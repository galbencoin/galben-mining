//go:build testnet

// Transaction selection under reduced block limits.

package mining

import (
	"errors"
	"math/rand"
	"testing"

	"galben.org/node/internal/block"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/monetary"
	"galben.org/node/internal/transaction"
)

// Payments without funds must not use up the space or the attempts of a block.
func TestUnfundedPaymentsKeepCapacity(t *testing.T) {
	transfers := func(count, slots int) block.Rules {
		r := block.DefaultRules()
		r.MaxBlockSize = block.MinOrdinaryBlockSize + count*transaction.TransferSize
		r.MaxTransactionsPerBlock = block.RewardPaymentCount + slots
		return r
	}
	for _, x := range []struct {
		rules            block.Rules
		unfunded, funded int
	}{
		{transfers(1, 1), 1, 1},
		{transfers(10, 100), 0, 5},
		{transfers(10, 100), 9, 5},
		{transfers(10, 100), 10, 5},
		{transfers(10, 100), 20, 5},
		{transfers(100, 2), 40, 1},
	} {
		f := newJobs(x.rules)
		var keys []*identity.PrivateKey
		for range x.funded {
			keys = append(keys, must(identity.GenerateKey()))
			f.add(t, f.credit(keys[len(keys)-1], "0.1"))
		}
		for range x.funded {
			f.mine(t)
		}
		for range x.unfunded {
			f.add(t, f.pay(must(identity.GenerateKey()), 1, "0.01", "0.0001"))
		}
		for _, key := range keys {
			f.add(t, f.pay(key, 1, "0.01", "0.00000001"))
		}
		if body := f.mine(t); len(body) != block.RewardPaymentCount+x.funded {
			t.Fatal("funded payments left out", x.unfunded, len(body)-block.RewardPaymentCount)
		}
	}
}

// Unfunded payments leave room for a transfer, but not for a funded batch. The
// batch returns when they are discarded, before a newer transfer of its sender.
func TestSkippedPaymentReturns(t *testing.T) {
	const batchSize = transaction.BatchTransferBaseSize + 20*transaction.RecipientSize
	for _, x := range []struct{ space, unfunded, want int }{
		{batchSize + transaction.TransferSize - 1, 1, 1},
		{2*transaction.TransferSize + batchSize - 1, 2, 2},
	} {
		r := block.DefaultRules()
		r.MaxBlockSize = block.MinOrdinaryBlockSize + x.space
		f := newJobs(r)
		key := must(identity.GenerateKey())
		f.add(t, f.credit(key, "0.5"))
		f.mine(t)
		var recipients []transaction.Recipient
		for i := range byte(20) {
			recipients = append(recipients, transaction.Recipient{RecipientAddress: identity.Address{i + 1}, Amount: must(monetary.ParseGLB("0.001"))})
		}
		batch := must(transaction.NewBatchTransfer(1, 20, key.PublicKey(), recipients, must(monetary.ParseGLB("0.00000002"))))
		ctx := transaction.Context{ChainID: f.chain}
		if err := ctx.Sign(batch, key); err != nil {
			t.Fatal(err)
		}
		for range x.unfunded {
			f.add(t, f.pay(must(identity.GenerateKey()), 1, "0.01", "0.0001"))
		}
		f.add(t, batch)
		f.add(t, f.pay(key, 2, "0.01", "0.00000002"))
		body := f.mine(t)[block.RewardPaymentCount:]
		if len(body) != x.want || body[0].TypeCode() != transaction.TypeBatchTransfer {
			t.Fatal("skipped batch did not return", x.space, len(body))
		}
	}
}

func TestRandomChainsReducedRules(t *testing.T) {
	for seed := range int64(16) {
		rng := rand.New(rand.NewSource(seed))
		r := block.DefaultRules()
		r.MaxTransactionsPerBlock = block.RewardPaymentCount + 1 + rng.Intn(12)
		if seed%2 == 0 {
			r.MaxBlockSize = block.MinOrdinaryBlockSize + transaction.StakeDepositSize + rng.Intn(6*transaction.TransferSize)
		}
		randomChain(t, seed, r)
	}
}

// Deposits and payments share both limits of the block.
func TestDepositsShareLimits(t *testing.T) {
	const payments = 4
	for _, x := range []struct{ slots, space, deposits, want int }{
		{3, payments, 1, 2},
		{3, payments, 2, 1},
		{3, payments, 3, 0},
		{3, payments, 4, -1},
		{10, 2, 1, 2},
		{10, 0, 2, 0},
		{10, -1, 3, -1},
	} {
		r := block.DefaultRules()
		r.StakeActivationHeight = 20
		r.MaxTransactionsPerBlock = block.RewardPaymentCount + x.slots
		r.MaxBlockSize = block.MinOrdinaryBlockSize + x.deposits*transaction.StakeDepositSize + x.space*transaction.TransferSize
		f := newJobs(r)
		f.mine(t)
		f.mine(t)
		for i := range uint64(payments) {
			f.add(t, f.pay(f.key, i, "0.01", "0.00000001"))
		}
		var deposits []*transaction.StakeDeposit
		for i := range x.deposits {
			deposits = append(deposits, f.deposit(f.key, []string{"1", "2", "3", "4"}[i]))
		}
		if x.want < 0 {
			if j, err := f.build(deposits...); j != nil || !errors.Is(err, block.ErrFormat) {
				t.Fatal("too many deposits", x, err)
			}
			continue
		}
		if body := f.mine(t, deposits...); len(body) != block.RewardPaymentCount+x.deposits+x.want {
			t.Fatal("limits not shared", x, len(body))
		}
	}
}

// A funded payment that does not fit must not displace the ones that do.
func TestFundedPaymentsRespectSize(t *testing.T) {
	const batchSize = transaction.BatchTransferBaseSize + 20*transaction.RecipientSize
	for _, spare := range []int{0, 1} {
		r := block.DefaultRules()
		r.MaxBlockSize = block.MinOrdinaryBlockSize + transaction.TransferSize + batchSize - spare
		f := newJobs(r)
		a, b := must(identity.GenerateKey()), must(identity.GenerateKey())
		for _, key := range []*identity.PrivateKey{a, b} {
			f.add(t, f.credit(key, "0.4"))
			f.mine(t)
		}
		var recipients []transaction.Recipient
		for i := range byte(20) {
			recipients = append(recipients, transaction.Recipient{RecipientAddress: identity.Address{i + 1}, Amount: must(monetary.ParseGLB("0.001"))})
		}
		batch := must(transaction.NewBatchTransfer(1, 20, b.PublicKey(), recipients, must(monetary.ParseGLB("0.00000001"))))
		ctx := transaction.Context{ChainID: f.chain}
		if err := ctx.Sign(batch, b); err != nil {
			t.Fatal(err)
		}
		f.add(t, f.pay(a, 1, "0.01", "0.00000002"))
		f.add(t, batch)
		body := f.mine(t)[block.RewardPaymentCount:]
		if len(body) != 2-spare || body[0].TypeCode() != transaction.TypeTransfer {
			t.Fatal("wrong selection by size", spare, len(body))
		}
	}
}
