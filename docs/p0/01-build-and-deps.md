# P0-01 • Pane Windows build and dependency audit

## Environment Probe

T01 snapshot on 2026-12-27 (Asia/Shanghai). From the worktree root run

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/check-env.ps1 -Json
```

The probe checks executables by launching their version command, requiring a successful exit and recognizable output. `missing` means no executable resolved. `broken` includes launch failure, nonzero exit or unrecognized output. `timeout` is a separate failure. Only selected version fields, inventory, location labels and aggregate device counts leave the probe. The report is a dated observation, independent of later installs.

For JDK and SDK locations, `known` refers to the local paths below, `other` to another absolute drive path and `unset` to an absent variable. The probe skips quoted, malformed, relative and UNC roots, labels them `invalid` and continues checking the remaining locations. It never prints the configured paths.

| Component | Observed result |
| --- | --- |
| Windows / shell | Windows 11 25H2 build `26200.9457`, Windows PowerShell `5.1.26100.9444` |
| Git | `2.56.0.rc0.windows.1`, version command passed |
| JDK | `JAVA_HOME` unset. No `java` or `javac` on PATH. Both ran at `D:\Program Files\Java\jdk-17.0.4` and returned `17.0.4`. Local JDK release metadata identifies Oracle. |
| Android SDK | `ANDROID_HOME` points to `%LOCALAPPDATA%\Android\Sdk`, containing only platform-tools `37.0.3`. `ANDROID_SDK_ROOT` unset. Complete local SDK at `D:\Android\Sdk`. |
| Complete SDK inventory | `android-35`, `android-36`, `android-37.0`, build-tools `36.0.0`, cmdline-tools `latest` revision `23.0`, NDK `28.2.13676358`, platform-tools `37.0.1` |
| Go | `go version` unavailable on PATH, status `missing` |
| FFmpeg / FFprobe | Both PATH entries resolve to WinGet links. Both `-version` launches failed, status `broken`, link check `target_missing` for each. FlyingMouse Format and JiJiDown contain bundled FFmpeg candidates. Neither location yielded FFprobe. These are inventory only, unexecuted and excluded from builds. |
| GPU | `nvidia-smi` returned NVIDIA GeForce RTX 3080 Laptop GPU, driver `616.56`. NVENC runtime unverified. |
| ADB | PATH `37.0.3`. Existing localhost server on port 5037 returned 0 listed and 0 online devices. No attached phone visible. The read-only `host:devices` query never starts or restarts ADB. With no server this would be `unverified`. |
| Desktop CLIs | `codex --version` returned `codex-cli 0.179.0`. `agy --version` returned `1.6.1` initially and `1.6.4` on repeat. Record versions anew for T06. No desktop session control tested. |

### Pane verification (T02.5)

The [T02.5 verification command](02-pairing-and-revocation.md#reproduction-and-captured-output) runs the T01 checks on the inherited PATH before adding `D:\Agent\Tools\go\bin` for the Go steps. The T01 checks passed on 2026-12-27.

```text
PASS scaffold
PASS 6 schemas, A1-A6 and RFC 8831
PASS contract regression tests (invalid schema clones rejected)
PASS probe and binary health (Go missing, FFmpeg broken, FFprobe broken)
PASS P0-01 audit
```

In `daemon/` with the portable toolchain and `CGO_ENABLED=0`, `go version`, `go list -m`, `go mod verify` and `go list ./cmd/paned` returned the following.

```text
go version go1.27.5 windows/amd64
pane/daemon
all modules verified
pane/daemon/cmd/paned
```

## Dependency Matrix

Candidates are inputs for the respective implementation task. No dependency resolution, downloads, installation, compilation or redistribution was part of T01. Check each locked artifact's license and transitive notices before packaging.

| Component and source | Version and build implications | Distribution considerations |
| --- | --- | --- |
| [Go toolchain](https://go.dev/doc/devel/release) | [os.Root](https://go.dev/blog/osroot) requires Go 1.24+. Candidate Windows amd64 1.27.5. Check module minimums and current security patches at lock time. | [BSD-style license](https://go.dev/project). Retain notices. |
| [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite@v1.64.0) | Candidate v1.64.0 via Go modules. Pure Go avoids a release C compiler. Pin the matching modernc.org/libc from its go.mod and test FTS5. | BSD-3-Clause for the driver. Track translated code and transitive licenses separately. |
| [Pion WebRTC](https://pkg.go.dev/github.com/pion/webrtc/v4@v4.2.31) | Candidate v4.2.31. Test DataChannel interop, negotiated limits, actual ICE pair reporting and DTLS fingerprint checks. | MIT. Include notices and audit the ICE, SCTP and DTLS dependencies. |
| [JDK 17](https://www.oracle.com/java/technologies/javase/17-0-12-relnotes.html) and [Android SDK](https://developer.android.com/studio/terms) | Local 17.0.4 for initial reproduction. Select a supported patched JDK 17 before release. Compile and target 37 with build-tools 36.0.0. | Oracle terms vary by update. Keep JDK and SDK local, review vendor terms separately and do not bundle toolchains. |
| [AGP 9.2.0 compatibility](https://developer.android.com/build/releases/agp-9-2-0-release-notes) | Proposed Gradle 9.4.1 wrapper, AGP 9.2.0 from Google Maven, JDK 17, API 37.0 and build-tools 36.0.0. Use built-in Kotlin with KGP 2.2.10 baseline and match [Compose compiler](https://developer.android.com/develop/ui/compose/setup-compose-dependencies-and-compiler) to the actual locked Kotlin version. | Verify Gradle distribution checksum, wrapper provenance, plugin licenses and notices. No global Gradle assumed. |
| [AndroidX Media3](https://developer.android.com/jetpack/androidx/releases/media3) | Candidate 1.11.2 from Google Maven for common, ExoPlayer, HLS, UI and Session together. Verify AAR metadata including minimum SDK and Kotlin compatibility in T08/T09. Evaluate [ForwardingSimpleBasePlayer](https://developer.android.com/reference/androidx/media3/common/ForwardingSimpleBasePlayer) for A3. | [Apache 2.0](https://github.com/androidx/media/blob/release/LICENSE). Review bundled decoder and extension notices separately. |
| [Native WebRTC Android AAR](https://webrtc.googlesource.com/src/+/refs/heads/main/tools_webrtc/android/build_aar.py) | Revision unselected. Pin an upstream commit, DEPS, builder and ABI list, build in a dedicated supported environment and record SHA-256. Start with arm64-v8a and an emulator ABI. Measure APK growth. | [BSD-style license](https://webrtc.googlesource.com/src/+/refs/heads/main/LICENSE) plus third-party notices. Each security update requires rebuilding JNI and native libraries, ABI checks and Pion interop regression. Avoid unverifiable repackaged AARs. |
| [FFmpeg and FFprobe](https://ffmpeg.org/download.html) | No usable pair or verified version. Select a matched, checksum-pinned Windows build, capture both versions and build configuration. Test restricted input and cancellation. | [FFmpeg license](https://ffmpeg.org/legal.html) depends on configuration. Baseline LGPL 2.1+, optional GPL components change obligations. Exclude nonfree builds from redistribution. Audit corresponding source, notices and codec terms before shipping. |
| [NVIDIA NVENC matrix](https://developer.nvidia.com/video-encode-and-decode-gpu-support-matrix-new) | RTX 3080 Laptop is Ampere with seventh-generation NVENC. Driver 616.56 exceeds the Windows 610.0 minimum documented for [codec headers corresponding to SDK 13.1.15](https://github.com/FFmpeg/nv-codec-headers/blob/master/README). Check the actual build's API requirement. | Use the system driver. Keep proprietary driver and SDK out of the package. Hardware eligibility alone cannot establish working H.264 or HEVC encoding. |

## Gaps/Blockers

- **T02** Portable Go is available for `paned`. A separate T01 check found neither `gcc` nor `clang` on PATH. Windows [race testing](https://go.dev/doc/articles/race_detector) requires cgo and a compiler with mingw-w64 runtime 8 or later. Check `gcc --print-file-name libsynchronization.a` before the first race run. Obtain authorization before provisioning missing tools.
- **T05** Broken WinGet FFmpeg and FFprobe symlinks block media probing and encoding. After approval, verify both binaries and `ffmpeg -encoders`, then run a synthetic encode and decode with the chosen driver. Keep software fallback pending measurements.
- **T08–T10** `JAVA_HOME` is unset and `ANDROID_HOME` differs from `D:\Android\Sdk`. A process-local wrapper can select existing installations. No ADB phone is currently attached. Android 17 [local network permission](https://developer.android.com/privacy-and-security/local-network-permission), NSD, manual LAN access, route changes, playback and notifications need hardware tests.
- Desktop CLI version output does not verify original-session read or write support. Native WebRTC provenance, cross-platform compatibility and measured update cost remain open.

## Reproducible Build Plan

1. Record input commit, architecture, exact approved tool versions and artifact SHA-256 checksums. Fail early if an expected executable cannot run. Use explicit paths and child-process environment overrides. Never repair global PATH, environment variables or package links in a build.
2. The `pane/daemon` module requires Go 1.27.0 or later and records dependencies in `go.mod` and `go.sum`. Set `GOTOOLCHAIN=local`, verify modules, vet and test. Run `go test -race ./...` with `CGO_ENABLED=1` and the checked compiler. Build release binaries separately with `CGO_ENABLED=0`, `-mod=readonly -trimpath -buildvcs=false` into `build/`.
3. T08 adds `scripts/build-android.ps1` for `dev.pane.app`. In its child process point `JAVA_HOME` and PATH to the selected JDK, set `ANDROID_HOME` to the complete SDK and clear or align any conflicting `ANDROID_SDK_ROOT`. Verify the platform jar, build tools and ADB. Run the checked-in `gradlew.bat` with pinned distribution SHA-256, repository allowlist, version catalog, dependency locks and verification metadata. Run `testDebugUnitTest lintDebug assembleDebug` with a project-local Gradle cache.
4. T10 repeats from clean checkouts, records SHA-256 for binaries and APK, compares unsigned outputs and accounts for signing keys and timestamps. Keep signing keys external. No bit-for-bit build claim until this comparison passes.
