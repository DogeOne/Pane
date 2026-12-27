# P0-10 · Windows power, lid and login

**The real Windows sleep-prevention request was acquired and released on the same thread.** The running process saw an active session on AC with one monitor. Capture and keyboard control still require a physical test.

## Host evidence

Windows amd64, 2026-12-27, Go 1.27.5 and `CGO_ENABLED=0`. From `daemon` with isolated `TEMP`, `TMP` and `GOTMPDIR`, run

```powershell
go test -count=1 -v ./internal/lifecycle/...
go test -count=5 -shuffle=on ./internal/lifecycle/...
```

`TestDesktopProbe` returned the following sanitized snapshot.

```json
{"pcOnline":"daemon_running","desktopOperable":true,"monitors":1,"session":"active","defaultInputDesktop":true,"powerSource":"ac"}
```

`pcOnline` describes the running process in the current user session. This sample came from the test process. It does not establish network reachability or persistent daemon startup. `desktopOperable` is a local prerequisite check. It requires a positive `GetSystemMetrics(SM_CMONITORS)` count, active `WTSQuerySessionInformationW` connection state and read access to the default input desktop. A locked or inaccessible desktop can fail that last check even with an active session. Missing evidence leaves the desktop unavailable. `GetSystemPowerStatus` reports AC, battery or unknown separately. No user name, window title, session ID, monitor identifier or image is collected.

## Same-thread guard

- `TestWindowsExecutionState` wrapped the real `kernel32!SetThreadExecutionState` executor with `windows.GetCurrentThreadId()`. The result was `thread match=true flags=0x80000001 -> 0x80000000`. Both calls succeeded.
- `TestReferenceCountAndClose` checked overlapping leases, double release, reacquisition, closing with a live lease, late release and refusal after close. `TestConcurrentLeases` ran 12 rounds of 64 concurrent acquisitions with two releases per handle, including a close race. The injected executor verified one OS thread and exactly one set/reset pair per round.
- `TestExecutionFailures` checked failed acquisition without a phantom lease and reset failure without reuse of the affected thread. `TestDesktopProbe` also covered no monitors, disconnection, unavailable input and unknown state.

Use one `PowerGuard` for active transfer, playback and transcode work. Release each lease on completion, cancellation or error and close the guard at shutdown. The worker holds `runtime.LockOSThread` until exit. The first lease requests `ES_CONTINUOUS | ES_SYSTEM_REQUIRED`. The last release or shutdown clears it with `ES_CONTINUOUS`. A reset error closes the guard and the pinned worker exits, retiring the OS thread. The guard never requests `ES_DISPLAY_REQUIRED`, changes a power scheme, overrides intentional sleep or wakes the machine.

## Lid, lock and remote-control trials · 待真机与人工物理验证

| Setup | Record separately |
| --- | --- |
| Signed in, screen on and then off | Check PC reachability, changing frames, mouse, Chinese input, sound, reconnect and return to the original window. Ensure active work leaves the screen off and canceled work releases the request. |
| AC, lid closed, no external screen | Test files and video independently of capture and input. Check for frozen frames or black output in each available GPU mode. Reopen and check the original layout. |
| Battery and intentional sleep | Observe existing lid and battery policies without changing them. Record disconnect and recovery after a manual wake. |
| Win+L | Confirm the user daemon remains available. Check whether the selected third-party tool reaches Windows authentication. The owner authenticates and checks the original desktop and both agents. |
| Reboot before first login | Expect the per-user daemon to be absent. With no previously authorized and verified remote login service, log in locally. Verify startup after login, limited crash recovery and whether either agent must be reopened. |
| Third-party selection | Compare Sunshine + Moonlight on LAN, Chrome Remote Desktop and Sunlogin for supported networks, original-session recovery, lock handling, Chinese input, sound and reconnect. No tool has been selected or installed. |

If capture fails after lid closure, record the existing configuration first. A virtual display, driver, GPU mode change or remote login service requires separate authorization and a rollback plan. Pane stores no Windows password or PIN. Check for local screen exposure after remote authentication.

<details>
<summary>T06 round 2 verification transcript for P0-07, P0-09 and P0-10</summary>

The following commands ran from `daemon` in the isolated `t06-r2` scratch environment with Go 1.27.5, FFmpeg 9.1 and `CGO_ENABLED=0`. The sequence exited 0. Vet and build printed no output.

```powershell
go vet ./...
go test -count=1 -v ./internal/agent/... ./internal/events/... ./internal/lifecycle/...
go test -count=5 -shuffle=on ./internal/agent/... ./internal/events/... ./internal/lifecycle/...
go run ./cmd/pane-agent-probe
go test -count=1 ./...
go build ./...
```

```text
=== RUN   TestProbeOutputLimit
--- PASS: TestProbeOutputLimit (0.25s)
=== RUN   TestReadOnlyMatrix
--- PASS: TestReadOnlyMatrix (0.08s)
=== RUN   TestProbeMissingOrMalformed
--- PASS: TestProbeMissingOrMalformed (0.00s)
=== RUN   TestCLIsNeverAuthorizeWrites
--- PASS: TestCLIsNeverAuthorizeWrites (0.05s)
=== RUN   TestOriginalSessionGuard
--- PASS: TestOriginalSessionGuard (0.03s)
=== RUN   TestCodexSteerAndIdempotency
--- PASS: TestCodexSteerAndIdempotency (0.03s)
=== RUN   TestReceiptBeforeLiveTurn
=== RUN   TestReceiptBeforeLiveTurn/succeeded
=== RUN   TestReceiptBeforeLiveTurn/uncertain
--- PASS: TestReceiptBeforeLiveTurn (0.07s)
    --- PASS: TestReceiptBeforeLiveTurn/succeeded (0.03s)
    --- PASS: TestReceiptBeforeLiveTurn/uncertain (0.04s)
=== RUN   TestSidecarNeverSubstitutesCreate
--- PASS: TestSidecarNeverSubstitutesCreate (0.04s)
=== RUN   TestApprovalClaimAndVerification
--- PASS: TestApprovalClaimAndVerification (0.03s)
PASS
ok  	pane/daemon/internal/agent	0.714s
=== RUN   TestWireAndDirectOnly
--- PASS: TestWireAndDirectOnly (0.08s)
=== RUN   TestCatchUpWire
--- PASS: TestCatchUpWire (0.00s)
=== RUN   TestOnlineDisconnectAndDirectReplay
--- PASS: TestOnlineDisconnectAndDirectReplay (0.07s)
=== RUN   TestDirectDeviceMismatchBeforePublish
--- PASS: TestDirectDeviceMismatchBeforePublish (0.03s)
=== RUN   TestOpenPrunesBeforeDirectReplay
=== RUN   TestOpenPrunesBeforeDirectReplay/count
=== RUN   TestOpenPrunesBeforeDirectReplay/age
--- PASS: TestOpenPrunesBeforeDirectReplay (0.10s)
    --- PASS: TestOpenPrunesBeforeDirectReplay/count (0.04s)
    --- PASS: TestOpenPrunesBeforeDirectReplay/age (0.05s)
=== RUN   TestPublishDirectCommitOrder
=== RUN   TestPublishDirectCommitOrder/delivered
=== RUN   TestPublishDirectCommitOrder/suppressed
=== RUN   TestPublishDirectCommitOrder/failed
=== RUN   TestPublishDirectCommitOrder/revoked
--- PASS: TestPublishDirectCommitOrder (0.14s)
    --- PASS: TestPublishDirectCommitOrder/delivered (0.03s)
    --- PASS: TestPublishDirectCommitOrder/suppressed (0.04s)
    --- PASS: TestPublishDirectCommitOrder/failed (0.04s)
    --- PASS: TestPublishDirectCommitOrder/revoked (0.03s)
=== RUN   TestCloseDrainsBeforeReopen
=== RUN   TestCloseDrainsBeforeReopen/live_approval
=== RUN   TestCloseDrainsBeforeReopen/replay_approval
=== RUN   TestCloseDrainsBeforeReopen/live_send
=== RUN   TestCloseDrainsBeforeReopen/replay_send
=== RUN   TestCloseDrainsBeforeReopen/queued_behind_approval
--- PASS: TestCloseDrainsBeforeReopen (0.25s)
    --- PASS: TestCloseDrainsBeforeReopen/live_approval (0.05s)
    --- PASS: TestCloseDrainsBeforeReopen/replay_approval (0.05s)
    --- PASS: TestCloseDrainsBeforeReopen/live_send (0.05s)
    --- PASS: TestCloseDrainsBeforeReopen/replay_send (0.05s)
    --- PASS: TestCloseDrainsBeforeReopen/queued_behind_approval (0.05s)
=== RUN   TestWALRetentionAndRestart
--- PASS: TestWALRetentionAndRestart (0.10s)
=== RUN   TestDedupePayloadConflict
--- PASS: TestDedupePayloadConflict (0.04s)
=== RUN   TestPrunedCursorBoundary
--- PASS: TestPrunedCursorBoundary (0.06s)
=== RUN   TestConcurrentDeduplication
--- PASS: TestConcurrentDeduplication (0.05s)
=== RUN   TestApprovalFiltering
--- PASS: TestApprovalFiltering (0.06s)
=== RUN   TestAgePruningWithoutNewEvents
--- PASS: TestAgePruningWithoutNewEvents (0.04s)
=== RUN   TestLimitsAndOverflow
--- PASS: TestLimitsAndOverflow (0.04s)
PASS
ok  	pane/daemon/internal/events	8.546s
=== RUN   TestWindowsExecutionState
    lifecycle_windows_test.go:54: SetThreadExecutionState thread match=true flags=0x80000001 -> 0x80000000
--- PASS: TestWindowsExecutionState (0.00s)
=== RUN   TestReferenceCountAndClose
--- PASS: TestReferenceCountAndClose (0.00s)
=== RUN   TestConcurrentLeases
--- PASS: TestConcurrentLeases (0.00s)
=== RUN   TestExecutionFailures
--- PASS: TestExecutionFailures (0.00s)
=== RUN   TestDesktopProbe
    lifecycle_windows_test.go:177: {"pcOnline":"daemon_running","desktopOperable":true,"monitors":1,"session":"active","defaultInputDesktop":true,"powerSource":"ac"}
--- PASS: TestDesktopProbe (0.02s)
PASS
ok  	pane/daemon/internal/lifecycle	0.115s
ok  	pane/daemon/internal/agent	2.447s
ok  	pane/daemon/internal/events	4.949s
ok  	pane/daemon/internal/lifecycle	0.131s
{"kind":"capabilities","codex":{"version":"0.179.0","limitations":"CLI help lists app-server, remote-control, resume, queue, daemon, proxy, generate-json-schema, --listen, --stdio, --ws-auth. Desktop App Server ownership and turn/steer with expectedTurnId unverified. Desktop writes disabled.","list_sessions":"unverified","live_progress":"unverified","continue_session":"unverified","notifications":"unverified","approval":"unverified","create_task":"unverified","interrupt":"unverified","send_attachment":"unverified"},"antigravity":{"version":"1.6.4","limitations":"CLI help lists acp, conversations, --conversation, --project, remote-control, --stdio. ACP cannot load desktop-saved sessions. Sidecar agentapi not advertised in CLI help. Desktop writes disabled.","list_sessions":"unverified","live_progress":"unverified","continue_session":"unverified","notifications":"unverified","approval":"unverified","create_task":"unverified","interrupt":"unverified","send_attachment":"unverified"}}
?   	pane/daemon/cmd/pane-agent-probe	[no test files]
?   	pane/daemon/cmd/pane-bench	[no test files]
?   	pane/daemon/cmd/paned	[no test files]
ok  	pane/daemon/internal/agent	1.306s
ok  	pane/daemon/internal/crypto	0.364s
ok  	pane/daemon/internal/events	2.063s
ok  	pane/daemon/internal/files	6.308s
ok  	pane/daemon/internal/idempotency	1.176s
ok  	pane/daemon/internal/lifecycle	0.389s
ok  	pane/daemon/internal/media	94.374s
ok  	pane/daemon/internal/netguard	0.499s
ok  	pane/daemon/internal/pairing	1.062s
ok  	pane/daemon/internal/recycle	1.234s
ok  	pane/daemon/internal/scheduler	0.647s
ok  	pane/daemon/internal/signaling	4.123s
ok  	pane/daemon/internal/store	2.101s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	6.499s
ok  	pane/daemon/internal/transport/mtls	1.594s
```

</details>
