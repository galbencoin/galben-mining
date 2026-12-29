# galben-mining

Builds and completes Galben mining jobs using the current blockchain state and pending transactions.

This repository is an internal Go module of the Galben node (`galben.org/node/internal/mining`).

## Features

- Mining job construction and refresh
- Transaction selection and nonce-based challenges
- Block sealing and completion

## Job lifecycle

1. `Build` creates a complete candidate for the next height from the parent view, the mempool, the producer public key, a payout address and any signed stake deposits. It pays both the subsidy and the fees to the payout address.
2. `Job.Challenge` returns the 2,925 header bytes that precede the nonce. This is the only data a worker needs.
3. `Job.Refresh` reports whether the job must be replaced. That happens when the tip changes, the activation time is reached, or the mempool has changed and the refresh interval has elapsed.
4. `Job.Complete` receives only the 16-byte nonce. It checks the proof of work, signs the block and validates the result. `Job.Seal` does the same without the final validation, which the caller must then perform.

The candidate, target and signing key stay on the Go side. A worker cannot supply a block, target or digest.

`Build` returns an error if the clock is earlier than the parent activation. From the stake activation height (11 by default), the candidate also needs enough valid deposits from a single address.

## Transaction selection

The pool supplies transactions by fee, then by arrival order. Within each sender, the oldest timestamps go first. Selection is a local policy and does not affect block validity.

- Up to 1% of the maximum transactions per block is filled with genesis withdrawals first. Remaining slots go to transfers, then to more withdrawals.
- Payments are evaluated together, so a credit in the block can fund another payment in it. Transfers that remain unfunded are removed and retried within a limited budget.
- When a sender cannot fund all its transfers, the newest ones are discarded first. An older transfer without funds does not hold back the next ones.
- Entries that share a replay history are placed in timestamp order.

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- The Galben module versions pinned in `go.mod`, from the module cache or a configured proxy. To work on several modules together, add their sibling checkouts to a local Go workspace.

## Testing

Run both build profiles from this repository directory:

```sh
go test ./...
go test -tags=testnet ./...
```

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
