# Pane documentation · 文档索引

[简体中文](../README.md) · [English](../README_EN.md) · [GitHub Releases / 下载](https://github.com/DogeOne/Pane/releases)

## Getting started / 快速开始

| Start here / 入口 | What to check / 内容 |
| --- | --- |
| [Windows · pane-desktop, paned and panectl](../daemon/README.md) | Build the desktop app and CLI tools, configure shares and ports, pair and revoke · 电脑端桌面应用与命令行构建、共享权限、配对与撤权 |
| [Android · dev.pane.app](../android/README.md) | JDK/SDK versions, Gradle, debug APK, permissions and Media3 · 手机端构建、授权、播放与已知限制 |
| [Windows setup / Windows 安装](../daemon/README.md#install-or-update) | Per-user installation, updates and removal · 当前用户安装、更新与卸载 |
| [Signaling / 信令](p6/SIGNALING-SELF-HOST.md) | Optional self-hosted relay · 可选自托管服务 |

## Reproduce / 本机复现

From the repository root in Windows PowerShell 5.1 · 从仓库根目录运行

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1
```

[Full verification](../scripts/verify-all.ps1) runs the [protocol checks](../scripts/verify-protocol.ps1), [wrapper self-test](../scripts/test-build-android.ps1), Go vet and tests, and the [Android build](../scripts/build-android.ps1). For a read-only tool inventory use [check-env.ps1](../scripts/check-env.ps1) with `-Json`.

A successful run produces `build/pane-desktop.exe`, `build/paned.exe`, `build/panectl.exe` and `build/pane-debug.apk`. Compare their byte counts and `Get-FileHash -Algorithm SHA256` results with `build/SHA256SUMS.txt`. Run on a clean checkout for a reproducible source reference. The APK uses a local debug key. A new key can change the signed APK digest.

首次构建需要联网获取依赖。执行成功后，`build/` 中有桌面端 `pane-desktop.exe`、命令行程序 `paned.exe`/`panectl.exe`、中英双语调试 APK 和标明提交、工具版本、字节数及 SHA-256 的清单。请用干净的工作树复现。不同的本地调试签名密钥可能产生不同的 APK 摘要。

## Protocol v1 / 双端契约

Read the [wire rules](../shared/protocol/README.md) with the [pairing transcript](../shared/protocol/README.md#v1-interoperability-decisions). Resolve the six Draft 2020-12 schemas locally by their IDs. 结构校验之外，两端还要核验身份、权限、时效和消息方向。

| Contract / 契约 | JSON Schema |
| --- | --- |
| Messages, frames and lanes / 消息、分帧与优先级 | [envelope](../shared/protocol/envelope.schema.json) |
| Identity and signaling / 身份与信令 | [auth-pairing-signaling](../shared/protocol/auth-pairing-signaling.schema.json) |
| File grants and versions / 文件授权与版本 | [files](../shared/protocol/files.schema.json) |
| Media delivery / 原画区间与转码分段 | [media](../shared/protocol/media.schema.json) |
| Operation receipts / 幂等与审批 | [idempotency](../shared/protocol/idempotency.schema.json) |
| Capabilities, events and diagnostics / 能力、通知与诊断 | [agent-events](../shared/protocol/agent-events.schema.json) |

[Shared vectors / 共用测试向量](../shared/vectors/v1-interop.json) contain public test keys only. Never use them for real pairings. Both runtimes check RFC 8785 bytes, channel IDs, role signatures, SAS, HKDF, operation digests and original media envelopes. The `recoverable_delete` message binds the operation `recycle`. 向量中的固定密钥只供测试，不能用于实际配对。

[Go · wire and media](../daemon/internal/server/vectors_windows_test.go) · [Go · proof](../daemon/internal/pairing/vectors_test.go) · [Go · secret](../daemon/internal/crypto/vectors_test.go) · [Kotlin · protocol, Room and HTTP/2](../android/app/src/test/kotlin/dev/pane/app/SharedVectorsTest.kt)
