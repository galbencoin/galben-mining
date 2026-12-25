# galben-mining

Builds and completes Galben mining jobs using the current blockchain state and pending transactions.

This repository is an internal Go module of the Galben node (`galben.org/node/internal/mining`).

## Features

- Mining job construction and refresh
- Transaction selection and nonce-based challenges
- Block sealing and completion

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- The related Galben modules in sibling directories, using the shared Go workspace.

## Testing

Run from this repository directory:

```sh
go test ./...
```

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
