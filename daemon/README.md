# Pane for Windows

The `pane/daemon` Go module provides per-user DPAPI protection, pairing, device revocation, signaling and pinned mTLS over HTTP/2. The [`paned`](cmd/paned/main.go) command currently initializes or checks a local identity and prints its public pin. See the [store setup and compatibility notes](../docs/p0/02-pairing-and-revocation.md#integration-boundary) before running it.

Later modules add authorized file handles and recycling, a SQLite operation ledger, direct-route checks, prioritized transfer queues, media workers, agent adapters and a sequenced event store. T07 adds `panectl` and integrates the offline LAN flow.

Use Go 1.27 or later on Windows amd64. `go.mod` and `go.sum` pin the pure-Go SQLite dependencies. Pion v4 is planned. Release builds use `CGO_ENABLED=0`, `-trimpath` and the repository's `build/` directory. Windows race tests need a separate cgo-enabled compiler setup. Media processes require a separately verified FFmpeg and FFprobe pair. See the [audit](../docs/p0/01-build-and-deps.md) before building.
