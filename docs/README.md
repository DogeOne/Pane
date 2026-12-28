# Pane documentation · 文档索引

[English](../README.md) · [简体中文](../README_ZH.md) · [Roadmap / 开发任务](../TASKS.md)

## P1 · LAN trial / 局域网试用

| Start here / 入口 | What to check / 内容 |
| --- | --- |
| [Windows · pane-desktop, paned and panectl](../daemon/README.md) | Build the desktop app and CLI tools, configure shares and ports, pair and revoke · 电脑端桌面应用与命令行构建、共享权限、配对与撤权 |
| [Android · dev.pane.app](../android/README.md) | JDK/SDK versions, Gradle, debug APK, permissions and Media3 · 手机端构建、授权、播放与已知限制 |
| [Gate summary / 验证汇总](p0/SUMMARY.md) | Local results, A1–A6 and accepted follow-ups · 从自动验证进入双机试用的条件 |
| [T07 · Offline LAN](p1/07-offline-lan.md) | Windows CLI and HTTP/2 integration with a reference phone on loopback · 电脑端离线回环记录 |
| [Physical device checklist / 真机测试清单](p1/MANUAL-DEVICE-CHECKLIST.md) | WAN unplugged, Android 17, media, network changes, desktop sessions and power · 现场操作、验收条件与记录表 |

## Reproduce / 本机复现

From the repository root in Windows PowerShell 5.1 · 从仓库根目录运行

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1
```

[Full verification](../scripts/verify-all.ps1) runs the [T01 audit](../scripts/verify-t01.ps1), [wrapper self-test](../scripts/test-build-android.ps1), Go vet and tests, and the [Android build](../scripts/build-android.ps1). For a read-only tool inventory use [check-env.ps1](../scripts/check-env.ps1) with `-Json`.

A successful run produces `build/pane-desktop.exe`, `build/paned.exe`, `build/panectl.exe` and `build/pane-debug.apk`. Compare their byte counts and `Get-FileHash -Algorithm SHA256` results with `build/SHA256SUMS.txt`. Run on a clean checkout for a reproducible source reference. The APK uses a local debug key. A new key can change the signed APK digest.

首次构建需要联网获取依赖。执行成功后，`build/` 中有桌面端 `pane-desktop.exe`、命令行程序 `paned.exe`/`panectl.exe`、中英双语调试 APK 和标明提交、工具版本、字节数及 SHA-256 的清单。请用干净的工作树复现。不同的本地调试签名密钥可能产生不同的 APK 摘要。

## P0 · Evidence / 验证记录

Each report records the environment at the time of its run. For current commands use the platform guides above. 各报告保留当时的环境和结果，现行命令以平台指南为准。

| ID | Report / 报告 | Scope / 范围 |
| --- | --- | --- |
| 01 | [Build and dependencies](p0/01-build-and-deps.md) | 工具探测、依赖与打包计划 |
| 02 | [Pairing and revocation](p0/02-pairing-and-revocation.md) | 身份、签名、轮换频道、撤权 |
| 03 | [Direct paths and Clash](p0/03-direct-and-clash.md) | 路由、代理、ICE 与暂停条件 |
| 04 | [Playback and concurrency](p0/04-playback-and-concurrency.md) | 控制优先级、并发传输与回环基准 |
| 05 | [Transcoding and seeking](p0/05-transcode-and-seek.md) | NVENC、时间轴、fMP4 与 HLS |
| 06 | [File boundaries and recycling](p0/06-file-boundary-and-recycle.md) | NTFS 句柄、重叠权限与拒绝删除 |
| 07 | [Desktop adapters](p0/07-agent-adapters.md) | Codex 与 Antigravity 的能力矩阵 |
| 08 | [Idempotency and recovery](p0/08-idempotency-and-recovery.md) | 操作回执、审批竞争与崩溃恢复 |
| 09 | [Direct notifications](p0/09-notifications.md) | 离线补收、去重与过期审批过滤 |
| 10 | [Power, lid and login](p0/10-lid-and-login.md) | 电源请求、会话与远控前提 |

## Protocol v1 / 双端契约

Read the [wire rules](../shared/protocol/README.md) with the [pairing transcript](p0/02-pairing-and-revocation.md). Resolve the six Draft 2020-12 schemas locally by their IDs. 结构校验之外，两端还要核验身份、权限、时效和消息方向。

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
