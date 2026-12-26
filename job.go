// Package mining keeps the template and signing operations on the Go side.
package mining

import (
	"errors"
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/mempool"
	"galben.org/node/internal/monetary"
	"galben.org/node/internal/poas/asr"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
	"galben.org/node/internal/validation"
)

type Challenge [block.HeaderSize - block.NonceSize]byte
type Nonce [block.NonceSize]byte
type Job struct {
	candidate block.Block
	prefix    Challenge
	revision  uint64
	network   protocol.NetworkConfig
}

func (j *Job) Challenge() Challenge { return j.prefix }
func (j *Job) Refresh(parent *state.View, pool *mempool.Pool, now uint64, interval time.Duration) bool {
	h := j.candidate.Header
	if parent.Tip() != h.PreviousBlockHash || now >= h.ActivationTimestamp {
		return true
	}
	_, _, _, rev := pool.Stats()
	return now >= h.Timestamp && now-h.Timestamp >= uint64(interval/time.Second) && rev != j.revision
}

func Build(parent *state.View, pool *mempool.Pool, pk identity.PublicKey, pay identity.Address, deposits []*transaction.StakeDeposit, now uint64) (*Job, error) {
	if parent == nil {
		return nil, block.ErrFormat
	}
	cfg := parent.Config()
	rules := block.RulesFor(cfg)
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
	body := append(block.Body{subsidy, fee}, extra...)
	h.TransactionCount = uint32(len(body))
	h.PowTarget, err = cfg.Consensus.Target(height, fees)
	if err != nil {
		return nil, err
	}
	h.MerkleRoot, err = body.MerkleRoot(&ctx)
	if err != nil {
		return nil, err
	}
	b := block.Block{Body: body, Header: h}
	if err = b.CheckBodyWithRules(rules); err != nil {
		return nil, err
	}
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
	raw, err := h.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return &Job{b, Challenge(raw[:len(Challenge{})]), rev, cfg}, nil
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
	b := j.candidate
	if parent == nil || parent.Config() != j.network || parent.Tip() != b.Header.PreviousBlockHash {
		return nil, state.ErrParent
	}
	if sk, ok := signer.(*identity.PrivateKey); signer == nil || ok && !sk.Valid() || signer.PublicKey() != b.Header.PublicKey {
		return nil, identity.ErrSignature
	}
	if now < b.Header.Timestamp {
		return nil, protocol.ErrBeforeParent
	}
	b.Header.Nonce = nonce
	hash, err := b.Header.Hash()
	if err != nil {
		return nil, err
	}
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
