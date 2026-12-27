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

Each final-tenth test started a fresh stream without pulling earlier segments. FFprobe measured the concatenated init and media bytes. Every listed start matched a key packet to within 1 ms. The half-second zero-crossing check measured 880–882 Hz for the selected 880 Hz track. The video and audio tracks both started at 0 ms in every case. Each final segment reached 30,000 ms, set `isLast=true` and rejected another pull.

| Requested mode | Encoder | Target ms | Original segment starts ms | Output video / audio start ms | Video duration ms |
| --- | --- | ---: | --- | --- | ---: |
| Audio only at a keyframe | Copy | 27000 | 27000 | 0 / 0 | 3000 |
| Full video | H.264 NVENC | 27152 | 27152, 28167, 29167 | 0 / 0 | 2848 |
| Full video, GPU disabled | libx264 | 27201 | 27201, 28233, 29233 | 0 / 0 | 2799 |
| Audio only between keyframes | libx264 | 27201 | 27201, 28233, 29233 | 0 / 0 | 2799 |

For the 1080p MP4, FFprobe measured a start of 29,979 ms and a duration of 10,027 ms including the AAC timing. Three seeks requested 2,000, 4,100 and 6,745 ms. The three requests reused metadata from the pinned source. Only the last launched an encoder. An in-window move to 6,950 ms reused the session. A quality switch retained that position and the original duration. FFprobe confirmed 1080 and 720 output heights. Four stale IDs failed, a second connection could not use another player's ID, and a concurrent start returned the busy error.

HLS started at 152 ms with one ready segment. The next tested snapshot contained three immediately downloadable MPEG-TS segments through 3,181 ms. FFprobe checked their start times within 1 ms and durations within 35 ms. An unlisted ID failed. A position at 750 ms kept the existing ID. An out-of-window drag to 19,000 ms was superseded by 27,000 ms, producing a new single-entry playlist. The retired playlist could no longer serve bytes.

## First review regressions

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

## Second review regressions

| Finding | Regression and observation |
| --- | --- |
| I1 · Skipping a segment | `TestHLSForwardSkip` checked both `Seek` and `Position` against a blocked 360 KiB window. A move to 2,100 ms after downloading `s0` freed `s1` and kept `s2` readable before the next GET. The player reached 7,000 ms. `TestHLSHighBitrate/skip` repeated the move as soon as `s2` was ready, fetched `s2` through `s41` without `s1` and reached 42,000 ms. `TestHLSInFlightEviction` checked protection for a pending GET and a rewind. |
| I2 · Source timing | `TestFirstFrameOffsets` delivered all twelve combinations below through 5,000 ms. `TestFirstFrameAfterInputSeek` checked that a later input seek still detects a missed GOP and that copying still requires exact alignment. |
| I3 · Superseded probe | `TestSupersededProbeCannotRevive` held the first FFprobe at 0 ms, published a 2,500 ms replacement, cancelled it by request ID and waited for cleanup. Releasing the first probe returned no media. No player or preparation remained and the stale pull failed. |
| I4 · Shared grant | `TestSharedDeviceGrant` started two peers on the same device and file ID with two slots. After the first stopped and disconnected, the second still received fragments and a five-byte tail. A writer could open the source only after the second stopped. `TestSharedGrantRevocation` confirmed that share removal reaches both peers. |
| M1 · Terminal release | `TestTerminalGrantRelease` verified write access after wire cancellation during FFprobe, cancellation of a published player and idle timeout. The connection stayed open throughout each test. |

FFprobe measured the following video offsets from the requested positions in both formats. Each fMP4 audio stream started at 0 ms. Each MPEG-TS stream started audio at −21 ms after subtracting its transport offset.

| Input | Target 0 ms | Target 1,250 ms | Target 2,000 ms |
| --- | ---: | ---: | ---: |
| `delayed.mp4` with a 640 ms audio lead | 640 ms | 30 ms | 0 ms |
| `vfr.mp4` with a frame spanning 960–1,960 ms | 0 ms | 0 ms | 0 ms |

## Third review regressions

The three tests below reproduced the review findings against `8b98d67` before the fixes. Each used a real FFmpeg or FFprobe child and a source pinned by the media engine.

| Test | Measurement after the fix |
| --- | --- |
| I1 · `TestHLSSeekToPriorDownload` | On a nine-second MP4 with a 360 KiB window, the client fetched `s0`, skipped `s1` and prefetched `s2`. Once the producer blocked, a seek to 2,100 ms retained `s2` at 2,000 ms. The next GET returned identical bytes. The player then fetched through `s8` and reached 9,000 ms. |
| I2 · `TestHeldVFRPicture` | The only white source frame covered 960–1,960 ms. After a 1,250 ms seek, both fMP4 and HLS decoded white at 0 ms and black at 710 ms, with grayscale samples of 255 and 0. Both reached 5,000 ms. The separate delayed-video fixture retained its full 640 ms of leading audio. |
| M1 · `TestTimeoutDuringProbeReleasesPin` | A 50 ms child deadline expired during FFprobe on a four-second MP4. The start returned `context.DeadlineExceeded`, and Windows immediately allowed a write-only open while the peer remained connected. |

## Playback behavior

**Seek and timestamp policy.** Full encoding seeks back at least two seconds or two sampled GOPs, limited to the beginning of the source. Output-side trimming follows decoding and any overlay. With bitmap cues the decoder starts from zero to recover display sets. After a nonzero input seek the engine checks the first picture against the source video start relative to the requested position. A missing or unexpectedly late picture can trigger a retry from zero before the first response. For VFR seeks, the video filter samples the active picture at the cut and preserves all later presentation timestamps. When the source has no picture yet, the filter keeps the original audio lead. Retrying from zero and restoring bitmap overlays can increase startup time on long files.

**End of stream.** fMP4 uses each track's decode clock, edit list and sample durations. HLS combines the muxer's video endpoint with the AAC presentation timestamps and 1,024-sample duration at 48 kHz. The reported end is capped at the original duration. During re-encoding, the engine can hold the last picture through a longer audio track or a sub-frame seek. It allows one AAC unit of padding at output with a stop time to cover encoder priming and end edits. The HLS timestamps below subtract the one-second transport offset, leaving the initial AAC priming packet at −21 ms.

**Retention.** `Config.HLSWindowBytes` bounds the ready playlist. An in-window seek resets the download history. A segment becomes eligible for oldest-first eviction after a successful GET begun since the seek or when the playhead advances past it. Each in-flight GET pins its segment. A GET that began before the seek cannot mark the new target as consumed, even if it finishes later. At capacity, the producer and loopback feeder wait for a download to finish or for the playhead to advance. FFmpeg can still drain already buffered packets to its private spool. Eviction and publication update the live window together. Segment numbers increase for the entire session. A request for an evicted ID returns `ErrNotReady`.

**Grant lifetime.** The engine owns one verified reader per authenticated device and file ID. Each peer borrows it for ranges, inspection and playback. An individual range cancellation leaves the grant available. Stop, wire cancellation of playback, a probe deadline, idle timeout and disconnect release that peer's ownership once its consumers drain. A superseded probe leaves the grant available to its replacement. The final release closes the handle. Later access then requires a fresh file ID.

**Start ordering.** A replacement acquires a reference and validates the candidate against the source metadata before cancelling previous work. The peer records the last accepted order for each player even after the session ends. A delayed probe cannot install an older session after a later one has stopped.

## Integration and boundaries

- **A4 and original reads.** Create one `media.Engine` per daemon and a `Peer` per authenticated connection. The service takes the authenticated device and local playback ID from the host. `Peer.Handle` accepts schema-checked scheduler messages and returns a payload for the matching request ID. The transport generates a fresh response message ID, suppresses cancelled responses and consumes `Peer.Aborts()` to invalidate cached data, including when playback is paused. Use `Peer.Close` to join cleanup on disconnect.
- The first read pins a preview grant in `internal/files`. Original ranges call `ReadRange` for ancestor reauthorization and use the same writer-excluding pin for bounded reads. A tail starts at `size - min(length, size)`. Cancellation stops a request while keeping the grant usable for the next seek. A changed version, expired grant or removed share stops old access with `media_abort` and `version_mismatch`. A 250 ms check catches attribute changes during idle periods. Tests also exercised a blocked writer, changed length, changed timestamps, another device and the intact `external_reopen_unsafe` guard.
- FFprobe, subtitle extraction and FFmpeg each get a new `127.0.0.1:0` listener and a random path token. HEAD and ranged GET use independent section readers over the same `files.VerifiedReader`. Only the service-generated URL reaches the input argument. HTTP proxy and report overrides are removed from the child environment. Protocol and demuxer allowlists exclude local file inputs and playlist/concat demuxers. The server closes and drains requests on completion, cancellation or grant loss. The grant survives individual tool invocations and seeks because closing a verified reader revokes its entire file ID.
- **A3.** All wire times are milliseconds from source start. FFprobe seeks to the absolute packet timestamp for the copy check. FFmpeg input seeks use source-relative time. The tested FFmpeg MKV includes the leading timestamp in container duration, so the engine subtracts it. MP4 duration already measures elapsed time. The playhead stays independent of generation progress. `Peer.Position` reports an available position. `Peer.Seek` reuses the half-open buffered window and rebuilds outside it. A quality change starts a new session at the saved playhead.
- **Copy policy.** Supply negotiated video compatibility and a bandwidth budget through `Client`. Track IDs use decimal stream indices, `default` selects the first matching track and `none` disables it. Copy requires a compatible 8-bit 4:2:0 stream, enough estimated bandwidth and GOP headroom, no scaling, burn-in or reordering, an aligned keyframe and nearby audio. Uncertain alignment takes the full encode path. `Peer.Mode` reports the actual mode locally. Text subtitles use `Peer.Text`. Selected PGS, DVD and DVB bitmap streams use the overlay filter.
- **A6.** fMP4 uses `ftyp` and `moov` followed by complete `moof` and `mdat` pairs. The parser handles extended sizes, per-track edit offsets, decode base times and default or per-sample durations. The final response waits for successful process exit. Pulls are ordered and apply backpressure. The fMP4 window grows with delivered fragments. HLS uses a separate session and a private absolute `Config.TempRoot`. After each muxer completion record the service opens its own generated filename with writer exclusion, reads the whole segment, checks the first video PTS and publishes an immutable byte snapshot. A one-second transport offset keeps AAC priming positive. `Peer.Playlist` supplies refresh snapshots to the transport. No future entries are inferred from duration.
- **Reclamation.** The default global limit is one per engine. Superseding a start cancels its predecessor, waits for cleanup and coalesces new requests for 65 ms. Children start suspended and are assigned to a Windows kill-on-close Job Object before resuming. Cancellation terminates the job and explicitly kills and waits for the child. Across the verbose media and standalone stress runs, tests checked 173 engine child PIDs and rebound 167 feeder addresses. Zero children remained alive and zero session spool entries remained after stop, control cancellation, timeout, disconnect, share removal and version mismatch. FFprobe cancellation was also exercised.

## Limits and follow-up

Raw responses are bounded at 5 MiB to fit the scheduler's 8 MiB envelope after encoding. The HLS live window defaults to 128 MiB and at most 4,096 segments. A single segment must fit both the response and live window budgets. The default inactivity timeout is 30 seconds. The existing file grant expires after two minutes, so a longer playback needs a freshly authorized ID and a restart at the saved position. The transport must keep old session IDs out of its playback queue and deliver playlist and position updates. The v1 schema has no separate playlist-refresh request.

GOP and frame-rate detection sample a bounded prefix. Bandwidth admission uses average container bitrate and a sampled GOP estimate. Other muxers' timestamp conventions, real long films, large or irregular GOPs, complex ASS styling, DVD/DVB rendering, and HDR/4K need further validation. T09 must exercise unknown-length fMP4 playback, in-app and MediaSession timing, device seek behavior, subtitle rendering and HLS fallback on real hardware.

## Reproduction and exact output

Run the following commands from the repository root using `cmd.exe`. The first command ran vet, the verbose media tests, all daemon tests and the build. It exited 0. Vet and build were silent. The verbose run passed 38 top-level tests and skipped the opt-in stress test. The daemon run passed 12 packages and reported three without test files.

```bat
powershell -NoProfile -ExecutionPolicy Bypass -Command "$scratch='D:\Agent\Orca\roaming\chat-scratch\2fcb6056554d1b24ce42f8bdc4f8db3a\tmp\t05-r3'; New-Item -ItemType Directory -Force -Path $scratch | Out-Null; $env:TEMP=$scratch; $env:TMP=$scratch; $env:GOTMPDIR=$scratch; $env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/media/...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build ./..."
```

```text
=== RUN   TestBitmapBurn
    bitmap_windows_test.go:66: PGS denied as text, forced libx264, grayscale at 0.5/2/4 s = [0 255 0]
    fixture_windows_test.go:143: cleanup: 5 child PIDs, 5 listeners checked, 0 live, 0 spool entries
--- PASS: TestBitmapBurn (2.16s)
=== RUN   TestSupersededProbeCannotRevive
    grant_windows_test.go:100: held 0 ms probe behind 2500 ms start and cancellation, no session revived
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestSupersededProbeCannotRevive (1.53s)
=== RUN   TestSharedDeviceGrant
    grant_windows_test.go:128: second peer retained playback and tail reads after first stop and disconnect, last stop released writer exclusion
    fixture_windows_test.go:143: cleanup: 6 child PIDs, 6 listeners checked, 0 live, 0 spool entries
--- PASS: TestSharedDeviceGrant (2.32s)
=== RUN   TestSharedGrantRevocation
--- PASS: TestSharedGrantRevocation (0.04s)
=== RUN   TestTerminalGrantRelease
=== RUN   TestTerminalGrantRelease/wire-cancel-during-probe
    fixture_windows_test.go:143: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
=== RUN   TestTerminalGrantRelease/wire-cancel
    fixture_windows_test.go:143: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
=== RUN   TestTerminalGrantRelease/idle-timeout
    fixture_windows_test.go:143: cleanup: 3 child PIDs, 3 listeners checked, 0 live, 0 spool entries
--- PASS: TestTerminalGrantRelease (2.95s)
    --- PASS: TestTerminalGrantRelease/wire-cancel-during-probe (0.44s)
    --- PASS: TestTerminalGrantRelease/wire-cancel (1.29s)
    --- PASS: TestTerminalGrantRelease/idle-timeout (1.22s)
=== RUN   TestTimeoutDuringProbeReleasesPin
    grant_windows_test.go:212: 50 ms probe deadline released writer exclusion while peer remained connected
    fixture_windows_test.go:143: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestTimeoutDuringProbeReleasesPin (0.57s)
=== RUN   TestRapidSeek
    lifetime_windows_test.go:114: MP4 start=29979 duration=10027, 3 seeks -> 6745, 1080p -> 720p at 6950, 4 stale IDs rejected, peer limit=1
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestRapidSeek (5.97s)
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
--- PASS: TestCleanup (9.34s)
    --- PASS: TestCleanup/stop (1.94s)
    --- PASS: TestCleanup/cancel (1.74s)
    --- PASS: TestCleanup/timeout (1.66s)
    --- PASS: TestCleanup/disconnect (1.43s)
    --- PASS: TestCleanup/share (1.29s)
    --- PASS: TestCleanup/version (1.28s)
=== RUN   TestCancelProbe
    lifetime_windows_test.go:191: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestCancelProbe (0.64s)
=== RUN   TestTerminalMDAT
--- PASS: TestTerminalMDAT (0.00s)
=== RUN   TestMP4Boundaries
--- PASS: TestMP4Boundaries (0.00s)
=== RUN   TestSampleDurations
--- PASS: TestSampleDurations (0.00s)
=== RUN   TestOriginal
--- PASS: TestOriginal (0.05s)
=== RUN   TestPausedVersionChange
--- PASS: TestPausedVersionChange (0.28s)
=== RUN   TestChangedAndRemoved
--- PASS: TestChangedAndRemoved (0.04s)
=== RUN   TestStrictWire
--- PASS: TestStrictWire (0.02s)
=== RUN   TestFeeder
--- PASS: TestFeeder (0.04s)
=== RUN   TestRejectPlaylistInput
    fixture_windows_test.go:143: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestRejectPlaylistInput (0.34s)
=== RUN   TestProbe
    playback_windows_test.go:25: MKV start=30000 duration=30000 VFR=true GOP=135 frames (4500 ms), keyframes=[0 4500 9000], 2 audio + subrip
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestProbe (2.80s)
=== RUN   TestNVENC
    playback_windows_test.go:47: h264_nvenc profile=high listed=true encoded=true
    playback_windows_test.go:47: hevc_nvenc profile=main listed=true encoded=true
    playback_windows_test.go:49: cleanup: 3 child PIDs, 0 listeners checked, 0 live, 0 spool entries
--- PASS: TestNVENC (1.40s)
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
--- PASS: TestDirectSeek (7.51s)
    --- PASS: TestDirectSeek/aligned (2.13s)
    --- PASS: TestDirectSeek/hardware (1.17s)
    --- PASS: TestDirectSeek/software (0.95s)
    --- PASS: TestDirectSeek/preroll (1.29s)
=== RUN   TestHLS
    playback_windows_test.go:277: initial ready=1, 3 immediate downloads through 3181 ms, rebuilt at 27000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLS (2.61s)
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
--- PASS: TestPrerollSeeks (8.01s)
    --- PASS: TestPrerollSeeks/ts-offset-false (3.55s)
    --- PASS: TestPrerollSeeks/ts-offset-true (2.40s)
    --- PASS: TestPrerollSeeks/mp4-offset-false (2.06s)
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
--- PASS: TestFirstFrameOffsets (13.70s)
    --- PASS: TestFirstFrameOffsets/delayed.mp4 (6.76s)
    --- PASS: TestFirstFrameOffsets/vfr.mp4 (6.94s)
=== RUN   TestHeldVFRPicture
=== RUN   TestHeldVFRPicture/fmp4
    timeline_windows_test.go:209: target=1250 ms, decoded grayscale=[255 0] at PTS=[0 710] ms, EOS=5000 ms
=== RUN   TestHeldVFRPicture/hls
    timeline_windows_test.go:209: target=1250 ms, decoded grayscale=[255 0] at PTS=[0 710] ms, EOS=5000 ms
=== NAME  TestHeldVFRPicture
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHeldVFRPicture (2.74s)
    --- PASS: TestHeldVFRPicture/fmp4 (1.44s)
    --- PASS: TestHeldVFRPicture/hls (0.98s)
=== RUN   TestFirstFrameAfterInputSeek
--- PASS: TestFirstFrameAfterInputSeek (0.00s)
=== RUN   TestAudioTail
    timeline_windows_test.go:246: mp4 target=0 first video/audio=0/0 ms window end=5000
    timeline_windows_test.go:246: mp4 target=4100 first video/audio=20/0 ms window end=5000
    timeline_windows_test.go:246: ts target=0 first video/audio=0/-21 ms window end=5000
    timeline_windows_test.go:246: ts target=4100 first video/audio=20/-21 ms window end=5000
    fixture_windows_test.go:143: cleanup: 8 child PIDs, 8 listeners checked, 0 live, 0 spool entries
--- PASS: TestAudioTail (5.08s)
=== RUN   TestOffsetEOS
    timeline_windows_test.go:266: mp4 target=0 first video/audio=21/0 ms window end=4032
    timeline_windows_test.go:266: ts target=0 first video/audio=21/-21 ms window end=4032
    timeline_windows_test.go:266: mp4 target=0 first video/audio=0/0 ms window end=4021
    timeline_windows_test.go:266: ts target=0 first video/audio=0/-21 ms window end=4021
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestOffsetEOS (5.03s)
=== RUN   TestMidCueBitmapSeek
    timeline_windows_test.go:285: mp4 seek=2000 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: ts seek=2000 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: mp4 seek=2150 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: ts seek=2150 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: mp4 seek=2500 ms, frames 1/8/40 grayscale=[255 255 0]
    timeline_windows_test.go:285: ts seek=2500 ms, frames 1/8/40 grayscale=[255 255 0]
    fixture_windows_test.go:143: cleanup: 8 child PIDs, 8 listeners checked, 0 live, 0 spool entries
--- PASS: TestMidCueBitmapSeek (5.00s)
=== RUN   TestHLSSlidingWindow
    window_windows_test.go:251: 7 unique segments, 794112 cumulative bytes, 245760 live budget, final window 5000..7000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLSSlidingWindow (3.69s)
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
--- PASS: TestHLSForwardSkip (7.18s)
    --- PASS: TestHLSForwardSkip/seek (3.57s)
    --- PASS: TestHLSForwardSkip/position (3.60s)
=== RUN   TestHLSSeekToPriorDownload
    window_windows_test.go:101: prefetched s2, seek=2100 ms, retained start=2000 ms, re-fetched s2 through EOS=9000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLSSeekToPriorDownload (5.05s)
=== RUN   TestHLSInFlightEviction
--- PASS: TestHLSInFlightEviction (0.00s)
=== RUN   TestInvalidFollowupDuringDebounce
    window_windows_test.go:291: 30001 ms rejected during debounce and after publication, 12000 ms session remained playable
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestInvalidFollowupDuringDebounce (1.97s)
=== RUN   TestCancelWaitingForPin
--- PASS: TestCancelWaitingForPin (0.02s)
=== RUN   TestStopReleasesLastPin
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestStopReleasesLastPin (2.68s)
=== RUN   TestStopDuringProbe
    window_windows_test.go:384: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestStopDuringProbe (0.42s)
PASS
ok  	pane/daemon/internal/media	103.932s
?   	pane/daemon/cmd/pane-bench	[no test files]
?   	pane/daemon/cmd/paned	[no test files]
ok  	pane/daemon/internal/crypto	0.164s
ok  	pane/daemon/internal/files	5.931s
ok  	pane/daemon/internal/idempotency	0.690s
ok  	pane/daemon/internal/media	94.541s
ok  	pane/daemon/internal/netguard	0.364s
ok  	pane/daemon/internal/pairing	0.532s
ok  	pane/daemon/internal/recycle	0.633s
ok  	pane/daemon/internal/scheduler	0.353s
ok  	pane/daemon/internal/signaling	3.649s
ok  	pane/daemon/internal/store	1.245s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	5.911s
ok  	pane/daemon/internal/transport/mtls	1.061s
```

The standalone stress command enabled the remaining test. Both the continuous and skip cases passed, bringing the total to 39 top-level media tests. This command also exited 0. All generated files used isolated scratch space, which was buried with Obituary after verification.

```bat
powershell -NoProfile -ExecutionPolicy Bypass -Command "$scratch='D:\Agent\Orca\roaming\chat-scratch\2fcb6056554d1b24ce42f8bdc4f8db3a\tmp\t05-r3'; New-Item -ItemType Directory -Force -Path $scratch | Out-Null; $env:TEMP=$scratch; $env:TMP=$scratch; $env:GOTMPDIR=$scratch; $env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; $env:PANE_HLS_STRESS='1'; go test -count=1 -v -run '^TestHLSHighBitrate$' ./internal/media/..."
```

```text
=== RUN   TestHLSHighBitrate
=== RUN   TestHLSHighBitrate/continuous
    window_windows_test.go:251: 42 unique segments, 172724436 cumulative bytes, 134217728 live budget, final window 10000..42000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
=== RUN   TestHLSHighBitrate/skip
    window_windows_test.go:188: fetched s0, moved to 2100 ms, fetched s2..s41 without s1, final window 10000..42000 ms
    fixture_windows_test.go:143: cleanup: 4 child PIDs, 4 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLSHighBitrate (77.02s)
    --- PASS: TestHLSHighBitrate/continuous (39.19s)
    --- PASS: TestHLSHighBitrate/skip (37.83s)
PASS
ok  	pane/daemon/internal/media	77.153s
```
