package mining

import (
	"bytes"
	"cmp"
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

// Newer payments that a rejected one can replace.
const maxReplaced = 16

// stream identifies a replay history: an address as sender or as recipient of
// withdrawals. Its transactions must be included in timestamp order.
type stream struct {
	address    state.Address
	withdrawal bool
}

// payment contains the data of a candidate used by the selection.
type payment struct {
	tx transaction.Transaction
	stream
	timestamp  uint64
	size       int
	fee        state.Amount
	recipients []transaction.Recipient
}

// cost returns the total debit of the payment, including the fee.
func (p *payment) cost() *big.Int {
	n := p.fee.Units()
	for _, r := range p.recipients {
		n.Add(n, r.Amount.Units())
	}
	return n
}

// totalSize adds up the encoded sizes.
func totalSize(payments []payment) int {
	n := 0
	for _, p := range payments {
		n += p.size
	}
	return n
}

// describe extracts the selection data from a transaction.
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

// selectFrom fills the block with the candidates supplied by next. The result
// starts with the stakes and contains at most slots additional transactions.
func selectFrom(v *state.View, next func(bool) (transaction.Transaction, error), stakes block.Body, ts uint64, slots int) (block.Body, error) {
	const maxPasses = 16
	rules := block.RulesFor(v.Config())
	capacity := rules.MaxBlockSize - block.MinOrdinaryBlockSize - len(stakes)*transaction.StakeDepositSize
	remaining := capacity
	var selected, skipped []payment
	held := map[stream]bool{}
	reserves := map[state.ID]*big.Int{}
	// offer selects a payment if there is space, or keeps it for the next
	// pass.
	offer := func(p payment) {
		if len(selected) == slots || held[p.stream] || p.size > remaining {
			// A newer payment would invalidate this one if it has funds.
			held[p.stream] = held[p.stream] || v.NextFunds(p.address).Cmp(p.cost()) >= 0
			skipped = append(skipped, p)
			return
		}
		remaining -= p.size
		selected = append(selected, p)
	}
	// fill consumes candidates of one type until it reaches the limit.
	fill := func(withdrawal bool, limit int) error {
		smallest := transaction.TransferSize
		if withdrawal {
			smallest = transaction.GenesisWithdrawalSize
		}
		for len(selected) < limit && remaining >= smallest {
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
			p.size = size
			// Several withdrawals can use the same issuance, so track what is
			// left.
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
			offer(p)
		}
		return nil
	}
	// Withdrawals pay no fee, so a small share of the block is reserved for
	// them.
	reserved := min(slots, rules.MaxTransactionsPerBlock*config.GenesisWithdrawalReservedPercent/100)
	if err := fill(true, reserved); err != nil {
		return nil, err
	}
	var rejected []payment
	var funds map[state.Address]*big.Int
	// Each pass offers the skipped payments again and consumes new candidates.
	// Rejected payments release their space. Bound the total work instead of
	// the passes, which only examine a few candidates under reduced limits.
	for work := maxPasses * block.MaxTransactionsPerBlock; work > 0 && len(selected) < slots; {
		before := len(selected)
		waiting := skipped
		skipped = nil
		clear(held)
		for _, p := range waiting {
			offer(p)
		}
		if err := fill(false, slots); err != nil {
			return nil, err
		}
		if err := fill(true, slots); err != nil {
			return nil, err
		}
		if len(selected) == before && funds != nil {
			break
		}
		work -= len(selected) + len(waiting)
		selected, funds = settle(v, stakes, selected, &rejected, nil)
		remaining = capacity - totalSize(selected)
	}
	// Local selection policy only. Charge every candidate examined, including
	// overlap between trials, independently of the consensus limits.
	retryBudget := max(64, 2*(slots-len(selected)))
	sortHistories(rejected)
	selected = retryRejected(v, selected, rejected, funds, slots, remaining, retryBudget)
	selected = preferOldest(v, stakes, selected, rejected, funds, capacity-totalSize(selected))
	// Preserve the template order of transfers followed by withdrawals.
	sort.SliceStable(selected, func(i, j int) bool { return !selected[i].withdrawal && selected[j].withdrawal })
	return ordered(stakes, selected), nil
}

// retryRejected offers the rejected payments again, in groups, using the
// space and funds that are left. The budget limits the number of candidates
// examined.
func retryRejected(v *state.View, selected, rejected []payment, funds map[state.Address]*big.Int, slots, space, budget int) []payment {
	// Only transfers can be rejected by settlement. Stakes and reserved
	// withdrawals are already reflected in funds and never run a second time.
	for len(selected) < slots && len(rejected) > 0 && budget > 0 {
		n := min(slots-len(selected), len(rejected), budget)
		for i, size := 0, 0; i < n; i++ {
			if size += rejected[i].size; size > space {
				n = i
			}
		}
		if n == 0 {
			// The newer payments of this sender wait for the one that does not fit.
			blocked := rejected[0].stream
			rejected = slices.DeleteFunc(slices.Clone(rejected), func(p payment) bool { return p.stream == blocked })
			budget--
			continue
		}
		budget -= n
		// settle compacts its input. Keep both the original positions
		// and the committed balances untouched until a group succeeds.
		trial := slices.Clone(rejected[:n])
		kept, changes := settle(v, nil, trial, nil, funds)
		if len(kept) != 0 {
			selected = append(selected, kept...)
			space -= totalSize(kept)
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

// preferOldest replaces the newest payments of a sender with an older rejected
// one if that releases enough funds and space for it. Payments examined in
// separate passes would otherwise invalidate it. The final settlement drops the
// payments that depended on a replaced one.
func preferOldest(v *state.View, stakes block.Body, selected, rejected []payment, funds map[state.Address]*big.Int, space int) []payment {
	// Index the selected payments of each history by timestamp.
	chosen := map[transaction.Transaction]bool{}
	histories := map[stream][]int{}
	for i, p := range selected {
		chosen[p.tx] = true
		histories[p.stream] = append(histories[p.stream], i)
	}
	byTime := func(i int, ts uint64) int { return cmp.Compare(selected[i].timestamp, ts) }
	for _, indexes := range histories {
		slices.SortFunc(indexes, func(i, j int) int { return byTime(i, selected[j].timestamp) })
	}
	removed := map[int]bool{}
	replaced := false
	for _, old := range rejected {
		indexes := histories[old.stream]
		position, _ := slices.BinarySearchFunc(indexes, old.timestamp, byTime)
		if chosen[old.tx] || position == len(indexes) {
			continue
		}
		// Remove payments from the newest one until the older payment fits.
		first, size := len(indexes), space-old.size
		left := new(big.Int).Sub(funds[old.address], old.cost())
		for first > max(position, len(indexes)-maxReplaced) && (first == len(indexes) || size < 0 || left.Sign() < 0) {
			first--
			p := &selected[indexes[first]]
			size += p.size
			left.Add(left, p.cost())
		}
		if size < 0 || left.Sign() < 0 {
			continue
		}
		funds[old.address], space, replaced = left, size, true
		for _, i := range indexes[first:] {
			removed[i] = true
		}
		i := indexes[first]
		selected[i], removed[i] = old, false
		histories[old.stream] = slices.Insert(indexes[:first:first], position, i)
	}
	if !replaced {
		return selected
	}
	kept := selected[:0]
	for i, p := range selected {
		if !removed[i] {
			kept = append(kept, p)
		}
	}
	kept, _ = settle(v, stakes, kept, nil, nil)
	return kept
}

// settle keeps the payments that the resulting balances can fund, and returns
// them with those balances. It reuses the array of selected.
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
	// Dropping a payment also removes the credit of its recipients, which can
	// leave them without funds in turn.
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
		cost := p.cost()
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

// ordered builds the final list, with the stakes first.
func ordered(stakes block.Body, selected []payment) block.Body {
	sortHistories(selected)
	result := make(block.Body, len(stakes), len(stakes)+len(selected))
	copy(result, stakes)
	for _, p := range selected {
		result = append(result, p.tx)
	}
	return result
}
