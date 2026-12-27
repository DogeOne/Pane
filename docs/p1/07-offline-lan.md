# T07 Windows LAN verification

On 2026-12-27, the Windows amd64 run used Go 1.27.5 and FFmpeg 9.1 with `CGO_ENABLED=0`. The [daemon guide](../../daemon/README.md) describes the listener settings, pairing flow, LAN evidence and HTTP resources.

## Scope

- An offline reference phone paired over pinned TLS 1.3 and HTTP/2. The tests compared the signed transcript and SAS, exercised the real CLI, rejected repeated challenges, and checked the isolation of the admin, pairing and business listeners.
- The file tests covered device and share scope, overlapping permissions, denial of the private data directory, signed share persistence, search, hashed upload and download, operation conflicts, replay and conservative recycling.
- The media tests compared the generated MP4's bytes at the beginning, middle and tail, pulled fMP4 and HLS segments, checked power leases and source-handle release, and restored playback state after restart. A raw HTTP/2 client held a range response open using a 64-byte stream window. Share removal reset the stream. Device revocation closed the socket and invalidated the rotating channel and peer key.
- The test checks the TLS alert directly because the HTTP/2 client can replace the rejection with a generic connection error. A second attempt checks that no HTTP response is delivered. The previous assertion on the HTTP transport's error text failed during an earlier run.
- Discovery tests used an injected transport. Actual Android QR scanning, physical Wi-Fi multicast, real-device path evidence and WAN-unplugged trials are still pending. The local tests used numeric loopback bindings and synthetic media.

## Verification output

The requested PowerShell sequence set `TEMP`, `TMP` and `GOTMPDIR` to the designated T07 scratch directory. It ran `go vet ./...`, the verbose targeted tests, `go test -count=1 ./...` and both builds. Exit code was 0. Vet and the builds produced no console output.

```text
=== RUN   TestOfflineDiscovery
--- PASS: TestOfflineDiscovery (0.00s)
PASS
ok  	pane/daemon/internal/discovery	2.788s
=== RUN   TestPrivateBootstrapAndRotation
--- PASS: TestPrivateBootstrapAndRotation (0.06s)
=== RUN   TestSASDecisionsAreTranscriptBound
--- PASS: TestSASDecisionsAreTranscriptBound (0.07s)
PASS
ok  	pane/daemon/internal/admin	8.186s
=== RUN   TestSocketEvidence
--- PASS: TestSocketEvidence (0.01s)
=== RUN   TestOfflineLAN
--- PASS: TestOfflineLAN (10.99s)
=== RUN   TestPanectlPairAndRevoke
--- PASS: TestPanectlPairAndRevoke (2.37s)
=== RUN   TestFilesIsolationAndLedger
--- PASS: TestFilesIsolationAndLedger (0.48s)
=== RUN   TestStrictRequestsAndHLSDisconnect
--- PASS: TestStrictRequestsAndHLSDisconnect (3.22s)
PASS
ok  	pane/daemon/internal/server	25.172s
=== RUN   TestLocalCommands
--- PASS: TestLocalCommands (0.21s)
PASS
ok  	pane/daemon/cmd/panectl	5.491s
=== RUN   TestCommandShutdown
--- PASS: TestCommandShutdown (0.15s)
PASS
ok  	pane/daemon/cmd/paned	5.422s
?   	pane/daemon/cmd/pane-agent-probe	[no test files]
?   	pane/daemon/cmd/pane-bench	[no test files]
ok  	pane/daemon/cmd/panectl	2.661s
ok  	pane/daemon/cmd/paned	2.656s
ok  	pane/daemon/internal/admin	2.456s
ok  	pane/daemon/internal/agent	1.969s
ok  	pane/daemon/internal/crypto	1.503s
ok  	pane/daemon/internal/discovery	0.175s
ok  	pane/daemon/internal/events	8.315s
ok  	pane/daemon/internal/files	13.393s
ok  	pane/daemon/internal/idempotency	4.292s
ok  	pane/daemon/internal/lifecycle	0.286s
ok  	pane/daemon/internal/media	103.604s
ok  	pane/daemon/internal/netguard	0.400s
ok  	pane/daemon/internal/pairing	14.161s
ok  	pane/daemon/internal/recycle	4.190s
ok  	pane/daemon/internal/scheduler	4.096s
ok  	pane/daemon/internal/server	25.484s
ok  	pane/daemon/internal/signaling	9.850s
ok  	pane/daemon/internal/store	7.817s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	15.367s
ok  	pane/daemon/internal/transport/mtls	10.727s
```

Both built executables ran with `--help`. The following lines are from the binary and process checks.

```text
panectl.exe 16530432 bytes
paned.exe 20857344 bytes
paned --help exit 0
panectl --help exit 0
ffmpeg/ffprobe processes 0
tracked .exe 0
```
