<p align="center">
  <strong>English</strong> · <a href="README_ZH.md">简体中文</a> · <a href="docs/README.md">Docs</a> · <a href="docs/p1/MANUAL-DEVICE-CHECKLIST.md">Device checklist</a> · <a href="docs/p0/SUMMARY.md">P0 results</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/hero-en-dark.svg">
    <img src="docs/assets/readme/hero-en-light.svg" alt="Pane · Watch films from a Windows PC on an Android phone over the local network" width="100%">
  </picture>
</p>

<p align="center">
  <img alt="Pane P1 LAN MVP" src="https://img.shields.io/badge/Pane-P1%20LAN%20MVP-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Windows Go 1.27" src="https://img.shields.io/badge/Windows-Go%201.27-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Android API 28+" src="https://img.shields.io/badge/Android-API%2028%2B-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Player Media3" src="https://img.shields.io/badge/Player-Media3-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Protocol v1" src="https://img.shields.io/badge/Protocol-v1-006b59?style=flat-square&color=006b59&labelColor=172d29">
</p>

Share folders and local AI agents from Windows and access them directly over your LAN on Android — combining **Explorer-grade file management, zero-download direct viewers & APK stream-install, an iOS-style filmstrip media player, and an Orca-inspired Agent Workbench**. Includes Windows `StrCmpLogicalW` natural sorting, multi-color file-type icons & verified-handle APK real app icon extraction, long-press breadcrumb full-path popup, in-memory TXT/MD/GBK/DOCX/XLSX & native PDF viewers, `PackageInstaller` APK stream-install, original audio streaming, background foreground-service transfer queue with selective retry, remembered IP/port with optional auto-connect, in-place desktop share permission editing, tag-based soft trash, multi-audio & WebVTT/PGS subtitles, **local Orca CLI bridge + SQLite-persisted direct Codex/Antigravity sessions (resume, model/effort & ACP config) + pinned HTTP/2 SSE streaming + workspace-grouped Android workbench (Markdown & copyable code blocks, collapsible tool/thinking/colored diff cards, queued follow-ups, one-tap bottom-sheet launcher & biometric approvals)**, and Moonlight remote entry. Currently shipping the **P1–P5 LAN feature-complete debug build**; WAN direct networking (P6) follows next.

## Quick start

**1 · Build both ends**

Open Windows PowerShell 5.1 in the repository root. The scripts use Go 1.27.5 at `D:\Agent\Tools\go\bin`, FFmpeg and FFprobe 9.1 at `D:\Agent\Tools\ffmpeg\bin`, JDK 17.0.4 at `D:\Program Files\Java\jdk-17.0.4` and the Android SDK at `D:\Android\Sdk` (API 37, Build Tools 36.0.0). The first build needs internet access for dependencies.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1
```

After all six stages pass, install `build/pane-debug.apk` on the phone (automatically follows Simplified Chinese or English system locales). Beside it are the lightweight desktop app `build/pane-desktop.exe`, CLI tools `paned.exe` / `panectl.exe`, and `build/SHA256SUMS.txt`. For an Android-only build, run the command below and install `android/app/build/outputs/apk/debug/app-debug.apk`.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug
```

**2 · Option A: Double-click the Windows desktop app (recommended)**

Connect both devices to the same private LAN. You do not need to disable Clash / browser system proxies on Windows, nor everyday phone VPNs or Android Private DNS.

1. Double-click `.\build\pane-desktop.exe` (if FFmpeg is not on `PATH`, pass `--ffmpeg-dir 'D:\Agent\Tools\ffmpeg\bin'` or place `ffmpeg.exe` and `ffprobe.exe` beside `pane-desktop.exe` or under `build\ffmpeg\bin\`).
2. In the bilingual desktop panel, click **Add share** to pick a folder with the native Windows dialog and select its permissions (for video playback, grant browse, stat and preview).
3. Click **Generate pairing QR** (automatically filters out virtual/VPN adapters and embeds the physical LAN IP). On Android, unlock Pane → **Pair a computer** → **Scan QR code** → **Verify invitation**.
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
> Windows browser proxies / Clash (including TUN mode with LAN direct) and Android VPNs / Private DNS can remain enabled: Android binds LAN sockets directly to the physical Wi-Fi/Ethernet `Network`, while Windows verifies hardware interface status, on-link subnet routing, kernel Winsock 4-tuples, and pinned TLS 1.3 mTLS. Traffic routed into a virtual/VPN interface, off-subnet hop or captive portal still fails closed.<br>
> Discovery grants no access; keep invitations private and revoke devices anytime from Pane Desktop or `panectl revoke DEVICE_ID`. On Android 17 (API 37), general discovery and manual IP require `ACCESS_LOCAL_NETWORK`, while the system picker grants access only to the selected service.

> [!WARNING]
> Overlapping shares use the strictest permissions. Moving an item to Trash from Android only writes a soft-trash tag without touching the file on disk; physical removal into the Windows Recycle Bin happens only after local confirmation in `pane-desktop.exe` (Trash tab) or `panectl trash`, with no permanent-delete fallback. Legacy `files/recycle` remains `recycle_unavailable`.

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

Use `.\build\` for the packaged programs. Run the last two commands from `daemon/` with Go on PATH and `CGO_ENABLED=0`.

| Command | Purpose |
| --- | --- |
| `pane-desktop` | Lightweight Windows tray + Edge WebView2 desktop console with native folder picker (coexists with `panectl`). |
| `paned` | Run the headless daemon in the signed-in Windows session. Stop with Ctrl+C. |
| `panectl` | Use `status`, `share list`, `pair`, `devices` and `revoke DEVICE_ID` locally. |
| `scripts/verify-all.ps1` | Audit, test, build, verify the APK and write `build/SHA256SUMS.txt`. |
| `scripts/build-android.ps1` | Run Android unit tests and assemble debug by default. Accepts Gradle task names. |
| `scripts/check-env.ps1 -Json` | Inspect tool versions and availability without changing system settings. |
| `go run ./cmd/pane-agent-probe` | Inspect local Codex and Antigravity CLI capabilities without writing to sessions. |
| `go run ./cmd/pane-bench -duration 5s` | Compare synthetic HTTP/2 and Pion DataChannel traffic on loopback. |

## Documentation

| Topic | Guides and evidence |
| --- | --- |
| Start here | [Index](docs/README.md) · [Windows](daemon/README.md) · [Android](android/README.md) · [Roadmap](TASKS.md) |
| Trial | [P0 gate](docs/p0/SUMMARY.md) · [P1 LAN](docs/p1/07-offline-lan.md) · [Device checklist](docs/p1/MANUAL-DEVICE-CHECKLIST.md) |
| Protocol | [Wire rules and schemas](shared/protocol/README.md) · [Go ↔ Kotlin vectors](shared/vectors/v1-interop.json) |
| Setup and trust | [01 Dependencies](docs/p0/01-build-and-deps.md) · [02 Pairing](docs/p0/02-pairing-and-revocation.md) · [03 Direct paths](docs/p0/03-direct-and-clash.md) |
| Media and files | [04 Concurrency](docs/p0/04-playback-and-concurrency.md) · [05 Transcoding](docs/p0/05-transcode-and-seek.md) · [06 File boundaries](docs/p0/06-file-boundary-and-recycle.md) |
| Desktop and recovery | [07 Agents](docs/p0/07-agent-adapters.md) · [08 Receipts](docs/p0/08-idempotency-and-recovery.md) · [09 Notifications](docs/p0/09-notifications.md) · [10 Power](docs/p0/10-lid-and-login.md) |

## Current status and test coverage

- **Verified locally (P0–P4).** Covers the Windows tray/WebView2 desktop app `pane-desktop.exe`, proxy/VPN-coexisting direct LAN binding, Windows `StrCmpLogicalW` sorting, verified thumbnails & filmstrips, search/favorites/SHA-256 transfers/organize, tag-based soft trash & desktop OS Recycle Bin confirmation, multi-audio/WebVTT/PGS playback, Codex App Server & Antigravity ACP managed sessions/approvals/direct event catch-up, and Sunshine probe + official Moonlight launch. Both runtimes verify the same v1 vectors.
- **Pending on physical hardware.** The diagrams illustrate the design. Newly integrated P2 file mutations, P3 subtitle tracks and P4 live model turns passed scripted/offline suites; run the [physical checklist](docs/p1/MANUAL-DEVICE-CHECKLIST.md) on real hardware for full end-to-end validation.
- **Planned next (P5–P6).** Public IPv6/IPv4 WebRTC direct connectivity, deep lockscreen/lid remote desktop validation, and signed Release APK / Windows installer packages remain separate milestones.
