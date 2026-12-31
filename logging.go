package mining

import (
	"context"
	"log/slog"
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/mempool"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

// BuildWithLogger is Build with an optional diagnostic logger, which already
// includes its component. The caller reports the errors.
func BuildWithLogger(parent *state.View, pool *mempool.Pool, pk identity.PublicKey, pay identity.Address, deposits []*transaction.StakeDeposit, now uint64, logger *slog.Logger) (*Job, error) {
	start := time.Now()
	j, err := Build(parent, pool, pk, pay, deposits, now)
	if err == nil && logger != nil && logger.Enabled(context.Background(), slog.LevelDebug) {
		j.describe(logger, time.Since(start))
	}
	return j, err
}

// describe records the size of a new job and how much of the block it fills.
func (j *Job) describe(logger *slog.Logger, elapsed time.Duration) {
	rules := block.RulesFor(j.network)
	size := block.FixedSize
	for _, tx := range j.candidate.Body {
		size += block.TransactionSize(tx, rules)
	}
	fees, _ := transaction.TotalFees(j.candidate.Body)
	h := j.candidate.Header
	logger.Debug("[mining] Job built", "height", h.Height, "transactions", h.TransactionCount, "fees", fees.String(), "bytes", size, "limit_bytes", rules.MaxBlockSize,
		"fill_percent", float64(size*10000/rules.MaxBlockSize)/100, "activation", h.ActivationTimestamp, "duration", elapsed.Round(time.Microsecond))
}
