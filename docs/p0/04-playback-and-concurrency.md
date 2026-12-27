# P0-04 · Playback and concurrent transfer

**Use mTLS over HTTP/2 as the LAN baseline.** In this five-second Windows loopback sample it sustained 24.32 Mb/s of playback with a 4.03 ms control p95. Pion delivered 18.74 Mb/s with a 153.23 ms control p95. The DataChannel case needs further latency and playback testing before making a mobile performance claim.

## Reproduction

On 2026-12-27, Windows amd64, Go 1.27.5 and `CGO_ENABLED=0`, run from `daemon` with `TEMP`, `TMP` and `GOTMPDIR` set to the isolated T04 scratch directory.

```powershell
go test -count=1 -v ./internal/scheduler/... ./internal/transfer/...
go build ./cmd/pane-bench
.\pane-bench.exe -duration 5s
```

Each transport gets its own five-second measurement after connection setup. The same producer attempts 12 KiB of playback every 4 ms (24.576 Mb/s offered), 12 KiB of bulk upload every millisecond, a control ping every 50 ms and cancellation of the previous bulk request every 200 ms. Full data queues reject excess offers. Only complete received synthetic payload bytes contribute to throughput. Control RTT starts before scheduling and ends at the returned pong. Cancel time ends when the remote receiver has also applied the purge. In-flight samples at shutdown are excluded.

| Measured value | mTLS + HTTP/2 | Pion v4 DataChannel |
| --- | ---: | ---: |
| Elapsed seconds | 5.0001769 | 5.0004167 |
| Completed pings | 99 | 98 |
| Control p50 / p95 / max, ms | 1.5134 / 4.0332 / 5.5005 | 61.0959 / 153.2324 / 194.3460 |
| Playback, Mb/s | 24.3195 | 18.7352 |
| Background transfer, Mb/s | 24.0640 | 24.2594 |
| Completed cancels | 24 | 24 |
| Cancel flush p95 / max, ms | 4.0429 / 4.5023 | 104.4327 / 125.8415 |
| Peak sender queue depth, messages | 12 | 17 |
| Largest serialized DataChannel frame, bytes | 0 (no frames) | 16,384 |
| High-water pauses / resumes | 2,461 / 2,460 | 2,236 / 2,235 |
| Low-water events | 2,461 | 3,063 |
| Purged queued units at both ends | 188 | 122 |

HTTP/2 used one loopback TLS 1.3 connection, fresh in-memory identities, mutually pinned public keys and one v1 message per HTTP body. Its backpressure signal counts bytes dispatched on streams awaiting completion. Pion `github.com/pion/webrtc/v4 v4.2.31` used one reliable ordered DataChannel, UDP4 loopback filtering, disabled mDNS, no ICE servers and a checked host/host pair at both ends. No TURN, port mapping, external signaling or real user data participated. The Pion result uses actual `BufferedAmount` and `OnBufferedAmountLow`. A callback can arrive before the sender samples a high crossing. Shutdown can occur during a pause. Transport buffers can retain already dispatched data beyond the application queue.

## Queue and framing checks

Control, playback and transfer have separate capacities of 16, 8 and 8 messages per direction in the benchmark. At 16 KiB outstanding, data dispatch pauses until at most 4 KiB remain. Control continues. Tests filled the transfer slots and partial-message budget independently, preempted a transfer between frames, canceled inbound and outbound work, and rejected late data.

The binary embeds the six checked-in v1 schemas through the local `pane/shared` module. Validation is offline, including payload type, date-time, lane and unknown field checks. In the [RFC 8831 section 6.6](https://www.rfc-editor.org/rfc/rfc8831.html#section-6.6) test a 70,000-byte payload with 128-character IDs reassembled in reverse order. A negotiated 512-byte maximum gave 474 frames, largest 512. Limits of 16,384 and 65,536 both gave eight frames, largest 16,384. Sizes include JSON, identifiers and base64url expansion.

Each peer limits one logical message to 8 MiB, 4,096 parts, 15 seconds of assembly, 32 partial messages and 16 MiB of incomplete data per lane. The receiver rejects duplicates, inconsistent headers and mismatched inner identities. The wire frame omits `requestId`. Cancellation also discards partial messages whose request ID cannot yet be determined. Cancellation history is bounded to 32,768 IDs per session and requires reconnect at capacity.

## File and search checks

Transfer tests covered empty files, verified contiguous resume, rejected gaps and bad hashes, exact whole-file hashes, failed publication after revocation, keep-both naming and confirmed overwrite with rollback. Download ranges shared a pinned handle. Replacement, changed timestamps, mismatched versions and stricter overlapping grants stopped the old transfer.

A separate run with 1,026 synthetic directory entries measured 215.62 ms for recursive live search, 326.36 ms to build the in-memory FTS5 index and 4.00 ms for an indexed Chinese query with a fresh handle check. The index encodes code points as tokens and matches phrases. Tests exercised real [ReadDirectoryChangesW](https://learn.microsoft.com/en-us/windows/win32/api/winbase/nf-winbase-readdirectorychangesw) creation and rename notifications, unsafe link filtering, removal and re-addition of the share, simulated empty or malformed overflow batches and a missed event repaired by a periodic scan. The production rescan period is two minutes. No sustained kernel-buffer overflow stress run was performed.

## Pending physical tests

The loopback benchmark uses synthetic segments without decoding. Measure first frame, stalls, memory, control latency under WAN loss, mobile battery and APK delta on the same Android device and sample in the Android integration tasks. Record native WebRTC library provenance and update cost there. This run establishes neither WAN reachability nor a mobile frame-rate guarantee.
