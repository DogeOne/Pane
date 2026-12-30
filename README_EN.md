<p align="center">
  <a href="README.md">简体中文</a> · <strong>English</strong> · <a href="docs/README.md">Docs</a> · <a href="https://github.com/DogeOne/Pane/releases">Download</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/hero-en-dark.svg">
    <img src="docs/assets/readme/hero-en-light.svg" alt="Pane · Watch films from a Windows PC on an Android phone over the local network" width="100%">
  </picture>
</p>

<p align="center">
  <img alt="Pane v1.4.0" src="https://img.shields.io/badge/Pane-v1.4.0-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Windows Go 1.27" src="https://img.shields.io/badge/Windows-Go%201.27-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Android API 28+" src="https://img.shields.io/badge/Android-API%2028%2B-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Player Media3" src="https://img.shields.io/badge/Player-Media3-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Protocol v1" src="https://img.shields.io/badge/Protocol-v1-006b59?style=flat-square&color=006b59&labelColor=172d29">
</p>

**Pane v1.4.0** lets you browse Windows shares, open documents, stream media and optionally control your Windows desktop with live PC audio from an Android phone. Pair once on your LAN (with idempotent recovery for interrupted post-approval exchanges so other paired PCs are never disrupted). Files stay on the PC until you choose to transfer them.

- **Explorer on Android.** Browse in Windows natural order, search with direct server-side path resolution, pin favorites, multi-select for batch download/move/soft-trash, and rename or move folders atomically. Reconcile ambiguous upload commits against the daemon's idempotency ledger via **Check result** to prevent duplicate copies. Multi-color file icons distinguish formats, including app icons extracted from compiled APKs. Soft trash hides items until you restore them or confirm exact-version recycling on the PC.
- **Open without a separate download & gallery actions.** Read TXT and Markdown (including GBK), PDF (automatically re-staged after backgrounding), DOCX and XLSX; save or securely share the currently viewed photo right from the image gallery; stream APKs into Android’s package installer, listen to original audio or queue background transfers with selective retries.
- **Video & audio playback.** Resume recent movies in one tap from the **Continue watching** shelf on the Shares screen. Long videos load a fast 24-frame initial filmstrip overview inside a byte-budgeted bitmap cache, keeping the current frame centered. External sidecar subtitles (`.srt`, `.ass`, `.ssa`, `.vtt`, including GBK/GB18030 and UTF-16 conversion to WebVTT) are discovered automatically alongside embedded tracks. Switch `Fit / Zoom / Fill` framing, adjust WebVTT caption size and background, tap rapid consecutive ±10 s skips, pre-warm timed grant renewals while preserving unacknowledged local resume progress, switch audio tracks or PGS subtitle burn-in, play folder audio queues with auto-next and Previous/Next controls, and set a Sleep Timer (`15m / 30m / 60m / End of item`) in both players.
- **Self-healing LAN discovery & direct WebRTC P2P hole-punching.** Windows shares mDNS port 5353 and refreshes broadcasts after sleep/resume or DHCP changes; even when routers or 5G CPEs drop mDNS multicast, Android automatically performs a permission-gated, distance-ordered **pinned-TLS `/24` unicast sweep** on the physical Wi-Fi link to recover drifted LAN IPs without manual entry. Over WAN, Pane combines staggered IPv6/IPv4/DDNS/overlay dialing with **full direct WebRTC `pane-h2` UDP hole-punching** (zero TURN relays, RFC 8827 DTLS fingerprint verification + inner TLS 1.3 mTLS HTTP/2 covering files, media playback, and remote desktop audio/video) plus actionable bilingual network and NAT diagnostics on both PC and Android.
- **Zero-VPS serverless signaling.** The optional [self-hosted `pane-signal` mailbox](docs/p6/SIGNALING-SELF-HOST.md) handles A1 encrypted rendezvous and signed WebRTC signaling with `Pane-Relay-Boot` cursor resync and 5-minute epoch boundary rollover. The desktop UI includes one-click recommended STUN presets and a **Test network** probe, and you can deploy your own blind relay in minutes on the free allowance of [Cloudflare Workers](deploy/cloudflare-worker/) or [Deno Deploy](deploy/deno-deploy/) with no VPS required.
- **Native remote desktop & system audio (opt-in).** Enable remote control on the PC (strictly off by default, with separate input/clipboard/audio toggles, non-blocking emergency stop in desktop/tray/`panectl remote-control`, negotiated held-input keepalive leases to auto-release stuck drags/keys on drop, and `displayId` monitor topology binding). Windows prefers direct GPU DXGI `ddagrab` + `h264_nvenc` / `h264_qsv` / `h264_amf` (automatic `gdigrab` and `libx264` fallbacks) with zero-corruption keyframe recovery over pinned TLS 1.3 mTLS, plus optional pure-Go Windows WASAPI Loopback 48 kHz stereo AAC-LC desktop audio streaming with no virtual audio cable; Android decodes video and audio with hardware `MediaCodec` + low-latency `AudioTrack` behind strong biometric confirmation, featuring toolbar mute/unmute, Touch and active-monitor-anchored Trackpad mode with an on-screen pointer ring, foreground surface grace, IME-aware Send / Send + Enter drafts, pinch-to-zoom, sticky hotkeys, live stream stats, and two-way clipboard sync alongside the Moonlight / Sunshine shortcut.
- **Verified in-app updates & fail-closed recovery.** Both Windows and Android check GitHub Releases for updates (manual by default, optional automatic checks, system-proxy aware) and verify `SHA256SUMS.txt` (and Windows PE metadata) before launching installation. Setup protects user-placed files and hard links via an ownership manifest; if a shared drive goes offline or is replaced, Pane stays fail-closed until resolved via the desktop recovery card or offline `panectl share repair`.
- **Optional controls.** App Lock and Screenshot protection are separate Android settings, both off by default.

## Quick start

### Download

Choose your files on [GitHub Releases](https://github.com/DogeOne/Pane/releases).

- **Windows Full (recommended for new installs)** · Run `Pane-Setup-v1.4.0-windows-amd64-full.exe` for an offline installation with FFmpeg and FFprobe included.
- **Windows Slim** · Run `Pane-Setup-v1.4.0-windows-amd64.exe` for a smaller download. If FFmpeg is missing, setup can install it through winget with an internet connection.
- **Windows portable** · Extract `pane-windows-amd64-v1.4.0.zip` and open `Pane.exe`.
- **Android** · Install `pane-v1.4.0-release.apk` on your phone.
- **Linux relay** · Use `pane-signal-linux-amd64-v1.4.0` only if you [host signaling yourself](docs/p6/SIGNALING-SELF-HOST.md).

Both installers support optional Desktop and Start Menu shortcuts, upgrades and removal from Windows Settings. For video transcoding and remote desktop on Slim or portable installations, you can also run `winget install Gyan.FFmpeg` or put `ffmpeg.exe` and `ffprobe.exe` in `ffmpeg\bin` under the Pane folder. If you downloaded the apps, skip to step 2.

Silent setup skips winget by default. Use `--install-ffmpeg` to opt in or `--no-ffmpeg` to skip winget explicitly. Full always includes both tools.

**1 · Build from source (optional)**

Run Windows PowerShell 5.1 from the repository root. The reference setup uses Go 1.27.5, FFmpeg and FFprobe 9.1, JDK 17 and Android SDK 37 (Build Tools 36.0.0). For a first checkout, run the development checks with network access to populate the dependency caches.

```powershell
# Development verification and debug builds
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1

# Offline v1.4.0 release with a reusable local signing key
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-release.ps1 -GenerateLocalKeystore
```

The development script writes the Windows tools and `pane-debug.apk` to `build/`. The release script runs Go vet and tests, Android unit tests and lint, then packages both Windows installers, four versioned Windows programs, the Linux amd64 relay and an R8-minified APK. Find these outputs in `build/release/` or set `-OutputDir`.

| Release file | Use |
| --- | --- |
| `Pane-Setup-v1.4.0-windows-amd64-full.exe` | Full offline installer with FFmpeg and FFprobe. Recommended for new installs. |
| `Pane-Setup-v1.4.0-windows-amd64.exe` | Lightweight Slim installer with optional automatic FFmpeg installation via winget. |
| `pane-windows-amd64-v1.4.0.zip` | Extract to a permanent folder. Run `Pane.exe` there, or use the CLI. |
| `pane-v1.4.0-release.apk` | Install on Android. Updates require the same signing key. |
| `pane-signal-linux-amd64-v1.4.0` | Optional Linux relay. Follow the [self-hosting guide](docs/p6/SIGNALING-SELF-HOST.md). |
| `SHA256SUMS.txt` | Check each file with `Get-FileHash`. The manifest includes sizes, tool versions and the Git commit. |

**Signing.** The release builder prefers the complete set of `PANE_KEYSTORE_PATH`, `PANE_KEYSTORE_PASSWORD`, `PANE_KEY_ALIAS` and `PANE_KEY_PASSWORD`. Alternatively, set `storeFile`, `storePassword`, `keyAlias` and `keyPassword` in the ignored `android/keystore.properties`. Relative paths start at `android/`. Incomplete credentials fail the build.

Without either source, `-GenerateLocalKeystore` creates or reuses a PKCS12 key and plaintext password file in `build/release-signing/`. Back up both privately before cleaning `build/`. Never distribute them. Omitting the flag with no credentials yields `pane-v1.4.0-release-unsigned.apk`, which requires signing before installation.

The release builder accepts `PANE_GO_BIN`, `PANE_FFMPEG_BIN`, `JAVA_HOME` and `ANDROID_HOME` or `ANDROID_SDK_ROOT`. It also searches `PATH` and the reference tool locations. Use `-SkipTests` only after verification. The examples below use the development output paths. For a release, substitute your extracted Windows folder.

**2 · Option A: Double-click the Windows desktop app (recommended)**

Connect both devices to the same private LAN. You do not need to disable Clash / browser system proxies on Windows, nor everyday phone VPNs or Android Private DNS.

1. Open Pane from Start or run the portable `Pane.exe`. For a development build, run `.\build\pane-desktop.exe`.
2. In the bilingual desktop panel, click **Add share** to pick a folder with the native Windows dialog and select its permissions (for video playback, grant browse, stat and preview).
3. Click **Generate pairing QR** (automatically filters out virtual/VPN adapters and embeds the physical LAN IP). On Android, open Pane → **Pair a computer** → **Scan QR code** → **Verify invitation**.
4. Compare **all six digits** on both screens and click **Approve** on the PC only when they match. Closing the window minimizes Pane to the system tray without interrupting playback.

**3 · Option B: Headless CLI (optional)**

If you prefer terminals, open two PowerShell windows under the same Windows account at the repository root:

```powershell
# Window 1: start the daemon
.\build\paned.exe --ffmpeg-dir 'D:\Agent\Tools\ffmpeg\bin'

# Window 2: share a folder and create a pairing invite (replace folder and IP)
.\build\panectl.exe share add movies 'D:\Movies' --browse --stat --preview
.\build\panectl.exe pair --ttl 5m --lan-hint 192.168.1.10:44772
```

Android also supports mDNS discovery (**Find computers**) and manual numeric IP entry (default ports: pairing `44772`, business `44771`). [Connection guide](android/README.md)

> [!IMPORTANT]
> **Security boundaries and proxy coexistence**<br>
> Windows browser proxies / Clash (including TUN mode with LAN direct) and Android VPNs / Private DNS can remain enabled: Android binds LAN sockets directly to the physical Wi-Fi/Ethernet `Network`, while Windows verifies hardware interface status, on-link subnet routing, kernel Winsock 4-tuples, and pinned TLS 1.3 mTLS. On the LAN, traffic routed into a virtual/VPN interface, off-subnet hop or captive portal still fails closed.<br>
> Discovery grants no access; keep invitations private and revoke devices anytime from Pane Desktop or `panectl revoke DEVICE_ID`. On Android 17 (API 37), general discovery and manual IP require `ACCESS_LOCAL_NETWORK`, while the system picker grants access only to the selected service.

> [!WARNING]
> Overlapping shares use the strictest permissions. Moving an item to Trash from Android only writes a soft-trash tag without touching the file on disk; physical removal into the Windows Recycle Bin happens only after local confirmation in Pane (Trash tab) or `panectl trash`, with no permanent-delete fallback. Legacy `files/recycle` remains `recycle_unavailable`.

<br>

<h3 align="center">Two screens, one six-digit code</h3>

<p align="center">Scan a single-use invite, compare both codes and confirm on the PC. Each pairing has its own secret, protected by Windows DPAPI and Android Keystore.</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/f-security-en-dark.svg">
    <img src="docs/assets/readme/f-security-en-light.svg" alt="Example SAS 530 003, pinned mTLS and the four access checks" width="100%">
  </picture>
</p>

<br>

<h3 align="center">Seek on the original timeline</h3>

<p align="center">Media3 reads the bytes it needs, including the end of the file. The app and system controls use the same position, even when the PC starts a new transcode.</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/f-playback-en-dark.svg">
    <img src="docs/assets/readme/f-playback-en-light.svg" alt="Byte ranges, sequential fMP4 and ready-only HLS at the same source position" width="100%">
  </picture>
</p>

<br>

<h3 align="center">Keep the movie on the PC</h3>

<p align="center">Find the PC by mDNS or enter its LAN address. The PC checks the share and streams directly to Pane over authenticated HTTP/2. The router can stay offline.</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/f-architecture-en-dark.svg">
    <img src="docs/assets/readme/f-architecture-en-light.svg" alt="paned pairs on TCP 44772 and serves Pane on TCP 44771 by default" width="100%">
  </picture>
</p>

## Command reference

Use `.\build\` for the packaged programs. Run the last command from `daemon/` with Go on PATH and `CGO_ENABLED=0`.

| Command | Purpose |
| --- | --- |
| `pane-desktop` | Lightweight Windows tray + Edge WebView2 desktop console with native folder picker (coexists with `panectl`). |
| `paned` | Run the headless daemon in the signed-in Windows session. Stop with Ctrl+C. |
| `panectl` | Use `status`, `share list`/`share repair`, `pair`, `devices`, `revoke DEVICE_ID`, `wan`, `remote-control` and `update` locally. |
| `scripts/verify-all.ps1` | Audit, test, build, verify the APK and write `build/SHA256SUMS.txt`. |
| `scripts/build-android.ps1` | Run Android unit tests and assemble debug by default. Accepts Gradle task names. |
| `scripts/check-env.ps1 -Json` | Inspect tool versions and availability without changing system settings. |
| `pane-signal` | Optional encrypted signaling mailbox. All four programs accept `--version` and `--help`. |
| `go run ./cmd/pane-bench -duration 5s` | Compare synthetic HTTP/2 and Pion DataChannel traffic on loopback. |

## Documentation

| Topic | Guides |
| --- | --- |
| Start here | [Index](docs/README.md) · [Windows](daemon/README.md) · [Android](android/README.md) |
| Protocol | [Wire rules and schemas](shared/protocol/README.md) · [Go ↔ Kotlin vectors](shared/vectors/v1-interop.json) |
