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

Each final-tenth test started a fresh stream without pulling earlier segments. FFprobe measured the concatenated init and media bytes. Every listed start matched a key packet to within 1 ms. The second audio track decoded to 880 Hz in all four cases. Video and audio start differences were at most 32 ms. Each final segment reached 30,000 ms, set `isLast=true` and rejected another pull.

| Requested mode | Encoder | Target ms | Original segment starts ms | Output video / audio start ms | Video duration ms |
| --- | --- | ---: | --- | --- | ---: |
| Audio only at a keyframe | Copy | 27000 | 27000 | 0 / 0 | 3000 |
| Full video | H.264 NVENC | 27152 | 27167, 28167, 29167 | 15 / 0 | 2833 |
| Full video, GPU disabled | libx264 | 27201 | 27233, 28233, 29233 | 32 / 0 | 2767 |
| Audio only between keyframes | libx264 | 27201 | 27233, 28233, 29233 | 32 / 0 | 2767 |

For the 1080p MP4, FFprobe measured a start of 29,979 ms and a duration of 10,027 ms including the AAC timing. Three seeks requested 2,000, 4,100 and 6,745 ms. Only the last launched probes and an encoder. An in-window move to 6,950 ms reused the session. A quality switch retained that position and the original duration. FFprobe confirmed 1080 and 720 output heights. Four stale IDs failed, a second connection could not use another player's ID, and a concurrent start returned the busy error.

HLS started at 152 ms with one ready segment. The next tested snapshot contained three immediately downloadable MPEG-TS segments through 3,166 ms. FFprobe checked their start times within 1 ms and durations within 35 ms. An unlisted ID failed. A position at 750 ms kept the existing ID. An out-of-window drag to 19,000 ms was superseded by 27,000 ms, producing a new single-entry playlist. The retired playlist could no longer serve bytes.

## Integration and boundaries

- **A4 and original reads.** Create one `media.Engine` per daemon and a `Peer` per authenticated connection. The service takes the authenticated device and local playback ID from the host. `Peer.Handle` accepts schema-checked scheduler messages and returns a payload for the matching request ID. The transport generates a fresh response message ID, suppresses cancelled responses and consumes `Peer.Aborts()` to invalidate cached data, including when playback is paused. Use `Peer.Close` to join cleanup on disconnect.
- The first read pins a preview grant in `internal/files`. Original ranges call `ReadRange` for ancestor reauthorization and use the same writer-excluding pin for bounded reads. A tail starts at `size - min(length, size)`. Cancellation stops a request while keeping the grant usable for the next seek. A changed version, expired grant or removed share stops old access with `media_abort` and `version_mismatch`. A 250 ms check catches attribute changes during idle periods. Tests also exercised a blocked writer, changed length, changed timestamps, another device and the intact `external_reopen_unsafe` guard.
- FFprobe, subtitle extraction and FFmpeg each get a new `127.0.0.1:0` listener and a random path token. HEAD and ranged GET use independent section readers over the same `files.VerifiedReader`. Only the service-generated URL reaches the input argument. HTTP proxy and report overrides are removed from the child environment. Protocol and demuxer allowlists exclude local file inputs and playlist/concat demuxers. The server closes and drains requests on completion, cancellation or grant loss. The grant survives individual tool invocations and seeks because closing a verified reader revokes its entire file ID.
- **A3.** All wire times are milliseconds from source start. FFprobe seeks to the absolute packet timestamp for the copy check. FFmpeg input seeks use source-relative time. The tested FFmpeg MKV includes the leading timestamp in container duration, so the engine subtracts it. MP4 duration already measures elapsed time. The playhead stays independent of generation progress. `Peer.Position` reports an available position. `Peer.Seek` reuses the half-open buffered window and rebuilds outside it. A quality change starts a new session at the saved playhead.
- **Copy policy.** Supply negotiated video compatibility and a bandwidth budget through `Client`. Track IDs use decimal stream indices, `default` selects the first matching track and `none` disables it. Copy requires a compatible 8-bit 4:2:0 stream, enough estimated bandwidth and GOP headroom, no scaling, burn-in or reordering, an aligned keyframe and nearby audio. Uncertain alignment takes the full encode path. `Peer.Mode` reports the actual mode locally. Text subtitles use `Peer.Text`. Selected PGS, DVD and DVB bitmap streams use the overlay filter.
- **A6.** fMP4 uses `ftyp` and `moov` followed by complete `moof` and `mdat` pairs. The parser handles extended sizes, video edit offsets, decode base times and default or per-sample durations. The final response waits for successful process exit. Pulls are ordered and apply backpressure. The fMP4 window grows with delivered fragments. HLS uses a separate session and a private absolute `Config.TempRoot`. After each muxer completion record the service opens its own generated filename with writer exclusion, reads the whole segment, checks the first video PTS and publishes an immutable byte snapshot. A one-second transport offset keeps AAC priming positive. `Peer.Playlist` supplies refresh snapshots to the transport. No future entries are inferred from duration.
- **Reclamation.** The default global limit is one per engine. Superseding a start cancels its predecessor, waits for cleanup and coalesces new requests for 65 ms. Children start suspended and are assigned to a Windows kill-on-close Job Object before resuming. Cancellation terminates the job and explicitly kills and waits for the child. In the verbose run, tests checked 69 engine child PIDs and rebound 63 feeder addresses. Zero children remained alive and zero session spool entries remained after stop, control cancellation, timeout, disconnect, share removal and version mismatch. FFprobe cancellation was also exercised.

## Limits and follow-up

Raw responses are bounded at 5 MiB to fit the scheduler's 8 MiB envelope after encoding. HLS bounds retained data at 128 MiB and 4,096 segments per session. The default inactivity timeout is 30 seconds. The existing file grant expires after two minutes, so a longer playback needs a freshly authorized ID and a restart at the saved position. The transport must keep old session IDs out of its playback queue and deliver playlist and position updates. The v1 schema has no separate playlist-refresh request.

GOP and frame-rate detection sample a bounded prefix. Bandwidth admission uses average container bitrate and a sampled GOP estimate. Other muxers' timestamp conventions, real long films, large or irregular GOPs, complex ASS styling, DVD/DVB rendering, and HDR/4K need further validation. T09 must exercise unknown-length fMP4 playback, in-app and MediaSession timing, device seek behavior, subtitle rendering and HLS fallback on real hardware.

## Reproduction and exact output

Run from the repository root using `cmd.exe`. The isolated scratch location used here was removed with Obituary after verification. All generated sources and captures used test temporary directories.

```bat
powershell -NoProfile -ExecutionPolicy Bypass -Command "$scratch='D:\Agent\Orca\roaming\chat-scratch\2fcb6056554d1b24ce42f8bdc4f8db3a\tmp\t05-dev'; New-Item -ItemType Directory -Force -Path $scratch | Out-Null; $env:TEMP=$scratch; $env:TMP=$scratch; $env:GOTMPDIR=$scratch; $env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/media/...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build ./..."
```

The command exited 0. Vet and build were silent. All 17 top-level media tests passed. The daemon run passed 13 packages and reported three without test files.

```text
=== RUN   TestBitmapBurn
    bitmap_windows_test.go:66: PGS denied as text, forced libx264, grayscale at 0.5/2/4 s = [0 255 0]
    fixture_windows_test.go:143: cleanup: 5 child PIDs, 5 listeners checked, 0 live, 0 spool entries
--- PASS: TestBitmapBurn (1.61s)
=== RUN   TestRapidSeek
    lifetime_windows_test.go:114: MP4 start=29979 duration=10027, 3 seeks -> 6745, 1080p -> 720p at 6950, 4 stale IDs rejected, peer limit=1
    fixture_windows_test.go:143: cleanup: 11 child PIDs, 11 listeners checked, 0 live, 0 spool entries
--- PASS: TestRapidSeek (4.90s)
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
--- PASS: TestCleanup (6.00s)
    --- PASS: TestCleanup/stop (0.98s)
    --- PASS: TestCleanup/cancel (1.02s)
    --- PASS: TestCleanup/timeout (0.98s)
    --- PASS: TestCleanup/disconnect (0.95s)
    --- PASS: TestCleanup/share (0.98s)
    --- PASS: TestCleanup/version (1.09s)
=== RUN   TestCancelProbe
    lifetime_windows_test.go:191: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestCancelProbe (0.42s)
=== RUN   TestMP4Boundaries
--- PASS: TestMP4Boundaries (0.00s)
=== RUN   TestSampleDurations
--- PASS: TestSampleDurations (0.00s)
=== RUN   TestOriginal
--- PASS: TestOriginal (0.04s)
=== RUN   TestPausedVersionChange
--- PASS: TestPausedVersionChange (0.26s)
=== RUN   TestChangedAndRemoved
--- PASS: TestChangedAndRemoved (0.03s)
=== RUN   TestStrictWire
--- PASS: TestStrictWire (0.02s)
=== RUN   TestFeeder
--- PASS: TestFeeder (0.02s)
=== RUN   TestRejectPlaylistInput
    fixture_windows_test.go:143: cleanup: 1 child PIDs, 1 listeners checked, 0 live, 0 spool entries
--- PASS: TestRejectPlaylistInput (0.24s)
=== RUN   TestProbe
    playback_windows_test.go:25: MKV start=30000 duration=30000 VFR=true GOP=135 frames (4500 ms), keyframes=[0 4500 9000], 2 audio + subrip
    fixture_windows_test.go:143: cleanup: 7 child PIDs, 7 listeners checked, 0 live, 0 spool entries
--- PASS: TestProbe (1.89s)
=== RUN   TestNVENC
    playback_windows_test.go:47: h264_nvenc profile=high listed=true encoded=true
    playback_windows_test.go:47: hevc_nvenc profile=main listed=true encoded=true
    playback_windows_test.go:49: cleanup: 3 child PIDs, 0 listeners checked, 0 live, 0 spool entries
--- PASS: TestNVENC (1.07s)
=== RUN   TestDirectSeek
=== RUN   TestDirectSeek/aligned
    playback_windows_test.go:203: target=27000 encoder=copy segments=[27000] video/audio start=0/0 video duration=3000 audio=880 Hz end=30000 EOS=true
=== RUN   TestDirectSeek/hardware
    playback_windows_test.go:203: target=27152 encoder=h264_nvenc segments=[27167 28167 29167] video/audio start=15/0 video duration=2833 audio=880 Hz end=30000 EOS=true
=== RUN   TestDirectSeek/software
    playback_windows_test.go:203: target=27201 encoder=libx264 segments=[27233 28233 29233] video/audio start=32/0 video duration=2767 audio=880 Hz end=30000 EOS=true
=== RUN   TestDirectSeek/preroll
    playback_windows_test.go:203: target=27201 encoder=libx264 segments=[27233 28233 29233] video/audio start=32/0 video duration=2767 audio=880 Hz end=30000 EOS=true
=== NAME  TestDirectSeek
    fixture_windows_test.go:143: cleanup: 17 child PIDs, 14 listeners checked, 0 live, 0 spool entries
--- PASS: TestDirectSeek (6.64s)
    --- PASS: TestDirectSeek/aligned (1.36s)
    --- PASS: TestDirectSeek/hardware (1.39s)
    --- PASS: TestDirectSeek/software (1.22s)
    --- PASS: TestDirectSeek/preroll (1.36s)
=== RUN   TestHLS
    playback_windows_test.go:278: initial ready=1, 3 immediate downloads through 3166 ms, rebuilt at 27000 ms
    fixture_windows_test.go:143: cleanup: 6 child PIDs, 6 listeners checked, 0 live, 0 spool entries
--- PASS: TestHLS (2.10s)
=== RUN   TestCopyAndSubtitlePolicy
--- PASS: TestCopyAndSubtitlePolicy (0.00s)
PASS
ok  	pane/daemon/internal/media	25.317s
?   	pane/daemon/cmd/pane-bench	[no test files]
?   	pane/daemon/cmd/paned	[no test files]
ok  	pane/daemon/internal/crypto	8.767s
ok  	pane/daemon/internal/files	25.385s
ok  	pane/daemon/internal/idempotency	8.740s
ok  	pane/daemon/internal/media	35.208s
ok  	pane/daemon/internal/netguard	8.617s
ok  	pane/daemon/internal/pairing	17.599s
ok  	pane/daemon/internal/recycle	1.837s
ok  	pane/daemon/internal/scheduler	13.440s
ok  	pane/daemon/internal/signaling	19.206s
ok  	pane/daemon/internal/store	12.393s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	17.284s
ok  	pane/daemon/internal/transport/mtls	12.202s
```
