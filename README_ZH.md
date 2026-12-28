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

在 Windows 上共享文件夹与本机智能体，用安卓手机在局域网内直连完成 **文件管理、零下载直开、影片/音频播放与类 Orca Agent 工作台协作**。支持 Windows 资源管理器自然排序、多格式矢量图标与 APK 真实应用图标提取、长按顶部面包屑完整路径弹窗、零下载阅读 TXT/MD/PDF/DOCX/XLSX 与 APK 流式直装、音频在线流播、后台防中断传输队列、记住上次连通 IP/端口与解锁后自动连接、桌面端原地编辑共享目录权限、标签式软回收站、iOS 相册式胶片帧播放器（多音轨、WebVTT 软字幕与 PGS 烧录），以及 **本机 Orca CLI 桥接 + SQLite 持久直连（Codex 续聊 & Antigravity 模型/思考深度）+ HTTP/2 SSE 实时流 + 类 Orca 手机端工作台（工作区分组、Markdown/代码块复制、折叠工具与彩色 Diff、运行中排队追问、底栏可视化新建与生物识别审批）** 和 Moonlight 远控入口。当前提供 **P1–P5 局域网全功能调试版**，跨公网直连（P6）留待下一阶段。

## 快速开始

**1 · 构建电脑端和手机端**

在仓库根目录打开 Windows PowerShell 5.1。脚本使用 `D:\Agent\Tools\go\bin` 下的 Go 1.27.5、`D:\Agent\Tools\ffmpeg\bin` 下的 FFmpeg 与 FFprobe 9.1、`D:\Program Files\Java\jdk-17.0.4` 和 `D:\Android\Sdk`（API 37、Build Tools 36.0.0）。首次构建需要联网下载依赖。

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1
```

六项检查都通过后，在手机上安装 `build/pane-debug.apk`（跟随手机系统语言自动显示简体中文或英文）。同一目录下包含轻量桌面端 `build/pane-desktop.exe`、命令行服务 `paned.exe` / `panectl.exe` 以及 SHA-256 校验清单。只需重建 Android 时，运行下面的命令，安装 `android/app/build/outputs/apk/debug/app-debug.apk`。

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug
```

**2 · 方式 A：直接双击启动 Windows 桌面端（推荐）**

让电脑和手机接入同一私有局域网，无需关闭电脑的 Clash / 浏览器系统代理或手机的日常代理与私人 DNS。

1. 双击 `.\build\pane-desktop.exe`（若系统 `PATH` 未包含 FFmpeg，也可在终端执行 `.\build\pane-desktop.exe --ffmpeg-dir 'D:\Agent\Tools\ffmpeg\bin'`，或将 `ffmpeg.exe` / `ffprobe.exe` 放在同目录或 `build\ffmpeg\bin\` 下）。
2. 在桌面窗口（自带中/英文切换）点击**「添加共享」**，用原生文件夹选择器选定视频目录并勾选权限（仅看片建议只勾浏览、信息、预览）。
3. 点击**「生成配对二维码」**（自动排除虚拟/VPN 网卡并填入本机物理局域网 IP），手机打开 Pane（自动简体中文）→ 解锁 → **配对电脑** → **扫描二维码** → **验证邀请**。
4. 逐位核对两端显示的 **6 位核对码**，完全一致后在电脑桌面弹窗点击**「确认配对」**。关闭主窗会最小化到系统托盘不断播，右键托盘可随时打开面板或彻底退出。

**3 · 方式 B：命令行启动与管理（可选）**

如果偏好纯命令行，可在仓库根目录分两个同用户 PowerShell 窗口运行：

```powershell
# 窗口 1：启动服务端
.\build\paned.exe --ffmpeg-dir 'D:\Agent\Tools\ffmpeg\bin'

# 窗口 2：添加共享目录并发起配对（把示例目录与 IP 换成你自己的）
.\build\panectl.exe share add movies 'D:\Movies' --browse --stat --preview
.\build\panectl.exe pair --ttl 5m --lan-hint 192.168.1.10:44772
```

手机端也可在**「查找电脑」**中通过 mDNS 自动发现，或在**「配对 IP 和端口」**手动填入电脑的局域网 IP（默认配对端口 `44772`，业务端口 `44771`）。[连接说明](android/README.md)

> [!IMPORTANT]
> **安全边界与代理共存**<br>
> 电脑端可正常保持 Clash（系统代理或开启局域网直连的 TUN）运行，手机端也可保持日常代理与系统默认「私人 DNS」开启：手机端将局域网 Socket 直接绑定到物理 Wi-Fi/以太网网卡，电脑端继续核验物理硬件网卡、同网段直连路由、内核 Winsock 四元组以及双向 TLS 1.3 公钥指纹。若流量落入虚拟/VPN 网卡、跨网段或强制门户，仍会自动暂停保护。<br>
> 局域网内默认不信任发现广播，请妥善保管配对邀请；可随时在桌面端或 `panectl revoke DEVICE_ID` 立即撤权。Android 17（API 37）上常规发现和手动 IP 需要 `ACCESS_LOCAL_NETWORK`，系统选择器只授权所选服务。

> [!WARNING]
> 共享目录重叠时按最严格的权限处理。手机端「移入回收站」只给目标打逻辑标签、不动原盘物理文件，需在电脑桌面端 `pane-desktop.exe` 的「回收站」页面或 `panectl trash` 确认后才移入 Windows 系统回收站（永不退回永久删除）。原协议 `files/recycle` 保持 `recycle_unavailable`。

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
| `pane-desktop` | 轻量 Windows 桌面端（系统托盘 + Edge WebView2 图形控制台 + 原生文件夹选择器），零黑框，支持与 `panectl` 共存。 |
| `paned` | 纯命令行服务端，在当前登录用户的会话中启动服务，按 Ctrl+C 停止。 |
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

- **已完成并通过双端自动化验证（P0–P4）。** 包含 Windows 轻量桌面端 `pane-desktop.exe`、代理/VPN 共存直连、Windows `StrCmpLogicalW` 自然排序、缩略图与胶片预览条、搜索/收藏/断点校验传输/目录整理、标签式软回收站与桌面系统回收站复核、多音轨/WebVTT/PGS 字幕切换、Codex App Server 与 Antigravity ACP 托管会话/审批/直连离线通知补收，以及 Sunshine 探测与官方 Moonlight 唤起。两端共享同一份 v1 测试向量。
- **待真机现场回归。** 以上配图为功能示意。新合入的 P2 文件操作、P3 复杂字幕与 P4 真实 Codex/Antigravity 模型回合均在离线/脚本化环境下通过回归，真机全流程仍建议按[真机清单](docs/p1/MANUAL-DEVICE-CHECKLIST.md)复核。
- **留待后续阶段（P5–P6）。** 跨公网 IPv6/IPv4 WebRTC 直连、合盖/锁屏深度远控与正式签名 Release 安装包在后续阶段展开。当前调试包使用本机调试签名。
