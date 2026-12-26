package mining

import (
	"bytes"
	"galben.org/node/internal/block"
	"galben.org/node/internal/genesis"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/monetary"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/transaction"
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
	if got := retryRejected(v, base, rejected, funds, 4, 1); len(got) != 3 || funds[rejected[1].address].String() != before || rejected[0].tx == nil {
		t.Fatal("exhausted trial changed committed state")
	}
	if got := retryRejected(v, base, rejected, funds, 4, 2); len(got) != 4 || got[3].tx != rejected[1].tx {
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
	got := retryRejected(v, base, rejected, funds, 4, 4)
	if len(got) != 4 || got[2].tx != rejected[1].tx || got[3].tx != rejected[2].tx {
		t.Fatal("funding cycle split across attempts")
	}
	for _, key := range []*identity.PrivateKey{a, b} {
		if funds[address(key)].Cmp(must(monetary.ParseGLB("0.0999")).Units()) != 0 {
			t.Fatal("failed trial leaked credit or charged fees twice")
		}
	}
}
