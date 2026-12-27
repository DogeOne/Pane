# T07 Windows LAN verification

On 2026-12-27, the Windows amd64 run used Go 1.27.5 and FFmpeg 9.1 with `CGO_ENABLED=0`. The [daemon guide](../../daemon/README.md) describes the listener settings, pairing flow, LAN evidence and HTTP resources.

## Scope

- An offline reference phone paired over pinned TLS 1.3 and HTTP/2. The tests compared the signed transcript and SAS, exercised the real CLI, rejected repeated challenges, and checked the isolation of the admin, pairing and business listeners.
- The file tests covered device and share scope, overlapping permissions, denial of the private data directory, signed share persistence, search, hashed upload and download, operation conflicts, replay and conservative recycling.
- The media tests compared the generated MP4's bytes at the beginning, middle and tail, pulled fMP4 and HLS segments, checked power leases and source-handle release, and restored playback state after restart. A raw HTTP/2 client held a range response open using a 64-byte stream window. Share removal reset the stream. Device revocation closed the socket and invalidated the rotating channel and peer key.
- The test checks the TLS alert directly because the HTTP/2 client can replace the rejection with a generic connection error. A second attempt checks that no HTTP response is delivered. The previous assertion on the HTTP transport's error text failed during an earlier run.
- Discovery tests used an injected transport. Actual Android QR scanning, physical Wi-Fi multicast, real-device path evidence and WAN-unplugged trials are still pending. The local tests used numeric loopback bindings and synthetic media.

## Initial verification output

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

## Round 1 review fixes

This run covers I1 through I7 from the review of `e42f3ca8bfa32e4e14b76da0b59e0b58dd3ef24e`. It used Windows amd64, Go 1.27.5, FFmpeg 9.1 and `CGO_ENABLED=0`. All three temporary directory variables (`TEMP`, `TMP`, `GOTMPDIR`) pointed to the designated `t07-dev-r1` directory. The tests used pinned loopback connections, synthetic files and local FFmpeg processes.

| Finding | Fix and regression coverage |
| --- | --- |
| I1 | `panectl pair` displays the derived six digits and requires an affirmative line on stdin. `TestLocalCommands/RejectPreapproval` rejects `--yes`. `TestPanectlPairAndRevoke` reads the CLI output, compares it with the phone SAS and checks that pairing is still pending before writing the answer. |
| I2 | Each device has a cancellable policy context under the common share policy. `TestRevokeTabletPreservesPhoneUploadAndRange` revokes the tablet while a phone upload is staged and a phone range is blocked. It verifies the completed file and exact range bytes. Share changes still invalidate overlapping grants. |
| I3 | Each connection drains `Peer.Aborts()` until shutdown. Invalidations yield `media_abort` before output or reset an affected stream in flight. `Pane-Media-Cache-Epoch` also signals idle invalidations on the next response. `TestVersionChangeResetsBlockedRange` changes the timestamp and grants fresh window credit after the reset. `TestMediaAbortsDrainedAcrossReaderEvictions` completes 150 fresh-stat reads on one socket. |
| I4 | Request IDs stay registered through the final flush. `TestCancelBlockedRangeThroughFlush` blocks stream 1 at 64 bytes and sends a cancellation on stream 3. It verifies HTTP 204 and a stream reset, checks for excess DATA after granting credit and reuses the grant after the power lease reaches zero. |
| I5 | A failed start write, flush or context cancellation stops only the session created by that request. `TestResetStartReleasesExactSession` resets a 480p fMP4 init at 64 bytes, checks write access and zero leases, and starts another player. `TestResetOldStartPreservesReplacement` verifies a newer same-connection session survives the old reset. |
| I6 | The ledger stores the effective upload parameters and share grant atomically with the reservation. `TestUploadReceiptAcrossReconnectAndRestart` retries the commit on the same connection, a new socket and after restart. It checks for duplicate files and rejects altered inputs, expired bindings, other devices and removed or recreated shares. |
| I7 | Fresh mutations verify the source handle and version. Replay verifies the original source and destination paths, current permissions, grant IDs, digest and TTL. `TestOpaqueRenameReceiptAcrossReconnect` replays an opaque-ID rename immediately, after reconnect and after restart. It also checks a new key against the missing source and denial under a stricter overlapping share. |

The signed share configuration carries a new random grant ID for each addition. Existing signed configurations load with an empty legacy ID. Earlier operations that lack saved authorization metadata fail closed on receipt retrieval.

### Round 1 console output

The requested sequence ran `go vet ./...`, the five targeted packages with `-count=1 -v`, `go test -count=1 ./...` and the builds for `../build/paned.exe` and `../build/panectl.exe`. The sequence exited 0. Vet and both builds were silent.

```text
=== RUN   TestOfflineDiscovery
--- PASS: TestOfflineDiscovery (0.00s)
PASS
ok  	pane/daemon/internal/discovery	0.120s
=== RUN   TestPrivateBootstrapAndRotation
--- PASS: TestPrivateBootstrapAndRotation (0.05s)
=== RUN   TestSASDecisionsAreTranscriptBound
--- PASS: TestSASDecisionsAreTranscriptBound (0.07s)
PASS
ok  	pane/daemon/internal/admin	0.254s
=== RUN   TestRevokeTabletPreservesPhoneUploadAndRange
--- PASS: TestRevokeTabletPreservesPhoneUploadAndRange (0.26s)
=== RUN   TestVersionChangeResetsBlockedRange
--- PASS: TestVersionChangeResetsBlockedRange (0.39s)
=== RUN   TestMediaAbortsDrainedAcrossReaderEvictions
--- PASS: TestMediaAbortsDrainedAcrossReaderEvictions (2.47s)
=== RUN   TestCancelBlockedRangeThroughFlush
--- PASS: TestCancelBlockedRangeThroughFlush (0.13s)
=== RUN   TestResetStartReleasesExactSession
--- PASS: TestResetStartReleasesExactSession (3.81s)
=== RUN   TestResetOldStartPreservesReplacement
--- PASS: TestResetOldStartPreservesReplacement (3.09s)
=== RUN   TestSocketEvidence
--- PASS: TestSocketEvidence (0.00s)
=== RUN   TestOfflineLAN
--- PASS: TestOfflineLAN (6.92s)
=== RUN   TestPanectlPairAndRevoke
--- PASS: TestPanectlPairAndRevoke (3.65s)
=== RUN   TestFilesIsolationAndLedger
--- PASS: TestFilesIsolationAndLedger (0.45s)
=== RUN   TestStrictRequestsAndHLSDisconnect
--- PASS: TestStrictRequestsAndHLSDisconnect (2.73s)
=== RUN   TestUploadReceiptAcrossReconnectAndRestart
--- PASS: TestUploadReceiptAcrossReconnectAndRestart (0.30s)
=== RUN   TestOpaqueRenameReceiptAcrossReconnect
--- PASS: TestOpaqueRenameReceiptAcrossReconnect (0.24s)
PASS
ok  	pane/daemon/internal/server	32.900s
=== RUN   TestLocalCommands
=== RUN   TestLocalCommands/RejectPreapproval
--- PASS: TestLocalCommands (0.13s)
    --- PASS: TestLocalCommands/RejectPreapproval (0.00s)
PASS
ok  	pane/daemon/cmd/panectl	8.566s
=== RUN   TestCommandShutdown
--- PASS: TestCommandShutdown (0.09s)
PASS
ok  	pane/daemon/cmd/paned	5.999s
?   	pane/daemon/cmd/pane-agent-probe	[no test files]
?   	pane/daemon/cmd/pane-bench	[no test files]
ok  	pane/daemon/cmd/panectl	16.655s
ok  	pane/daemon/cmd/paned	16.185s
ok  	pane/daemon/internal/admin	9.166s
ok  	pane/daemon/internal/agent	9.284s
ok  	pane/daemon/internal/crypto	0.271s
ok  	pane/daemon/internal/discovery	0.145s
ok  	pane/daemon/internal/events	16.545s
ok  	pane/daemon/internal/files	28.475s
ok  	pane/daemon/internal/idempotency	16.039s
ok  	pane/daemon/internal/lifecycle	0.225s
ok  	pane/daemon/internal/media	104.059s
ok  	pane/daemon/internal/netguard	0.341s
ok  	pane/daemon/internal/pairing	8.332s
ok  	pane/daemon/internal/recycle	3.776s
ok  	pane/daemon/internal/scheduler	0.293s
ok  	pane/daemon/internal/server	38.054s
ok  	pane/daemon/internal/signaling	7.479s
ok  	pane/daemon/internal/store	5.894s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	10.775s
ok  	pane/daemon/internal/transport/mtls	8.774s
```

The additional `go test -count=5 -shuffle=on ./internal/discovery/... ./internal/admin/... ./internal/server/... ./cmd/panectl/... ./cmd/paned/...` run exited 0.

```text
ok  	pane/daemon/internal/discovery	0.085s
ok  	pane/daemon/internal/admin	0.717s
ok  	pane/daemon/internal/server	134.078s
ok  	pane/daemon/cmd/panectl	0.938s
ok  	pane/daemon/cmd/paned	0.724s
```

The help check replaced the local worktree and application data paths with `%WORKTREE%` and `%APPDATA%` and expanded indentation tabs.

```text
panectl.exe 16532480 bytes
paned.exe 20913664 bytes
Usage of %WORKTREE%\build\paned.exe:
  -admin-addr string
        local management loopback IP:port (default "127.0.0.1:0")
  -data-dir string
        dedicated private directory (default "%APPDATA%\\Pane")
  -disable-mdns
        disable local multicast announcements
  -ffmpeg-dir string
        directory containing ffmpeg.exe and ffprobe.exe (default PATH)
  -mtls-addr string
        business IP:port (default ":44771")
  -pair-addr string
        pairing IP:port (default ":44772")
paned --help exit 0
panectl [--data-dir DIR] status | devices | revoke DEVICE
panectl [--data-dir DIR] pair [--ttl 5m] [--lan-hint IP:PORT]
panectl [--data-dir DIR] share list | remove SHARE
panectl [--data-dir DIR] share add SHARE PATH [--browse --search --stat --preview --download --upload --organize --recycle]
Only named permissions are enabled. Pairing requires confirmation after comparing the six digits.
panectl --help exit 0
```

The cleanup checks ran after the five shuffled passes and burial of both executables and the designated scratch directory.

```text
ffmpeg/ffprobe processes 0
tracked .exe 0
worktree .exe 0
t07-dev-r1 exists False
git diff --exit-code master...HEAD -- TASKS.md shared/protocol exit 0
```

## Round 2 playback replacement

On Windows amd64, the original code at `39196a1` failed both new write-open checks. After a fresh `stat` of the same MP4, Windows still denied write access after stop. When switching to a second MP4, it denied write access to the first while the second played. Reusing the same file ID passed.

A successful start now gives the HTTP handler a cleanup function bound to that session's cancellation and completion signals. A failed write, flush or request can cancel and join the exact job even after its player slot changes. A replacement inherits the old pin only when it uses the same grant. Before the replacement publishes its init, the previous session gives up its reference. When the file ID changes, the engine closes the old handle immediately if it has no other users. Active readers keep it open until they drain. A superseded probe also checks whether the replacement uses the same file ID.

`TestResetOldStartPreservesReplacement` stalls the first fMP4 init at 64 bytes on stream 1 and receives the replacement init on stream 3 of the same HTTP/2 socket. It sends `RST_STREAM(CANCEL)`, verifies a PING acknowledgment and checks that one playback lease remains. All three cases require HTTP 204 on stop, immediate write access to the replacement file, zero leases and a further PING acknowledgment.

| Case | Additional check |
| --- | --- |
| `same-grant` | The new session survives a late reset of the original start on the same grant. |
| `fresh-stat` | The same MP4 has two distinct file IDs. A single write-open after stop checks that both handles closed. |
| `different-file` | The 12-second MP4 opens for writing before the reset and again after stream 5 returns sequence 1 of the 8-second MP4. The second player remains active until stop on stream 7. |

`TestReplacedStartDrainsSharedGrant` holds a range reader across a switch and late delivery failure. That reader stays usable and excludes a writer until it drains. The test then opens the old source for writing, pulls the next player's first segment and checks child processes, listeners and spool cleanup after stop.

### Round 2 console output

The 2026-12-27 run used Go 1.27.5, FFmpeg 9.1 and `CGO_ENABLED=0`. PowerShell placed `TEMP`, `TMP`, `GOTMPDIR` and `GOCACHE` under the designated `t07-dev-r2` scratch directory. Go commands ran in `daemon`.

`go test -count=1 -v -run '^TestReplacedStartDrainsSharedGrant$' ./internal/media/...` exited 0.

```text
=== RUN   TestReplacedStartDrainsSharedGrant
    grant_windows_test.go:241: cleanup: 6 child PIDs, 6 listeners checked, 0 live, 0 spool entries
--- PASS: TestReplacedStartDrainsSharedGrant (2.53s)
PASS
ok  	pane/daemon/internal/media	5.278s
```

`go vet ./...` exited 0 with no output. `go test -count=1 -v ./internal/discovery/... ./internal/admin/... ./internal/server/... ./cmd/panectl/... ./cmd/paned/...` exited 0.

```text
=== RUN   TestOfflineDiscovery
--- PASS: TestOfflineDiscovery (0.00s)
PASS
ok  	pane/daemon/internal/discovery	0.087s
=== RUN   TestPrivateBootstrapAndRotation
--- PASS: TestPrivateBootstrapAndRotation (0.06s)
=== RUN   TestSASDecisionsAreTranscriptBound
--- PASS: TestSASDecisionsAreTranscriptBound (0.06s)
PASS
ok  	pane/daemon/internal/admin	0.268s
=== RUN   TestRevokeTabletPreservesPhoneUploadAndRange
--- PASS: TestRevokeTabletPreservesPhoneUploadAndRange (0.34s)
=== RUN   TestVersionChangeResetsBlockedRange
--- PASS: TestVersionChangeResetsBlockedRange (0.39s)
=== RUN   TestMediaAbortsDrainedAcrossReaderEvictions
--- PASS: TestMediaAbortsDrainedAcrossReaderEvictions (3.48s)
=== RUN   TestCancelBlockedRangeThroughFlush
--- PASS: TestCancelBlockedRangeThroughFlush (0.15s)
=== RUN   TestResetStartReleasesExactSession
--- PASS: TestResetStartReleasesExactSession (4.55s)
=== RUN   TestResetOldStartPreservesReplacement
=== RUN   TestResetOldStartPreservesReplacement/same-grant
=== RUN   TestResetOldStartPreservesReplacement/fresh-stat
=== RUN   TestResetOldStartPreservesReplacement/different-file
--- PASS: TestResetOldStartPreservesReplacement (13.56s)
    --- PASS: TestResetOldStartPreservesReplacement/same-grant (3.94s)
    --- PASS: TestResetOldStartPreservesReplacement/fresh-stat (4.79s)
    --- PASS: TestResetOldStartPreservesReplacement/different-file (4.83s)
=== RUN   TestSocketEvidence
--- PASS: TestSocketEvidence (0.00s)
=== RUN   TestOfflineLAN
--- PASS: TestOfflineLAN (8.21s)
=== RUN   TestPanectlPairAndRevoke
--- PASS: TestPanectlPairAndRevoke (2.86s)
=== RUN   TestFilesIsolationAndLedger
--- PASS: TestFilesIsolationAndLedger (0.65s)
=== RUN   TestStrictRequestsAndHLSDisconnect
--- PASS: TestStrictRequestsAndHLSDisconnect (3.29s)
=== RUN   TestUploadReceiptAcrossReconnectAndRestart
--- PASS: TestUploadReceiptAcrossReconnectAndRestart (0.30s)
=== RUN   TestOpaqueRenameReceiptAcrossReconnect
--- PASS: TestOpaqueRenameReceiptAcrossReconnect (0.29s)
PASS
ok  	pane/daemon/internal/server	44.643s
=== RUN   TestLocalCommands
=== RUN   TestLocalCommands/RejectPreapproval
--- PASS: TestLocalCommands (0.23s)
    --- PASS: TestLocalCommands/RejectPreapproval (0.00s)
PASS
ok  	pane/daemon/cmd/panectl	10.549s
=== RUN   TestCommandShutdown
--- PASS: TestCommandShutdown (0.18s)
PASS
ok  	pane/daemon/cmd/paned	10.487s
```

`go test -count=5 -shuffle=on ./internal/media/... ./internal/server/...` exited 0.

```text
ok  	pane/daemon/internal/media	464.953s
ok  	pane/daemon/internal/server	191.093s
```

`go test -count=1 ./...` exited 0.

```text
?   	pane/daemon/cmd/pane-agent-probe	[no test files]
?   	pane/daemon/cmd/pane-bench	[no test files]
ok  	pane/daemon/cmd/panectl	0.456s
ok  	pane/daemon/cmd/paned	0.417s
ok  	pane/daemon/internal/admin	0.376s
ok  	pane/daemon/internal/agent	0.720s
ok  	pane/daemon/internal/crypto	0.207s
ok  	pane/daemon/internal/discovery	0.251s
ok  	pane/daemon/internal/events	1.125s
ok  	pane/daemon/internal/files	4.242s
ok  	pane/daemon/internal/idempotency	0.624s
ok  	pane/daemon/internal/lifecycle	0.251s
ok  	pane/daemon/internal/media	81.003s
ok  	pane/daemon/internal/netguard	0.275s
ok  	pane/daemon/internal/pairing	0.494s
ok  	pane/daemon/internal/recycle	0.432s
ok  	pane/daemon/internal/scheduler	0.254s
ok  	pane/daemon/internal/server	27.334s
ok  	pane/daemon/internal/signaling	2.278s
ok  	pane/daemon/internal/store	0.860s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	3.912s
ok  	pane/daemon/internal/transport/mtls	0.741s
```

Both builds were silent. The verification script ran `go build -o ../build/paned.exe ./cmd/paned` and `go build -o ../build/panectl.exe ./cmd/panectl`, captured each binary's `--help` text in scratch and checked for the command name and a successful exit.

```text
paned build exit 0
panectl build exit 0
panectl.exe 16532480 bytes
paned.exe 20914688 bytes
paned --help exit 0
panectl --help exit 0
```

After `obit bury` removed both executables and the scratch directory from their working locations, the cleanup checks returned the following output.

```text
ffmpeg/ffprobe processes 0
tracked .exe 0
worktree .exe 0
t07-dev-r2 exists False
git diff --exit-code master...HEAD -- TASKS.md shared/protocol exit 0
```
