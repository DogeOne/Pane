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

## Round 3 HTTP/2 delivery across a playback switch

At `8205021` with the pending range fix, switching from A to B let a writer open A while the first download chunk was blocked at 64 bytes. Media and downloads shared one verified handle, and closing the old player retired the whole grant.

Range and tail reads now hold their source through the final HTTP/2 flush or reset. Playback and each download own independent references to the same verified handle. A successful chunk keeps one reference between requests on its connection. `files/download/finish` holds the handle through delivery of the whole-file SHA-256. The last owner releases it immediately. Expiry, revocation and version changes still invalidate the grant.

The tests check exact range bytes, chunk and whole-file hashes, writer exclusion, cache epochs and continued playback of B. They also cover a finish overtaking a blocked chunk, two connections downloading A, finishing while A still plays, and timestamp changes during blocked writes and flushes.

### Round 3 console output

The 2026-12-27 Windows amd64 run used Go 1.27.5, FFmpeg 9.1 and `CGO_ENABLED=0`. From `daemon`, `TEMP`, `TMP` and `GOTMPDIR` pointed to `D:\Agent\Orca\roaming\chat-scratch\2fcb6056554d1b24ce42f8bdc4f8db3a\tmp\t07-dev-r3`. `GOCACHE` used its `go-cache` subdirectory.

The initial `go test -count=1 -v -run '^(TestResetOldStartPreservesReplacement|TestBlockedReadAcrossPlaybackSwitch|TestDownloadAcrossPlaybackSwitch)$' ./internal/server` exited 1. The failure appeared at the end of the run.

```text
=== RUN   TestDownloadAcrossPlaybackSwitch
    delivery_windows_test.go:496: expected writer exclusion on movie.mp4, got <nil>
--- FAIL: TestDownloadAcrossPlaybackSwitch (3.12s)
FAIL
FAIL	pane/daemon/internal/server	25.069s
FAIL
```

The same command after the fix exited 0.

```text
=== RUN   TestResetOldStartPreservesReplacement
=== RUN   TestResetOldStartPreservesReplacement/same-grant
=== RUN   TestResetOldStartPreservesReplacement/fresh-stat
=== RUN   TestResetOldStartPreservesReplacement/different-file
--- PASS: TestResetOldStartPreservesReplacement (8.59s)
    --- PASS: TestResetOldStartPreservesReplacement/same-grant (2.46s)
    --- PASS: TestResetOldStartPreservesReplacement/fresh-stat (3.00s)
    --- PASS: TestResetOldStartPreservesReplacement/different-file (3.13s)
=== RUN   TestBlockedReadAcrossPlaybackSwitch
=== RUN   TestBlockedReadAcrossPlaybackSwitch/original-range/change
=== RUN   TestBlockedReadAcrossPlaybackSwitch/original-range/complete
=== RUN   TestBlockedReadAcrossPlaybackSwitch/tail-read/change
=== RUN   TestBlockedReadAcrossPlaybackSwitch/tail-read/reset
--- PASS: TestBlockedReadAcrossPlaybackSwitch (13.01s)
    --- PASS: TestBlockedReadAcrossPlaybackSwitch/original-range/change (3.30s)
    --- PASS: TestBlockedReadAcrossPlaybackSwitch/original-range/complete (3.28s)
    --- PASS: TestBlockedReadAcrossPlaybackSwitch/tail-read/change (3.28s)
    --- PASS: TestBlockedReadAcrossPlaybackSwitch/tail-read/reset (3.14s)
=== RUN   TestDownloadAcrossPlaybackSwitch
--- PASS: TestDownloadAcrossPlaybackSwitch (3.12s)
PASS
ok  	pane/daemon/internal/server	26.518s
```

`go test -count=1 ./internal/media ./internal/transfer ./internal/files` exited 0.

```text
ok  	pane/daemon/internal/media	76.171s
ok  	pane/daemon/internal/transfer	3.554s
ok  	pane/daemon/internal/files	6.560s
```

`go vet ./...` exited 0 with no output. `go test -count=1 -v ./internal/discovery/... ./internal/admin/... ./internal/server/... ./internal/media/... ./internal/transfer/... ./cmd/panectl/... ./cmd/paned/...` exited 0.

<details>
<summary>Verbose results for all seven packages</summary>

```text
=== RUN   TestOfflineDiscovery
--- PASS: TestOfflineDiscovery (0.00s)
PASS
ok  	pane/daemon/internal/discovery	0.104s
=== RUN   TestPrivateBootstrapAndRotation
--- PASS: TestPrivateBootstrapAndRotation (0.04s)
=== RUN   TestSASDecisionsAreTranscriptBound
--- PASS: TestSASDecisionsAreTranscriptBound (0.05s)
PASS
ok  	pane/daemon/internal/admin	7.131s
=== RUN   TestRevokeTabletPreservesPhoneUploadAndRange
--- PASS: TestRevokeTabletPreservesPhoneUploadAndRange (0.21s)
=== RUN   TestVersionChangeResetsBlockedRange
--- PASS: TestVersionChangeResetsBlockedRange (0.33s)
=== RUN   TestMediaAbortsDrainedAcrossReaderEvictions
--- PASS: TestMediaAbortsDrainedAcrossReaderEvictions (1.79s)
=== RUN   TestCancelBlockedRangeThroughFlush
--- PASS: TestCancelBlockedRangeThroughFlush (0.10s)
=== RUN   TestResetStartReleasesExactSession
--- PASS: TestResetStartReleasesExactSession (3.50s)
=== RUN   TestResetOldStartPreservesReplacement
=== RUN   TestResetOldStartPreservesReplacement/same-grant
=== RUN   TestResetOldStartPreservesReplacement/fresh-stat
=== RUN   TestResetOldStartPreservesReplacement/different-file
--- PASS: TestResetOldStartPreservesReplacement (10.95s)
    --- PASS: TestResetOldStartPreservesReplacement/same-grant (2.89s)
    --- PASS: TestResetOldStartPreservesReplacement/fresh-stat (3.52s)
    --- PASS: TestResetOldStartPreservesReplacement/different-file (4.54s)
=== RUN   TestBlockedReadAcrossPlaybackSwitch
=== RUN   TestBlockedReadAcrossPlaybackSwitch/original-range/change
=== RUN   TestBlockedReadAcrossPlaybackSwitch/original-range/complete
=== RUN   TestBlockedReadAcrossPlaybackSwitch/tail-read/change
=== RUN   TestBlockedReadAcrossPlaybackSwitch/tail-read/reset
--- PASS: TestBlockedReadAcrossPlaybackSwitch (15.27s)
    --- PASS: TestBlockedReadAcrossPlaybackSwitch/original-range/change (3.85s)
    --- PASS: TestBlockedReadAcrossPlaybackSwitch/original-range/complete (3.86s)
    --- PASS: TestBlockedReadAcrossPlaybackSwitch/tail-read/change (3.87s)
    --- PASS: TestBlockedReadAcrossPlaybackSwitch/tail-read/reset (3.68s)
=== RUN   TestDownloadAcrossPlaybackSwitch
--- PASS: TestDownloadAcrossPlaybackSwitch (3.68s)
=== RUN   TestDownloadFinishPreservesPlayback
--- PASS: TestDownloadFinishPreservesPlayback (2.44s)
=== RUN   TestDownloadsOnSeparateConnections
--- PASS: TestDownloadsOnSeparateConnections (0.11s)
=== RUN   TestDownloadDeliveryLifetime
=== RUN   TestDownloadDeliveryLifetime/finish-before-chunk
=== RUN   TestDownloadDeliveryLifetime/reset-chunk
=== RUN   TestDownloadDeliveryLifetime/change-chunk
=== RUN   TestDownloadDeliveryLifetime/change-finish
--- PASS: TestDownloadDeliveryLifetime (0.91s)
    --- PASS: TestDownloadDeliveryLifetime/finish-before-chunk (0.10s)
    --- PASS: TestDownloadDeliveryLifetime/reset-chunk (0.11s)
    --- PASS: TestDownloadDeliveryLifetime/change-chunk (0.35s)
    --- PASS: TestDownloadDeliveryLifetime/change-finish (0.36s)
=== RUN   TestSocketEvidence
--- PASS: TestSocketEvidence (0.00s)
=== RUN   TestOfflineLAN
--- PASS: TestOfflineLAN (6.12s)
=== RUN   TestPanectlPairAndRevoke
--- PASS: TestPanectlPairAndRevoke (2.15s)
=== RUN   TestFilesIsolationAndLedger
--- PASS: TestFilesIsolationAndLedger (0.42s)
=== RUN   TestStrictRequestsAndHLSDisconnect
--- PASS: TestStrictRequestsAndHLSDisconnect (2.73s)
=== RUN   TestUploadReceiptAcrossReconnectAndRestart
--- PASS: TestUploadReceiptAcrossReconnectAndRestart (0.22s)
=== RUN   TestOpaqueRenameReceiptAcrossReconnect
--- PASS: TestOpaqueRenameReceiptAcrossReconnect (0.21s)
PASS
ok  	pane/daemon/internal/server	56.092s
=== RUN   TestBitmapBurn
    bitmap_windows_test.go:66: PGS denied as text, forced libx264, grayscale at 0.5/2/4 s = [0 255 0]
    fixture_windows_test.go:143: cleanup: 5 child PIDs, 5 listeners checked, 0 live, 0 spool entries
--- PASS: TestBitmapBurn (1.59s)
=== RUN   TestSupersededProbeCannotRevive
    grant_windows_test.go:102: held 0 ms probe behind 2500 ms start and cancellation, no session revived
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestSupersededProbeCannotRevive (1.23s)
=== RUN   TestSharedDeviceGrant
    grant_windows_test.go:130: second peer retained playback and tail reads after first stop and disconnect, last stop released writer exclusion
    fixture_windows_test.go:143: cleanup: 6 child PIDs, 6 listeners checked, 0 live, 0 spool entries
--- PASS: TestSharedDeviceGrant (2.05s)
=== RUN   TestSharedGrantRevocation
--- PASS: TestSharedGrantRevocation (0.02s)
=== RUN   TestTerminalGrantRelease
=== RUN   TestTerminalGrantRelease/wire-cancel-during-probe
    fixture_windows_test.go:143: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
=== RUN   TestTerminalGrantRelease/wire-cancel
    fixture_windows_test.go:143: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
=== RUN   TestTerminalGrantRelease/idle-timeout
    fixture_windows_test.go:143: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
--- PASS: TestTerminalGrantRelease (2.39s)
    --- PASS: TestTerminalGrantRelease/wire-cancel-during-probe (0.38s)
    --- PASS: TestTerminalGrantRelease/wire-cancel (1.01s)
    --- PASS: TestTerminalGrantRelease/idle-timeout (1.00s)
=== RUN   TestTimeoutDuringProbeReleasesPin
    grant_windows_test.go:214: 50 ms probe deadline released writer exclusion while peer remained connected
    fixture_windows_test.go:143: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestTimeoutDuringProbeReleasesPin (0.43s)
=== RUN   TestReplacedStartDrainsSharedGrant
    grant_windows_test.go:241: cleanup: 6 child PIDs, 6 listeners checked, 0 live, 0 spool entries
--- PASS: TestReplacedStartDrainsSharedGrant (2.04s)
=== RUN   TestRapidSeek
    lifetime_windows_test.go:114: MP4 start=29979 duration=10027, 3 seeks -> 6745, 1080p -> 720p at 6950, 4 stale IDs rejected, peer limit=1
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestRapidSeek (4.32s)
=== RUN   TestCleanup
=== RUN   TestCleanup/stop
    lifetime_windows_test.go:169: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
=== RUN   TestCleanup/cancel
    lifetime_windows_test.go:169: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
=== RUN   TestCleanup/timeout
    lifetime_windows_test.go:169: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
=== RUN   TestCleanup/disconnect
    lifetime_windows_test.go:169: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
=== RUN   TestCleanup/share
    lifetime_windows_test.go:169: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
=== RUN   TestCleanup/version
    lifetime_windows_test.go:169: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
--- PASS: TestCleanup (6.63s)
    --- PASS: TestCleanup/stop (1.13s)
    --- PASS: TestCleanup/cancel (1.10s)
    --- PASS: TestCleanup/timeout (1.16s)
    --- PASS: TestCleanup/disconnect (1.06s)
    --- PASS: TestCleanup/share (1.12s)
    --- PASS: TestCleanup/version (1.05s)
=== RUN   TestCancelProbe
    lifetime_windows_test.go:191: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestCancelProbe (0.44s)
=== RUN   TestTerminalMDAT
--- PASS: TestTerminalMDAT (0.00s)
=== RUN   TestMP4Boundaries
--- PASS: TestMP4Boundaries (0.00s)
=== RUN   TestSampleDurations
--- PASS: TestSampleDurations (0.00s)
=== RUN   TestOriginal
--- PASS: TestOriginal (0.05s)
=== RUN   TestPausedVersionChange
--- PASS: TestPausedVersionChange (0.27s)
=== RUN   TestChangedAndRemoved
--- PASS: TestChangedAndRemoved (0.02s)
=== RUN   TestStrictWire
--- PASS: TestStrictWire (0.01s)
=== RUN   TestFeeder
--- PASS: TestFeeder (0.02s)
=== RUN   TestRejectPlaylistInput
    fixture_windows_test.go:143: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestRejectPlaylistInput (0.24s)
=== RUN   TestProbe
    playback_windows_test.go:25: MKV start=30000 duration=30000 VFR=true GOP=135 frames (4500 ms), keyframes=[0 4500 9000], 2 audio + subrip
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestProbe (2.25s)
=== RUN   TestNVENC
    playback_windows_test.go:47: h264_nvenc profile=high listed=true encoded=true
    playback_windows_test.go:47: hevc_nvenc profile=main listed=true encoded=true
    playback_windows_test.go:49: cleanup: 3 child PIDs, 0 listeners checked, 0 live, 0 spool entries
--- PASS: TestNVENC (1.21s)
=== RUN   TestDirectSeek
=== RUN   TestDirectSeek/aligned
    playback_windows_test.go:202: target=27000 encoder=copy segments=[27000] video/audio start=0/0 video duration=3000 audio=880 Hz end=30000 EOS=true
=== RUN   TestDirectSeek/hardware
    playback_windows_test.go:202: target=27152 encoder=h264_nvenc segments=[27152 28167 29167] video/audio start=0/0 video duration=2848 audio=880 Hz end=30000 EOS=true
=== RUN   TestDirectSeek/software
    playback_windows_test.go:202: target=27201 encoder=libx264 segments=[27201 28233 29233] video/audio start=0/0 video duration=2799 audio=882 Hz end=30000 EOS=true
=== RUN   TestDirectSeek/preroll
    playback_windows_test.go:202: target=27201 encoder=libx264 segments=[27201 28233 29233] video/audio start=0/0 video duration=2799 audio=882 Hz end=30000 EOS=true
=== NAME  TestDirectSeek
    fixture_windows_test.go:143: cleanup: 11 child PIDs, 8 listeners checked, 0 live, 0 spool entries
--- PASS: TestDirectSeek (5.26s)
    --- PASS: TestDirectSeek/aligned (1.42s)
    --- PASS: TestDirectSeek/hardware (0.92s)
    --- PASS: TestDirectSeek/software (0.65s)
    --- PASS: TestDirectSeek/preroll (0.87s)
=== RUN   TestHLS
    playback_windows_test.go:277: initial ready=1, 3 immediate downloads through 3181 ms, rebuilt at 27000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLS (1.86s)
=== RUN   TestCopyAndSubtitlePolicy
--- PASS: TestCopyAndSubtitlePolicy (0.00s)
=== RUN   TestPrerollSeeks
=== RUN   TestPrerollSeeks/ts-offset-false
    timeline_windows_test.go:108: mp4 target=3700 first video/audio=1/0 ms window end=4021
    timeline_windows_test.go:108: ts target=3700 first video/audio=1/-21 ms window end=4021
    timeline_windows_test.go:108: mp4 target=3250 first video/audio=11/0 ms window end=4021
    timeline_windows_test.go:108: ts target=3250 first video/audio=11/-21 ms window end=4021
    fixture_windows_test.go:143: cleanup: 6 child PIDs, 6 listeners checked, 0 live, 0 spool entries
=== RUN   TestPrerollSeeks/ts-offset-true
    timeline_windows_test.go:108: mp4 target=1500 first video/audio=1/0 ms window end=4021
    timeline_windows_test.go:108: ts target=1500 first video/audio=1/-21 ms window end=4021
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
=== RUN   TestPrerollSeeks/mp4-offset-false
    timeline_windows_test.go:108: mp4 target=3999 first video/audio=0/0 ms window end=4000
    timeline_windows_test.go:108: ts target=3999 first video/audio=0/-21 ms window end=4000
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestPrerollSeeks (6.06s)
    --- PASS: TestPrerollSeeks/ts-offset-false (2.76s)
    --- PASS: TestPrerollSeeks/ts-offset-true (1.79s)
    --- PASS: TestPrerollSeeks/mp4-offset-false (1.50s)
=== RUN   TestFirstFrameOffsets
=== RUN   TestFirstFrameOffsets/delayed.mp4
    timeline_windows_test.go:160: mp4 target=0 first video/audio=640/0 ms, EOS=5000
    timeline_windows_test.go:160: ts target=0 first video/audio=640/-21 ms, EOS=5000
    timeline_windows_test.go:160: mp4 target=1250 first video/audio=30/0 ms, EOS=5000
    timeline_windows_test.go:160: ts target=1250 first video/audio=30/-21 ms, EOS=5000
    timeline_windows_test.go:160: mp4 target=2000 first video/audio=0/0 ms, EOS=5000
    timeline_windows_test.go:160: ts target=2000 first video/audio=0/-21 ms, EOS=5000
    fixture_windows_test.go:143: cleanup: 10 child PIDs, 10 listeners checked, 0 live, 0 spool entries
=== RUN   TestFirstFrameOffsets/vfr.mp4
    timeline_windows_test.go:160: mp4 target=0 first video/audio=0/0 ms, EOS=5000
    timeline_windows_test.go:160: ts target=0 first video/audio=0/-21 ms, EOS=5000
    timeline_windows_test.go:160: mp4 target=1250 first video/audio=0/0 ms, EOS=5000
    timeline_windows_test.go:160: ts target=1250 first video/audio=0/-21 ms, EOS=5000
    timeline_windows_test.go:160: mp4 target=2000 first video/audio=0/0 ms, EOS=5000
    timeline_windows_test.go:160: ts target=2000 first video/audio=0/-21 ms, EOS=5000
    fixture_windows_test.go:143: cleanup: 10 child PIDs, 10 listeners checked, 0 live, 0 spool entries
--- PASS: TestFirstFrameOffsets (10.35s)
    --- PASS: TestFirstFrameOffsets/delayed.mp4 (5.19s)
    --- PASS: TestFirstFrameOffsets/vfr.mp4 (5.16s)
=== RUN   TestHeldVFRPicture
=== RUN   TestHeldVFRPicture/fmp4
    timeline_windows_test.go:209: target=1250 ms, decoded grayscale=[255 0] at PTS=[0 710] ms, EOS=5000 ms
=== RUN   TestHeldVFRPicture/hls
    timeline_windows_test.go:209: target=1250 ms, decoded grayscale=[255 0] at PTS=[0 710] ms, EOS=5000 ms
=== NAME  TestHeldVFRPicture
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHeldVFRPicture (1.86s)
    --- PASS: TestHeldVFRPicture/fmp4 (1.07s)
    --- PASS: TestHeldVFRPicture/hls (0.59s)
=== RUN   TestFirstFrameAfterInputSeek
--- PASS: TestFirstFrameAfterInputSeek (0.00s)
=== RUN   TestAudioTail
    timeline_windows_test.go:246: mp4 target=0 first video/audio=0/0 ms window end=5000
    timeline_windows_test.go:246: mp4 target=4100 first video/audio=20/0 ms window end=5000
    timeline_windows_test.go:246: ts target=0 first video/audio=0/-21 ms window end=5000
    timeline_windows_test.go:246: ts target=4100 first video/audio=20/-21 ms window end=5000
    fixture_windows_test.go:143: cleanup: 8 child PIDs, 8 listeners checked, 0 live, 0 spool entries
--- PASS: TestAudioTail (3.41s)
=== RUN   TestOffsetEOS
    timeline_windows_test.go:266: mp4 target=0 first video/audio=21/0 ms window end=4032
    timeline_windows_test.go:266: ts target=0 first video/audio=21/-21 ms window end=4032
    timeline_windows_test.go:266: mp4 target=0 first video/audio=0/0 ms window end=4021
    timeline_windows_test.go:266: ts target=0 first video/audio=0/-21 ms window end=4021
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestOffsetEOS (3.56s)
=== RUN   TestMidCueBitmapSeek
    timeline_windows_test.go:285: mp4 seek=2000 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: ts seek=2000 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: mp4 seek=2150 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: ts seek=2150 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: mp4 seek=2500 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: ts seek=2500 ms, frames 1/8/40 grayscale=[255 255 0]
    fixture_windows_test.go:143: cleanup: 8 child PIDs, 8 listeners checked, 0 live, 0 spool entries
--- PASS: TestMidCueBitmapSeek (3.59s)
=== RUN   TestHLSSlidingWindow
    window_windows_test.go:251: 7 unique segments, 794112 cumulative bytes, 245760 live budget, final window 5000..7000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLSSlidingWindow (3.19s)
=== RUN   TestHLSHighBitrate
    window_windows_test.go:21: set PANE_HLS_STRESS=1 for the 42 s 32 Mbit/s run
--- SKIP: TestHLSHighBitrate (0.00s)
=== RUN   TestHLSForwardSkip
=== RUN   TestHLSForwardSkip/seek
    window_windows_test.go:188: fetched s0, moved to 2100 ms, fetched s2..s6 without s1, final window 4000..7000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
=== RUN   TestHLSForwardSkip/position
    window_windows_test.go:188: fetched s0, moved to 2100 ms, fetched s2..s6 without s1, final window 4000..7000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLSForwardSkip (6.35s)
    --- PASS: TestHLSForwardSkip/seek (3.16s)
    --- PASS: TestHLSForwardSkip/position (3.18s)
=== RUN   TestHLSSeekToPriorDownload
    window_windows_test.go:101: prefetched s2, seek=2100 ms, retained start=2000 ms, re-fetched s2 through EOS=9000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLSSeekToPriorDownload (4.50s)
=== RUN   TestHLSInFlightEviction
--- PASS: TestHLSInFlightEviction (0.00s)
=== RUN   TestInvalidFollowupDuringDebounce
    window_windows_test.go:291: 30001 ms rejected during debounce and after publication, 12000 ms session remained playable
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestInvalidFollowupDuringDebounce (1.36s)
=== RUN   TestCancelWaitingForPin
--- PASS: TestCancelWaitingForPin (0.02s)
=== RUN   TestStopReleasesLastPin
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestStopReleasesLastPin (2.00s)
=== RUN   TestStopDuringProbe
    window_windows_test.go:384: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestStopDuringProbe (0.34s)
PASS
ok  	pane/daemon/internal/media	85.380s
=== RUN   TestLiveAndFTS5Watch
    search_windows_test.go:46: live search, 1026 entries: 183.5533ms
    search_windows_test.go:53: initial FTS5 scan: 263.6525ms
    search_windows_test.go:56: indexed search including reauthorization: 2.7896ms
--- PASS: TestLiveAndFTS5Watch (5.19s)
=== RUN   TestSearchRechecksStaleHits
--- PASS: TestSearchRechecksStaleHits (0.09s)
=== RUN   TestOverflowAndMissedEventsRescan
--- PASS: TestOverflowAndMissedEventsRescan (0.32s)
=== RUN   TestResumablePrivateUploadKeepBoth
--- PASS: TestResumablePrivateUploadKeepBoth (0.05s)
=== RUN   TestConcurrentKeepBoth
--- PASS: TestConcurrentKeepBoth (0.17s)
=== RUN   TestKeepBothMaxComponent
=== RUN   TestKeepBothMaxComponent/ascii
=== RUN   TestKeepBothMaxComponent/surrogate
=== RUN   TestKeepBothMaxComponent/long_extension
--- PASS: TestKeepBothMaxComponent (0.12s)
    --- PASS: TestKeepBothMaxComponent/ascii (0.04s)
    --- PASS: TestKeepBothMaxComponent/surrogate (0.04s)
    --- PASS: TestKeepBothMaxComponent/long_extension (0.04s)
=== RUN   TestConfirmedOverwrite
--- PASS: TestConfirmedOverwrite (0.05s)
=== RUN   TestOverwriteRollbackDuringConfirmation
--- PASS: TestOverwriteRollbackDuringConfirmation (0.07s)
=== RUN   TestBlockedOverwriteCancellation
=== RUN   TestBlockedOverwriteCancellation/remove_share
=== RUN   TestBlockedOverwriteCancellation/revoke_device
=== RUN   TestBlockedOverwriteCancellation/cancel_caller
--- PASS: TestBlockedOverwriteCancellation (0.11s)
    --- PASS: TestBlockedOverwriteCancellation/remove_share (0.04s)
    --- PASS: TestBlockedOverwriteCancellation/revoke_device (0.04s)
    --- PASS: TestBlockedOverwriteCancellation/cancel_caller (0.04s)
=== RUN   TestEmptyUpload
--- PASS: TestEmptyUpload (0.03s)
=== RUN   TestUploadRevocationAndIntegrity
=== RUN   TestUploadRevocationAndIntegrity/remove_readd
=== RUN   TestUploadRevocationAndIntegrity/incomplete
=== RUN   TestUploadRevocationAndIntegrity/wrong_whole
=== RUN   TestUploadRevocationAndIntegrity/changed_destination
=== RUN   TestUploadRevocationAndIntegrity/unverified_prefix
=== RUN   TestUploadRevocationAndIntegrity/forged_binding
--- PASS: TestUploadRevocationAndIntegrity (0.21s)
    --- PASS: TestUploadRevocationAndIntegrity/remove_readd (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/incomplete (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/wrong_whole (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/changed_destination (0.04s)
    --- PASS: TestUploadRevocationAndIntegrity/unverified_prefix (0.04s)
    --- PASS: TestUploadRevocationAndIntegrity/forged_binding (0.04s)
=== RUN   TestDownloadRangesResumeAndWholeFile
--- PASS: TestDownloadRangesResumeAndWholeFile (0.03s)
=== RUN   TestDownloadMutationAndRevocation
=== RUN   TestDownloadMutationAndRevocation/replace
=== RUN   TestDownloadMutationAndRevocation/wrong_version
=== RUN   TestDownloadMutationAndRevocation/remove
=== RUN   TestDownloadMutationAndRevocation/overlap
=== RUN   TestDownloadMutationAndRevocation/mtime
--- PASS: TestDownloadMutationAndRevocation (0.12s)
    --- PASS: TestDownloadMutationAndRevocation/replace (0.05s)
    --- PASS: TestDownloadMutationAndRevocation/wrong_version (0.02s)
    --- PASS: TestDownloadMutationAndRevocation/remove (0.01s)
    --- PASS: TestDownloadMutationAndRevocation/overlap (0.02s)
    --- PASS: TestDownloadMutationAndRevocation/mtime (0.02s)
PASS
ok  	pane/daemon/internal/transfer	6.675s
=== RUN   TestLocalCommands
=== RUN   TestLocalCommands/RejectPreapproval
--- PASS: TestLocalCommands (0.10s)
    --- PASS: TestLocalCommands/RejectPreapproval (0.00s)
PASS
ok  	pane/daemon/cmd/panectl	5.072s
=== RUN   TestCommandShutdown
--- PASS: TestCommandShutdown (0.09s)
PASS
ok  	pane/daemon/cmd/paned	8.703s
```

</details>

The verbose run skipped the opt-in HLS stress test. With `PANE_HLS_STRESS=1`, `go test -count=1 -v -run '^TestHLSHighBitrate$' ./internal/media/...` exited 0.

```text
=== RUN   TestHLSHighBitrate
=== RUN   TestHLSHighBitrate/continuous
    window_windows_test.go:251: 42 unique segments, 172724436 cumulative bytes, 134217728 live budget, final window 10000..42000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
=== RUN   TestHLSHighBitrate/skip
    window_windows_test.go:188: fetched s0, moved to 2100 ms, fetched s2..s41 without s1, final window 10000..42000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLSHighBitrate (70.55s)
    --- PASS: TestHLSHighBitrate/continuous (35.49s)
    --- PASS: TestHLSHighBitrate/skip (35.06s)
PASS
ok  	pane/daemon/internal/media	70.658s
```

`go test -count=5 -shuffle=on ./internal/media/... ./internal/server/...` exited 0.

```text
ok  	pane/daemon/internal/media	397.349s
ok  	pane/daemon/internal/server	251.600s
```

`go test -count=1 ./...` exited 0.

```text
?   	pane/daemon/cmd/pane-agent-probe	[no test files]
?   	pane/daemon/cmd/pane-bench	[no test files]
ok  	pane/daemon/cmd/panectl	0.293s
ok  	pane/daemon/cmd/paned	0.238s
ok  	pane/daemon/internal/admin	0.229s
ok  	pane/daemon/internal/agent	15.795s
ok  	pane/daemon/internal/crypto	0.131s
ok  	pane/daemon/internal/discovery	0.132s
ok  	pane/daemon/internal/events	14.248s
ok  	pane/daemon/internal/files	22.112s
ok  	pane/daemon/internal/idempotency	18.607s
ok  	pane/daemon/internal/lifecycle	1.319s
ok  	pane/daemon/internal/media	93.336s
ok  	pane/daemon/internal/netguard	0.327s
ok  	pane/daemon/internal/pairing	17.112s
ok  	pane/daemon/internal/recycle	1.472s
ok  	pane/daemon/internal/scheduler	0.329s
ok  	pane/daemon/internal/server	70.137s
ok  	pane/daemon/internal/signaling	22.053s
ok  	pane/daemon/internal/store	18.776s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	26.279s
ok  	pane/daemon/internal/transport/mtls	22.740s
```

`go build -o ../build/paned.exe ./cmd/paned` and `go build -o ../build/panectl.exe ./cmd/panectl` were silent. The script captured each `--help` response in scratch and checked its exit code and command name.

```text
paned build exit 0
panectl build exit 0
panectl.exe 16532480 bytes
paned.exe 20933632 bytes
paned --help exit 0
panectl --help exit 0
```

After `obit bury` removed both binaries and `t07-dev-r3` from their working locations, the cleanup checks returned the following output.

```text
ffmpeg/ffprobe processes 0
tracked .exe 0
worktree .exe 0
t07-dev-r3 exists False
git diff --exit-code master...HEAD -- TASKS.md shared/protocol exit 0
```
