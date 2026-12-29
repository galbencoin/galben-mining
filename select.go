package mining

import (
	"bytes"
	"math/big"
	"slices"
	"sort"

	"galben.org/node/internal/block"
	"galben.org/node/internal/config"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/monetary"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

type stream struct {
	address    state.Address
	withdrawal bool
}

type payment struct {
	tx transaction.Transaction
	stream
	timestamp  uint64
	fee        state.Amount
	recipients []transaction.Recipient
}

func describe(tx transaction.Transaction) payment {
	var p payment
	p.tx = tx
	switch x := tx.(type) {
	case *transaction.Transfer:
		p.address = identity.DeriveAddress(x.SenderPublicKey)
		p.timestamp = x.Timestamp
		p.fee = x.Fee
		p.recipients = []transaction.Recipient{{RecipientAddress: x.RecipientAddress, Amount: x.Amount}}
	case *transaction.BatchTransfer:
		p.address = identity.DeriveAddress(x.SenderPublicKey)
		p.timestamp = x.Timestamp
		p.fee = x.Fee
		p.recipients = x.Recipients
	case *transaction.GenesisWithdrawal:
		p.address = x.RecipientAddress
		p.timestamp = x.Timestamp
		p.withdrawal = true
	}
	return p
}

func selectBody(v *state.View, entries []transaction.Transaction, stakes block.Body, ts uint64) block.Body {
	slots := block.RulesFor(v.Config()).MaxTransactionsPerBlock - block.RewardPaymentCount - len(stakes)
	return selectSlots(v, entries, stakes, ts, slots)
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

func selectFrom(v *state.View, next func(bool) (transaction.Transaction, error), stakes block.Body, ts uint64, slots int) (block.Body, error) {
	const maxPasses = 16
	rules := block.RulesFor(v.Config())
	remaining := rules.MaxBlockSize - block.MinOrdinaryBlockSize - len(stakes)*transaction.StakeDepositSize
	var selected []payment
	held := map[stream]bool{}
	reserves := map[state.ID]*big.Int{}
	fill := func(withdrawal bool, limit int) error {
		for len(selected) < limit {
			tx, err := next(withdrawal)
			if err != nil || tx == nil {
				return err
			}
			if transaction.ValidateInBlock(tx, ts, v.Height()+1) != nil {
				continue
			}
			size := block.TransactionSize(tx, rules)
			if size > rules.MaxBlockSize {
				continue
			}
			p := describe(tx)
			if held[p.stream] {
				continue
			}
			if rules.MaxBlockSize < block.MaxBlockSize && size > remaining {
				// A newer payment would invalidate this one if it has funds.
				kept, _ := settle(v, nil, []payment{p}, nil, nil)
				held[p.stream] = !withdrawal && len(kept) != 0
				continue
			}
			if w, ok := tx.(*transaction.GenesisWithdrawal); ok {
				left := reserves[w.GenesisTransactionHash]
				if left == nil {
					n, _ := v.Reserve(w.GenesisTransactionHash)
					left = n.Units()
					reserves[w.GenesisTransactionHash] = left
				}
				if left.Cmp(w.Amount.Units()) < 0 {
					continue
				}
				left.Sub(left, w.Amount.Units())
			}
			// Keep space for rejected payments until the final retry pass.
			remaining -= size
			selected = append(selected, p)
		}
		return nil
	}
	reserved := min(slots, rules.MaxTransactionsPerBlock*config.GenesisWithdrawalReservedPercent/100)
	if err := fill(true, reserved); err != nil {
		return nil, err
	}
	var rejected []payment
	var funds map[state.Address]*big.Int
	// Each pass consumes new candidates.
	for pass := 0; pass < maxPasses && len(selected) < slots; pass++ {
		before := len(selected)
		if err := fill(false, slots); err != nil {
			return nil, err
		}
		if err := fill(true, slots); err != nil {
			return nil, err
		}
		if len(selected) == before && pass > 0 {
			break
		}
		selected, funds = settle(v, stakes, selected, &rejected, nil)
	}
	// Local selection policy only. Charge every candidate examined, including
	// overlap between trials, independently of the consensus limits.
	retryBudget := max(64, 2*(slots-len(selected)))
	sortHistories(rejected)
	selected = retryRejected(v, selected, rejected, funds, slots, retryBudget)
	// Preserve the template order of transfers followed by withdrawals.
	sort.SliceStable(selected, func(i, j int) bool { return !selected[i].withdrawal && selected[j].withdrawal })
	return ordered(stakes, selected), nil
}

func retryRejected(v *state.View, selected, rejected []payment, funds map[state.Address]*big.Int, slots, budget int) []payment {
	// Only transfers can be rejected by settlement. Stakes and reserved
	// withdrawals are already reflected in funds and never run a second time.
	for len(selected) < slots && len(rejected) > 0 && budget > 0 {
		n := min(slots-len(selected), len(rejected), budget)
		budget -= n
		// settle compacts its input. Keep both the original positions
		// and the committed balances untouched until a group succeeds.
		trial := slices.Clone(rejected[:n])
		kept, changes := settle(v, nil, trial, nil, funds)
		if len(kept) != 0 {
			selected = append(selected, kept...)
			for a, balance := range changes {
				funds[a] = balance
			}
		} else if n == len(rejected) {
			break
		} else if n > 1 && budget >= len(rejected)-1 {
			// Try a cycle spanning the window boundary without starving the tail.
			n = 1
		}
		rejected = rejected[n:]
	}
	return selected
}

func settle(v *state.View, stakes block.Body, selected []payment, rejected *[]payment, base map[state.Address]*big.Int) ([]payment, map[state.Address]*big.Int) {
	// Net credits before discarding unfunded spends. Removing a spend can
	// invalidate downstream recipients, including members of a payment cycle.
	funds := map[state.Address]*big.Int{}
	balance := func(a state.Address) *big.Int {
		if funds[a] == nil {
			if n := base[a]; n != nil {
				funds[a] = new(big.Int).Set(n)
				return funds[a]
			}
			funds[a] = v.NextFunds(a)
		}
		return funds[a]
	}
	for _, tx := range stakes {
		s := tx.(*transaction.StakeDeposit)
		n := balance(identity.DeriveAddress(s.SenderPublicKey))
		n.Sub(n, monetary.Sum(s.Amount, s.Fee))
	}
	out := map[state.Address][]int{}
	for i, p := range selected {
		n := balance(p.address)
		if p.withdrawal {
			n.Add(n, p.tx.(*transaction.GenesisWithdrawal).Amount.Units())
			continue
		}
		out[p.address] = append(out[p.address], i)
		n.Sub(n, p.fee.Units())
		for _, r := range p.recipients {
			n.Sub(n, r.Amount.Units())
			d := balance(r.RecipientAddress)
			d.Add(d, r.Amount.Units())
		}
	}
	// A newer spend invalidates the older ones, so discard the newest first.
	for _, indexes := range out {
		sort.SliceStable(indexes, func(i, j int) bool { return selected[indexes[i]].timestamp < selected[indexes[j]].timestamp })
	}
	var deficits []state.Address
	for a, n := range funds {
		if n.Sign() < 0 {
			deficits = append(deficits, a)
		}
	}
	sort.Slice(deficits, func(i, j int) bool { return bytes.Compare(deficits[i][:], deficits[j][:]) < 0 })
	var dropped []int
	removed := make([]bool, len(selected))
	for len(deficits) > 0 {
		a := deficits[0]
		deficits = deficits[1:]
		n := funds[a]
		for n.Sign() < 0 && len(out[a]) > 0 {
			last := len(out[a]) - 1
			i := out[a][last]
			p := selected[i]
			out[a] = out[a][:last]
			dropped = append(dropped, i)
			removed[i] = true
			n.Add(n, p.fee.Units())
			for _, r := range p.recipients {
				n.Add(n, r.Amount.Units())
				d := funds[r.RecipientAddress]
				d.Sub(d, r.Amount.Units())
				if d.Sign() < 0 {
					deficits = append(deficits, r.RecipientAddress)
				}
			}
		}
	}
	// An unfunded spend must not take newer ones with it. Restore, from oldest
	// to newest for each sender, those that the final balances still cover.
	for _, i := range slices.Backward(dropped) {
		p := selected[i]
		cost := p.fee.Units()
		for _, r := range p.recipients {
			cost.Add(cost, r.Amount.Units())
		}
		if n := funds[p.address]; n.Cmp(cost) >= 0 {
			removed[i] = false
			n.Sub(n, cost)
			for _, r := range p.recipients {
				d := funds[r.RecipientAddress]
				d.Add(d, r.Amount.Units())
			}
		}
	}
	if rejected != nil {
		for _, i := range dropped {
			if removed[i] {
				*rejected = append(*rejected, selected[i])
			}
		}
	}
	kept := selected[:0]
	for i, p := range selected {
		if !removed[i] {
			kept = append(kept, p)
		}
	}
	return kept, funds
}

// sortHistories orders by timestamp the positions sharing a replay history.
func sortHistories(payments []payment) {
	positions := map[stream][]int{}
	for i, p := range payments {
		positions[p.stream] = append(positions[p.stream], i)
	}
	for _, indexes := range positions {
		if len(indexes) < 2 {
			continue
		}
		group := make([]payment, len(indexes))
		for i, j := range indexes {
			group[i] = payments[j]
		}
		sort.SliceStable(group, func(i, j int) bool { return group[i].timestamp < group[j].timestamp })
		for i, j := range indexes {
			payments[j] = group[i]
		}
	}
}

func ordered(stakes block.Body, selected []payment) block.Body {
	// Reorder only the positions sharing a replay history.
	positions := map[stream][]int{}
	result := make(block.Body, len(stakes), len(stakes)+len(selected))
	copy(result, stakes)
	for _, p := range selected {
		if p.tx != nil {
			positions[p.stream] = append(positions[p.stream], len(result))
			result = append(result, p.tx)
		}
	}
	for _, indexes := range positions {
		if len(indexes) < 2 {
			continue
		}
		group := make([]payment, len(indexes))
		for i, j := range indexes {
			group[i] = describe(result[j])
		}
		sort.Slice(group, func(i, j int) bool { return group[i].timestamp < group[j].timestamp })
		for i, j := range indexes {
			result[j] = group[i].tx
		}
	}
	return result
}
