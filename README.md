<p align="center">
  <strong>简体中文</strong> · <a href="README_EN.md">English</a> · <a href="docs/README.md">文档索引</a> · <a href="https://github.com/DogeOne/Pane/releases">下载发布包</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/hero-zh-dark.svg">
    <img src="docs/assets/readme/hero-zh-light.svg" alt="Pane · 在同一局域网里用安卓手机看 Windows 电脑上的电影" width="100%">
  </picture>
</p>

<p align="center">
  <img alt="Pane v1.4.0" src="https://img.shields.io/badge/Pane-v1.4.0-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Windows Go 1.27" src="https://img.shields.io/badge/Windows-Go%201.27-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Android API 28+" src="https://img.shields.io/badge/Android-API%2028%2B-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Player Media3" src="https://img.shields.io/badge/Player-Media3-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Protocol v1" src="https://img.shields.io/badge/Protocol-v1-006b59?style=flat-square&color=006b59&labelColor=172d29">
</p>

**Pane v1.4.0** 让你在安卓手机上浏览 Windows 共享目录、阅读文档、播放影音，并可按需低延迟远程控制本机桌面与收听电脑音频。在局域网内配对一次（支持电脑确认后断网中断的幂等配对恢复，无需轮换全部设备密钥），即可直接访问电脑上的文件，无需先把整份文件传到手机。

- **手机上的资源管理器。** 按 Windows 自然顺序浏览，支持搜索（服务端直达路径解析）、收藏、多选批量下载/移动/软回收，以及文件夹原子重命名与移动。上传提交中断后可通过「核对结果」与服务端幂等账本核验防重复副本。多色图标区分文件类型，还能从已编译的 APK 中提取应用图标。长按面包屑弹出完整路径。移入软回收站后可恢复，只有在电脑上按精确文件版本确认后才会移入系统回收站。
- **零下载直开与相册保存分享。** 支持 TXT、Markdown（MD，含 GBK 编码）、PDF（后台返回自动无缝重建预览）、DOCX 和 XLSX；图片浏览器支持直接保存或安全分享当前照片；可将 APK 流式送入安卓安装器，在线播放原始音频，也可在后台传输队列中单独重试失败任务。
- **视频播放与音频连播。** 共享页顶部提供「继续观看」进度条一键续播；长视频优先加载 24 帧快速首屏胶片条并限定解码内存上限，两级自适应胶片条始终将当前帧居中；自动发现同目录外挂字幕（`.srt` / `.ass` / `.ssa` / `.vtt`，含 GBK/GB18030 与 UTF-16 中文编码服务端转 WebVTT），支持适应 / 裁剪铺满 / 拉伸填充画面模式、WebVTT 字幕字号与背景调节、连续 ±10 秒即时快进快退、无感预热续租与断网本地进度保留、多音轨与 PGS 字幕烧录；音频播放器支持同目录自动连播队列（上一首/下一首），音视频均支持定时关闭（15/30/60 分钟或播完当前）。
- **自动恢复连接、局域网秒自愈与直连 P2P UDP 打洞。** Windows 与其他 mDNS 服务共用 5353 端口，休眠唤醒或 DHCP 换 IP 后自动刷新广播；即使路由器/5G CPE 拦截 mDNS 组播，安卓端也可在物理 Wi-Fi 下按距离优先执行 **Pinned-TLS `/24` 单播自动寻址**（强制核验 Ed25519 SPKI 指纹）秒级找回新 IP。外网支持公网 IPv6、公网 IPv4 / DDNS、私有组网（Tailscale / WireGuard），以及基于 **WebRTC `pane-h2` DataChannel 的全功能直连 P2P UDP 打洞**（STUN 零 TURN 中继、RFC 8827 DTLS 指纹校验 + 内层 TLS 1.3 mTLS HTTP/2，文件、影音播放与远程桌面音视频均自动兜底走通），双端内置可操作的中英文网络与 NAT 诊断。
- **零 VPS 免费无服务器信令。** 可选的 [自托管 `pane-signal` 零知识信令服务](docs/p6/SIGNALING-SELF-HOST.md)通过 A1 加密动态会合与签名信令让已配对设备追踪变动地址并完成 P2P 协商，支持中继重启 `Pane-Relay-Boot` 游标自愈与跨 5 分钟窗口边界轮转。桌面端提供推荐 STUN 一键填入与「检测网络」按钮，支持直接使用 [Cloudflare Workers](deploy/cloudflare-worker/) 或 [Deno Deploy](deploy/deno-deploy/) 的免费额度两分钟部署，无需购买 VPS。
- **原生低延迟远程桌面与系统音频（默认关闭）。** 在电脑端手动开启后（含独立的键鼠/剪贴板/系统音频细粒度开关、桌面端/托盘/`panectl remote-control` 无阻塞急停、按键长按保活租约自动释放，以及 `displayId` 显示器拓扑指纹绑定），Windows 优先通过 DXGI `ddagrab` GPU 直通与 `h264_nvenc` / `h264_qsv` / `h264_amf`（自动回退 `gdigrab` 与 `libx264`）推送零花屏关键帧 H.264 画面，并可选通过纯 Go Windows WASAPI Loopback 免虚拟声卡直推 48 kHz 立体声 AAC-LC 电脑音频；安卓端经强生物识别验证后以 `MediaCodec` 与 `AudioTrack` 低延迟解码播放，支持工具栏一键静音、直点 / 带可视准星与当前显示器锚定的触控板双模式、前台短时保活、IME 草稿发送 / 发送+回车、双指缩放平移、粘滞快捷键条、实时码率帧率状态胶囊及双向剪贴板同步，同时保留 Moonlight / Sunshine 快捷入口。
- **应用内校验更新与安全恢复。** Windows 与安卓端均内置 GitHub Releases 检查更新（默认手动检查，可按需开启自动检查，支持系统代理），严格核验 `SHA256SUMS.txt` 与可执行版本后才启动安装。安装程序按清单保护用户自备文件与硬链接；若某共享目录离线或被替换，服务端按安全闭环暂停监听，可通过桌面端恢复卡片或 `panectl share repair` 离线核对并处理。
- **独立安全选项。** 安卓端的应用锁（App Lock）和截屏保护可分别开启，默认均关闭。

## 快速开始

### 下载安装

在 [GitHub Releases](https://github.com/DogeOne/Pane/releases) 选择所需文件。

- **Windows 完整版（推荐首次安装）** · 运行 `Pane-Setup-v1.4.0-windows-amd64-full.exe` 离线安装，已内置 FFmpeg 和 FFprobe。
- **Windows 精简版** · 运行 `Pane-Setup-v1.4.0-windows-amd64.exe`，下载体积更小。如果缺少 FFmpeg，可勾选通过 winget 联网自动安装。
- **Windows 便携版** · 解压 `pane-windows-amd64-v1.4.0.zip`，双击 `Pane.exe`。
- **安卓客户端** · 在手机上安装 `pane-v1.4.0-release.apk`。
- **Linux 信令服务** · 仅[自托管信令](docs/p6/SIGNALING-SELF-HOST.md)时需要 `pane-signal-linux-amd64-v1.4.0`。

两种安装版都可创建桌面和开始菜单快捷方式，支持升级和从 Windows 设置卸载。精简版或便携版用户如需视频转码与远程桌面，也可运行 `winget install Gyan.FFmpeg`，或将 `ffmpeg.exe` 和 `ffprobe.exe` 放入 Pane 目录下的 `ffmpeg\bin`。已下载安装的用户可直接跳到第 2 步。

静默安装默认跳过 winget。传入 `--install-ffmpeg` 可启用自动安装，传入 `--no-ffmpeg` 可明确跳过 winget。完整版始终包含这两个工具。

**1 · 从源码构建（可选）**

在仓库根目录打开 Windows PowerShell 5.1。参考环境为 Go 1.27.5、FFmpeg 与 FFprobe 9.1、JDK 17 和 Android SDK 37（Build Tools 36.0.0）。首次构建请联网运行开发验证，缓存依赖。

```powershell
# 开发验证与调试包
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1

# 离线打包 v1.4.0，生成或复用本地签名密钥
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-release.ps1 -GenerateLocalKeystore
```

开发验证会在 `build/` 下生成 Windows 程序和 `pane-debug.apk`。发布脚本先执行 Go vet、Go 测试、Android 单元测试和 lint，再打包两种 Windows 安装程序、四个带版本信息的 Windows 程序、Linux amd64 信令服务和经 R8 精简的 APK。产物默认位于 `build/release/`，可用 `-OutputDir` 指定其他目录。

| 发布文件 | 使用方式 |
| --- | --- |
| `Pane-Setup-v1.4.0-windows-amd64-full.exe` | 离线完整版，内置 FFmpeg 和 FFprobe，推荐首次安装。 |
| `Pane-Setup-v1.4.0-windows-amd64.exe` | 精简版，可选通过 winget 自动安装 FFmpeg。 |
| `pane-windows-amd64-v1.4.0.zip` | 解压到固定目录，运行 `Pane.exe` 或命令行工具。 |
| `pane-v1.4.0-release.apk` | 安装到安卓手机。后续覆盖升级需使用同一签名密钥。 |
| `pane-signal-linux-amd64-v1.4.0` | 可选的 Linux 信令服务，详见[自托管指南](docs/p6/SIGNALING-SELF-HOST.md)。 |
| `SHA256SUMS.txt` | 用 `Get-FileHash` 逐项核对。清单还记录文件大小、工具版本和 Git 提交。 |

**发布签名。** 优先使用整组环境变量 `PANE_KEYSTORE_PATH`、`PANE_KEYSTORE_PASSWORD`、`PANE_KEY_ALIAS` 和 `PANE_KEY_PASSWORD`。也可在 Git 忽略的 `android/keystore.properties` 中设置 `storeFile`、`storePassword`、`keyAlias` 和 `keyPassword`。相对路径以 `android/` 为起点，配置不完整时构建会报错。

两种配置都没有时，`-GenerateLocalKeystore` 会在 `build/release-signing/` 生成或复用 PKCS12 密钥及明文密码文件。清理 `build/` 前请妥善备份两者，切勿随发布包分发。无签名配置且省略此参数时生成 `pane-v1.4.0-release-unsigned.apk`，需要签名后才能安装。

发布脚本支持 `PANE_GO_BIN`、`PANE_FFMPEG_BIN`、`JAVA_HOME` 和 `ANDROID_HOME` 或 `ANDROID_SDK_ROOT`，也会查找 `PATH` 和参考环境的工具目录。仅在完成验证后使用 `-SkipTests`。下文示例采用开发构建路径，使用发布包时请换成解压目录。

**2 · 方式 A：直接双击启动 Windows 桌面端（推荐）**

让电脑和手机接入同一私有局域网，无需关闭电脑的 Clash / 浏览器系统代理或手机的日常代理与私人 DNS。

1. 从开始菜单启动 Pane，或双击便携版的 `Pane.exe`。开发构建请运行 `.\build\pane-desktop.exe`。
2. 在桌面窗口（自带中/英文切换）点击**「添加共享」**，用原生文件夹选择器选定视频目录并勾选权限（仅看片建议只勾浏览、信息、预览）。
3. 点击**「生成配对二维码」**（自动排除虚拟/VPN 网卡并填入本机物理局域网 IP），手机打开 Pane（自动简体中文）→ **配对电脑** → **扫描二维码** → **验证邀请**。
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
> 电脑端可正常保持 Clash（系统代理或开启局域网直连的 TUN）运行，手机端也可保持日常代理与系统默认「私人 DNS」开启：手机端将局域网 Socket 直接绑定到物理 Wi-Fi/以太网网卡，电脑端继续核验物理硬件网卡、同网段直连路由、内核 Winsock 四元组以及双向 TLS 1.3 公钥指纹。局域网模式下若流量落入虚拟/VPN 网卡、跨网段或强制门户，仍会自动暂停保护。<br>
> 局域网内默认不信任发现广播，请妥善保管配对邀请；可随时在桌面端或 `panectl revoke DEVICE_ID` 立即撤权。Android 17（API 37）上常规发现和手动 IP 需要 `ACCESS_LOCAL_NETWORK`，系统选择器只授权所选服务。

> [!WARNING]
> 共享目录重叠时按最严格的权限处理。手机端「移入回收站」只给目标打逻辑标签、不动原盘物理文件，需在电脑桌面端 Pane 的「回收站」页面或 `panectl trash` 确认后才移入 Windows 系统回收站（永不退回永久删除）。原协议 `files/recycle` 保持 `recycle_unavailable`。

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

打包后的程序从 `.\build\` 运行。最后一条命令在 `daemon/` 下执行，需将 Go 加入当前终端的 PATH，并设置 `CGO_ENABLED=0`。

| 命令 | 用途 |
| --- | --- |
| `pane-desktop` | 轻量 Windows 桌面端（系统托盘 + Edge WebView2 图形控制台 + 原生文件夹选择器），零黑框，支持与 `panectl` 共存。 |
| `paned` | 纯命令行服务端，在当前登录用户的会话中启动服务，按 Ctrl+C 停止。 |
| `panectl` | 本机管理。用 `status` 看状态、`share list`/`share repair` 管共享、`pair` 配对、`devices` 查设备、`revoke DEVICE_ID` 撤权、`wan` 配外网、`remote-control` 管远程桌面、`update` 检查/安装更新。 |
| `scripts/verify-all.ps1` | 检查环境与协议，测试并打包两端，核验 APK，生成 `build/SHA256SUMS.txt`。 |
| `scripts/build-android.ps1` | 默认跑单元测试并构建调试包，可追加 Gradle 任务名。 |
| `scripts/check-env.ps1 -Json` | 输出脱敏的工具版本与可用性，不修改系统配置。 |
| `pane-signal` | 可选加密信令服务。四个程序均支持 `--version` 和 `--help`。 |
| `go run ./cmd/pane-bench -duration 5s` | 用本机回环模拟并发流量，对比 HTTP/2 与 Pion DataChannel。 |

## 文档导航

| 主题 | 指南 |
| --- | --- |
| 上手 | [文档索引](docs/README.md) · [Windows 服务端](daemon/README.md) · [Android 客户端](android/README.md) |
| 协议 | [传输规则与六份 Schema](shared/protocol/README.md) · [Go ↔ Kotlin 共用向量](shared/vectors/v1-interop.json) |
