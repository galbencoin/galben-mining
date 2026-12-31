// Selection order, funding between payments and replacement of newer ones.

package mining

import (
	"bytes"
	"galben.org/node/internal/block"
	"galben.org/node/internal/genesis"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/mempool"
	"galben.org/node/internal/monetary"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
	"galben.org/node/internal/validation"
	"slices"
	"sort"
	"testing"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestRefillAndStakeOwnership(t *testing.T) {
	key := must(identity.GenerateKey())
	other := must(identity.GenerateKey())
	chain := block.ChainID{1}
	g := must(genesis.CreateGenesisBlock(chain, 0, key))
	v := must(genesis.InitializeGenesisState(protocol.NetworkConfig{Mode: protocol.CompiledNetworkMode, ChainID: chain, GenesisBlockHash: g.Hash, Consensus: protocol.Consensus{BaseDifficulty: 1000, DifficultyGrowthInterval: 105120}}, must(g.MarshalBinary())))
	ctx := g.Header.Context(chain)
	amount := must(monetary.ParseGLB("0.1"))
	fee := must(monetary.ParseGLB("0.0001"))
	dest := transaction.Recipient{RecipientAddress: identity.Address{5}, Amount: amount}
	a := must(transaction.NewTransfer(0, 20, other.PublicKey(), dest, fee))
	b := must(transaction.NewTransfer(0, 20, key.PublicKey(), dest, fee))
	w := must(transaction.NewGenesisWithdrawal(0, 20, must(ctx.Hash(g.Body[0])), transaction.Recipient{RecipientAddress: identity.DeriveAddress(key.PublicKey()), Amount: must(monetary.ParseGLB("0.2"))}))
	backing := block.Body{a}
	body := selectSlots(v, []transaction.Transaction{a, b, w}, backing[:0], 0, 2)
	if len(body) != 2 || body[0] != b || body[1] != w || backing[0] != a {
		t.Fatal("refill or alias")
	}
}

func TestSharedWithdrawalReserve(t *testing.T) {
	key := must(identity.GenerateKey())
	chain := block.ChainID{1}
	g := must(genesis.CreateGenesisBlock(chain, 0, key))
	v := must(genesis.InitializeGenesisState(protocol.NetworkConfig{Mode: protocol.CompiledNetworkMode, ChainID: chain, GenesisBlockHash: g.Hash, Consensus: protocol.Consensus{BaseDifficulty: 1000, DifficultyGrowthInterval: 105120}}, must(g.MarshalBinary())))
	ctx := g.Header.Context(chain)
	source := must(ctx.Hash(g.Body[0]))
	reserve, ok := v.Reserve(source)
	if !ok {
		t.Fatal("missing reserve")
	}
	withdrawal := func(i byte) *transaction.GenesisWithdrawal {
		return must(transaction.NewGenesisWithdrawal(0, 20, source, transaction.Recipient{RecipientAddress: identity.Address{i}, Amount: reserve}))
	}
	a, b := withdrawal(1), withdrawal(2)
	body := selectSlots(v, []transaction.Transaction{a, b}, nil, 0, 2)
	if len(body) != 1 || body[0] != a {
		t.Fatal("reserve overspent or order changed")
	}
}

func TestLastSlotAfterLateCredit(t *testing.T) {
	funder := must(identity.GenerateKey())
	chain := block.ChainID{1}
	g := must(genesis.CreateGenesisBlock(chain, 0, funder))
	v := must(genesis.InitializeGenesisState(protocol.NetworkConfig{Mode: protocol.CompiledNetworkMode, ChainID: chain, GenesisBlockHash: g.Hash, Consensus: protocol.Consensus{BaseDifficulty: 1000, DifficultyGrowthInterval: 105120}}, must(g.MarshalBinary())))
	ctx := g.Header.Context(chain)
	fee := must(monetary.ParseGLB("0.0001"))
	dest := transaction.Recipient{RecipientAddress: identity.Address{5}, Amount: must(monetary.ParseGLB("0.1"))}
	var rejected []payment
	for range 3 {
		key := must(identity.GenerateKey())
		rejected = append(rejected, describe(must(transaction.NewTransfer(0, 20, key.PublicKey(), dest, fee))))
	}
	// Settlement visits deficient accounts in address order.
	sort.Slice(rejected, func(i, j int) bool {
		return bytes.Compare(rejected[i].address[:], rejected[j].address[:]) < 0
	})
	w := must(transaction.NewGenesisWithdrawal(0, 20, must(ctx.Hash(g.Body[0])), transaction.Recipient{RecipientAddress: identity.DeriveAddress(funder.PublicKey()), Amount: must(monetary.ParseGLB("0.9"))}))
	credit := must(transaction.NewTransfer(1, 20, funder.PublicKey(), transaction.Recipient{RecipientAddress: rejected[1].address, Amount: must(monetary.ParseGLB("0.2"))}, fee))
	other := must(transaction.NewTransfer(0, 20, funder.PublicKey(), dest, fee))
	entries := []transaction.Transaction{rejected[0].tx, rejected[1].tx, rejected[2].tx, credit, other, w}
	body := selectSlots(v, entries, nil, 1, 4)
	if len(body) != 4 || body[0] != other || body[1] != credit || body[2] != rejected[1].tx || body[3] != w {
		t.Fatal("missed late funding or changed sender order")
	}
	if got := selectSlots(v, entries[:3], nil, 1, 1); len(got) != 0 {
		t.Fatal("unfunded candidate selected")
	}
	base, funds := settle(v, nil, []payment{describe(w), describe(credit), describe(other)}, nil, nil)
	before := funds[rejected[1].address].String()
	if got := retryRejected(v, base, rejected, funds, 4, 0, 1); len(got) != 3 || funds[rejected[1].address].String() != before || rejected[0].tx == nil {
		t.Fatal("exhausted trial changed committed state")
	}
	if got := retryRejected(v, base, rejected, funds, 4, 0, 2); len(got) != 4 || got[3].tx != rejected[1].tx {
		t.Fatal("second candidate was within budget")
	}
}

func TestRetryFundingCycle(t *testing.T) {
	a, b := must(identity.GenerateKey()), must(identity.GenerateKey())
	chain := block.ChainID{1}
	g := must(genesis.CreateGenesisBlock(chain, 0, a))
	v := must(genesis.InitializeGenesisState(protocol.NetworkConfig{Mode: protocol.CompiledNetworkMode, ChainID: chain, GenesisBlockHash: g.Hash, Consensus: protocol.Consensus{BaseDifficulty: 1000, DifficultyGrowthInterval: 105120}}, must(g.MarshalBinary())))
	ctx := g.Header.Context(chain)
	source := must(ctx.Hash(g.Body[0]))
	address := func(k *identity.PrivateKey) identity.Address { return identity.DeriveAddress(k.PublicKey()) }
	credit := func(k *identity.PrivateKey) payment {
		return describe(must(transaction.NewGenesisWithdrawal(0, 20, source, transaction.Recipient{RecipientAddress: address(k), Amount: must(monetary.ParseGLB("0.1"))})))
	}
	send := func(from, to *identity.PrivateKey) payment {
		dest := transaction.Recipient{RecipientAddress: address(to), Amount: must(monetary.ParseGLB("0.2"))}
		return describe(must(transaction.NewTransfer(0, 20, from.PublicKey(), dest, must(monetary.ParseGLB("0.0001")))))
	}
	base, funds := settle(v, nil, []payment{credit(a), credit(b)}, nil, nil)
	rejected := []payment{send(must(identity.GenerateKey()), a), send(a, b), send(b, a)}
	got := retryRejected(v, base, rejected, funds, 4, 0, 4)
	if len(got) != 4 || got[2].tx != rejected[1].tx || got[3].tx != rejected[2].tx {
		t.Fatal("funding cycle split across attempts")
	}
	for _, key := range []*identity.PrivateKey{a, b} {
		if funds[address(key)].Cmp(must(monetary.ParseGLB("0.0999")).Units()) != 0 {
			t.Fatal("failed trial leaked credit or charged fees twice")
		}
	}
}

func selectSlots(v *state.View, entries []transaction.Transaction, stakes block.Body, ts uint64, slots int) block.Body {
	var transferIndex, withdrawalIndex int
	next := func(withdrawal bool) (transaction.Transaction, error) {
		i := &transferIndex
		if withdrawal {
			i = &withdrawalIndex
		}
		for *i < len(entries) {
			tx := entries[*i]
			(*i)++
			_, ok := tx.(*transaction.GenesisWithdrawal)
			if ok == withdrawal {
				return tx, nil
			}
		}
		return nil, nil
	}
	body, _ := selectFrom(v, next, stakes, ts, slots)
	return body
}

type selectionFixture struct {
	v      *state.View
	source state.ID
	chain  block.ChainID
}

func newSelection(rules protocol.BlockRules) selectionFixture {
	chain := block.ChainID{1}
	g := must(genesis.CreateGenesisBlock(chain, 0, must(identity.GenerateKey())))
	v := must(genesis.InitializeGenesisState(protocol.NetworkConfig{Mode: protocol.CompiledNetworkMode, ChainID: chain, GenesisBlockHash: g.Hash, Consensus: protocol.Consensus{BaseDifficulty: 2, DifficultyGrowthInterval: 105120}, Rules: rules}, must(g.MarshalBinary())))
	ctx := g.Header.Context(chain)
	return selectionFixture{v, must(ctx.Hash(g.Body[0])), chain}
}

func (f selectionFixture) credit(key *identity.PrivateKey, value string) *transaction.GenesisWithdrawal {
	return must(transaction.NewGenesisWithdrawal(0, 20, f.source, transaction.Recipient{RecipientAddress: identity.DeriveAddress(key.PublicKey()), Amount: must(monetary.ParseGLB(value))}))
}

func (f selectionFixture) pay(key *identity.PrivateKey, ts uint64, value, fee string) *transaction.Transfer {
	return f.send(key, identity.Address{5}, ts, value, fee)
}

func (f selectionFixture) send(key *identity.PrivateKey, to identity.Address, ts uint64, value, fee string) *transaction.Transfer {
	tx := must(transaction.NewTransfer(ts, 20, key.PublicKey(), transaction.Recipient{RecipientAddress: to, Amount: must(monetary.ParseGLB(value))}, must(monetary.ParseGLB(fee))))
	ctx := transaction.Context{ChainID: f.chain}
	if err := ctx.Sign(tx, key); err != nil {
		panic(err)
	}
	return tx
}

// choose admits the transactions in order and selects from the pool.
func (f selectionFixture) choose(t *testing.T, slots int, txs ...transaction.Transaction) block.Body {
	t.Helper()
	pool := mempool.New(must(validation.New(validation.DefaultLimits())), f.v, 1<<20)
	for _, tx := range txs {
		if r := pool.AddWithLock(tx, 100, nil); r.Status != validation.Valid && r.Status != validation.PendingFunding {
			t.Fatal(r)
		}
	}
	c, _, err := pool.Candidates(f.v.Tip())
	if err != nil {
		t.Fatal(err)
	}
	return must(selectFrom(f.v, c.Next, nil, 100, slots))
}

func timestamps(body block.Body, key *identity.PrivateKey) []uint64 {
	var out []uint64
	for _, tx := range body {
		if x, ok := tx.(*transaction.Transfer); ok && x.SenderPublicKey == key.PublicKey() {
			out = append(out, x.Timestamp)
		}
	}
	return out
}

func TestOldestPaymentFirst(t *testing.T) {
	f := newSelection(protocol.BlockRules{})
	a, b := must(identity.GenerateKey()), must(identity.GenerateKey())
	check := func(name string, got []uint64, want ...uint64) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatal(name, got, want)
		}
	}
	// The withdrawal uses the reserved slot and leaves one for transfers.
	for _, fee := range []string{"0.00000001", "0.00000002"} {
		body := f.choose(t, 2, f.pay(a, 20, "0.01", fee), f.pay(a, 10, "0.01", "0.00000001"), f.credit(a, "0.5"))
		check("single slot", timestamps(body, a), 10)
	}
	// A payment waits for the older ones of its sender, whatever its fee.
	body := f.choose(t, 5,
		f.pay(a, 10, "0.01", "0.00000001"), f.pay(a, 20, "0.01", "0.00000005"), f.pay(a, 30, "0.01", "0.00000004"),
		f.pay(b, 10, "0.01", "0.00000002"), f.pay(b, 20, "0.01", "0.00000003"),
		f.credit(a, "0.5"), f.credit(b, "0.5"))
	check("shared slots", timestamps(body, a), 10)
	check("shared slots", timestamps(body, b), 10, 20)
	// With funds for one payment and free slots the newest one must wait.
	body = f.choose(t, 10, f.pay(a, 20, "0.1", "0.00000002"), f.pay(a, 10, "0.1", "0.00000001"), f.credit(a, "0.15"))
	check("limited funds", timestamps(body, a), 10)
	// An older payment without funds does not hold back the next one.
	for _, slots := range []int{2, 10} {
		body = f.choose(t, slots, f.pay(a, 20, "0.1", "0.00000002"), f.pay(a, 10, "0.4", "0.00000001"), f.credit(a, "0.15"))
		check("unfunded predecessor", timestamps(body, a), 20)
	}
}

func TestRetryOldestFirst(t *testing.T) {
	f := newSelection(protocol.BlockRules{})
	key, other := must(identity.GenerateKey()), must(identity.GenerateKey())
	rejected := []payment{describe(f.pay(key, 30, "0.1", "0.00000003")), describe(f.pay(other, 5, "0.1", "0.00000001")), describe(f.pay(key, 10, "0.1", "0.00000001"))}
	sortHistories(rejected)
	if rejected[0].timestamp != 10 || rejected[1].timestamp != 5 || rejected[2].timestamp != 30 {
		t.Fatal("wrong retry order")
	}
	base, funds := settle(f.v, nil, []payment{describe(f.credit(key, "0.15"))}, nil, nil)
	got := retryRejected(f.v, base, rejected, funds, 2, 0, 4)
	if len(got) != 2 || got[1].timestamp != 10 {
		t.Fatal("newer payment retried first")
	}
}

// A credit that arrives after the first passes must reach the oldest payment,
// whatever the number of slots.
func TestOldestPaymentAcrossPasses(t *testing.T) {
	f := newSelection(protocol.BlockRules{})
	for slots := 3; slots <= 8; slots++ {
		a, funder := must(identity.GenerateKey()), must(identity.GenerateKey())
		credit := f.send(funder, identity.DeriveAddress(a.PublicKey()), 10, "0.15", "0.00000001")
		body := f.choose(t, slots,
			f.pay(a, 10, "0.1", "0.00000003"), f.pay(a, 20, "0.1", "0.00000003"), f.pay(a, 30, "0.1", "0.00000003"),
			credit, f.credit(funder, "0.5"))
		if got := timestamps(body, a); !slices.Equal(got, []uint64{10}) || len(timestamps(body, funder)) != 1 {
			t.Fatal(slots, got)
		}
	}
}

// The funder also has an older payment without funds. Restoring its credit must
// not favor the newer payment of the recipient in any address order.
func TestOldestPaymentAfterRestoredCredit(t *testing.T) {
	f := newSelection(protocol.BlockRules{})
	for i := range 8 {
		a, funder := must(identity.GenerateKey()), must(identity.GenerateKey())
		body := f.choose(t, 10,
			f.pay(a, 10, "0.1", "0.00000001"), f.pay(a, 20, "0.1", "0.00000001"),
			f.pay(funder, 10, "0.4", "0.00000001"), f.send(funder, identity.DeriveAddress(a.PublicKey()), 20, "0.12", "0.00000001"),
			f.credit(funder, "0.15"))
		if got := timestamps(body, a); !slices.Equal(got, []uint64{10}) || !slices.Equal(timestamps(body, funder), []uint64{20}) {
			t.Fatal(i, got)
		}
	}
}

// Dropping the replaced payment also drops the one that it funded.
func TestReplacedCredit(t *testing.T) {
	f := newSelection(protocol.BlockRules{})
	a, b := must(identity.GenerateKey()), must(identity.GenerateKey())
	older := describe(f.pay(a, 10, "0.1", "0.00000001"))
	newer := describe(f.send(a, identity.DeriveAddress(b.PublicKey()), 20, "0.1", "0.00000001"))
	base, funds := settle(f.v, nil, []payment{describe(f.credit(a, "0.15")), newer, describe(f.pay(b, 10, "0.05", "0.00000001"))}, nil, nil)
	if len(base) != 3 {
		t.Fatal("unfunded fixture")
	}
	got := preferOldest(f.v, nil, base, []payment{older}, funds, 0)
	if len(got) != 2 || got[1].tx != older.tx {
		t.Fatal("older payment not restored", len(got))
	}
}
