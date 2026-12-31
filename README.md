# galben-mining

Builds and seals Galben mining jobs using the current blockchain state and pending transactions.

This repository is an internal Go module of the Galben node (`galben.org/node/internal/mining`).

## Features

- Mining job construction and refresh
- Transaction selection and nonce-based challenges
- Block sealing

## Job lifecycle

1. `Build` creates a complete candidate for the next height from the parent view, the mempool, the producer public key, a payout address and any signed stake deposits. It pays both the subsidy and the fees to the payout address.
2. `Job.Challenge` returns the 2,925 header bytes that precede the nonce. This is the only data a worker needs.
3. `Job.Refresh` reports whether the job must be replaced. That happens when the tip changes, the activation time is reached, the clock moves back before the job timestamp, or the mempool has changed and the refresh interval has elapsed. The interval starts when `Build` receives the time, or when the caller reports the end of construction with `Job.Ready`. `Job.Expired` checks only the tip and the clock. A mempool change does not invalidate a solution already found.
4. `Job.Seal` receives only the 16-byte nonce. It checks the proof of work and signs the block. The caller must then validate the result.

The candidate, target and signing key stay on the Go side. A worker cannot supply a block, target or digest.

`Build` returns an error if the clock is earlier than the parent activation. From the stake activation height (11 by default), the candidate also needs enough valid deposits from a single address. `Build` checks them before it reads the mempool and returns `state.ErrStake` if they are missing, insufficient or unfunded.

## Transaction selection

The pool supplies transactions by fee, then by arrival order. A payment waits for the older ones of its sender, as described in `galben-mempool`. Selection is a local policy and does not affect block validity.

- Up to 1% of the maximum transactions per block is filled with genesis withdrawals first. Remaining slots go to transfers, then to more withdrawals.
- Payments are evaluated together, so a credit in the block can fund another payment in it. Transfers that remain unfunded are removed and retried within a limited budget.
- When a sender cannot fund all its transfers, the newest ones are discarded first. This also applies when a credit is found after the older ones were discarded. An older transfer without funds does not hold back the next ones.
- Discarded transfers release their slots and bytes for the remaining candidates, within a limited amount of work.
- Entries that share a replay history are placed in timestamp order.

## Flow

```text
view + pool + deposits -> Build -> Job
Job.Challenge() -> worker searches a nonce -> Nonce
Nonce -> Job.Seal -> check work -> sign -> encoded block
encoded block -> validation and activation in the ledger
```

The worker is an external process. `galben-daemon` starts `galben-miner` and sends it the challenge and the target through the protocol described in `MINER-PROTOCOL.md`. This module does not know about processes or devices.

## Ports and adapters

| Port | Direction | Adapters |
| --- | --- | --- |
| `block.Signer` | Outbound | `*identity.PrivateKey`. The node can also pass an external signer. |
| `Challenge` and `Nonce` | Values exchanged with a worker | `galben-node` exposes them, and `galben-daemon` connects them to `galben-miner` |
| `*slog.Logger` in `BuildWithLogger` | Outbound, optional | One `[mining]` message with the size of each job |

| Module | Relation |
| --- | --- |
| `galben-mempool` | Source of transactions, read through `Candidates` |
| `galben-state` | Parent view, balances, ancestors and the trial transition |
| `galben-poas-asr`, `galben-poas-pos`, `galben-monetary` | Activity proof, required stake and subsidy |
| `galben-ledger` | Calls `Build`, `Refresh` and `Seal`, and submits the result |

## Example

```go
package mining_test

import (
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/mempool"
	"galben.org/node/internal/mining"
	"galben.org/node/internal/state"
	"galben.org/node/internal/validation"
)

// mine builds one job and tries consecutive nonces on the CPU.
func mine(view *state.View, pool *mempool.Pool, v *validation.Validator, key *identity.PrivateKey) ([]byte, error) {
	now := func() uint64 { return uint64(time.Now().Unix()) }
	pay := identity.DeriveAddress(key.PublicKey())
	job, err := mining.Build(view, pool, key.PublicKey(), pay, nil, now())
	if err != nil {
		return nil, err
	}
	var nonce mining.Nonce
	for !job.Expired(view, now()) {
		if raw, err := job.Seal(nonce, view, key, now()); err == nil {
			return raw, v.ValidateBytes(view, raw, now()).Err
		}
		for i := block.NonceSize - 1; i >= 0; i-- {
			nonce[i]++
			if nonce[i] != 0 {
				break
			}
		}
	}
	return nil, mining.ErrClock
}
```

This is only practical with a testnet difficulty. It passes no deposits, so it works below the stake activation height.

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- The Galben module versions pinned in `go.mod`, from the module cache or a configured proxy. To work on several modules together, add their sibling checkouts to a local Go workspace.

## Build

This is a library, so `go build` only checks that it compiles. Build it once for each profile:

```sh
go build ./...
go build -tags=testnet ./...
```

## Testing

Run both build profiles from this repository directory:

```sh
go test ./...
go test -tags=testnet ./...
```

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
