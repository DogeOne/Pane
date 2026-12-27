# P0-05 · Windows transcoding and seeking

**The Windows tests passed for sequential fMP4 and session HLS.** On 2026-12-27 the local RTX 3080 Laptop GPU encoded H.264 High and HEVC Main. The player reached the uncached final tenth of the synthetic source by video copy, NVENC and software encoding. The next playback gate is Android Media3 on a physical device in T09.

## Machine and scope

The host ran Windows amd64 build 26200, NVIDIA driver 616.56, Gyan FFmpeg and FFprobe 9.1 full, Go 1.27.5 and `CGO_ENABLED=0`. Tests ran locally with IPv4 loopback and generated data. No phone, LAN throughput test or external service participated.

| Encoder | In build | Three 256×144 frames produced a nonempty bitstream | Playback test |
| --- | --- | --- | --- |
| `h264_nvenc` High | Yes | Yes | Real seek and encode |
| `hevc_nvenc` Main | Yes | Yes | Capability probe only |
| `libx264` | Yes | Tested on playback | Hardware disabled and misaligned copy fallback |

The engine caches completed probes. When hardware is disabled, missing, unusable or fails before the first response, software H.264 uses `veryfast` and `zerolatency`. After publishing an init segment or a playlist, an encoder failure ends the session. A different encoder requires its own initialization. AV1, 10-bit and HDR remain unverified.

## Results on generated media

The MKV has a 30,000 ms start timestamp, a 30,000 ms normalized duration, variable frame spacing, H.264, two PCM tracks at 400 and 880 Hz and embedded SubRip. The first 320 video packets showed keyframes at 0, 4,500 and 9,000 ms with a maximum GOP of 135 frames. The text reader produced WebVTT with the cue at 27,000–28,500 ms. A separate generated PGS track was refused as text. Selecting it forced video encoding. Grayscale samples from the resulting picture were 0, 255 and 0 at 0.5, 2 and 4 seconds.

Each final-tenth test started a fresh stream without pulling earlier segments. FFprobe measured the concatenated init and media bytes. Every listed start matched a key packet to within 1 ms. The half-second zero-crossing check measured 880–882 Hz for the selected 880 Hz track. Video and audio start differences were at most 32 ms. Each final segment reached 30,000 ms, set `isLast=true` and rejected another pull.

| Requested mode | Encoder | Target ms | Original segment starts ms | Output video / audio start ms | Video duration ms |
| --- | --- | ---: | --- | --- | ---: |
| Audio only at a keyframe | Copy | 27000 | 27000 | 0 / 0 | 3000 |
| Full video | H.264 NVENC | 27152 | 27167, 28167, 29167 | 15 / 0 | 2833 |
| Full video, GPU disabled | libx264 | 27201 | 27233, 28233, 29233 | 32 / 0 | 2767 |
| Audio only between keyframes | libx264 | 27201 | 27233, 28233, 29233 | 32 / 0 | 2767 |

For the 1080p MP4, FFprobe measured a start of 29,979 ms and a duration of 10,027 ms including the AAC timing. Three seeks requested 2,000, 4,100 and 6,745 ms. The three requests reused metadata from the pinned source. Only the last launched an encoder. An in-window move to 6,950 ms reused the session. A quality switch retained that position and the original duration. FFprobe confirmed 1080 and 720 output heights. Four stale IDs failed, a second connection could not use another player's ID, and a concurrent start returned the busy error.

HLS started at 152 ms with one ready segment. The next tested snapshot contained three immediately downloadable MPEG-TS segments through 3,181 ms. FFprobe checked their start times within 1 ms and durations within 35 ms. An unlisted ID failed. A position at 750 ms kept the existing ID. An out-of-window drag to 19,000 ms was superseded by 27,000 ms, producing a new single-entry playlist. The retired playlist could no longer serve bytes.

## Review regression results

The round-one regression suite used the same authenticated feeder and real FFmpeg builds as playback. The engine measured the following boundaries from the bytes it delivered.

| Finding | Regression and observation |
| --- | --- |
| I1 · HLS retention | The 42 s, 32 Mbit/s MKV produced 42 unique MPEG-TS segments, 172,724,436 bytes in total. The 128 MiB live window advanced to 10,000–42,000 ms and reached EOS. A second run stalled the consumer against a 245,760-byte limit, resumed on GET and delivered seven segments totalling 794,112 bytes through 7,000 ms. |
| I2 · Final GOP | In both formats the first picture was 1 ms after a 3,700 ms seek, 11 ms after 3,250 ms, and 1 ms after 1,500 ms on the offset TS. Seeking to 3,999 ms of a 4,000 ms MP4 delivered the held final frame at the requested position. |
| I3 · Bitmap display state | Both fMP4 and HLS retained the active PGS overlay on seeks to 2,000, 2,150 and 2,500 ms. Decoded grayscale values at frames 1, 8 and 40 were 255, 255 and 0 for each seek. |
| I4 · Selected track span | Both formats reached 5,000 ms with three seconds of video and five seconds of audio. A 4,100 ms position worked after video copy and on direct seek into the tail. EOS positions were accepted at 4,032 ms for offset MP4 and 4,021 ms for offset MKV. |
| I5 · Invalid follow-up | `Peer.Handle` rejected 30,001 ms both during debounce and after publication. The valid 12,000 ms session still returned its first fragment. |
| M1 · Pin wait | A cancelled range returned before a held authorization completed. The other consumer kept its reference. |
| M2 · Terminal stop | A writer remained excluded after the first of two players stopped. After the last stopped, a writer opened the source with the connection still alive. Stopping during FFprobe also drained the job and released the pin. |
| M3 · MP4 to EOF | A terminal size-zero `mdat` preserved its header and all three test bytes. Empty, oversized, nested and non-`mdat` size-zero inputs failed. |

**Seek and timestamp policy.** Full encoding seeks back at least two seconds or two sampled GOPs, limited to the beginning of the source. Output-side trimming follows decoding and any overlay. With bitmap cues the decoder starts from zero to recover display sets. If the first video sample is absent or unexpectedly late, playback can retry from zero before committing a response. This fallback and bitmap rendering can cost more startup time on long files.

**End of stream.** fMP4 uses each track's decode clock, edit list and sample durations. HLS combines the muxer's video endpoint with the AAC presentation timestamps and 1,024-sample duration at 48 kHz. The reported end is capped at the original duration. During re-encoding, the engine can hold the last picture through a longer audio track or a sub-frame seek. It allows one AAC unit of padding at output with a stop time to cover encoder priming and end edits. The HLS timestamps below subtract the one-second transport offset, leaving the initial AAC priming packet at −21 ms.

**Retention.** `Config.HLSWindowBytes` bounds the ready playlist. A completed GET makes a segment eligible for oldest-first eviction. At capacity, the producer waits for a consumer and the loopback feeder pauses new reads. FFmpeg can still drain already buffered packets to its private spool. Eviction and publication update the live window together. Segment numbers increase for the entire session. A request for an evicted ID returns `ErrNotReady`.

**Grant lifetime.** Each file ID has a completion channel for authorization. Range, inspection and playback callers borrow the pin independently. A replacement acquires its reference before releasing the predecessor. Source metadata on that same pin validates candidate positions before cancellation. `Peer.Stop` is terminal for the last player and releases the grant once outstanding consumers finish. A later playback after terminal stop needs a fresh file ID.

## Integration and boundaries

- **A4 and original reads.** Create one `media.Engine` per daemon and a `Peer` per authenticated connection. The service takes the authenticated device and local playback ID from the host. `Peer.Handle` accepts schema-checked scheduler messages and returns a payload for the matching request ID. The transport generates a fresh response message ID, suppresses cancelled responses and consumes `Peer.Aborts()` to invalidate cached data, including when playback is paused. Use `Peer.Close` to join cleanup on disconnect.
- The first read pins a preview grant in `internal/files`. Original ranges call `ReadRange` for ancestor reauthorization and use the same writer-excluding pin for bounded reads. A tail starts at `size - min(length, size)`. Cancellation stops a request while keeping the grant usable for the next seek. A changed version, expired grant or removed share stops old access with `media_abort` and `version_mismatch`. A 250 ms check catches attribute changes during idle periods. Tests also exercised a blocked writer, changed length, changed timestamps, another device and the intact `external_reopen_unsafe` guard.
- FFprobe, subtitle extraction and FFmpeg each get a new `127.0.0.1:0` listener and a random path token. HEAD and ranged GET use independent section readers over the same `files.VerifiedReader`. Only the service-generated URL reaches the input argument. HTTP proxy and report overrides are removed from the child environment. Protocol and demuxer allowlists exclude local file inputs and playlist/concat demuxers. The server closes and drains requests on completion, cancellation or grant loss. The grant survives individual tool invocations and seeks because closing a verified reader revokes its entire file ID.
- **A3.** All wire times are milliseconds from source start. FFprobe seeks to the absolute packet timestamp for the copy check. FFmpeg input seeks use source-relative time. The tested FFmpeg MKV includes the leading timestamp in container duration, so the engine subtracts it. MP4 duration already measures elapsed time. The playhead stays independent of generation progress. `Peer.Position` reports an available position. `Peer.Seek` reuses the half-open buffered window and rebuilds outside it. A quality change starts a new session at the saved playhead.
- **Copy policy.** Supply negotiated video compatibility and a bandwidth budget through `Client`. Track IDs use decimal stream indices, `default` selects the first matching track and `none` disables it. Copy requires a compatible 8-bit 4:2:0 stream, enough estimated bandwidth and GOP headroom, no scaling, burn-in or reordering, an aligned keyframe and nearby audio. Uncertain alignment takes the full encode path. `Peer.Mode` reports the actual mode locally. Text subtitles use `Peer.Text`. Selected PGS, DVD and DVB bitmap streams use the overlay filter.
- **A6.** fMP4 uses `ftyp` and `moov` followed by complete `moof` and `mdat` pairs. The parser handles extended sizes, per-track edit offsets, decode base times and default or per-sample durations. The final response waits for successful process exit. Pulls are ordered and apply backpressure. The fMP4 window grows with delivered fragments. HLS uses a separate session and a private absolute `Config.TempRoot`. After each muxer completion record the service opens its own generated filename with writer exclusion, reads the whole segment, checks the first video PTS and publishes an immutable byte snapshot. A one-second transport offset keeps AAC priming positive. `Peer.Playlist` supplies refresh snapshots to the transport. No future entries are inferred from duration.
- **Reclamation.** The default global limit is one per engine. Superseding a start cancels its predecessor, waits for cleanup and coalesces new requests for 65 ms. Children start suspended and are assigned to a Windows kill-on-close Job Object before resuming. Cancellation terminates the job and explicitly kills and waits for the child. In the verbose run, tests checked 115 engine child PIDs and rebound 109 feeder addresses. Zero children remained alive and zero session spool entries remained after stop, control cancellation, timeout, disconnect, share removal and version mismatch. FFprobe cancellation was also exercised.

## Limits and follow-up

Raw responses are bounded at 5 MiB to fit the scheduler's 8 MiB envelope after encoding. The HLS live window defaults to 128 MiB and at most 4,096 segments. A single segment must fit both the response and live window budgets. The default inactivity timeout is 30 seconds. The existing file grant expires after two minutes, so a longer playback needs a freshly authorized ID and a restart at the saved position. The transport must keep old session IDs out of its playback queue and deliver playlist and position updates. The v1 schema has no separate playlist-refresh request.

GOP and frame-rate detection sample a bounded prefix. Bandwidth admission uses average container bitrate and a sampled GOP estimate. Other muxers' timestamp conventions, real long films, large or irregular GOPs, complex ASS styling, DVD/DVB rendering, and HDR/4K need further validation. T09 must exercise unknown-length fMP4 playback, in-app and MediaSession timing, device seek behavior, subtitle rendering and HLS fallback on real hardware.

## Reproduction and exact output

Run from the repository root using `cmd.exe`. The environment flag includes the 42-second stress test in both test runs. The short sliding-window regression runs by default. The isolated scratch directory was buried with Obituary after verification. All generated sources and captures used test temporary directories.

```bat
set PANE_HLS_STRESS=1
powershell -NoProfile -ExecutionPolicy Bypass -Command "$scratch='D:\Agent\Orca\roaming\chat-scratch\2fcb6056554d1b24ce42f8bdc4f8db3a\tmp\t05-r1'; New-Item -ItemType Directory -Force -Path $scratch | Out-Null; $env:TEMP=$scratch; $env:TMP=$scratch; $env:GOTMPDIR=$scratch; $env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/media/...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build ./..."
```

The command exited 0. Vet and build were silent. All 28 top-level media tests passed. The daemon run passed 13 packages and reported three without test files.

```text
=== RUN   TestBitmapBurn
    bitmap_windows_test.go:66: PGS denied as text, forced libx264, grayscale at 0.5/2/4 s = [0 255 0]
    fixture_windows_test.go:143: cleanup: 5 child PIDs, 5 listeners checked, 0 live, 0 spool entries
--- PASS: TestBitmapBurn (1.36s)
=== RUN   TestRapidSeek
    lifetime_windows_test.go:114: MP4 start=29979 duration=10027, 3 seeks -> 6745, 1080p -> 720p at 6950, 4 stale IDs rejected, peer limit=1
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestRapidSeek (3.64s)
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
--- PASS: TestCleanup (5.52s)
    --- PASS: TestCleanup/stop (0.91s)
    --- PASS: TestCleanup/cancel (0.92s)
    --- PASS: TestCleanup/timeout (0.96s)
    --- PASS: TestCleanup/disconnect (0.92s)
    --- PASS: TestCleanup/share (0.90s)
    --- PASS: TestCleanup/version (0.91s)
=== RUN   TestCancelProbe
    lifetime_windows_test.go:191: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestCancelProbe (0.35s)
=== RUN   TestTerminalMDAT
--- PASS: TestTerminalMDAT (0.00s)
=== RUN   TestMP4Boundaries
--- PASS: TestMP4Boundaries (0.00s)
=== RUN   TestSampleDurations
--- PASS: TestSampleDurations (0.00s)
=== RUN   TestOriginal
--- PASS: TestOriginal (0.03s)
=== RUN   TestPausedVersionChange
--- PASS: TestPausedVersionChange (0.26s)
=== RUN   TestChangedAndRemoved
--- PASS: TestChangedAndRemoved (0.02s)
=== RUN   TestStrictWire
--- PASS: TestStrictWire (0.01s)
=== RUN   TestFeeder
--- PASS: TestFeeder (0.02s)
=== RUN   TestRejectPlaylistInput
    fixture_windows_test.go:143: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestRejectPlaylistInput (0.20s)
=== RUN   TestProbe
    playback_windows_test.go:25: MKV start=30000 duration=30000 VFR=true GOP=135 frames (4500 ms), keyframes=[0 4500 9000], 2 audio + subrip
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestProbe (1.64s)
=== RUN   TestNVENC
    playback_windows_test.go:47: h264_nvenc profile=high listed=true encoded=true
    playback_windows_test.go:47: hevc_nvenc profile=main listed=true encoded=true
    playback_windows_test.go:49: cleanup: 3 child PIDs, 0 listeners checked, 0 live, 0 spool entries
--- PASS: TestNVENC (0.94s)
=== RUN   TestDirectSeek
=== RUN   TestDirectSeek/aligned
    playback_windows_test.go:202: target=27000 encoder=copy segments=[27000] video/audio start=0/0 video duration=3000 audio=880 Hz end=30000 EOS=true
=== RUN   TestDirectSeek/hardware
    playback_windows_test.go:202: target=27152 encoder=h264_nvenc segments=[27167 28167 29167] video/audio start=15/0 video duration=2833 audio=880 Hz end=30000 EOS=true
=== RUN   TestDirectSeek/software
    playback_windows_test.go:202: target=27201 encoder=libx264 segments=[27233 28233 29233] video/audio start=32/0 video duration=2767 audio=882 Hz end=30000 EOS=true
=== RUN   TestDirectSeek/preroll
    playback_windows_test.go:202: target=27201 encoder=libx264 segments=[27233 28233 29233] video/audio start=32/0 video duration=2767 audio=882 Hz end=30000 EOS=true
=== NAME  TestDirectSeek
    fixture_windows_test.go:143: cleanup: 11 child PIDs, 8 listeners checked, 0 live, 0 spool entries
--- PASS: TestDirectSeek (4.57s)
    --- PASS: TestDirectSeek/aligned (1.11s)
    --- PASS: TestDirectSeek/hardware (0.83s)
    --- PASS: TestDirectSeek/software (0.59s)
    --- PASS: TestDirectSeek/preroll (0.85s)
=== RUN   TestHLS
    playback_windows_test.go:277: initial ready=1, 3 immediate downloads through 3181 ms, rebuilt at 27000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLS (1.66s)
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
--- PASS: TestPrerollSeeks (5.38s)
    --- PASS: TestPrerollSeeks/ts-offset-false (2.44s)
    --- PASS: TestPrerollSeeks/ts-offset-true (1.58s)
    --- PASS: TestPrerollSeeks/mp4-offset-false (1.35s)
=== RUN   TestAudioTail
    timeline_windows_test.go:132: mp4 target=0 first video/audio=0/0 ms window end=5000
    timeline_windows_test.go:132: mp4 target=4100 first video/audio=20/0 ms window end=5000
    timeline_windows_test.go:132: ts target=0 first video/audio=0/-21 ms window end=5000
    timeline_windows_test.go:132: ts target=4100 first video/audio=20/-21 ms window end=5000
    fixture_windows_test.go:143: cleanup: 8 child PIDs, 8 listeners checked, 0 live, 0 spool entries
--- PASS: TestAudioTail (3.15s)
=== RUN   TestOffsetEOS
    timeline_windows_test.go:152: mp4 target=0 first video/audio=21/0 ms window end=4032
    timeline_windows_test.go:152: ts target=0 first video/audio=21/-21 ms window end=4032
    timeline_windows_test.go:152: mp4 target=0 first video/audio=0/0 ms window end=4021
    timeline_windows_test.go:152: ts target=0 first video/audio=0/-21 ms window end=4021
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestOffsetEOS (3.34s)
=== RUN   TestMidCueBitmapSeek
    timeline_windows_test.go:171: mp4 seek=2000 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:171: ts seek=2000 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:171: mp4 seek=2150 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:171: ts seek=2150 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:171: mp4 seek=2500 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:171: ts seek=2500 ms, frames 1/8/40 grayscale=[255 255 0]
    fixture_windows_test.go:143: cleanup: 8 child PIDs, 8 listeners checked, 0 live, 0 spool entries
--- PASS: TestMidCueBitmapSeek (3.32s)
=== RUN   TestHLSSlidingWindow
    window_windows_test.go:93: 7 unique segments, 794112 cumulative bytes, 245760 live budget, final window 5000..7000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLSSlidingWindow (3.14s)
=== RUN   TestHLSHighBitrate
    window_windows_test.go:93: 42 unique segments, 172724436 cumulative bytes, 134217728 live budget, final window 10000..42000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLSHighBitrate (29.09s)
=== RUN   TestInvalidFollowupDuringDebounce
    window_windows_test.go:133: 30001 ms rejected during debounce and after publication, 12000 ms session remained playable
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestInvalidFollowupDuringDebounce (1.42s)
=== RUN   TestCancelWaitingForPin
--- PASS: TestCancelWaitingForPin (0.02s)
=== RUN   TestStopReleasesLastPin
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestStopReleasesLastPin (1.91s)
=== RUN   TestStopDuringProbe
    window_windows_test.go:224: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestStopDuringProbe (0.28s)
PASS
ok  	pane/daemon/internal/media	71.367s
?   	pane/daemon/cmd/pane-bench	[no test files]
?   	pane/daemon/cmd/paned	[no test files]
ok  	pane/daemon/internal/crypto	0.102s
ok  	pane/daemon/internal/files	4.019s
ok  	pane/daemon/internal/idempotency	0.560s
ok  	pane/daemon/internal/media	72.137s
ok  	pane/daemon/internal/netguard	0.310s
ok  	pane/daemon/internal/pairing	0.390s
ok  	pane/daemon/internal/recycle	0.456s
ok  	pane/daemon/internal/scheduler	0.254s
ok  	pane/daemon/internal/signaling	2.561s
ok  	pane/daemon/internal/store	0.889s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	4.556s
ok  	pane/daemon/internal/transport/mtls	0.644s
```
