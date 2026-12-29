# Pane 自动开发任务清单（TASKS.md）

> 架构基线：[用手机访问和控制个人电脑.md](file:///D:/Agent/Agents-Shared/co-session/connect/用手机访问和控制个人电脑.md)（2026-12-27 审阅修订稿）
> 审阅整合：已结合 **Astra 对 Neon 两轮架构审查的复核结论**，作为 P0 → P1 工程落地与验收约束。

## 一、结合 Astra 审查的关键架构约束（全体 Worker 必须遵守）

| 编号 | 来源结论 | 强制工程要求 |
| --- | --- | --- |
| A1 | **采纳：每台设备独立配对密钥派生轮换信令频道**（Neon 复审 #1） | 双方基于每台设备独立的长期配对密钥（与设备身份密钥分离）派生短期轮换信令频道 ID；必须支持**时钟偏差容忍窗口**（如 `t-1 / t / t+1` 三个时间桶）；频道名不授予任何权限；撤权后该设备派生的频道与旧凭据必须立即失效并断开连接。 |
| A2 | **拒绝过强结论：保留严格直连“证据不足即暂停”**（修正 Neon 复审 #2） | **禁止**把 Android `!TRANSPORT_VPN` 或 Windows “非 Wintun 出口网卡”单独当作直连硬证明。保留 fail-closed 原则：结合网卡/路由、代理与重定向风险信号、ICE 最终选中候选对（拒绝 `relay`、不配 TURN、不开 UPnP/PCP）综合判定；证据不足即暂停传输并明确诊断提示，不提供默认跳过通道。 |
| A3 | **采纳一致性要求，不锁定旧实现：统一原片时间轴与系统播控**（修正 Neon 复审 #3） | 应用内控制与 `MediaSession` 系统播控必须共享**原片时间轴**，仅在跨窗口跳转时重建转码会话，切换画质后保持进度与跳转一致；优先评估官方推荐的 `ForwardingSimpleBasePlayer`（不强绑旧 `ForwardingPlayer`，也不把 PiP 进度条当作必然存在）。 |
| A4 | **保留 Windows 文件安全保守边界**（修正 Neon 复审对共享句柄的过度自信） | 持有只读共享句柄可降低风险，但**不足以单独证明**外部进程（如 FFmpeg）按路径重开后仍指向已授权对象（依微软 `CreateFileW` 共享与 `FILE_RENAME_INFORMATION` 规则）。检查与读写必须尽量复用同一已打开句柄；外部进程需读取时优先通过已验证句柄/管道传入，若必须按路径重开且无法保证对象身份与授权，**保守拒绝并停止**。 |
| A5 | **补齐高优遗漏：Android 17 (API 37+) 局域网访问权限**（Astra 新增） | 本机 Android SDK 已含 `android-37.0`。必须显式规划 targetSdk 策略与 Android 17+ 局域网权限状态机（申请、拒绝、运行时撤销、降级至系统设备选择器或手动引导与诊断），覆盖 mDNS 发现和直连局域网 IP 两条路径。 |
| A6 | **保持转码协议分离与非预填 HLS 兜底**（否定 Neon 初审瑕疵） | 原画直放使用自定义字节区间 `DataSource`；实时转码/仅转音频优先顺序分段 MP4（`fMP4`），兜底方案采用按会话 HLS，清单**只列已生成可立即下载的片段**（RFC 8216 §6.2.1），跳出窗口重建会话，严禁按 `ffprobe` 时长预填整部影片的虚拟清单。 |

## 二、Orca Orchestration 执行规范与安全闸门

- **执行模式**：严格按本文件顺序逐项执行，所有开发与审查均通过独立 Orca worker 完成（禁止用普通子代理替代）。
- **模型与推理等级**（按任务复杂度在 `high`–`ultra` 之间自选，常规开发/审查/复审优先 `high`–`xhigh`，高难并发或顽固回归按需升级 `max`/`ultra`）：
  - 开发 Worker：统一使用 `codex` / `gpt-6.3-astra`（按复杂度自选 `high`–`ultra`）。
  - 审查 Worker：使用 `codex / gpt-6.3-astra`（独立新 worker，按复杂度自选 `high`–`xhigh`）。
- **单任务闭环**：
  1. 在新子 worktree（`--worktree new-child`）启动开发 worker，完成实现、跑通指定验证命令并 `git commit`，汇报改动摘要与命令输出。
  2. 在**同一 worktree** 启动独立审查 worker，基于与 `master` 的 `git diff` 严格审查，只报真实缺陷并按 `Critical / Important / Minor` 分级，最终输出 `PASS` 或 `REJECT`。
  3. 若 `REJECT`（存在 `Critical` 或 `Important`）：用 `orchestration send` 发回原开发 worker 原地修复、重新验证并 commit，再复审；单分支最多返工 2 轮，超过 2 轮立即暂停汇报用户。
  4. 若 `PASS`：总控回到 `master` 执行 `git merge --no-ff`，在 `master` 上重新执行该任务验证命令确认全绿，勾选本清单对应项并提交，随后清理该 worktree，继续下一项。
- **安全闸门（触发立即暂停询问用户）**：
  - `git merge` 出现冲突且无法 100% 安全判定
  - 单分支返工超过 2 轮仍未通过
  - 需要安装/修改未授权系统工具链或敏感配置、删除重要数据、或 `git push` 到远程仓库

---

## 三、Phase 0（P0）：可行性验证底座与安全/协议基线

> 说明：本机当前已确认 `JDK 17.0.4`（`D:\Program Files\Java\jdk-17.0.4`）、`Android SDK`（`D:\Android\Sdk`，含 `android-35 / 36 / 37.0` 与 `build-tools 36.0.0`）、`RTX 3080 Laptop GPU`、`codex-cli 0.179.0`、`agy 1.6.1`。经用户授权，Go（1.24+）与 FFmpeg/FFprobe 便携安装至 `D:\Agent\Tools\go` 与 `D:\Agent\Tools\ffmpeg`（不改动全局系统 PATH），供 `T02` 及后续任务通过构建包装脚本或会话 PATH 使用。

- [x] **T01｜仓库底座、双端共享协议契约与 P0-01 环境依赖核验**（对应 P0-01，已合并 `7f021e4`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (high)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - 初始化仓库结构：`daemon/`、`android/`、`shared/protocol/`、`scripts/`、`docs/p0/`、`.gitignore`、`README.md`。
    - 在 `shared/protocol/` 沉淀机器可校验的 JSON Schema / 协议契约文档：
      - 消息封装与优先级车道（控制/取消/授权/审批 > 播放片段 > 后台大文件；RFC 8831 单条消息含应用头 `<= 16 KiB` 分片约束）
      - 配对、mTLS 身份绑定、每设备独立配对密钥轮换信令频道（含时钟偏差窗口与撤权语义，约束 A1）
      - 幂等请求契约（`idempotencyKey`、payload 摘要、TTL、待核对状态、审批版本绑定）
      - 文件浏览/区间读取/传输/回收/搜索契约，以及原画随机读 vs 实时转码（fMP4 + 非预填 HLS 兜底，约束 A6）契约
      - Agent 能力矩阵与带序号直连本地通知事件契约
    - 编写 `scripts/check-env.ps1`（只读探测本机 JDK、Android SDK 含 API 35/36/37、Go、FFmpeg/FFprobe、GPU/NVENC、ADB 设备、Codex/Antigravity CLI，支持 `-Json` 输出，脱敏且不改系统配置）和 `scripts/verify-t01.ps1`（校验仓库目录、所有协议 JSON 语法及必填字段、运行环境探测并核对报告一致性）。
    - 输出实测环境基线报告 `docs/p0/01-build-and-deps.md`，明确版本、来源、分发/许可注意事项、当前缺失项及可复现构建方案。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-t01.ps1`

- [x] **T02｜Windows Go 后台底座：DPAPI 密钥保护、局域网配对、轮换信令频道与 mTLS/HTTP2 认证**（对应 P0-02，已合并 `d8b0cbf`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (max)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - 初始化 `daemon/go.mod`（Go 1.24+，采用零 CGO 纯 Go SQLite 如 `modernc.org/sqlite` 保证 Windows 可复现构建）；SQLite **严禁明文存放私钥**。
    - `internal/crypto`：Windows DPAPI（`CryptProtectData` / `CryptUnprotectData`，当前用户范围）封装，分离管理长期设备身份密钥、每设备独立配对密钥与临时传输证书。
    - `internal/pairing`：离线局域网一次性短时邀请二维码载荷、双向私钥持有证明、SAS 核对码、电脑端确认门禁；邀请使用后或超时立即作废。
    - `internal/signaling`：落实约束 A1——基于每设备独立配对密钥派生短期轮换信令频道 ID，支持时钟偏差容忍窗口（`t-1 / t / t+1`）与限流，频道名不授予任何权限；实现不可信信令下的 WebRTC offer/answer/candidate 长期密钥验签（覆盖双方身份、角色、会话 ID、新鲜随机数、有效期、防重放缓存与全部 DTLS 证书指纹，RFC 8827 §5.1.1）。
    - `internal/transport/mtls`：局域网 mTLS + HTTP/2 服务端，握手阶段核验客户端证书与已配对公钥的绑定；身份校验通过前拒绝一切业务请求；实现**立即撤权**（踢下线、取消进行中请求与传输、拒绝旧凭据与派生频道重连）。
    - 输出 `docs/p0/02-pairing-and-revocation.md`（覆盖过期二维码、未知设备、签名/指纹不匹配、重放攻击、传输中撤权与时钟偏差测试结果）。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/crypto/... ./internal/pairing/... ./internal/signaling/... ./internal/transport/mtls/... ./internal/store/...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build ./..."`

- [x] **T02.5｜全面更名为 Pane（Go 模块、CLI、协议契约、域分离标识与文档全量同步）**（仓库已更名为 `DogeOne/Pane`，已合并 `f737bc3`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - Go 模块路径 `connect/daemon` → `pane/daemon`，所有内部 import 同步更新；入口目录 `daemon/cmd/connectd` → `daemon/cmd/paned`。
    - 协议契约 `shared/protocol/*.schema.json` 与 `shared/protocol/README.md`：`https://connect.invalid/protocol/v1/...` → `https://pane.invalid/protocol/v1/...`，标题/说明中的 `Connect` → `Pane`；同步更新 `scripts/verify-t01.ps1`。
    - 代码内所有产品域分离前缀（如 DPAPI purpose、签名/审批/频道域前缀、`connectd` 描述、测试常量与报告 `README.md` / `daemon/README.md` / `android/README.md` / `docs/p0/*`）统一改为 `Pane` / `pane` / `paned`（保留历史架构文档的真实原始路径引用不变）。
    - 全量回归 `scripts/verify-t01.ps1` 与全部 Go 测试、10 轮乱序测试及 `go build ./...`。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-t01.ps1; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; $env:Path='D:\Agent\Tools\go\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build ./..."`

- [x] **T03｜Windows 共享目录安全边界、受限句柄访问与可恢复回收站机制**（对应 P0-06，已合并 `1f1e2ac`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (max)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - `internal/files`：共享根注册与权限判定（整盘/指定目录、分操作授权；**共享范围重叠时取更严格权限**；移除共享后立即中止读取并屏蔽索引/收藏）。
    - 基于 Go 1.24+ `os.Root` 与 Windows 句柄检查（`CreateFileW`、`FILE_ID_INFO` / `BY_HANDLE_FILE_INFORMATION`、`GetFinalPathNameByHandleW`、重解析点属性）：
      - 核验共享根本身，逐级拒绝未经许可的重解析点（符号链接、目录联接、挂载点）。
      - 拒绝设备路径、保留设备名（`CON/NUL/AUX/PRN/COM1-9/LPT1-9`）和 NTFS 备用数据流（ADS）。
      - 按实际打开对象核对短文件名（8.3）；首版对**多硬链接文件（`nNumberOfLinks > 1`）**无法证明跨目录授权时保守拒绝。
      - 检查与读写复用同一已打开句柄防 TOCTOU；跨目录操作同验源/目标；跨卷移动先复制并校验再移除源文件。
      - **落实约束 A4**：为外部读取进程（FFmpeg/ffprobe）提供受控句柄/管道读取封装；不把“仅持有只读共享句柄”视为按路径重开的安全保证，无法保持对象身份与授权时保守拒绝。
    - `internal/recycle`：基于 Windows Shell `IFileOperation` + `FOFX_RECYCLEONDELETE` + `IFileOperationProgressSink`（`PreDeleteItem` 可取消、`PostDeleteItem` 核验结果），执行前检查回收可恢复性，无法保证可恢复（禁回收站、超配额、超长路径、移动盘等）时**执行前拒绝且严禁降级为永久删除**。
    - 在隔离临时测试目录内完成目录联接、硬链接、ADS、保留名、路径替换、只读目标、重叠共享及实际回收+还原核验测试，输出 `docs/p0/06-file-boundary-and-recycle.md`。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/files/... ./internal/recycle/..."`

- [x] **T04｜幂等操作账本、文件变化校验、优先级队列调度与严格直连核验器**（对应 P0-03、P0-04、P0-08，已合并 `f67d735`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (max)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - `internal/idempotency`（P0-08）：SQLite 事务型幂等账本，按 `(device_id, idempotency_key)` 唯一约束先登记再执行；支持 payload 摘要校验（同号不同内容返回冲突拒绝）、TTL 过期禁重放、崩溃后未落盘外部操作标为 `uncertain`（“结果待核对”，严禁盲目重发）；实现审批单次领取状态机（绑定 `agent_instance / session_id / turn_id / approval_id / version / expires_at`）。
    - `internal/transfer`：文件标识（卷序列号 + FileID + 长度 + mtime）变更检测、临时文件断点续传与分块哈希校验、完整校验后再原子提交、源文件替换时立即中止旧传输/播放；提供大目录搜索基线与权限复核过滤（含 FTS5 + `ReadDirectoryChangesW` 增量索引模块与中文/部分文件名测试）。
    - `internal/scheduler`（P0-04）：三级优先级调度器（控制/取消/授权/审批 > 播放片段 > 后台文件传输）、有界队列、RFC 8831 `<= 16 KiB` 分片（遵守协商更小上限）、`bufferedAmount` 高低水位背压与双向取消清理；附并发基准测试工具 `cmd/pane-bench`（对比局域网 HTTP/2 与 Pion WebRTC DataChannel 并发控制延迟与吞吐）。
    - `internal/netguard`（P0-03，落实约束 A2）：严格直连核验与换网暂停状态机——收集网卡、路由、代理环境变量/系统代理/WFP 重定向风险与 ICE 最终选中候选对（零 TURN、拒绝 `relay`、不启用 UPnP/PCP），**绝不单凭非 VPN/非 Wintun 网卡放行**，证据不足即暂停并输出脱敏诊断摘要（不记录完整路径、密钥、会话正文或信令原文）。
    - 输出 `docs/p0/03-direct-and-clash.md`、`docs/p0/04-playback-and-concurrency.md`、`docs/p0/08-idempotency-and-recovery.md`（区分自动化结果与需人工切换 Clash/异地网络的真机待测项）。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/idempotency/... ./internal/transfer/... ./internal/scheduler/... ./internal/netguard/...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build ./cmd/pane-bench"`

- [x] **T05｜媒体引擎：原画随机读接口、FFprobe/FFmpeg 实时转码会话与定位验证**（对应 P0-05，依赖 FFmpeg + FFprobe，已合并 `9c96b51`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (max)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - `internal/media`：
      - 原画随机读服务：基于 `T03` 已验证句柄按 `file_id + file_version + offset + length` 提供字节区间读取，支持文件尾读取、即时取消与文件版本变化熔断。
      - `ffprobe` 媒体探测与 `FFmpeg` 实时转码/仅转音频会话管理：遵循约束 A4（受控输入边界，拒绝不安全路径重开）与约束 A6（优先顺序 `fMP4` 初始化段 + 带原片时间戳媒体段；实现按会话 HLS 兜底，清单**仅列出已可下载片段**，跨窗口重建会话，禁止预填整片虚拟清单）。
      - 仅在画面兼容、带宽允许、无需烧录字幕且能对齐起点时拷贝视频只转音频；处理关键帧预滚偏差并在无法同步时降级完整转码；文本字幕独立提取供端侧渲染，位图字幕（PGS/VobSub）绝不当作文本转换。
      - 硬件 NVENC 自动探测与软件档位回退；单播放单活跃转码、整机默认并发上限 `1`；连续拖动仅处理最后一次有效定位，关闭/超时/断开/切画质后确认 `0` 进程与临时文件泄漏。
    - 自动化合成样片验证测试（长关键帧间隔、VFR、非零起始时间戳、多音轨、文本字幕；覆盖直跳最后 10%、连续拖动 3 次、切画质、进程回收），输出 `docs/p0/05-transcode-and-seek.md`。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/media/..."`

- [x] **T06｜Agent 适配器探测桩、直连事件序号账本与 Windows 电源生命周期守护**（对应 P0-07、P0-09、P0-10，已合并 `3b27776`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - `internal/agent`（P0-07）：定义统一 Agent 能力模型（8 项能力 + 5 档实测状态标记）与适配器接口；实现 **Codex** 适配器探测（核验 App Server、线程与 `expectedTurnId` 轮次绑定，禁止私改桌面私有数据库，禁止用新建任务冒充续聊）与 **Antigravity** 适配器探测（核验 Sidecar `agentapi`，明确区分 ACP 不加载桌面历史会话）；提供探测命令行 `cmd/pane-agent-probe`，基于本机 `codex-cli 0.179.0` 与 `agy 1.6.1` 如实产出 `docs/p0/07-agent-adapters.md`（无法确认目标的写操作默认禁用并提供官方入口元数据）。
    - `internal/events`（P0-09）：有期限的带单调序号事件存储、断线重连补取（`since_seq`）与去重、补收时重新核对审批权威状态（已处理/过期审批失效）；严禁接入第三方推送或通过信令通道转交通知。输出 `docs/p0/09-notifications.md`。
    - `internal/lifecycle`（P0-10）：在固定 OS 线程（`runtime.LockOSThread`）按需调用 `SetThreadExecutionState` 仅在活跃传输/播放/转码期间阻止空闲睡眠（不强制亮屏），空闲立即在同一线程释放；提供显示器/桌面可采集状态与电源策略诊断，输出 `docs/p0/10-lid-and-login.md`。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/agent/... ./internal/events/... ./internal/lifecycle/...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build ./cmd/pane-agent-probe"`

---

## 四、Phase 1（P1）：首个局域网试用版（Windows 守护进程 + Android 原生应用）

- [x] **T07｜Windows `paned` / `panectl` 局域网服务端完整集成与离线局域网端到端验证**（对应 P1 电脑端，已合并 `44476ff`；已知待办：250ms 仅时间戳 `os.Chtimes` 轮询窗口、M1 取消空闲下载 `Close` 计数清理、M2 同 ID 越权请求隔离）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - 整合 `T02`–`T06` 交付可执行程序 `daemon/cmd/paned` 与本地管理 CLI `daemon/cmd/panectl`：
      - 局域网 mDNS/DNS-SD 服务发布（仅发现元数据，无宽带断网可用）。
      - 配对管理（`panectl pair` 生成二维码与核对码并交互确认、`devices` 查看、`revoke` 立即撤权）。
      - 共享目录管理（`panectl share add/remove/list` 与权限位配置）。
      - mTLS + HTTP/2 业务 API：设备握手与诊断、共享列表、目录浏览与搜索、文件信息与原画字节区间流、转码会话启停、断点续播位置读写、带序号事件拉取。
    - 编写端到端离线局域网集成测试（配对 → 确认 → mTLS 建连 → 浏览共享目录 → 原画随机读与拖动 → 续播位置保存 → 撤权后立即断开并拒连）。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build -o ../build/paned.exe ./cmd/paned; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build -o ../build/panectl.exe ./cmd/panectl"`

- [x] **T08｜Android 工程底座（Pane / `dev.pane.app`）：Keystore 身份、指纹门禁、Android 17+ 局域网权限与严格直连守卫**（对应 P1 手机端底座，落实约束 A1/A2/A5，已合并 `1626677`；已知待办：Android 17 系统选择器首包到达前的极窄离线窗口，待真机实测）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - 初始化 Kotlin + Jetpack Compose + Gradle Android 工程（`android/`），提供 `scripts/build-android.ps1` 自动指向本机 `JDK 17.0.4`（`D:\Program Files\Java\jdk-17.0.4`）与 `D:\Android\Sdk`（不修改系统全局环境变量）。
    - 实现 Android Keystore 长期设备身份密钥与加密配对库（SQLite 不存明文私钥），实现与电脑端一致的每设备轮换信令频道派生与时钟偏差窗口（约束 A1）。
    - 实现 `BiometricPrompt` 本人验证门禁：打开应用默认指纹验证；删除文件/Agent 审批/进入远控执行前二次指纹确认（仅对当次目标生效，取消即中止）；降低安全保护级别前先验证本人。
    - **落实约束 A5（Android 17 / API 37+ 局域网权限）**：在 `AndroidManifest` 与权限控制器中完整支持 targetSdk 策略、Android 17+ 局域网访问权限申请/拒绝/撤销状态机、NSD/mDNS 发现与手动本地地址回退及清晰诊断提示。
    - **落实约束 A2（严格直连守卫）**：不申请 `VpnService` 权限；监听网络与 VPN 状态变化并先暂停发送，绝不把 `!TRANSPORT_VPN` 单独当成直连证明，证据不足保持暂停并提示。
    - 实现基于已配对公钥绑定的 mTLS + HTTP/2 客户端、Room 本地状态（配置、收藏、续播、幂等请求号、最后同步时间），配套完备 JVM 单元测试。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest assembleDebug`

- [x] **T09｜Android 局域网试用版核心闭环：扫码配对、目录浏览、Media3 原画随机播与统一时间轴**（对应 P1 手机端功能，落实约束 A3/A6，已合并 `4c86f96`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - Compose 页面与 ViewModel：
      - 扫码配对 / 手动输入邀请、核对码确认、撤权与重连处理、脱敏连接状态与诊断页（局域网 / 待核验暂停 / 离线与最后同步时间）。
      - 授权共享目录浏览、文件详情、空态/无权/断线降级提示（断线绝不自动跳转外部应用）。
    - **Media3 播放器**：
      - 自定义原画字节区间 `DataSource`（按 `fileId + version + offset + length` 取流，支持文件尾读取、拖动即时取消旧请求、源文件变化熔断提示）。
      - **落实约束 A3**：基于 `ForwardingSimpleBasePlayer` 思路构建统一原片时间轴与 `MediaSession` 播控封装，确保应用内进度条与系统播控统一原片时间轴、跨窗口才重建转码会话、切换画质后进度与跳转一致；支持断点续播、全屏/横竖屏、手势调亮度/音量/进度、0.5–3x 倍速、画中画入口（不假设 PiP 必带进度条）与锁屏后台声音（`mediaPlayback` 前台服务）。
    - 编写自定义 `DataSource`、统一时间轴与跳转窗口、续播持久化、断线/撤权状态机单元测试，并跑通 lint 与 Debug APK 构建。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

- [x] **T10｜双端协议联调回归、P0→P1 准入门禁核验与可复现产物打包**（对应 P0 汇总与 P1 交付门槛，已合并 `d7f3971`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (xhigh)`
  - **目标与交付物**：
    - 编写双端契约回归测试（Go 与 Kotlin 共用测试向量验证轮换信令频道派生、签名载荷、幂等摘要、原画区间协议一致性）与 `scripts/verify-all.ps1` 一键全量回归脚本。
    - 构建可复现交付产物（`build/paned.exe`、`build/panectl.exe`、`build/pane-debug.apk` 及 SHA-256 校验清单）。
    - 汇总 `docs/p0/SUMMARY.md`（P0 十项自动验证结果 + 准入门禁核对）与 `docs/p1/MANUAL-DEVICE-CHECKLIST.md`（真机实测清单：Android 实机、断宽带局域网、Android 17 局域网权限、Clash 开关切换、异地公网 IPv6/IPv4 直连、RTX 3080 实片转码、Codex/Antigravity 桌面实测、合盖与锁屏远控）。
    - 按 `ccch1mneyyy/dsh-TUI/README_ZH.md` 标准编写双语根文档 `README.md` 与 `README_ZH.md` 及 `docs/README.md`：顶部居中导航、暗/亮自适应 `<picture>` Hero 与核心特性配图（置于 `docs/assets/readme/`）、统一配色 `flat-square` 徽章、通俗易懂的快速开始与安全提示、结构化文档导航表与如实的实测限制说明。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1`

### P1 体验打磨（用户追加）

- [x] **T11｜Android 端全面中文化与双语资源化（跟随系统语言自动切换中文/英文）**（已合并 `8a157f7`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (high)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 在 `android/app/src/main/res/values/strings.xml`（英文）与 `android/app/src/main/res/values-zh-rCN/strings.xml`（自然地道的简体中文）抽离全部用户可见文案，覆盖指纹锁屏与生物识别弹窗、连接状态徽章与诊断、Android 17 局域网权限引导、扫码/手动配对与 6 位核对码界面、共享目录与文件浏览、撤权与轮换身份确认弹窗、Media3 播放器控制/画质/手势/画中画提示。
    - 严禁修改底层协议字段、HTTP 头、错误枚举语义或安全边界；保留并新增中文 locale（`zh-CN`）下的 Robolectric UI/资源回归测试，确保 `testDebugUnitTest lintDebug assembleDebug` 全绿。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

- [x] **T12｜Windows 轻量桌面端 `pane-desktop.exe`（系统托盘 + Edge WebView2 图形控制台 + 原生文件夹选择器）**（已合并 `3e094c9`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 新增 `daemon/internal/desktop` 与 `daemon/cmd/pane-desktop`（零 CGO `CGO_ENABLED=0`，无终端黑框 `-ldflags="-H=windowsgui"`），单程序内托管 `paned` 服务，同时完全兼容现有 `paned.exe` 与 `panectl.exe` CLI。
    - 原生 Windows 系统托盘（`Shell_NotifyIconW` 图标、悬停状态、右键菜单：打开面板/配对新手机/退出 Pane；关闭主窗最小化到托盘不断播）。
    - 基于 Windows 11 自带 Edge WebView2 运行时构建本地独立桌面窗口（进程内绑定/受保护本地桥接，不向局域网暴露任何控制台端口），提供简洁现代的中/英双语界面（默认跟随系统语言，支持一键切换中文/English）：
      - 服务运行总览（局域网 IP、44771/44772 端口、mDNS 状态、活跃连接/电源防休眠状态、脱敏直连诊断）；
      - 共享目录管理（调用原生 Windows `IFileOpenDialog` 文件夹选择器挑选目录、可视化勾选浏览/搜索/信息/预览/下载/上传/整理权限开关、移除共享）；
      - 图形配对中心（一键生成高清矢量二维码 + `pane://pair?...` 链接、收到手机连接后自动弹窗显示 6 位核对码并由用户鼠标点击「确认配对 / 拒绝」——严禁自动跳过核对码）；
      - 已配对设备管理（查看已配对/已撤权手机、一键立即撤权）。
    - 补齐 `daemon/internal/desktop` 单元测试，验证零 CGO 构建、无终端窗口运行逻辑与优雅退出零泄漏。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/desktop/... ./cmd/pane-desktop/...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build -ldflags='-H=windowsgui' -o ../build/pane-desktop.exe ./cmd/pane-desktop"`

- [x] **T13｜电脑端 Windows 资源管理器自然排序 + 安全受控缩略图与胶片预览条接口**（已合并 `32ed493`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 在 `daemon/internal/files` 实现与 Windows 资源管理器一致的目录排序：文件夹永远优先，默认调用 `shlwapi.dll!StrCmpLogicalW` 自然排序（`第2集` 排在 `第10集` 前），支持 `POST /v1/files/browse?sortBy=name|modified|size|type&sortOrder=asc|desc`（不破坏 v1 `files.schema.json` 请求体），先全目录排序再分页、且只对返回页签发 `FileID`。
    - 在 `daemon/internal/media` 与 `daemon/internal/server` 新增两个安全受控辅助接口（严格走 `OpenVerifiedReader(..., Preview, &version)` 与权限/版本核验，绝不向 FFmpeg 暴露原始路径，并发与播放槽位隔离，带受控内存 LRU 缓存）：
      - `POST /v1/media/thumbnail`：返回图片/视频 JPEG 缩略图及视频 `durationMs`（视频跳过片头黑帧抽代表帧，图片支持自动旋转缩放）。
      - `POST /v1/media/filmstrip`：利用 Range 快速 seek 抽取 4–40 帧拼成轻量 JPEG 胶片雪碧图及每帧时间戳，供手机端 iOS 相册式底部拖动预览进度条使用。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./internal/files/... ./internal/media/... ./internal/server/..."`

- [x] **T14｜手机端类 Windows/MaterialFiles 文件浏览器（记忆滚动位置、排序、缩略图/网格、图片预览）+ iOS 相册式胶片拖动视频播放器**（已合并 `40412b7`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 重构文件浏览器（借鉴 Windows 资源管理器、`files-community/Files` 与 `zhanghai/MaterialFiles`）：
      - 完整记忆每层路径的滚动位置与已加载快照，从视频播放器、图片预览或子文件夹返回时精确还原原位不跳顶；
      - 顶部提供排序切换（名称/修改日期/大小/类型 + 升/降序，默认匹配 Windows 自然排序并持久记住）、列表/网格双视图切换、可点击自动滚动面包屑与右侧快速滚动条；
      - 屏幕可见项按需并发拉取并内存缓存视频/图片缩略图（视频带时长角标，退出/撤权清空、不写入系统相册），点击图片进入全屏缩放/左右滑切大图预览器。
    - 重构视频播放器（模仿 iOS 相册视频播放器体验）：
      - 底部替换粗糙滑块为连续胶片帧缩略图进度条（Filmstrip Scrubber），按住左右拖动实时在指尖上方弹出当前帧高清预览窗与精准时间戳，带触觉反馈，松手即丝滑跳转；
      - 渐变通透控件、清晰矢量图标、3.5s 自动隐藏、双击左右 ±10s/中间暂停、长按 2× 临时倍速、锁屏防误触、静音/倍速/画质/旋转/画中画；完整简体中文/英文双语资源。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

---

## 五、后续阶段路线图（P2–P6，按用户确认优先级推进）

### P2 完整文件管理（含标签式软回收站）

- [x] **T15｜电脑端标签式软回收站 + 桌面端回收站复核清理与 `panectl trash`**（已合并 `a0e2f34`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 在 `daemon/internal/store` 新增 `trash_tags` 表（随共享移除级联清理），保留原盘物理文件不动；在 `daemon/internal/server` 新增手机端 mTLS 接口 `POST /v1/trash/tag`、`GET /v1/trash/list`、`POST /v1/trash/restore`，并在 `files/browse` 与 `files/search` 自动过滤已打标条目（保持既有 v1 `files.schema.json` 与 `files/recycle` 返回 `recycle_unavailable` 完全兼容）。
    - 在 `daemon/internal/desktop` 开放 `recycle` 共享权限开关（标记回收·桌面端复核），新增本地管理路由 `/trash/list`、`/trash/restore`、`/trash/recycle-os`（校验路径位于共享根内且无符号链接逃逸后调用 Windows 原生 `IFileOperation` 移入系统回收站，绝不永久删除），并在 `pane-desktop.exe` 桌面界面新增中/英双语「回收站」页面与 `panectl trash` 命令。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./internal/store/... ./internal/server/... ./internal/desktop/... ./cmd/panectl/..."`

- [x] **T16｜手机端 P2 完整文件管理（搜索、收藏、上传/下载进度与断点校验、新建/重命名/复制/移动、生物识别确认软回收站）**（已合并 `0085d33`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 接入全目录/当前目录搜索（`/v1/files/search` 分页）、本地 Room 收藏夹（`FavoriteEntity`）、单/多文件上传（`OpenDocument` 流式 SHA-256 + `upload/start|chunk|commit` + 进度与取消）、文件下载（`download/chunk|finish` + 整文件 SHA-256 校验写入系统下载目录）、文件夹与文件整理（新建文件夹/重命名/复制/移动，带幂等绑定与目标目录选择器）。
    - 接入标签式软回收站：删除项需经 `AuthGate` 强生物识别确认后调用 `/v1/trash/tag`（原盘文件保留），并在手机端提供「共享目录 / 收藏 / 回收站」视图支持一键还原；全部新文案完整覆盖中/英双语资源。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

### P3 视频播放深度打磨（多音轨、字幕与画质切换）

- [x] **T17｜双端多音轨与字幕轨道切换（WebVTT 软字幕渲染 + PGS 位图字幕烧录 + 原画/自动画质切换）**（已合并 `fe18788`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 电脑端：在 `/v1/media/probe` 轨道中返回语言与字幕类型（`language`、`subtitleKind`），新增 `POST /v1/media/subtitle` 调用 `Peer.Text` 安全输出 WebVTT 文本字幕（继续走已验证句柄）。
    - 手机端：在 iOS 相册风格播放器底部接入 **音轨** 与 **字幕** 选择菜单及 `自动/原画/1080p/720p/480p` 画质切换；文本字幕（SRT/ASS/WebVTT）以原片时间轴叠加渲染（不强制转码），PGS/DVD/DVB 位图字幕自动切换转码并保留精确进度烧录呈现，双语资源完整覆盖。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1`

### P4 Agent 中心与远控入口（Codex App Server + Antigravity ACP + 直连通知 + Sunshine/Moonlight）

- [x] **T18｜电脑端 Agent 中心桥接（Codex App Server / Antigravity ACP 会话、审批、发消息、中断、直连通知推送与 Sunshine 状态探测）**（已合并 `98843b8`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 在 `daemon/internal/agent` 与 `daemon/internal/server` 新增面向真实本地 CLI 协议的托管会话桥接（`codex app-server --stdio` 与 `agy acp --stdio`，无黑框，退出时零进程残留），支持创建会话、查看消息流、发送后续消息、中断当前轮次、单胜者幂等审批决定并自动写入 `daemon/internal/events` 直连通知账本；同时只读探测本地 Sunshine 远控服务状态与已有 CLI 会话列表。
    - 在 `pane-desktop.exe` 总览增加 Agent 活跃会话与 Sunshine 状态摘要。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./internal/agent/... ./internal/events/... ./internal/server/... ./internal/desktop/..."`

- [x] **T19｜手机端完整 Agent 中心（会话/消息/发指令/中断、生物识别确认审批卡片、直连离线通知补收与 Sunshine/Moonlight 远控入口）**（已合并 `6a0d14e`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 在已连接电脑视图新增 **智能体 / Agents** 与 **远程桌面 / Remote** 入口：实时查看 Codex / Antigravity 会话与消息流、新建会话、发消息、中断任务、经 `AuthGate` 强生物识别确认后批准或拒绝审批卡片；
    - 接入 `/v1/events/catch-up`（基于 Room `SyncCursorEntity` 持久化游标，支持断线重连补收与去重、过期审批自动过滤）；提供 Sunshine/Moonlight 状态与一键唤起入口；双语资源全覆盖。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

### P4.5 体验精修（用户反馈 + 独立 UX 评审）

- [x] **T20｜电脑端原地修改共享目录权限（桌面端 + `panectl`）与 APK 真实应用图标缩略图提取**（已合并 `c940276`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 在 `daemon/internal/store`、`files`、`server`、`desktop` 与 `panectl` 新增 `/share/update` 原地修改已添加共享目录权限（保留软回收站标签与续播进度，立刻推进权限 epoch 生效），并在 `pane-desktop.exe` 每张共享卡片提供中/英双语「编辑权限」交互。
    - 在 `daemon/internal/media` 扩展 `/v1/media/thumbnail` 支持通过已验证句柄安全读取 `.apk` 内嵌图标（纯 Go `archive/zip`，严禁路径直读，若仅含自适应矢量图标则干净返回 422 由手机端回退安卓安装包矢量图标）。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./internal/store/... ./internal/files/... ./internal/media/... ./internal/server/... ./internal/desktop/... ./cmd/panectl/..."`

- [x] **T21｜手机端全格式文件图标、长按面包屑完整路径弹窗、全套零下载直开/APK流式直装、后台传输队列与记忆连通地址**（已合并 `36dc18f`，含 `AndroidPathMonitor` 防误报修复）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 设计全格式多色矢量文件图标（APK 绿标并优先拉取真实 App 图标、TXT/MD 笔记本、PDF/Word/Excel/PPT、压缩包、音频、代码等），以及 **长按顶部面包屑路径栏弹出独立悬浮窗**（完整不截断展示所有层级路径、点击直达任意级、复制路径、点弹窗外关闭）。
    - 实现全套零下载直开/无感直装：TXT/MD/JSON/代码内存阅读（自动 UTF-8/GBK 防乱码）、PDF 原生 `PdfRenderer` 阅读（退出即删私有缓存）、DOCX/XLSX 纯内存轻阅读 + 复杂文档 `FileProvider` 临时移交系统 WPS/Office（退出清理，不进 Downloads）、APK 经 `PackageInstaller.Session` 流式直装（不留 Downloads 垃圾文件）、音频在线流式播放（Media3 + 锁屏控制）。
    - 独立后台传输队列（按返回/切后台不中断，带系统进度通知与失败项一键重试）；保存最近成功连通的 IP/端口、置顶最近电脑、提供「解锁后自动连接」开关与连接失败快捷查找/改地址；同步修复 `AndroidPathMonitor` 在蜂窝/VPN 信号波动或 Wi-Fi RSSI 微调时的误报断连。双语资源全覆盖，零新增外部依赖。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

### P5 类 Orca Agent 工作台（本机 Orca 桥接 + 原生直连持久化/SSE + 类 Orca 手机端 UI）

- [x] **T22｜电脑端 Agent 引擎升级：本机 Orca CLI 桥接、原生会话 SQLite 持久化与 Codex 续聊、SSE 实时流及桌面端对话面板**（已合并 `552e701`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 新增 `daemon/internal/agent/orca_windows.go` 只读/受控桥接本机官方 `orca` CLI（自动探测 `ORCA_CLI_COMMAND` / 安装目录 / `PATH`，零弹窗、无黑框、未运行时优雅降级 `orcaAvailable: false`）：列出 Orca Worktrees、已安装 Agent 与模型/思考深度目录、全部实时 Orca 会话与结构化记录、幂等续发消息（支持 `--now` 与 `--retry-request`）及在指定 Worktree 下静默拉起新会话（`--surface chat`，不抢焦点）。
    - 升级 Pane 原生直连引擎：去掉 Codex `ephemeral: true`，落地 SQLite 会话/消息持久化（重启不丢、支持 Codex `thread/resume` 续聊）、支持选择工作区/模型/思考深度/权限模式（`on-request` / `workspace-write` / `read-only`）、结构化消息块（`text` / `thinking` / `tool` / `diff` / `system`）、新增 `GET /v1/agents/stream`（HTTP/2 SSE 实时推流）与工作区/目录/模型元数据接口。
    - 升级 `pane-desktop.exe` 桌面端 Agent 标签页：展示统一的工作区与实时会话（Orca + 直连），支持查看实时记录与本地确认/拒绝审批。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./internal/agent/... ./internal/events/... ./internal/server/... ./internal/desktop/..."`

- [x] **T23｜手机端类 Orca Agent 工作台 UI：工作区分组、Markdown/代码块复制、折叠工具与 Diff 卡片、SSE 实时流、排队追问与底栏新建**（已合并 `220468a`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 借鉴并优化 Orca 安卓端交互逻辑重构 `AgentCenter` 与 `AgentSessionScreen`：顶部状态/来源筛选条（全部/进行中/待处理/Orca/直连）、按项目/Worktree 分组的可折叠工作区卡片（带分支、模型、活跃态、最后回复预览）、顶部紧凑会话头（点开看完整路径与元数据）。
    - 纯 Compose 实现结构化时间线（零新增 Gradle 依赖）：原生 Markdown 渲染与可横滑一键复制代码块、可折叠思考/工具调用卡片（运行/成功/失败态与耗时/输出展开）、红绿行级 Diff 视图、流内强生物识别审批卡片与回底按钮；接入 `GET /v1/agents/stream` SSE 实时流（断线平滑回退轮询）。
    - 底部输入栏支持运行中排队发送下一条（Queue / 插队 `--now` / 取消排队 / 一键打断）；新建会话改用可视化 `ModalBottomSheet`（一键切换 Orca 本机 / Pane 直连，点选 Worktree 或共享目录，动态选 Agent / 模型 / 思考强度 / 权限档位并记住偏好，告别手打 Windows 路径）。双语资源全覆盖。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

### P6 外网直连（IPv6 / 公网 IPv4 / DDNS / 组网双通道自动切换）

- [x] **T24｜电脑端外网直连引擎（opt-in WAN mTLS 校验、公网 IPv6/组网地址自动探测、自定义 DDNS/端口配置、`panectl wan` 与桌面端外网面板）**（已合并 `24eb9d7`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 配对端口（`44772`）保持严格仅局域网访问；业务 mTLS 端口（`44771`）新增显式开启（默认关闭）的外网直连策略（持久化于 `host.db`），支持三类经双向 TLS 1.3 公钥指纹验证的远程路径：**原生公网 IPv6 直连（`ipv6_direct`）**、**公网 IPv4 / 端口映射直连（`ipv4_direct`）**、以及独立开关控制的**私有组网直连（`overlay_direct`，如 Tailscale / ZeroTier / WireGuard）**。
    - 自动探测本机物理网卡的全局公网 IPv6 地址与组网 IP、支持配置自定义外网地址/DDNS（`host:port`），在认证后的 `/v1/diagnostics` 附带 `remoteAccess` 供手机端在家连通时自动记忆最新外网地址；提供 Windows 防火墙入站检测与一键复制放行命令（只读探测、绝不静默提权）。
    - 在 `pane-desktop.exe` 新增中/英双语「外网直连 / Remote」设置区（开启开关、组网开关、自定义 DDNS/地址、探测到的 IPv6/组网地址一键复制、防火墙状态提示）与 `panectl wan status|enable|disable|set` 命令。零新增 Go 依赖。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./internal/netguard/... ./internal/store/... ./internal/server/... ./internal/admin/... ./internal/desktop/... ./cmd/panectl/..."`

- [x] **T25｜手机端外网直连与双通道无缝切换（自动学习 PC 外网地址、LAN→WAN 自动回退、5G/外网 Wi-Fi 直连守卫、自定义 DDNS 与路径诊断标识）**（已合并 `6a26895`）

- [x] **T26｜手机端首页 UI 精修、实用安全策略、播放器标题跑马灯、居中滚动胶片进度条与完整文件夹操作菜单**（已合并 `c7aade9`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 重构手机端首页（`Computers` / 入口页）视觉与信息层级：精简顶栏（`Pane` 标识 + 紧凑通道徽章 + 右上角「配对 `+`」与「设置 `⚙`」按钮，去掉顶部冗余同步时间与大段技术提示）；已配对电脑卡片置顶为核心首屏（电脑图标、状态/外网就绪徽章、一键连接主按钮、`⋮` 溢出菜单收纳外网地址与撤权），已连接时置顶显示快捷「进入文件与影音」卡片；「查找局域网电脑 / 手动输入地址」折叠收纳在电脑列表下方，空态提供居中欢迎引导卡片。
    - 优化手机端安全策略默认体验并在「设置」`ModalBottomSheet` 中提供直观开关：
      - **默认允许截屏**（移除启动强制 `FLAG_SECURE`），提供「防截屏保护」开关按需实时切换（开启前校验设备是否具备强生物识别，避免无硬件自锁）；
      - **默认关闭启动应用锁**（打开或切回前台直进首页，不再每次强弹指纹；同时在设置中可选 `关闭 / 5 分钟 / 30 分钟 / 每次离开` 应用锁，并美化开启后的居中锁屏页），保留业务 mTLS 公钥固定与敏感操作验证能力；
      - 将「自动连接」与「轮换本机密钥」收纳进设置底栏。
    - **播放器体验增强**：视频与音频播放器长文件名启用 Compose 原生 `basicMarquee()` 平滑循环滚动；新增**居中固定指针 + 按时长比例拉宽的右向左滚动胶片时间轴模式**（支持自然拖动、悬浮预览与一键切换持久化，切后台返回自动重载胶片帧）。
    - **完整文件夹操作菜单**：点击文件夹 `⋮` 提供打开、收藏、在此文件夹内搜索、重命名、移动到...（自动禁用移入自身及子目录）、复制名称、复制路径、属性详情与移入回收站。双语资源全覆盖，零新增外部依赖与 Room 架构变更。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

- [x] **T27｜电脑端安全原子目录重命名与同卷移动（配合手机端完整文件夹操作）**（已合并 `829c3dd`）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 在 `daemon/internal/files/mutate_windows.go` 与 `daemon/internal/server/files_windows.go` 安全开放同卷原子目录 `rename` 与 `move`（复用已验证目录句柄的内核重命名，严禁目录 `copy` 与跨卷目录 `move`；强制拒绝移入自身/子目录、包含重叠子共享根或受保护 `DataDir` 的目录、以及包含待复核软回收站标签子项的目录）。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./internal/files/... ./internal/server/..."`

### P7 连接与常驻补强、自适应预览与瘦身、P6.5 极端外网兜底与 v1.0 Release 正式打包

- [x] **T28｜电脑端 Windows mDNS 5353 复用广播修复与设置内可选开机托盘自启（默认关闭）**（已在 `f4a8ac0` 合并 `7ff2273` 并完成独立评审 PASS）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 修复 `daemon/internal/discovery` 在 Windows 上与系统 `dnscache` 争用 UDP `5353` 静默失败的问题（改用 `SO_REUSEADDR` 绑定 + `ipv4`/`ipv6` `JoinGroup` 广播，并监听本机物理网卡 DHCP IP 变化自动刷新广播地址，真实开机可观测到 UDP 5353 监听与响应）。
    - 在 `pane-desktop.exe` 新增 `--minimized` 启动参数（直接静默驻留系统托盘不弹主窗），并在桌面端设置区增加**「随 Windows 登录静默托盘自启 / Start minimized in tray on Windows sign-in」开关（严格默认关闭，绝不自动写入注册表；用户手动开启后写入 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`，关闭即移除）**。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./internal/discovery/... ./internal/netguard/... ./internal/desktop/... ./internal/server/... ./cmd/pane-desktop/..."`

- [x] **T29｜手机端换 DHCP IP 自动 mDNS 无感重连与电脑卡片直接修改局域网地址**（已在 `03f5d0f` 合并 `df0dbde` 并完成独立复审 PASS）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - Wi-Fi 下连接记住的旧局域网 IP 失败时，自动执行约 2.5 秒后台 mDNS 扫描，按精确 `hostId` + `fingerprintPrefix` 匹配到同一台电脑的新 DHCP IP 后直接静默重连并更新记忆地址（若仍未找到再按既有逻辑回退外网或报错）。
    - 在首页已配对电脑卡片的 `⋮` 菜单新增**「修改局域网地址 / Edit LAN address」**弹窗（支持直接填写 `IP` 或 `IP:端口` 保存并立即连接），同时保留底部「局域网发现与手动地址」卡片。双语全覆盖，零新增外部依赖。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

- [x] **T30｜电脑端自适应两级预览雪碧图（按时长自动调间隔 + 分段窗口加密）与彻底移除 Agent 模块（保留 Sunshine 远程桌面探测）**（已在 `c1308a8` 合并 `8cb4604` 并完成 Neon 交叉独立复审 PASS）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `codex / gpt-6.3-astra (high)` / `antigravity / gemini-4-neon (high)`
  - **目标与交付物**：
    - 升级 `daemon/internal/media` 的 `/v1/media/filmstrip`：支持按视频时长自动选择全局帧数（上限放宽至 `120` 帧，短片 1–2 秒/张、中长片自适应）与可选 `startMs`/`endMs` 分段窗口高密抽帧（5–10 秒/张），优化关键帧快抽与并发、扩展雪碧图分块 LRU 缓存，保证 10 cols 布局与 `maxPayload` 安全余量。
    - 彻底移除电脑端 Agent 运行时、`/v1/agents/*` 路由、`cmd/pane-agent-probe` 及桌面端智能体中心面板；将纯 Sunshine 状态检测抽离为独立轻量包 `daemon/internal/remotedesktop` 并暴露 `GET /v1/remote-desktop`，保留既有 `internal/events` 与 v1 协议向量测试 100% 通过。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./..."`

- [x] **T31｜手机端两级自适应居中滚动预览条、切后台自动无感重连修复与彻底移除 Agent 模块（保留 Moonlight 远程桌面快捷入口）**（已在 `d03c51c` 合并 `7e5800f` 并完成 2 轮 Astra 交叉审查与全量回归 PASS）
  - **Worker 配置**：Dev `antigravity / gemini-4-neon (high)` ｜ Review `codex / gpt-6.3-astra (high)`
  - **目标与交付物**：
    - 手机端播放器接入自适应全局雪碧图（省略硬编码帧数由电脑端按时长自动决定，1 帧对齐 1 格消除连续重复），并在长视频居中滚动/拖拽时后台按需拉取当前时间段对应的 `startMs`/`endMs` 高密分块（5–10 秒/张、带有限内存 LRU 缓存、防抖取消与退后台清理），平滑替换可见缩略图与悬浮预览。
    - 根治切后台频繁断线与退回首页痛点：切回前台自动清理被安卓省电/冻结的空闲僵尸 HTTP/2 连接池（支持幂等只读请求安全原地重连一次），非撤权/非证书变更的后台 `OFFLINE / CONNECTION_LOST` 记住当前电脑与浏览目录并在回前台时自动原地重连恢复，同时在浏览页离线态提供直接「重新连接 / Reconnect」按钮。
    - 彻底移除手机端 Agent 标签页、工作台界面、模型、SSE/事件轮询与冗余字符串；保留并提升 Moonlight/Sunshine 快捷入口至已连接电脑顶部操作栏弹窗（对接 `GET /v1/remote-desktop`），零新增依赖、零 Room 架构改动、双语全覆盖。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`

- [x] **T32｜P6.5 电脑端与自托管轻量信令服务 `pane-signal` + A1 动态寻址 & Pion WebRTC P2P 打洞桥接**（已在 `1b46715` 合并 `d9798c9` 并完成 Neon 交叉独立复审 PASS）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `antigravity / gemini-4-neon (high)`
  - **目标与交付物**：
    - 新增零依赖单二进制自托管信令服务 `daemon/cmd/pane-signal`（零数据库、严格包大小/速率限制、TTL 过期、盲转 A1 轮换频道签名载荷）与自托管部署文档 `docs/p6/SIGNALING-SELF-HOST.md`。
    - 电脑端 `paned` / `pane-desktop.exe` 接入信令 URL 配置、RFC 5389 STUN 公网地址/NAT 类型探测、AES-256-GCM + Ed25519 签名 A1 轮换频道动态地址发布（零 DDNS 自动同步最新 IPv6/STUN IPv4），以及基于已有 `pion/webrtc/v4` + `internal/signaling` + `internal/scheduler` 的零 TURN 纯 P2P DataChannel 业务桥接（严格 `netguard.Guard` 拒绝 `relay`）。

- [x] **T33｜P6.5 手机端接入 `pane-signal` A1 动态寻址、STUN/NAT 诊断与手机开 VPN 时物理网卡直连外网修复**（已在 `2963174` 合并 `e1d7550` 并完成 Neon/Astra 交叉复审 PASS）
  - **Worker 配置**：Dev `antigravity / gemini-4-neon (high)` + `codex / gpt-6.3-astra (high)` ｜ Review `codex / gpt-6.3-astra (high)` / `antigravity / gemini-4-neon (high)`
  - **目标与交付物**：
    - 修复手机同时开着代理/VPN 时外网直连被本地 `collectRemote()` 误判为「无法验证直连」的问题：非组网外网模式自动从 `allNetworks` 选择底层物理 5G/Wi-Fi 网卡并通过 `bindSocket` 直连绕过代理（与局域网模式保持一致的代理/VPN 共存体验），并在被拦截时给出清晰的中文/英文诊断提示。
    - 同步保存电脑 `/v1/diagnostics` 下发或手动配置的 `pane-signal` URL 与 STUN 服务器列表；外网直连失败时自动通过 A1 轮换频道（`epochSeconds = 300`）拉取并解密验签电脑最新 `endpoint_announce`（AES-256-GCM `Box` + Ed25519 签名 + 防重放，逐字节匹配 `TestBoxVector`），动态刷新 IPv6/IPv4 并静默重试连接，展示 NAT 类型与信令状态。零新增外部依赖、零 Room 架构改动。

- [x] **T34｜v1.0 Release 正式打包体系（Android R8 压缩签名 Release APK + Windows 便携发布包与统一版本号）**（已在 `4aa3647` 合并 `c1b2e6c` 并完成 Neon 交叉独立评审与开箱即用复测 PASS）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (high)` ｜ Review `antigravity / gemini-4-neon (high)`
  - **目标与交付物**：
    - 配置 Android `release` buildType（`isMinifyEnabled = true`、`isShrinkResources = true`、`proguard-rules.pro`、本地 keystore 签名与 ABI 裁剪支持），显著缩小 APK 体积并跑通 Release 验签。
    - 统一注入 `1.0.0` 版本号元数据（含 Windows PE 文件版本与产品信息以降低安全软件误报），新增 `scripts/build-release.ps1` 一键产出 `build/release/`（Windows 便携包 + Android Release APK + `SHA256SUMS.txt`），同步更新 `README.md` 与 `README_ZH.md`。

### v1.1 原生低延迟远程桌面控制（免装 Sunshine/Moonlight）

- [x] **T35｜v1.1 电脑端原生低延迟远程桌面引擎（DXGI/GDI 采集 + NVENC/x264 推流 + Win32 键鼠与双向剪贴板回控）**（已在 `5b5916c` 合并 `7468116` 并完成 Neon 交叉独立复审 PASS）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `antigravity / gemini-4-neon (high)`
  - **目标与交付物**：
    - 在 `daemon/internal/store` 与桌面端设置、`panectl remote-control` 中新增**默认关闭**的「允许远程控制本机桌面」显式开关（含输入/剪贴板细粒度权限与一键急停当前会话）。
    - 扩展 `daemon/internal/remotedesktop`：Win32 多显示器物理分辨率枚举、FFmpeg `ddagrab`（DXGI）→ `gdigrab` 自动回退采集与 `h264_nvenc`（`-tune ull -zerolatency 1`）→ `libx264` 低延迟 Annex-B H.264 推流（Job Object 托管、退出/撤权/禁用毫秒级终止）、Win32 `SendInput` 绝对/相对鼠标、滚轮、组合键与 Unicode 文本输入（退出自动释放全部按住的修饰键防止卡键）、以及 `CF_UNICODETEXT` 双向剪贴板同步。
    - 在配对 mTLS 业务服务暴露 `POST /v1/remote-desktop/session`、`GET /v1/remote-desktop/stream`（帧头封装低延迟 H.264 二进制流）、`POST /v1/remote-desktop/input`、`GET/POST /v1/remote-desktop/clipboard`、`POST /v1/remote-desktop/stop`，并向后兼容扩展 `GET /v1/remote-desktop` 返回本机能力与显示器列表。零新增 Go 依赖，默认单测严格 `127.0.0.1` 回环零防火墙弹窗。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;D:\Agent\Tools\ffmpeg\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 ./internal/remotedesktop/... ./internal/store/... ./internal/server/... ./internal/desktop/... ./cmd/panectl/..."`

- [x] **T36｜v1.1 手机端原生 MediaCodec 硬解远程控制与 CrossDesk 风格触控交互**（已在 `2075911` 合并 `40710f5` 并完成 Neon 交叉独立复审 PASS）
  - **Worker 配置**：Dev `codex / gpt-6.3-astra (xhigh)` ｜ Review `antigravity / gemini-4-neon (high)`
  - **目标与交付物**：
    - 零新增 Gradle 依赖、零 Room 架构改动：实现帧封装 Annex-B H.264 流解析器与 Android 原生 `MediaCodec`（`video/avc` 低延迟硬件解码）+ `SurfaceView` 全屏远程桌面播放器，支持旋转/后台安全暂停与重连。
    - 借鉴 CrossDesk 移动端交互：提供**直点模式 / 触控板模式**一键切换、双指缩放（`1x–3x`）与平移、长按右键、双指滚轮、悬浮控制栏（清晰度 `720p/1080p` 与 `30/60fps` 切换、多显示器切换、一键拉取/推送剪贴板、软键盘中英文输入）以及底部快捷键条（`Esc`/`Tab`/粘滞 `Ctrl`/`Alt`/`Shift`/`Win`/`Ctrl+C`/`Ctrl+V`/`Ctrl+Z`/`Alt+Tab`/`Del`/方向键）。
    - 在现有顶部栏 `RemoteDesktopSheet` 保留 Moonlight/Sunshine 入口的同时置顶 Pane 原生远程桌面入口（强生物识别鉴权），三套语言资源零缺漏。
  - **验证命令**：
    - `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug`
