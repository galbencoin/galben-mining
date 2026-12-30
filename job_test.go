// Life cycle of a mining job and validity of its blocks.

package mining

import (
	"bytes"
	"errors"
	"math/big"
	"math/rand"
	"testing"
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/mempool"
	"galben.org/node/internal/monetary"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
	"galben.org/node/internal/validation"
)

type jobFixture struct {
	selectionFixture
	key       *identity.PrivateKey
	validator *validation.Validator
	pool      *mempool.Pool
	now       uint64
}

func newJobs(rules protocol.BlockRules) *jobFixture {
	f := newSelection(rules)
	validator := must(validation.New(validation.DefaultLimits()))
	return &jobFixture{f, must(identity.GenerateKey()), validator, mempool.New(validator, f.v, 1<<24), 1}
}

func (f *jobFixture) build(deposits ...*transaction.StakeDeposit) (*Job, error) {
	return Build(f.v, f.pool, f.key.PublicKey(), identity.DeriveAddress(f.key.PublicKey()), deposits, f.now)
}

func (f *jobFixture) add(t *testing.T, tx transaction.Transaction) {
	t.Helper()
	if r := f.pool.Add(tx, f.now); r.Status != validation.Valid && r.Status != validation.PendingFunding {
		t.Fatal(r)
	}
}

// solve sees only the challenge, like a worker.
func solve(c Challenge, valid bool) Nonce {
	var h block.Header
	if err := h.UnmarshalBinary(append(c[:], make([]byte, block.NonceSize)...)); err != nil {
		panic(err)
	}
	for ; ; h.Nonce[len(h.Nonce)-1]++ {
		hash := must(h.Hash())
		if (bytes.Compare(hash[:], h.PowTarget[:]) < 0) == valid {
			return h.Nonce
		}
	}
}

// mine completes one job and activates its block.
func (f *jobFixture) mine(t *testing.T, deposits ...*transaction.StakeDeposit) block.Body {
	t.Helper()
	j, err := f.build(deposits...)
	if err != nil {
		t.Fatal(err)
	}
	raw := must(j.Complete(solve(j.Challenge(), true), f.v, f.validator, f.key, f.now))
	f.now = j.candidate.Header.ActivationTimestamp
	r := f.validator.ValidateBytes(f.v, raw, f.now)
	if r.Status != validation.Valid {
		t.Fatal(r)
	}
	if err := r.View().Audit(); err != nil {
		t.Fatal(err)
	}
	f.v = r.View()
	f.pool.Rebase(f.v, nil, f.now)
	return j.candidate.Body
}

func TestJobCompletion(t *testing.T) {
	f := newJobs(protocol.BlockRules{})
	sender := must(identity.GenerateKey())
	f.add(t, f.credit(sender, "0.5"))
	f.add(t, f.pay(sender, 0, "0.1", "0.00000003"))
	batch := must(transaction.NewBatchTransfer(1, 20, sender.PublicKey(), []transaction.Recipient{
		{RecipientAddress: identity.Address{6}, Amount: must(monetary.ParseGLB("0.1"))},
		{RecipientAddress: identity.Address{7}, Amount: must(monetary.ParseGLB("0.2"))},
	}, must(monetary.ParseGLB("0.00000004"))))
	ctx := transaction.Context{ChainID: f.chain}
	if err := ctx.Sign(batch, sender); err != nil {
		t.Fatal(err)
	}
	f.add(t, batch)
	j := must(f.build())
	challenge := j.Challenge()
	challenge[0] ^= 1
	if j.Challenge() == challenge {
		t.Fatal("shared challenge")
	}
	challenge = j.Challenge()
	nonce, activation := solve(challenge, true), j.candidate.Header.ActivationTimestamp
	if fees := must(transaction.TotalFees(j.candidate.Body)); len(j.candidate.Body) != block.RewardPaymentCount+3 || fees != must(monetary.ParseGLB("0.00000007")) {
		t.Fatal("incomplete candidate", len(j.candidate.Body), fees)
	}
	for _, x := range []struct {
		now    uint64
		status validation.Status
	}{{f.now, validation.PendingActivation}, {activation - 1, validation.PendingActivation}, {activation, validation.Valid}} {
		raw, err := j.Complete(nonce, f.v, f.validator, f.key, x.now)
		if err != nil {
			t.Fatal(x.now, err)
		}
		if r := f.validator.ValidateBytes(f.v, raw, x.now); r.Status != x.status || r.View().Balance(identity.Address{7}) != must(monetary.ParseGLB("0.2")) {
			t.Fatal(x.now, r)
		}
	}
	if j.Challenge() != challenge {
		t.Fatal("completion changed the job")
	}
	other := newJobs(protocol.BlockRules{})
	for _, x := range []struct {
		name   string
		nonce  Nonce
		parent *state.View
		signer block.Signer
		now    uint64
		want   error
	}{
		{"missing parent", nonce, nil, f.key, f.now, state.ErrParent},
		{"other parent", nonce, other.v, f.key, f.now, state.ErrParent},
		{"missing signer", nonce, f.v, nil, f.now, identity.ErrSignature},
		{"empty signer", nonce, f.v, &identity.PrivateKey{}, f.now, identity.ErrSignature},
		{"other signer", nonce, f.v, sender, f.now, identity.ErrSignature},
		{"earlier clock", nonce, f.v, f.key, f.now - 1, ErrClock},
		{"insufficient work", solve(challenge, false), f.v, f.key, f.now, nil},
	} {
		if raw, err := j.Seal(x.nonce, x.parent, x.signer, x.now); raw != nil || err == nil || x.want != nil && !errors.Is(err, x.want) {
			t.Fatal(x.name, err)
		}
		if raw, err := j.Complete(x.nonce, x.parent, f.validator, x.signer, x.now); raw != nil || err == nil || x.want != nil && !errors.Is(err, x.want) {
			t.Fatal(x.name, err)
		}
	}
	f.mine(t)
	if raw, err := j.Seal(nonce, f.v, f.key, f.now); raw != nil || !errors.Is(err, state.ErrParent) {
		t.Fatal("superseded job", err)
	}
	if _, err := Build(nil, f.pool, f.key.PublicKey(), identity.Address{1}, nil, f.now); !errors.Is(err, block.ErrFormat) {
		t.Fatal("missing parent", err)
	}
	if _, err := Build(f.v, f.pool, f.key.PublicKey(), identity.Address{1}, nil, f.now-1); !errors.Is(err, protocol.ErrBeforeParent) {
		t.Fatal("inactive parent", err)
	}
}

func TestJobRefresh(t *testing.T) {
	const interval = 3
	f := newJobs(protocol.BlockRules{})
	j := must(f.build())
	activation := j.candidate.Header.ActivationTimestamp
	check := func(name string, now uint64, want bool) {
		t.Helper()
		if got := j.Refresh(f.v, f.pool, now, interval*time.Second); got != want {
			t.Fatal(name, now, got)
		}
		_, err := j.Seal(solve(j.Challenge(), true), f.v, f.key, now)
		if errors.Is(err, ErrClock) && !want {
			t.Fatal("retained a job that cannot be sealed", now)
		}
	}
	check("earlier clock", f.now-1, true)
	check("new job", f.now, false)
	check("unchanged pool", activation-1, false)
	check("activation", activation, true)
	f.add(t, f.credit(f.key, "0.1"))
	check("changed pool", f.now+interval-1, false)
	check("changed pool", f.now+interval, true)
	if j.Expired(f.v, f.now) || j.Expired(f.v, f.now+interval) || j.Expired(f.v, activation-1) || !j.Expired(f.v, f.now-1) || !j.Expired(f.v, activation) {
		t.Fatal("expiration does not depend only on the clock and the parent")
	}
	// Construction took longer than the interval and the pool changed meanwhile.
	ready := f.now + interval + 1
	j.Ready(ready)
	check("just ready", ready, false)
	check("clock behind construction", ready-1, false)
	check("elapsed interval", ready+interval-1, false)
	check("elapsed interval", ready+interval, true)
	f.mine(t)
	check("other parent", ready, true)
	if !j.Expired(f.v, ready) {
		t.Fatal("job outlived its parent")
	}
}

func (f *jobFixture) deposit(key *identity.PrivateKey, value string) *transaction.StakeDeposit {
	d := must(transaction.NewStakeDeposit(key.PublicKey(), must(monetary.ParseGLB(value)), must(monetary.ParseGLB("0.00000001"))))
	h := block.Header{PreviousBlockHash: f.v.Tip(), PublicKey: f.key.PublicKey()}
	h.ActivationTimestamp = must(protocol.BlockInterval(block.MinimumBlockInterval).Activation(f.now))
	ctx := h.Context(f.chain)
	if err := ctx.Sign(d, key); err != nil {
		panic(err)
	}
	return d
}

func TestBuildDeposits(t *testing.T) {
	f := newJobs(protocol.BlockRules{})
	for f.v.Height()+1 < block.DefaultRules().StakeActivationHeight {
		f.mine(t)
	}
	other := must(identity.GenerateKey())
	valid, forged := f.deposit(f.key, "5"), f.deposit(f.key, "5")
	forged.Amount = must(monetary.ParseGLB("6"))
	pool := f.pool
	f.pool = nil // Every deposit must be rejected before reading the pool.
	for _, x := range []struct {
		name     string
		deposits []*transaction.StakeDeposit
		want     error
	}{
		{"missing", nil, state.ErrStake},
		{"insufficient", []*transaction.StakeDeposit{f.deposit(f.key, "4.99999999")}, state.ErrStake},
		{"unfunded", []*transaction.StakeDeposit{f.deposit(other, "5")}, state.ErrStake},
		{"exceeds balance", []*transaction.StakeDeposit{f.deposit(f.key, "1000")}, state.ErrStake},
		{"nil", []*transaction.StakeDeposit{nil}, block.ErrFormat},
		{"two owners", []*transaction.StakeDeposit{valid, f.deposit(other, "5")}, block.ErrFormat},
		{"duplicate", []*transaction.StakeDeposit{valid, valid}, state.ErrDuplicate},
		{"forged", []*transaction.StakeDeposit{forged}, identity.ErrSignature},
	} {
		if j, err := f.build(x.deposits...); j != nil || !errors.Is(err, x.want) {
			t.Fatal(x.name, err)
		}
	}
	f.pool = pool
	// The candidate keeps its own copies. Payments cannot spend the deposit.
	f.add(t, f.pay(f.key, 0, "95.1", "0.00000001"))
	parts := []*transaction.StakeDeposit{f.deposit(f.key, "2"), f.deposit(f.key, "3")}
	j := must(f.build(parts...))
	want := *parts[0]
	parts[0].Amount = must(monetary.ParseGLB("9"))
	if len(j.candidate.Body) != block.RewardPaymentCount+2 || *j.candidate.Body[2].(*transaction.StakeDeposit) != want {
		t.Fatal("candidate shares a deposit or spends it twice")
	}
	if _, err := j.Complete(solve(j.Challenge(), true), f.v, f.validator, f.key, f.now); err != nil {
		t.Fatal(err)
	}
	if body := f.mine(t, valid); len(body) != block.RewardPaymentCount+1 {
		t.Fatal("unexpected body", len(body))
	}
}

// randomChain mines random payments among a few accounts. It fails if a block
// is invalid or if a payment enters while the pool keeps an older one of the
// same sender that needs neither more funds nor more space.
func randomChain(t *testing.T, seed int64, rules protocol.BlockRules) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	f := newJobs(rules)
	var keys []*identity.PrivateKey
	for i := range 5 {
		keys = append(keys, identity.NewKeyFromSeed([identity.SeedSize]byte{byte(i), byte(seed)}))
	}
	value := func(limit int) monetary.Amount {
		return must(monetary.FromUnits(big.NewInt(int64(transaction.MinimumPayment + rng.Intn(limit)))))
	}
	ctx := transaction.Context{ChainID: f.chain}
	ts, until := uint64(0), uint64(0)
	for range 8 {
		until = f.v.Height() + 20
		for range rng.Intn(14) {
			i := rng.Intn(len(keys))
			key := keys[i]
			fee := must(monetary.FromUnits(big.NewInt(int64(transaction.MinimumFee + rng.Intn(transaction.MaximumFee)))))
			var recipients []transaction.Recipient
			for k := 1; k < len(keys); k++ {
				a := identity.DeriveAddress(keys[(i+k)%len(keys)].PublicKey())
				recipients = append(recipients, transaction.Recipient{RecipientAddress: a, Amount: value(500_000)})
			}
			var tx transaction.Transaction
			switch rng.Intn(6) {
			case 0:
				tx = must(transaction.NewGenesisWithdrawal(ts, until, f.source, transaction.Recipient{RecipientAddress: identity.DeriveAddress(key.PublicKey()), Amount: value(3_000_000)}))
			case 1:
				tx = must(transaction.NewBatchTransfer(ts, until, key.PublicKey(), recipients, fee))
			default:
				recipients[0].Amount = value(2_500_000)
				tx = must(transaction.NewTransfer(ts, until, key.PublicKey(), recipients[0], fee))
			}
			if _, ok := tx.(*transaction.GenesisWithdrawal); !ok {
				if err := ctx.Sign(tx, key); err != nil {
					t.Fatal(err)
				}
			}
			f.pool.Add(tx, f.now)
			ts = min(ts+1, f.now+protocol.MaxFutureTimestamp)
		}
		before, _, err := f.pool.Snapshot(f.v.Tip())
		if err != nil {
			t.Fatal(err)
		}
		created := f.now
		included := map[state.ID]bool{}
		for _, tx := range f.mine(t) {
			included[must(ctx.Hash(tx))] = true
		}
		newest := map[stream]payment{}
		for _, tx := range before {
			if p := describe(tx); included[must(ctx.Hash(tx))] && p.timestamp >= newest[p.stream].timestamp {
				newest[p.stream] = p
			}
		}
		for _, tx := range before {
			p := describe(tx)
			last, ok := newest[p.stream]
			if ok && !p.withdrawal && !included[must(ctx.Hash(tx))] && p.timestamp < min(last.timestamp, created) && p.cost().Cmp(last.cost()) <= 0 && len(p.recipients) <= len(last.recipients) {
				t.Fatalf("seed %d: payment at %d invalidated by the one at %d", seed, p.timestamp, last.timestamp)
			}
		}
	}
}

func TestRandomChains(t *testing.T) {
	for seed := range int64(8) {
		randomChain(t, seed, protocol.BlockRules{})
	}
}
