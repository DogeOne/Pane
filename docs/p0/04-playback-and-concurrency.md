# P0-04 · Playback and concurrent transfer

**Use mTLS over HTTP/2 as the LAN baseline.** In the five-second Windows loopback retest it sustained 24.53 Mb/s of playback with a 4.11 ms control p95. Pion delivered 18.50 Mb/s with a 161.44 ms control p95. The DataChannel case needs further latency and playback testing before making a mobile performance claim.

## Reproduction

On 2026-12-27, Windows amd64, Go 1.27.5 and `CGO_ENABLED=0`, run from `daemon` with `TEMP`, `TMP` and `GOTMPDIR` set to the isolated T04 scratch directory.

```powershell
go test -count=1 -v ./internal/scheduler/... ./internal/transfer/...
go run ./cmd/pane-bench -duration 5s
```

Each transport gets its own five-second measurement after connection setup. The same producer attempts 12 KiB of playback every 4 ms (24.576 Mb/s offered), 12 KiB of bulk upload every millisecond, a control ping every 50 ms and cancellation of the previous bulk request every 200 ms. Full data queues reject excess offers. Only complete received synthetic payload bytes contribute to throughput. Control RTT starts before scheduling and ends at the returned pong. Cancel time ends when the remote receiver has also applied the purge. In-flight samples at shutdown are excluded.

| Measured value | mTLS + HTTP/2 | Pion v4 DataChannel |
| --- | ---: | ---: |
| Elapsed seconds | 5.0004974 | 5.0000997 |
| Completed pings | 99 | 98 |
| Control p50 / p95 / max, ms | 1.5193 / 4.1059 / 6.0252 | 62.2328 / 161.4448 / 197.5042 |
| Playback, Mb/s | 24.5342 | 18.5004 |
| Background transfer, Mb/s | 29.0361 | 24.4379 |
| Completed cancels | 24 | 24 |
| Cancel flush p95 / max, ms | 2.7917 / 3.0266 | 146.2028 / 183.0719 |
| Peak sender queue depth, messages | 11 | 17 |
| Largest serialized DataChannel frame, bytes | 0 (no frames) | 16,384 |
| High-water pauses / resumes | 2,725 / 2,724 | 2,235 / 2,234 |
| Low-water events | 2,725 | 3,042 |
| Purged queued units at both ends | 179 | 140 |

HTTP/2 used one loopback TLS 1.3 connection, fresh in-memory identities, mutually pinned public keys and one v1 message per HTTP body. Its backpressure signal counts bytes dispatched on streams awaiting completion. Pion `github.com/pion/webrtc/v4 v4.2.31` used one reliable ordered DataChannel, UDP4 loopback filtering, disabled mDNS, no ICE servers and a checked host/host pair at both ends. No TURN, port mapping, external signaling or real user data participated. The Pion result uses actual `BufferedAmount` and `OnBufferedAmountLow`. A callback can arrive before the sender samples a high crossing. Shutdown can occur during a pause. Transport buffers can retain already dispatched data beyond the application queue.

## Queue and framing checks

Control, playback and transfer have separate capacities of 16, 8 and 8 messages per direction in the benchmark. At 16 KiB outstanding, data dispatch pauses until at most 4 KiB remain. Control continues. Tests filled the transfer slots and partial-message budget independently, preempted a transfer between frames, canceled inbound and outbound work, and rejected late data.

The binary embeds the six checked-in v1 schemas through the local `pane/shared` module. Validation is offline, including payload type, date-time, lane and unknown field checks. In the [RFC 8831 section 6.6](https://www.rfc-editor.org/rfc/rfc8831.html#section-6.6) test a 70,000-byte payload with 128-character IDs reassembled in reverse order. A negotiated 512-byte maximum gave 474 frames, largest 512. Limits of 16,384 and 65,536 both gave eight frames, largest 16,384. Sizes include JSON, identifiers and base64url expansion.

Each peer limits one logical message to 8 MiB, 4,096 parts, 15 seconds of assembly, 32 partial messages and 16 MiB of incomplete data per lane. The receiver rejects duplicates, inconsistent headers and mismatched inner identities. The wire frame omits `requestId`. The receiver retains unidentified partial messages within those bounds and checks cancellation when the ID becomes readable and before delivery. Cancellation history is bounded to 32,768 IDs per session and requires reconnect at capacity.

`TestCancelKeepsUnidentifiedAssemblies` delivered B intact after canceling A, both when frame 1 arrived first and when 128-character IDs crossed the 512-byte frame boundary. The receiver discarded A as soon as the missing prefix arrived. `TestRejectedOutboundCancelIsAtomic` filled the control lane and checked that `ErrFull` preserved queued frames, inbound assembly and eligibility for delivery. An accepted cancel could reuse a slot held by its target.

## File and search checks

Transfer tests covered empty files, verified contiguous resume, rejected gaps and bad hashes, exact whole-file hashes, failed publication after revocation, keep-both naming and confirmed overwrite with rollback. Download ranges shared a pinned handle. Replacement, changed timestamps, mismatched versions and stricter overlapping grants stopped the old transfer.

Twelve simultaneous `keep_both` commits on one ledger published 12 distinct files with the expected contents. A forced Windows rename collision preserved the existing object and allowed reuse of the staged handle. Tests covered a 255-unit filename, a surrogate pair at the truncation boundary and a long extension. Share removal, device revocation and caller cancellation each woke a blocked overwrite confirmation in under 100 ms. The original bytes remained readable and the ledger held a terminal failure. The three transfer regressions passed 20 additional shuffled runs.

The verification run with 1,026 synthetic directory entries measured 199.94 ms for recursive live search, 285.93 ms to build the in-memory FTS5 index and 2.00 ms for an indexed Chinese query with a fresh handle check. The index encodes code points as tokens and matches phrases. Tests exercised real [ReadDirectoryChangesW](https://learn.microsoft.com/en-us/windows/win32/api/winbase/nf-winbase-readdirectorychangesw) creation and rename notifications, unsafe link filtering, removal and re-addition of the share, simulated empty or malformed overflow batches and a missed event repaired by a periodic scan. The production rescan period is two minutes. No sustained kernel-buffer overflow stress run was performed.

## Pending physical tests

The loopback benchmark uses synthetic segments without decoding. Measure first frame, stalls, memory, control latency under WAN loss, mobile battery and APK delta on the same Android device and sample in the Android integration tasks. Record native WebRTC library provenance and update cost there. This run establishes neither WAN reachability nor a mobile frame-rate guarantee.
