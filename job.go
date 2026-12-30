// Package mining keeps the template and signing operations on the Go side.
package mining

import (
	"errors"
	"math/big"
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/mempool"
	"galben.org/node/internal/monetary"
	"galben.org/node/internal/poas/asr"
	"galben.org/node/internal/poas/pos"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
	"galben.org/node/internal/validation"
)

// ErrClock reports a clock that moved back behind the job.
var ErrClock = errors.New("clock is earlier than the mining job")

// Challenge is the serialized header without its last field, the nonce.
type Challenge [block.HeaderSize - block.NonceSize]byte

// Nonce is the value that a worker searches for.
type Nonce [block.NonceSize]byte

// Job is a block template. It does not change after Ready. Seal writes the
// nonce and the signature to a copy.
type Job struct {
	candidate block.Block
	prefix    Challenge
	revision  uint64
	network   protocol.NetworkConfig
	ready     uint64
}

// Challenge returns the header bytes that a worker hashes before each nonce.
func (j *Job) Challenge() Challenge { return j.prefix }

// Ready starts the refresh interval when construction ends instead of when it
// begins. Call it at most once, before sharing the job.
func (j *Job) Ready(now uint64) { j.ready = now }

// Expired reports whether the job can no longer produce an acceptable block.
func (j *Job) Expired(parent *state.View, now uint64) bool {
	h := j.candidate.Header
	// Seal rejects every solution while the clock is behind the timestamp.
	return parent.Tip() != h.PreviousBlockHash || now < h.Timestamp || now >= h.ActivationTimestamp
}

// Refresh reports whether the job must be replaced. A pool change renews the
// template, but a solution already found stays valid until the job expires.
func (j *Job) Refresh(parent *state.View, pool *mempool.Pool, now uint64, interval time.Duration) bool {
	if j.Expired(parent, now) {
		return true
	}
	_, _, _, rev := pool.Stats()
	return now >= j.ready && now-j.ready >= uint64(interval/time.Second) && rev != j.revision
}

// Build creates a block template on top of parent, dated now. It selects the
// transactions, calculates the rewards and the target, and runs the
// transition to confirm that the block will be valid.
func Build(parent *state.View, pool *mempool.Pool, pk identity.PublicKey, pay identity.Address, deposits []*transaction.StakeDeposit, now uint64) (*Job, error) {
	if parent == nil {
		return nil, block.ErrFormat
	}
	cfg := parent.Config()
	rules := block.RulesFor(cfg)
	// Check the count before verifying any signature.
	if len(deposits) > rules.MaxTransactionsPerBlock-block.RewardPaymentCount || len(deposits) > (rules.MaxBlockSize-block.MinOrdinaryBlockSize)/transaction.StakeDepositSize {
		return nil, block.ErrFormat
	}
	prev, ok := parent.Header(parent.Height())
	if !ok {
		return nil, state.ErrContext
	}
	if now < prev.ActivationTimestamp {
		return nil, protocol.ErrBeforeParent
	}
	activation, err := protocol.BlockInterval(rules.MinimumBlockInterval).Activation(now)
	if err != nil {
		return nil, err
	}
	height := parent.Height() + 1
	ancestors, err := parent.Ancestors()
	if err != nil {
		return nil, err
	}
	// The activity proof depends only on the producer and the ancestors.
	proof, err := asr.WindowSize(rules.ASRWindow).Generate(cfg.ChainID, pk, height, parent.Tip(), ancestors)
	if err != nil {
		return nil, err
	}
	h := block.Header{Height: height, Version: block.Version, PublicKey: pk, PreviousBlockHash: parent.Tip(), Timestamp: now, ActivationTimestamp: activation, FirstBlockHash: proof.FirstBlockHash, ActivityProof: proof.ActivityProof}
	ctx := h.Context(cfg.ChainID)
	var extra block.Body
	seen := map[state.ID]bool{}
	for _, d := range deposits {
		if d == nil {
			return nil, block.ErrFormat
		}
		// Copy each deposit so that the caller cannot modify the template.
		stake := *d
		if err = ctx.Verify(&stake, stake.SenderPublicKey); err != nil {
			return nil, err
		}
		id, e := ctx.Hash(&stake)
		if e != nil {
			return nil, e
		}
		if seen[id] {
			return nil, state.ErrDuplicate
		}
		seen[id] = true
		extra = append(extra, &stake)
	}
	if err = checkStake(parent, height, rules, extra); err != nil {
		return nil, err
	}
	// The remaining slots are filled from the mempool.
	entries, rev, err := pool.Candidates(parent.Tip())
	if err != nil {
		return nil, err
	}
	extra, err = selectFrom(parent, entries.Next, extra, now, rules.MaxTransactionsPerBlock-block.RewardPaymentCount-len(extra))
	if err != nil {
		return nil, err
	}
	fees, err := transaction.TotalFees(extra)
	if err != nil {
		return nil, err
	}
	history, err := parent.FeeHistory()
	if err != nil {
		return nil, err
	}
	base, err := monetary.BlockSubsidy(height, history)
	if err != nil {
		return nil, err
	}
	subsidy, err := transaction.NewBlockSubsidy(transaction.Recipient{RecipientAddress: pay, Amount: base})
	if err != nil {
		return nil, err
	}
	fee, err := transaction.NewFeePayment(transaction.Recipient{RecipientAddress: pay, Amount: fees})
	if err != nil {
		return nil, err
	}
	// The subsidy and the fee payment always take the first two positions.
	body := append(block.Body{subsidy, fee}, extra...)
	h.TransactionCount = uint32(len(body))
	// The target depends on the fees, so it is calculated after the
	// selection.
	h.PowTarget, err = cfg.Consensus.Target(height, fees)
	if err != nil {
		return nil, err
	}
	h.MerkleRoot, err = body.MerkleRoot(&ctx)
	if err != nil {
		return nil, err
	}
	b := block.Block{Body: body, Header: h}
	// Prepare also validates the body under the same rules.
	t, err := parent.Prepare(&b)
	if err != nil {
		return nil, err
	}
	if err = t.CheckStake(); err != nil {
		return nil, err
	}
	if err = t.CheckRewards(); err != nil {
		return nil, err
	}
	// The nonce is the last field, so the prefix is everything before it.
	raw, err := h.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return &Job{b, Challenge(raw[:len(Challenge{})]), rev, cfg, now}, nil
}

// checkStake rejects missing or unfunded deposits before selecting payments.
// Prepare and CheckStake remain the final checks.
func checkStake(parent *state.View, height uint64, rules block.Rules, deposits block.Body) error {
	required, err := pos.RequiredStakeFrom(height, rules.StakeActivationHeight)
	if err != nil {
		return err
	}
	var staker state.Address
	total, cost := new(big.Int), new(big.Int)
	for i, tx := range deposits {
		d := tx.(*transaction.StakeDeposit)
		a := identity.DeriveAddress(d.SenderPublicKey)
		if i > 0 && a != staker {
			return block.ErrFormat
		}
		staker = a
		total.Add(total, d.Amount.Units())
		cost.Add(cost, monetary.Sum(d.Amount, d.Fee))
	}
	if total.Cmp(required.Units()) < 0 || cost.Cmp(parent.NextFunds(staker)) > 0 {
		return state.ErrStake
	}
	return nil
}

// Complete never accepts a block, target or digest supplied by the worker.
func (j *Job) Complete(nonce Nonce, parent *state.View, v *validation.Validator, signer block.Signer, now uint64) ([]byte, error) {
	raw, err := j.Seal(nonce, parent, signer, now)
	if err != nil {
		return nil, err
	}
	r := v.ValidateBytes(parent, raw, now)
	if r.Err != nil {
		return nil, r.Err
	}
	if r.Status != validation.Valid && r.Status != validation.PendingActivation {
		return nil, errors.New("candidate not ready")
	}
	return raw, nil
}

// Seal signs the candidate. The caller must validate the returned frame.
func (j *Job) Seal(nonce Nonce, parent *state.View, signer block.Signer, now uint64) ([]byte, error) {
	// Struct assignment copies the header, which leaves the template
	// unchanged.
	b := j.candidate
	if parent == nil || parent.Config() != j.network || parent.Tip() != b.Header.PreviousBlockHash {
		return nil, state.ErrParent
	}
	if sk, ok := signer.(*identity.PrivateKey); signer == nil || ok && !sk.Valid() || signer.PublicKey() != b.Header.PublicKey {
		return nil, identity.ErrSignature
	}
	if now < b.Header.Timestamp {
		return nil, ErrClock
	}
	b.Header.Nonce = nonce
	hash, err := b.Header.Hash()
	if err != nil {
		return nil, err
	}
	// Check the work before using the signing key.
	fees, err := transaction.TotalFees(b.Body)
	if err != nil {
		return nil, err
	}
	if err = j.network.Consensus.Verify(b.Header.Height, fees, hash, b.Header.PowTarget); err != nil {
		return nil, err
	}
	rules := block.RulesFor(j.network)
	if err = b.SignWithRules(j.network.ChainID, signer, rules); err != nil {
		return nil, err
	}
	return b.MarshalWithRules(rules)
}
