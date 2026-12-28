<p align="center">
  <a href="README.md">English</a> · <strong>简体中文</strong> · <a href="docs/README.md">文档索引</a> · <a href="docs/p1/MANUAL-DEVICE-CHECKLIST.md">真机测试清单</a> · <a href="docs/p0/SUMMARY.md">P0 验证汇总</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/hero-zh-dark.svg">
    <img src="docs/assets/readme/hero-zh-light.svg" alt="Pane · 在同一局域网里用安卓手机看 Windows 电脑上的电影" width="100%">
  </picture>
</p>

<p align="center">
  <img alt="Pane P1 LAN MVP" src="https://img.shields.io/badge/Pane-P1%20LAN%20MVP-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Windows Go 1.27" src="https://img.shields.io/badge/Windows-Go%201.27-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Android API 28+" src="https://img.shields.io/badge/Android-API%2028%2B-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Player Media3" src="https://img.shields.io/badge/Player-Media3-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Protocol v1" src="https://img.shields.io/badge/Protocol-v1-006b59?style=flat-square&color=006b59&labelColor=172d29">
</p>

在 Windows 上选一个文件夹共享，就能用安卓手机浏览里面的视频。可以直接看原画，也可以切换到更低的分辨率，下次打开时接着看。当前提供 **P1 局域网试用调试版**，双机真机验收仍待完成。

## 快速开始

**1 · 构建电脑端和手机端**

在仓库根目录打开 Windows PowerShell 5.1。脚本使用 `D:\Agent\Tools\go\bin` 下的 Go 1.27.5、`D:\Agent\Tools\ffmpeg\bin` 下的 FFmpeg 与 FFprobe 9.1、`D:\Program Files\Java\jdk-17.0.4` 和 `D:\Android\Sdk`（API 37、Build Tools 36.0.0）。首次构建需要联网下载依赖。

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1
```

六项检查都通过后，在手机上安装 `build/pane-debug.apk`。同一目录下有两个 Windows 程序和校验清单。只需重建 Android 时，运行下面的命令，安装 `android/app/build/outputs/apk/debug/app-debug.apk`。

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug
```

**2 · 启动电脑端服务**

让两台设备接入同一私有局域网。启动服务后保留这个窗口。

```powershell
.\build\paned.exe --ffmpeg-dir 'D:\Agent\Tools\ffmpeg\bin'
```

**3 · 共享一个目录，扫码配对**

用同一 Windows 账户在仓库根目录打开第二个窗口。把 `D:\Movies` 换成你愿意共享的现有目录。示例只开放浏览、查看文件信息和预览。

```powershell
.\build\panectl.exe share add movies 'D:\Movies' --browse --stat --preview
.\build\panectl.exe pair --ttl 5m
```

1. 解锁 Pane 并允许访问局域网，点 **Find computers**（查找电脑），在 **Nearby PC** 列表中选中你的电脑。
2. 点 **Pair a computer**（配对电脑）→ **Scan QR code**（扫描二维码）。扫码会填入邀请，再点 **Verify invitation**（验证邀请）开始配对。
3. 逐位核对两端的 **六位数**，完全一致才在电脑上输入 `y`。点 **Connect**（连接），打开 `movies` 并选择视频。

如果找不到电脑，请先在 **Pairing IP and port** 中填写电脑的局域网 IP 和配对端口，再验证邀请。也可以用 `.\build\panectl.exe pair --lan-hint 192.168.1.10:44772` 生成带地址的邀请。请把示例 IP 换成电脑的实际地址。默认配对端口为 `44772`，业务端口为 `44771`。[连接说明](android/README.md)

> [!IMPORTANT]
> **安全边界提示**<br>
> 局域网内也要验证设备身份。请保管好邀请，发现设备名不会获得访问权。路由、VPN、代理或重定向证据不足时会暂停传输。在电脑上用 `panectl devices` 查设备，用 `panectl revoke DEVICE_ID` 撤权。<br>
> Android 17（API 37）上，常规发现和手动 IP 都需要 `ACCESS_LOCAL_NETWORK`。系统选择器只授权选中的服务。

> [!WARNING]
> 共享目录重叠时按最严格的权限处理。文件身份或恢复能力无法确认时，电脑会拒绝操作。当前真实共享的回收功能已禁用（`recycle_unavailable`），不会退回永久删除。

<br>

<h3 align="center">两块屏幕，同一个核对码</h3>

<p align="center">扫码读取一次性邀请，在两端核对六位数，再由电脑确认。每台设备有独立的配对密钥，两端分别用 DPAPI 和 Android Keystore 保护。</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/f-security-zh-dark.svg">
    <img src="docs/assets/readme/f-security-zh-light.svg" alt="示例核对码 530 003、双向 TLS 与四项访问约束" width="100%">
  </picture>
</p>

<br>

<h3 align="center">换画质，进度跟着走</h3>

<p align="center">Media3 按需读取原片，索引在文件末尾也能单独取回。应用与系统播控共用原片时间轴，切换画质时从刚才的位置重新开始转码。</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/f-playback-zh-dark.svg">
    <img src="docs/assets/readme/f-playback-zh-light.svg" alt="原画区间读取、顺序 fMP4 和只列就绪片段的 HLS 共用原片进度" width="100%">
  </picture>
</p>

<br>

<h3 align="center">影片留在电脑上</h3>

<p align="center">用 mDNS 找电脑，也可以手动填局域网地址。电脑核验共享权限后，通过双向认证的 HTTP/2 直接向手机发送数据。路由器可以断开外网。</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/f-architecture-zh-dark.svg">
    <img src="docs/assets/readme/f-architecture-zh-light.svg" alt="paned 与 Pane 默认通过 TCP 44772 配对、44771 访问业务接口" width="100%">
  </picture>
</p>

## 常用入口

打包后的程序从 `.\build\` 运行。最后两条命令在 `daemon/` 下执行，需将 Go 加入当前终端的 PATH，并设置 `CGO_ENABLED=0`。

| 命令 | 用途 |
| --- | --- |
| `paned` | 在当前登录用户的会话中启动服务，按 Ctrl+C 停止。 |
| `panectl` | 本机管理。用 `status` 看状态、`share list` 看共享、`pair` 配对、`devices` 查设备、`revoke DEVICE_ID` 撤权。 |
| `scripts/verify-all.ps1` | 检查环境与协议，测试并打包两端，核验 APK，生成 `build/SHA256SUMS.txt`。 |
| `scripts/build-android.ps1` | 默认跑单元测试并构建调试包，可追加 Gradle 任务名。 |
| `scripts/check-env.ps1 -Json` | 输出脱敏的工具版本与可用性，不修改系统配置。 |
| `go run ./cmd/pane-agent-probe` | 只读探测 Codex 和 Antigravity 命令行能力，不写入会话。 |
| `go run ./cmd/pane-bench -duration 5s` | 用本机回环模拟并发流量，对比 HTTP/2 与 Pion DataChannel。 |

## 文档导航

| 主题 | 指南与验证记录 |
| --- | --- |
| 上手 | [文档索引](docs/README.md) · [Windows 服务端](daemon/README.md) · [Android 客户端](android/README.md) · [路线图](TASKS.md) |
| 试用验收 | [P0 验证汇总](docs/p0/SUMMARY.md) · [P1 离线局域网](docs/p1/07-offline-lan.md) · [真机测试清单](docs/p1/MANUAL-DEVICE-CHECKLIST.md) |
| 协议 | [传输规则与六份 Schema](shared/protocol/README.md) · [Go ↔ Kotlin 共用向量](shared/vectors/v1-interop.json) |
| 环境与信任 | [01 构建依赖](docs/p0/01-build-and-deps.md) · [02 配对与撤权](docs/p0/02-pairing-and-revocation.md) · [03 直连与 Clash](docs/p0/03-direct-and-clash.md) |
| 媒体与文件 | [04 播放与并发](docs/p0/04-playback-and-concurrency.md) · [05 转码与跳转](docs/p0/05-transcode-and-seek.md) · [06 文件边界](docs/p0/06-file-boundary-and-recycle.md) |
| 桌面与恢复 | [07 桌面助手](docs/p0/07-agent-adapters.md) · [08 幂等与恢复](docs/p0/08-idempotency-and-recovery.md) · [09 通知](docs/p0/09-notifications.md) · [10 合盖与登录](docs/p0/10-lid-and-login.md) |

## 当前版本状态与实测边界

- **本机已验证。** P0 检查和 P1 回归覆盖 Windows 回环配对、浏览、撤权与合成媒体，以及 Android JVM 上的 Room、双向认证 HTTP/2、权限状态和播放逻辑。两端读取同一份 v1 向量。
- **待真机验证。** 以上配图为功能示意。断外网双机、Android 17 权限、相机、生物识别、VPN 切换、4K/HDR 实片、画中画与锁屏播控均需按[真机清单](docs/p1/MANUAL-DEVICE-CHECKLIST.md)实测。
- **试用范围之外。** 公网 IPv6/IPv4 WebRTC、桌面助手真实会话控制、手机端任务通知与远程桌面另行验收。调试包在本机签名，当前不提供正式 APK 或 Windows 安装程序。
