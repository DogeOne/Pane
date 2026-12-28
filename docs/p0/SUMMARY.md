# P0 → P1 · LAN engineering gate

[Documentation](../README.md) · [Windows LAN results](../p1/07-offline-lan.md) · [Physical acceptance](../p1/MANUAL-DEVICE-CHECKLIST.md) · [Task record](../../TASKS.md)

**Decision · Admit the P1 LAN MVP to supervised two-device trials.** The automated gate covers Windows and Android JVM builds, local integration and v1 wire compatibility. Physical acceptance and release remain open. A guard refusing an unsafe operation counts as a passing safety check. It gives no evidence that the corresponding positive path works on a phone.

## Evidence matrix

The linked reports preserve the original environments, measurements and opt-in runs. The [one-shot check](../../scripts/verify-all.ps1) repeats the default suites. It does not repeat every historical benchmark, stress run or hardware experiment. Numbers in the last column refer to the [device checklist](../p1/MANUAL-DEVICE-CHECKLIST.md).

| P0 evidence | Automated result and scope | Remaining proof |
| --- | --- | --- |
| [01 · Build and dependencies](01-build-and-deps.md) | **Pass** · Scaffold, six schemas, negative contract tests and an independently checked tool probe. Portable Go and FFmpeg supersede the original PATH failures. The Android wrapper pins its JDK and SDK. | Release JDK, license review, Windows race toolchain, native WebRTC provenance and signed release builds are separate work. |
| [02 · Pairing and revocation](02-pairing-and-revocation.md) | **Pass** · Real current-user DPAPI, SQLite and loopback TLS 1.3. Single-use invites, both signatures, explicit approval, pinned peers, replay protection, signaling and active disconnects. | 1–4. Camera, human SAS comparison, hardware-backed storage and loss of a live phone connection. |
| [03 · Direct path and Clash](03-direct-and-clash.md) | **Pass for policy** · Controlled route and final ICE pair decisions. The real PC probe paused with `proxy_risk`. No throughput was measured in that state. | 5–6. Establish both endpoints independently. Measure actual Clash, NAT and network changes. |
| [04 · Playback with transfers](04-playback-and-concurrency.md) | **Pass on loopback** · Prioritized lanes, bounded queues, cancellation, complete frames ≤16,384 bytes, transfer hashes and live search. HTTP/2 and Pion measurements used synthetic traffic. | 6–7. Phone decoding under load, radio latency, stalls, battery and reconnection. |
| [05 · Transcode and seek](05-transcode-and-seek.md) | **Pass on generated clips** · RTX 3080 Laptop H.264 NVENC encode and seek, HEVC capability probe, software fallback, VFR, generated PGS, fMP4, ready HLS and process cleanup. | 7. Long 4K/HDR films, real codecs and subtitles, Android decoder, seeking and system controls. |
| [06 · Files and recovery](06-file-boundary-and-recycle.md) | **Pass with refusals** · NTFS object checks, overlapping permissions, pinned readers and isolated Shell restore. Live deletion returns `recycle_unavailable`. Whole-directory copy, move and rename are refused. | 1. Second volume, real storage policies, mount and removable media. A live recovery design still needs proof of identity and restoration. |
| [07 · Desktop adapters](07-agent-adapters.md) | **Pass for safeguards** · Read-only CLI inventory and controlled adapter tests. Shipping writes are refused. All 16 desktop capabilities remain `unverified`. | 8. Confirm each operation in its owning desktop instance and original session. |
| [08 · Receipts and recovery](08-idempotency-and-recovery.md) | **Pass** · Durable reservation, exclusive expiry, conflict detection, single approval claim, crash and lost receipts. Unproven effects stay `uncertain` without automatic re-execution. | 1 and 8. Reconcile against real files and authoritative desktop state after interruption. |
| [09 · Notifications](09-notifications.md) | **Pass for the daemon** · Ordered direct delivery to a test sink, deduplication, persisted sequence, gap detection, stale approval suppression and replay. | 8. Android permission, background survival, Doze and lock-screen privacy. A disconnected phone gets no immediate alert. |
| [10 · Power, lid and login](10-lid-and-login.md) | **Pass for the lease** · Real same-thread Windows execution-state acquire and release, overlapping leases, cancellation and failure handling. | 8. Lid, screen, sleep, login, remote picture and input must be observed separately. |

## A1–A6 cross-check

| Constraint | Local gate | Evidence |
| --- | --- | --- |
| A1 · Pair-specific signaling | Pass. Both languages reproduce both three-bucket windows. Channel knowledge grants no rights. Revocation invalidates channels and old credentials. | [Proofs and rate limits](02-pairing-and-revocation.md) · [Vectors](../../shared/vectors/v1-interop.json) |
| A2 · Direct paths only | Pass for enforcement. Require interface, route, proxy and redirection evidence on both sides. For WebRTC also require the actual selected non-relay pair. Pause first on changes. No TURN, UPnP or PCP. | [Guard](03-direct-and-clash.md) · [LAN integration](../p1/07-offline-lan.md) |
| A3 · One source timeline | Pass on local media and JVM. App and MediaSession use original milliseconds. A seek inside buffered data reuses it. Crossing the window or changing quality starts a session at the requested original position. | [Timestamp tests](05-transcode-and-seek.md) · [Android player](../../android/README.md) |
| A4 · Windows object identity | Pass with explicit refusals. Authorize by handle. The FFmpeg loopback input reads through that verified handle. Refuse uncertain path reopens and unprovable recycling. | [NTFS tests](06-file-boundary-and-recycle.md) · [FFmpeg input](05-transcode-and-seek.md) |
| A5 · Android 17 LAN access | Pass for JVM state transitions and the target 37 manifest. General discovery and manual IP require broad permission. The picker covers one selected service on its network. | [Android guide](../../android/README.md) · [Device cases](../p1/MANUAL-DEVICE-CHECKLIST.md) |
| A6 · Distinct delivery modes | Pass in local suites. Original uses byte ranges and tail reads. Sequential fMP4 starts with init. A session HLS list contains only complete, downloadable segments. | [Media contract](../../shared/protocol/media.schema.json) · [Seek and retention tests](05-transcode-and-seek.md) |

## Entry sign-off · 2026-12-28

- [x] T01–T06 have a local result and a recorded boundary for every row above.
- [x] [T07](../p1/07-offline-lan.md) covers the Windows CLI, loopback reference phone, HTTP/2 and teardown. [T08–T09](../../android/README.md) cover the Android shell, Room, pinned transport, browser and Media3 via JVM tests.
- [x] T10 checks the same fixture in Go and Kotlin, vets and tests the daemon, runs Android tests and lint, checks the debug APK and packages both Windows commands with a checksum manifest. Run `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1` from the root.
- [ ] Physical LAN sign-off requires attached evidence from the [device run](../p1/MANUAL-DEVICE-CHECKLIST.md). Keep remote, desktop and release claims separate.

**Accepted for trial, still open** per [T07 and T08](../../TASKS.md). A timestamp-only change (`os.Chtimes`) can fall within the 250 ms poll interval. T07 M1 concerns `Close` accounting after cancellation of an idle download. M2 concerns isolation of unauthorized requests reusing the same ID. For T08, a selected PC may disappear before the picker's first service update. Record these four cases explicitly. Stop a trial on unauthorized access, unsafe writes, stale playback after revocation or any unverified transmission.
