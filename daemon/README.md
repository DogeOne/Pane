# Windows daemon

T02 starts `connectd` with per-user DPAPI protection, pairing, device revocation, signaling and pinned mTLS over HTTP/2. Later modules add authorized file handles and recycling, a SQLite operation ledger, direct-route checks, prioritized transfer queues, media workers, agent adapters and a sequenced event store. T07 adds `connectctl` and integrates the offline LAN flow.

Plan for Windows amd64, a patched Go toolchain with `os.Root` (Go 1.24+), pinned `go.mod` and `go.sum`, pure-Go SQLite and Pion v4. Release builds use `CGO_ENABLED=0`, `-trimpath` and the repository's `build/` directory. Windows race tests need a separate cgo-enabled compiler setup. Media processes require a separately verified FFmpeg and FFprobe pair. See the [audit](../docs/p0/01-build-and-deps.md) before building. T01 has no Go module.
