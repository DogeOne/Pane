(() => {
  'use strict';
  const $ = id => document.getElementById(id);
  const all = selector => document.querySelectorAll(selector);
  const bridge = window.chrome.webview;
  const key = document.currentScript.nonce;
  let sequence = 0;
  const calls = new Map();
  const utf8 = new TextEncoder();
  function send(method, args = {}, id = ++sequence) {
    const message = {key, id, method, ...args};
    if (utf8.encode(JSON.stringify(message)).byteLength > 64 * 1024) throw 'bridgeTooLarge';
    bridge.postMessage(message);
  }
  function call(method, args) {
    return new Promise((resolve, reject) => {
      if (calls.size >= 64) return reject('bridgeBusy');
      const id = ++sequence;
      const timeout = ['pick', 'recycleTrash', 'update.install'].includes(method) ? 120000 : 20000;
      const timer = setTimeout(() => {
        if (calls.delete(id)) reject('bridgeTimeout');
      }, timeout);
      calls.set(id, {resolve, reject, timer});
      try { send(method, args, id); }
      catch (err) {
        clearTimeout(timer);
        calls.delete(id);
        reject(err === 'bridgeTooLarge' ? err : 'adminFailed');
      }
    });
  }
  bridge.addEventListener('message', ({data}) => {
    if (data.event === 'pair') {
      navigate('pair');
      return poll();
    }
    const pending = calls.get(data.id);
    if (!pending) return;
    calls.delete(data.id);
    clearTimeout(pending.timer);
    if (data.error) pending.reject(data.error);
    else pending.resolve(data.value);
  });

  const labels = {
    bridgeTooLarge:['请求超过 64 KiB。请减少所选项目或缩短输入后重试。','Request exceeds 64 KiB. Select fewer items or shorten the input and try again.'],
    bridgeBusy:['请求过多，请稍后重试。','Too many requests. Try again shortly.'],
    bridgeTimeout:['操作超时，请检查当前状态后重试。','Request timed out. Check the current state before retrying.'],
    serviceAddress:['局域网服务地址','LAN service address'],
    copyBusiness:['复制局域网服务地址','Copy LAN service address'],
    mediaTools:['媒体工具','Media tools'], recheck:['重新检测','Recheck'],
    encoders:['H.264 编码器','H.264 encoders'],
    toolReady:['就绪','Ready'], toolMissing:['未找到','Missing'], toolFailed:['运行失败','Failed'],
    mediaHelp:['请安装完整版，或将 ffmpeg.exe 和 ffprobe.exe 放在 Pane 的 ffmpeg\\bin 目录下，然后重新检测。','Install the Full edition or place ffmpeg.exe and ffprobe.exe in the ffmpeg\\bin folder under Pane, then recheck.'],
    mediaOverride:['请检查 --ffmpeg-dir 指定的目录中是否有可运行的 ffmpeg.exe 和 ffprobe.exe，然后重新检测。','Check that ffmpeg.exe and ffprobe.exe run in the directory set by --ffmpeg-dir, then recheck.'],
    softwareUpdate:['软件更新','Software updates'],
    checkUpdate:['检查更新','Check for updates'],
    installUpdate:['下载并安装更新','Download & Install'],
    current:['已是最新版本。','Pane is up to date.'],
    available:['发现新版本','Update available'],
    downloading:['正在下载并验证','Downloading and verifying'],
    launched:['安装程序已启动。','Setup has started.'],
    portableSetup:['将打开安装向导。','The setup wizard will open.'],
    silentSetup:['安装完成后 Pane 将自动重启。','Pane will restart after installation.'],
    checkFailed:['无法检查更新。请稍后重试。','Could not check for updates. Try again later.'],
    downloadFailed:['下载失败。请重新检查更新。','Download failed. Check for updates again.'],
    verificationFailed:['未能验证安装包，已取消安装。','Verification failed. Installation was canceled.'],
    launchFailed:['无法启动安装程序。','Could not start setup.'],
    general:['常规设置','General'],
    autostart:['随 Windows 登录静默托盘自启','Start minimized in tray on Windows sign-in'],
    autostartHelp:['默认关闭；开启后开机直接后台常驻托盘，不弹出主窗口','Off by default; runs quietly in the tray without opening a window'],
    autostartFailed:['无法访问 Windows 启动设置。','Could not access Windows startup settings.'],
    remoteEnabled:['允许远程控制本机桌面','Allow remote desktop control'],
    remoteHelp:['默认关闭。开启后，已配对的手机可以查看本机屏幕。关闭会立即结束当前会话。','Off by default. Paired phones can see your screen when enabled. Turning this off ends the current session.'],
    remoteInput:['允许键盘和鼠标输入','Allow keyboard and mouse input'],
    remoteClipboard:['允许双向同步剪贴板文本','Allow two-way clipboard text sharing'],
    remoteAudio:['允许共享系统音频（默认关闭）','Share system audio (off by default)'],
    remoteActive:['远程控制中','Remote session active'],
    remoteStop:['停止远程控制','Stop remote control'],
    wan:['外网直连','Remote Access'],
    wanEnable:['开启外网直连 (仅已配对设备 mTLS)','Enable remote direct access (paired devices only)'],
    wanSecurity:['配对仍需连接同一局域网。关闭后会立即断开所有外网连接。','Pairing still requires the same LAN. Turning this off disconnects all remote devices immediately.'],
    wanMesh:['允许私有组网直连 (Tailscale / WireGuard)','Allow private overlay mesh (Tailscale / WireGuard)'],
    wanCustom:['自定义外网地址 / DDNS (可选)','Custom remote address or DDNS (optional)'],
    wanSignal:['自托管信令服务 HTTPS 地址（可选，留空关闭）','Self-hosted signaling HTTPS URL (leave blank to disable)'],
    wanSTUN:['STUN 服务器（可选，最多 4 个，用逗号分隔）','STUN servers (optional, up to four, comma-separated)'],
    wanFillSTUN:['填入推荐 STUN','Fill recommended STUN'],
    wanConsent:['填入后请核对并保存。仅开启外网直连时，已保存的 STUN 服务器才会收到探测请求并看到你的公网 IP。','Review and save the addresses. Only when Remote Access is on can saved STUN servers receive probes and see your public IP.'],
    wanGuide:['如何免费自托管信令？','How can I host signaling for free?'],
    wanDeploy:['按 deploy/cloudflare-worker/（Cloudflare Workers）或 deploy/deno-deploy/（Deno Deploy）的说明，在免费额度内部署自己的 pane-signal 零知识信令服务，无需 VPS。将服务的 HTTPS 地址填入上方并保存。','Use the free allowance on Cloudflare Workers (deploy/cloudflare-worker/) or Deno Deploy (deploy/deno-deploy/) to host your own zero-knowledge pane-signal relay without a VPS. Enter its HTTPS origin above and save.'],
    wanPrivacy:['信令服务短暂保存密文，可见连接元数据。文件和音视频始终由设备直传。Deno Deploy 计划于 2027 年 4 月停止服务。','The relay briefly holds ciphertext and sees connection metadata. Files and media go directly between devices. Deno Deploy is scheduled to shut down in April 2027.'],
    wanDiagnosis:['网络诊断','Network diagnosis'], wanProbe:['检测网络','Test network'], wanProbing:['检测中…','Testing…'],
    wanLAN:['局域网地址','LAN addresses'], wanRelay:['信令服务','Signaling relay'],
    wanSavedOnly:['仅检测已保存的设置。要测试修改，请先保存。','The test uses saved settings. Save your changes to test them.'],
    wanLastProbe:['上次检测','Last test'], wanObserved:['观测公网 IPv4','Observed public IPv4'],
    wanIPv6Ready:['公网 IPv6 就绪','Global IPv6 ready'], wanIPv6Missing:['未检测到公网 IPv6','No global IPv6 detected'],
    wanReady:['P2P 打洞就绪','P2P hole punching ready'], wanNotReady:['P2P 未就绪','P2P not ready'],
    signalOff:['信令已关闭','Signaling off'], signalOK:['信令正常','Signaling reachable'],
    signalWaiting:['暂无配对设备，可检测信令','No paired devices yet. Test the relay to check it.'], signalFailed:['信令无法连通','Signaling unreachable'],
    invalidSignal:['请输入 HTTPS 信令地址和有效的 STUN 主机及端口。','Enter an HTTPS origin and valid STUN hosts with ports.'],
    natUnknown:['未检测','Undetermined'], natCone:['锥型 NAT（支持 P2P 打洞）','Cone NAT (supports P2P hole punching)'], natSymmetric:['对称型 NAT（建议 Tailscale 等组网）','Symmetric NAT (try a mesh such as Tailscale)'], natV6:['IPv6 直连','Direct IPv6'],
    wanAddresses:['外网地址','Remote addresses'], wanSaved:['已保存外网直连设置','Remote access settings saved'],
    wanSync:['手机在局域网连上一次后会自动记住这些地址。','Phone learns these addresses automatically on next LAN sync.'],
    wanDisabled:['外网直连已关闭','Remote access is off'], wanEmpty:['未检测到外网地址。可填写公网 IPv4 或 DDNS 和端口。','No remote addresses detected. Enter a public IPv4 address or DDNS name with a port.'],
    custom:['自定义','Custom'], overlay:['私有组网','Overlay'],
    invalidEndpoint:['请输入域名或 IP 地址和端口，例如 home.example.com:44771 或 [240e::1]:44771。','Enter a host and port, such as home.example.com:44771 or [240e::1]:44771.'],
    firewall:['Windows 防火墙','Windows Firewall'], allowed:['已放行','Allowed'], ruleMissing:['未检测到放行规则','No allow rule detected'],
    firewallHelp:['Pane 仅读取本机规则。如需放行，可复制以下命令并在管理员 PowerShell 中运行。','Pane only reads local rules. To add an allow rule, copy this command and run it in PowerShell as administrator.'],
    home:['概览','Overview'], pair:['扫码配对','Pair Phone'], shares:['共享目录','Shared Folders'], devices:['已配对设备','Paired Devices'],
    local:['本机管理','Local controls'], tray:['关闭窗口后，Pane 会继续在系统托盘中运行。','Closing this window keeps Pane running in the system tray.'],
    checking:['正在检查','Checking'], online:['服务运行中','Host running'], unavailable:['暂时不可用','Unavailable'],
    manual:['手机手动配对地址','Manual pairing address'], copy:['复制','Copy'], copied:['已复制','Copied'], copyFailed:['复制失败，请手动复制。','Select the text and copy it manually.'],
    network:['局域网连接','Local network'], lan:['本机地址','LAN addresses'], ports:['业务 / 配对端口','Service / Pairing'], connections:['活跃连接','Active connections'],
    host:['主机状态','Host status'], desktop:['桌面','Desktop'], operable:['可用','Ready'], locked:['不可操作','Not interactive'],
    yes:['可用','Available'], no:['不可用','Unavailable'], on:['已开启','On'], off:['未开启','Off'], leases:['个活动请求','active leases'],
    loopback:['本机回环','Loopback'], idle:['等待连接','Idle'], paused:['直连未验证','Unverified'], direct:['已验证直连','Direct verified'],
    noLAN:['未检测到私有地址','No private address'], pin:['主机指纹','Host fingerprint'], full:['复制完整指纹','Copy full fingerprint'],
    sameNetwork:['让手机和电脑连接同一局域网','Connect both devices to the same LAN'],
    steps:['生成二维码后，在手机上打开 Pane 扫码。随后请在两台设备上核对 6 位核对码。','Generate a code and scan it with Pane on your phone. Then compare the six digits on both devices.'],
    hint:['配对地址（可选，默认自动检测）','Pairing address (optional, detected automatically)'],
    generate:['生成配对二维码','Generate QR Code'], scanNow:['用手机上的 Pane 扫码','Scan with Pane on your phone'],
    scanHelp:['此二维码只能使用一次。扫码后，请等待手机完成身份验证。','This code works once. Wait for the phone to verify its identity after scanning.'],
    private:['请勿分享二维码或配对链接。','Keep the code and pairing link private.'],
    copyURI:['复制配对链接','Copy pairing link'], remaining:['剩余时间','Time left'], cancel:['取消','Cancel'],
    verify:['核对两台设备的 6 位核对码','Compare the six digits'], match:['仅当手机显示相同的核对码，且设备 ID 正确时，才确认配对。','Confirm only if the code on your phone matches and you recognize the device ID.'],
    approve:['确认配对','Confirm Pairing'], reject:['拒绝','Reject'], succeeded:['配对成功','Phone paired'], rejected:['已拒绝配对','Pairing rejected'],
    expired:['二维码已过期，请重新生成。','This code expired. Generate a new one.'], error:['配对已中断，请重试。','Pairing interrupted. Try again.'],
    shareID:['共享 ID','Share ID'], path:['本地文件夹','Local folder'], pick:['选择文件夹','Pick Folder'], add:['添加共享','Add Share'],
    recovery:['启动修复','Startup recovery'], servicePaused:['共享服务尚未启动','Sharing is offline'],
    repairHelp:['为保护共享权限，Pane 已暂停启动。请重新连接原驱动器或恢复原文件夹，再重试启动。若不再使用此共享，请核对下方路径和权限风险后移除。','Pane paused startup to protect your sharing permissions. Reconnect the original drive or restore the original folder, then retry. To retire a share, review its path and any access warning first.'],
    startupFailed:['启动失败。请检查专用数据目录和监听端口，再重试。','Startup failed. Check the private data folder and listening ports, then retry.'],
    repairFailed:['无法安全移除共享。请关闭其他实例，重试启动后重新核对。','Could not safely forget this share. Close any other instance and retry startup to review it again.'],
    retryStartup:['重试启动','Retry startup'], forgetUnavailable:['移除失效共享','Forget unavailable share'],
    forgetUnavailableDetail:['这将移除该共享的权限限制、回收标签和播放记录。电脑上的文件会保留。Pane 将重新验证所有共享。','This removes the share’s restrictions, trash tags and playback history. Files stay on this PC. Pane will recheck all shares.'],
    root_missing:['找不到原文件夹或驱动器','Original folder or drive missing'],
    root_replaced:['该路径指向其他文件夹或驱动器','A different folder or drive is at this path'],
    root_access_denied:['无法访问原文件夹','Access denied to the original folder'],
    root_invalid_root:['该路径不再是有效的本地共享目录','This path is no longer a valid local share root'],
    parentWarning:['移除后，手机可能通过以下上级共享访问此路径','Forgetting this share may expose its path through the following parent share'],
    editPermissions:['编辑权限','Edit permissions'], save:['保存','Save'], updated:['已保存共享权限','Share permissions saved'],
    permissions:['允许手机执行的操作','Phone permissions'], browse:['浏览','Browse'], stat:['信息','Info'], preview:['预览','Preview'],
    search:['搜索','Search'], download:['下载','Download'], upload:['上传','Upload'], organize:['整理','Organize'], recycle:['标记回收（桌面端复核）','Tag for trash (PC review)'],
    trash:['回收站','Trash'], emptyTrash:['没有待复核的项目','No items to review'],
    trashHelp:['手机标记的项目仍在原位置。还原后，手机可重新看到它们。只有在这台电脑上确认后，才会移入 Windows 回收站。','Tagged items stay in place. Restore makes them visible on phones again. Moving them to the Windows Recycle Bin requires confirmation on this PC.'],
    file:['文件','File'], directory:['文件夹','Folder'], taggedAt:['标记时间','Tagged'], bytes:['字节','bytes'],
    present:['原文件存在','Original present'], changed:['原文件已修改','Original modified'], missing:['原文件已不存在','Original missing'],
    restoreTrash:['还原','Restore'], restored:['已还原，手机可重新浏览此项目。','Restored. Phones can browse this item again.'],
    pruneTrash:['清理失效标签','Prune missing'], pruned:['已清理失效标签','Missing tags pruned'],
    recycleOne:['移入系统回收站','Move to Recycle Bin'], recycleAll:['全部移入系统回收站','Move all to Recycle Bin'],
    reviewStale:['文件或标签已更改。请刷新并重新复核后再试。','The file or tag changed. Refresh and review it again before retrying.'],
    modifiedAt:['修改时间','Modified'],
    reviewDetail:['将移入已复核的文件版本及文件夹内的所有内容。标记为不存在的项目只清理标签，已变更的项目需要重新复核。','Windows will move the reviewed version and all folder contents to the Recycle Bin. Items marked missing lose their tags. Changed items need a new review.'],
    reviewCount:['待复核项目','Items to review'], modifiedCount:['已修改','Modified'], recycled:['已移入系统回收站','Moved to Recycle Bin'],
    failed:['未能移动，已保留标签','Could not move, tags kept'], working:['正在处理…','Working…'],
    overlap:['目录重叠时，重叠部分按最严格的权限执行。','Overlapping folders use the strictest permissions.'],
    emptyShares:['尚未共享任何目录','No shared folders yet'], emptyDevices:['尚未配对手机','No phones paired yet'],
    remove:['移除','Remove'], removeDetail:['手机将立即失去此共享的访问权限。电脑上的文件会保留。','Phones will lose access to this share. Files on this PC will stay in place.'],
    active:['已配对','Paired'], revoked:['已撤权','Revoked'], revoke:['立即撤权','Revoke Now'],
    revokeDetail:['此手机将立即断开连接。再次配对需要新的设备身份。','This phone will disconnect immediately. Pairing again requires a new device identity.'],
    pairedAt:['配对时间','Paired'], added:['已添加共享目录','Share added'], removed:['已移除共享','Share removed'],
    invalidID:['共享 ID 只能包含 1 到 128 个英文字母、数字、下划线或短横线。','Use 1–128 letters (A–Z), digits, underscores or hyphens for the share ID.'],
    invalidRoot:['请选择可访问的本地目录。专用数据目录、链接和网络路径不可共享。','Choose an accessible local folder outside private data. Links and network paths are blocked.'],
    invalidPermissions:['请至少选择一项标记回收以外的权限。','Select at least one permission besides tagging for trash.'], duplicateID:['共享 ID 已存在，请换一个。','This share ID already exists. Choose another.'],
    pairFailed:['无法创建或确认配对，请重新生成二维码。','Pairing failed. Generate a new QR code.'],
    stalePair:['核对码已失效，请重试。','That comparison is no longer valid. Try again.'],
    invalidHint:['请输入私有 IP 地址和端口，或留空自动检测。','Enter a private IP address and port or leave blank for automatic detection.'],
    pickerFailed:['无法打开文件夹选择器，请直接输入路径。','Could not open the folder picker. Enter a path instead.'],
    adminFailed:['本机操作失败，请检查服务状态后重试。','Local operation failed. Check the host and try again.']
  };
  let lang = document.documentElement.lang;
  const t = name => (labels[name] || labels.adminFailed)[lang === 'en' ? 1 : 0];
  const set = (id, text) => { $(id).textContent = text; };
  const permissions = ['browse','stat','preview','search','download','upload','organize','recycle'];
  function node(tag, text, className) {
    const el = document.createElement(tag);
    if (text != null) el.textContent = text;
    if (className) el.className = className;
    return el;
  }
  for (const field of ['permissions','editPermissions']) {
    permissions.forEach((name, i) => {
      const label = node('label'), box = node('input'), caption = node('span');
      caption.dataset.t = name;
      Object.assign(box, {type:'checkbox', name, defaultChecked:i < 3});
      label.append(box, caption);
      $(field).append(label);
    });
  }
  function selectedPermissions(field) {
    return Object.fromEntries([...field.elements].map(box => [box.name,box.checked]));
  }
  let toastTimer;
  function notice(name, detail = '') {
    set('toast', t(name) + detail);
    $('toast').hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { $('toast').hidden = true; }, 4000);
  }
  function action(el, fn) {
    el.onclick = async event => {
      event.preventDefault();
      if (el.disabled) return;
      el.disabled = true;
      try { await fn(event); } catch (err) { notice(err); }
      finally { el.disabled = false; }
    };
  }
  function copy(value) {
    if (!value) return;
    const area = node('textarea');
    area.className = 'clipboard';
    area.value = value;
    document.body.append(area);
    area.select();
    try { notice(document.execCommand('copy') ? 'copied' : 'copyFailed'); }
    finally { area.remove(); }
  }

  let tab = 'home', status, connected, shares, devices, trash;
  let startup, repairing = false;
  let autostartBusy = false;
  let remoteBusy = false;
  const remoteFields = {remoteEnabled:'enabled',remoteInput:'allowInput',remoteClipboard:'allowClipboard',remoteAudio:'allowAudio'};
  let trashBusy = false;
  let state = {state:'idle'}, invite, polling = false, refreshing = false, refreshAgain = false;
  function navigate(next) {
    if (!startup?.running) next = 'recovery';
    tab = next;
    all('section').forEach(s => { s.hidden = s.id !== tab; });
    all('[data-tab]').forEach(b => b.setAttribute('aria-current', b.dataset.tab === tab ? 'page' : 'false'));
    set('title', t(tab));
    document.querySelector('main').scrollTop = 0;
    refresh();
  }
  all('[data-tab],[data-go]').forEach(b => { b.onclick = () => navigate(b.dataset.tab || b.dataset.go); });
  function translate(next) {
    lang = next;
    document.documentElement.lang = lang;
    all('[data-t]').forEach(el => { el.textContent = t(el.dataset.t); });
    all('.langs button').forEach(b => b.setAttribute('aria-pressed', b.lang === lang));
    set('title', t(tab));
    renderStatus();
    renderWAN();
    renderUpdate();
    renderPair();
    renderLists();
    if (tab === 'recovery') renderRecovery();
    send('language', {chinese:lang !== 'en'});
  }
  all('.langs button').forEach(b => { b.onclick = () => translate(b.lang); });

  function renderStatus() {
    set('live', t(connected === undefined ? 'checking' : connected ? 'online' : 'unavailable'));
    $('live').classList.toggle('off', !connected);
    if (!status) return;
    const s = status;
    $('remoteSession').hidden = !s.remoteControl.activeSession;
    for (const [id, field] of Object.entries(remoteFields)) {
      $(id).disabled = remoteBusy || !connected;
      if (!remoteBusy) $(id).checked = s.remoteControl.settings[field];
    }
    if (!autostartBusy) {
      $('autostart').checked = s.autostart;
      $('autostart').disabled = !connected || !s.autostartAvailable;
      $('autostartError').hidden = s.autostartAvailable;
    }
    set('address', s.lanHint || t('noLAN'));
    $('hint').placeholder = s.lanHint || '192.168.1.10:44772';
    $('copyAddress').disabled = !s.lanHint;
    set('businessAddress', s.businessAddress || t('noLAN'));
    $('copyBusiness').disabled = !s.businessAddress;
    set('shareCount', s.activeShares);
    set('deviceCount', s.pairedDevices);
    set('trashCount', s.trashCount);
    set('trashBadge', s.trashCount);
    $('trashBadge').hidden = !s.trashCount;
    set('ips', s.lan.join('\n') || t('noLAN'));
    set('ports', s.mtlsPort + ' / ' + s.pairPort);
    set('connections', s.activeConnections);
    set('sunshineRunning', t(s.sunshineRunning ? 'on' : 'off'));
    set('mdns', t(s.mdns ? 'on' : 'off'));
    set('netguard', t(s.direct ? 'direct' : s.netguard === 'loopback' ? 'loopback' : s.netguard === 'offline' ? 'idle' : 'paused'));
    set('desktop', t(s.lifecycle.desktopOperable ? 'operable' : 'locked'));
    set('leases', s.powerLeases + ' ' + t('leases'));
    const media = s.media;
    const toolLabels = {checking:'checking', ready:'toolReady', missing:'toolMissing', failed:'toolFailed'};
    for (const tool of ['ffmpeg','ffprobe']) {
      set(tool, t(toolLabels[media[tool]]));
      $(tool).classList.toggle('problem', ['missing','failed'].includes(media[tool]));
    }
    $('recheck').disabled = media.checking || !connected;
    set('encoders', media.checking ? t('checking') :
      media.encoders.map(name => name === 'libx264' ? 'CPU (libx264)' : name).join(' · ') || t('no'));
    $('mediaHelp').hidden = !['ffmpeg','ffprobe'].some(tool => ['missing','failed'].includes(media[tool]));
    set('mediaHelp', media.explicitDir ? t('mediaOverride') + ' ' + media.explicitDir : t('mediaHelp'));
    set('pin', s.shortFingerprint);
    $('pin').title = s.hostKeyFingerprint;
  }
  $('copyAddress').onclick = () => copy(status?.lanHint);
  $('copyBusiness').onclick = () => copy(status?.businessAddress);
  $('recheck').onclick = async () => {
    if (!status || $('recheck').disabled) return;
    $('recheck').disabled = true;
    try {
      const media = await call('media.recheck');
      hostRevision++;
      status.media = media;
    } catch (err) { notice(err); }
    finally { renderStatus(); refreshHost(); }
  };
  $('copyPin').onclick = () => copy(status?.hostKeyFingerprint);
  $('copyInvite').onclick = () => copy(invite?.inviteUri);

  $('autostart').onchange = async event => {
    const toggle = event.target;
    if (!status || toggle.disabled) return;
    autostartBusy = toggle.disabled = true;
    try {
      const enabled = await call('setAutostart', {enabled:toggle.checked});
      status.autostart = enabled;
    } catch (err) {
      notice(err);
    } finally {
      autostartBusy = false;
      renderStatus();
    }
  };

  for (const [id, field] of Object.entries(remoteFields)) {
    $(id).onchange = async () => {
      if (remoteBusy || !status) return;
      remoteBusy = true;
      renderStatus();
      try {
        const updated = await call('remoteControl.update', {remoteControl:{[field]:$(id).checked}});
        status.remoteControl = updated;
      } catch (err) { notice(err); }
      finally { remoteBusy = false; renderStatus(); }
    };
  }
  action($('remoteStop'), async () => {
    const updated = await call('remoteControl.stop');
    hostRevision++;
    status.remoteControl = updated;
    renderStatus();
  });

  let update, updateTimer, updateBusy = false;
  const version = value => /^\d/.test(value) ? 'v' + value : value;
  function renderUpdate() {
    const busy = update?.state === 'checking' || update?.state === 'downloading';
    $('checkUpdate').disabled = busy || updateBusy;
    $('installUpdate').disabled = updateBusy;
    $('installUpdate').hidden = update?.state !== 'available';
    if (!update) return;
    const {state, availableVersion, variant, notes, totalBytes, downloadedBytes} = update;
    set('currentVersion', version(update.currentVersion));
    let message = state === 'idle' ? '' : t(update.error || state);
    if (state === 'available') {
      message += ' · ' + version(availableVersion) + ' · ' + variant + '  ' + t(update.installed ? 'silentSetup' : 'portableSetup');
    }
    const bar = $('updateProgress');
    bar.hidden = state !== 'downloading';
    if (!bar.hidden) {
      const mb = n => (n / 1048576).toFixed(1);
      message += ' · ' + variant + ' · ' + mb(downloadedBytes);
      if (totalBytes) {
        bar.max = totalBytes;
        bar.value = downloadedBytes;
        message += ' / ' + mb(totalBytes);
      } else bar.removeAttribute('value');
      message += ' MiB';
    }
    set('updateState', message);
    $('updateState').classList.toggle('off', !!update.error);
    $('releaseNotes').hidden = state !== 'available' || !notes;
    set('releaseNotes', notes || '');
  }
  async function requestUpdate(method) {
    if (updateBusy) return;
    clearTimeout(updateTimer);
    updateBusy = true;
    renderUpdate();
    try { update = await call('update.' + method); }
    catch (err) { notice(err); }
    finally {
      updateBusy = false;
      renderUpdate();
      if (update?.state === 'checking' || update?.state === 'downloading')
        updateTimer = setTimeout(() => requestUpdate('status'), 500);
    }
  }
  $('checkUpdate').onclick = () => requestUpdate('check');
  $('installUpdate').onclick = event => { if (event.isTrusted) requestUpdate('install'); };

  let wan, wanBusy = false, wanProbing = false;
  const wanEdits = new Set();
  const endpoint = $('wanEndpoint');
  const signalURL = $('wanSignalURL'), stunInput = $('wanSTUN');
  const stunValues = () => stunInput.value.split(',').map(s => s.trim()).filter(Boolean);
  const wanValues = () => ({customEndpoint:endpoint.value, signalUrl:signalURL.value.trim(), stunServers:stunValues()});
  const settingsValues = () => ({customEndpoint:wan.settings.customEndpoint, signalUrl:wan.settings.signalUrl || '', stunServers:wan.settings.stunServers || []});
  function wanControls() {
    $('wanEnabled').disabled = endpoint.disabled = signalURL.disabled = stunInput.disabled = !wan || wanBusy;
    $('wanFillSTUN').disabled = $('wanProbe').disabled = !wan || wanBusy;
    set('wanProbe', t(wanProbing ? 'wanProbing' : 'wanProbe'));
    $('wanSavedOnly').hidden = !wanEdits.size;
    $('wanOverlay').disabled = !wan?.settings.enabled || wanBusy;
    $('wanSave').disabled = !wan || wanBusy || !wanEdits.size;
  }
  function renderWAN() {
    if (!wan) { set('wanFirewall', t('checking')); return; }
    const {settings, endpoints, firewall, port} = wan;
    $('wanEnabled').checked = settings.enabled;
    $('wanOverlay').checked = settings.allowOverlay;
    if (!wanEdits.has('customEndpoint')) endpoint.value = settings.customEndpoint;
    if (!wanEdits.has('signalUrl')) signalURL.value = settings.signalUrl || '';
    if (!wanEdits.has('stunServers')) stunInput.value = (settings.stunServers || []).join(', ');
    const nat = {ipv6_direct:'natV6', cone:'natCone', symmetric:'natSymmetric'}[wan.natType] || 'natUnknown';
    const signal = {off:'signalOff', ok:'signalOK', unreachable:'signalFailed', no_peers:'signalWaiting'}[wan.signalHealth]
      || (!settings.enabled || !settings.signalUrl ? 'signalOff' : wan.signalConnected ? 'signalOK' : 'signalWaiting');
    const ready = wan.p2pReady && wan.natType !== 'symmetric' && (wan.hasGlobalIpv6 || ['ipv6_direct','cone'].includes(wan.natType));
    set('wanReady', t(ready ? 'wanReady' : 'wanNotReady'));
    $('wanReady').classList.toggle('off', !ready);
    set('wanLAN', wan.lanAddresses?.join('\n') || t('unavailable'));
    set('wanIPv6', t(wan.hasGlobalIpv6 ? 'wanIPv6Ready' : 'wanIPv6Missing'));
    set('wanNAT', t(nat) + (wan.observedPublicIpv4 ? '\n' + t('wanObserved') + ' ' + wan.observedPublicIpv4 : ''));
    set('wanSignalStatus', t(signal));
    set('wanLastProbe', wan.lastProbeUtc ? t('wanLastProbe') + ' · ' + new Date(wan.lastProbeUtc).toLocaleString(lang) : '');
    wanControls();
    const list = $('wanEndpoints');
    list.replaceChildren();
    if (!endpoints.length) list.append(node('small', t(settings.enabled ? 'wanEmpty' : 'wanDisabled')));
    for (const {label, address} of endpoints) {
      const chip = node('div', null, 'row'), button = node('button', t('copy'), 'link');
      button.onclick = () => copy(address);
      button.setAttribute('aria-label', t('copy') + ' ' + address);
      const source = label === 'Custom' ? t('custom') : label === 'Overlay' ? t('overlay') : label;
      chip.append(node('small', source), node('code', address), button);
      list.append(chip);
    }
    set('wanFirewall', 'TCP ' + port + ' · ' + t(!firewall.checked ? 'unavailable' : firewall.allowed ? 'allowed' : 'ruleMissing'));
    $('wanFirewall').classList.toggle('off', !firewall.allowed);
    set('wanCommand', firewall.suggestedCommand);
    $('copyCommand').disabled = !firewall.suggestedCommand;
  }
  async function updateWAN(change) {
    if (!wan || wanBusy) return;
    wanBusy = true;
    wanControls();
    try {
      wan = await call('wan.update', {wan:change});
      for (const field of Object.keys(change)) wanEdits.delete(field);
      set('wanError', '');
      notice('wanSaved');
      refresh();
    } catch (err) { set('wanError', t(err)); }
    finally { wanBusy = false; renderWAN(); }
  }
  $('wanEnabled').onchange = event => updateWAN({enabled:event.target.checked});
  $('wanOverlay').onchange = event => updateWAN({allowOverlay:event.target.checked});
  $('wanFillSTUN').onclick = () => {
    stunInput.value = 'stun.cloudflare.com:3478, stun.miwifi.com:3478';
    wanEdits.add('stunServers');
    set('wanError', '');
    wanControls();
  };
  $('wanProbe').onclick = async () => {
    if (!wan || wanBusy) return;
    wanBusy = wanProbing = true;
    wanControls();
    try {
      wan = await call('wan.probe');
      set('wanError', '');
    } catch (err) { set('wanError', t(err)); }
    finally { wanBusy = wanProbing = false; renderWAN(); }
  };
  endpoint.oninput = signalURL.oninput = stunInput.oninput = () => {
    const original = settingsValues();
    for (const [field, value] of Object.entries(wanValues())) {
      if (JSON.stringify(value) === JSON.stringify(original[field])) wanEdits.delete(field);
      else wanEdits.add(field);
    }
    set('wanError', '');
    wanControls();
  };
  $('wanForm').onsubmit = event => {
    event.preventDefault();
    const values = wanValues();
    if (!$('wanSave').disabled) updateWAN(Object.fromEntries([...wanEdits].map(k => [k, values[k]])));
  };
  $('copyCommand').onclick = () => copy(wan?.firewall.suggestedCommand);

  function renderPair() {
    const scan = state.state === 'waiting_scan' && !!invite, verify = state.state === 'confirm_sas';
    $('intro').hidden = scan || verify;
    $('timer').hidden = !scan && !verify;
    $('waiting').hidden = !scan;
    $('sasCard').hidden = !verify;
    $('attention').hidden = !verify;
    if (scan) {
      if ($('uri').value !== invite.inviteUri) {
        $('qr').src = 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(invite.qrSvg);
        $('uri').value = invite.inviteUri;
      }
      set('inviteAddress', invite.lanHint || t('noLAN'));
    } else {
      invite = null;
      $('qr').removeAttribute('src');
      $('uri').value = '';
    }
    set('sas', state.sas || '');
    set('phoneID', state.phoneDeviceId || '');
    $('pairResult').hidden = scan || verify || state.state === 'idle';
    set('pairResult', $('pairResult').hidden ? '' : t(state.state));
    countdown();
  }
  function countdown() {
    if ($('timer').hidden) return;
    const seconds = Math.max(0, Math.ceil((Date.parse(state.expiresAt) - Date.now()) / 1000));
    set('countdown', Math.floor(seconds / 60) + ':' + String(seconds % 60).padStart(2,'0'));
    $('approve').disabled = $('reject').disabled = deciding || seconds === 0;
  }
  let deciding = false;
  async function poll() {
    if (polling || !['waiting_scan','confirm_sas'].includes(state.state)) return;
    polling = true;
    try {
      const next = await call('state');
      if (next.state !== state.state || next.transcriptDigest !== state.transcriptDigest) {
        state = next;
        renderPair();
        if (state.state === 'confirm_sas') navigate('pair');
        if (state.state === 'succeeded') refresh();
      }
    } catch (err) { notice(err); }
    finally { polling = false; }
  }
  action($('generate'), async () => {
    invite = await call('invite', {hint:$('hint').value.trim()});
    state = {state:'waiting_scan', expiresAt:invite.expiresAt};
    renderPair();
  });
  for (const method of ['approve','reject','cancel']) {
    action($(method), async event => {
      if (deciding || (method !== 'cancel' && !event.isTrusted)) return;
      deciding = true;
      countdown();
      try { await call(method, {digest:state.transcriptDigest || ''}); }
      finally { deciding = false; await poll(); }
    });
  }
  function confirmAction(method, target, detail = method + 'Detail') {
    set('confirmTitle', t(method));
    set('confirmTarget', target);
    set('confirmDetail', t(detail));
    set('yes', t(method));
    const dialog = $('confirm');
    dialog.returnValue = 'cancel';
    dialog.showModal();
    return new Promise(resolve => { dialog.onclose = () => resolve(dialog.returnValue === 'yes'); });
  }
  const editor = $('shareEditor'), options = $('editPermissions'), save = $('saveEdit');
  function validateEdit() {
    const valid = options.querySelector('input:checked:not([name="recycle"])');
    save.disabled = options.disabled || !valid;
    set('editError', valid ? '' : t('invalidPermissions'));
  }
  function editShare(item) {
    set('editShareID', item.shareId);
    set('editPath', item.path);
    for (const box of options.elements) box.checked = item.permissions[box.name];
    validateEdit();
    editor.showModal();
  }
  options.onchange = validateEdit;
  $('cancelEdit').onclick = () => editor.close();
  editor.oncancel = event => { if (options.disabled) event.preventDefault(); };
  $('editForm').onsubmit = async event => {
    event.preventDefault();
    if (save.disabled) return;
    const target = $('editShareID').textContent;
    const permissions = selectedPermissions(options);
    options.disabled = $('cancelEdit').disabled = save.disabled = true;
    try {
      await call('share.update', {target, permissions});
      editor.close();
      notice('updated');
      refresh();
    } catch (err) { set('editError', t(err)); }
    finally {
      options.disabled = $('cancelEdit').disabled = false;
      save.disabled = false;
    }
  };
  function renderList(list, items, isShares) {
    if (!items) return;
    const content = document.createDocumentFragment();
    if (!items.length) {
      const empty = node('article', null, 'empty');
      empty.append(node('h2', t(isShares ? 'emptyShares' : 'emptyDevices')));
      const b = node('button', t(isShares ? 'pick' : 'pair'));
      b.onclick = () => isShares ? $('pick').click() : navigate('pair');
      empty.append(b);
      content.append(empty);
    }
    for (const item of items) {
      const target = isShares ? item.shareId : item.deviceId;
      const card = node('article'), info = node('div'), title = node('h2', target);
      info.append(title);
      card.append(info);
      if (isShares) {
        info.append(node('code', item.path), node('p', permissions.filter(k => item.permissions[k]).map(t).join(' · ')));
        const edit = node('button', t('editPermissions'));
        edit.onclick = () => editShare(item);
        card.append(edit);
      } else {
        title.append(node('span', t(item.status), item.status === 'active' ? 'badge' : 'badge off'));
        const pin = node('code', 'SPKI  ' + item.fingerprint.slice(0,16));
        pin.title = item.fingerprint;
        info.append(pin, node('p', t('pairedAt') + '  ' + new Date(item.pairedAt).toLocaleString(lang)));
      }
      if (isShares || item.status === 'active') {
        const method = isShares ? 'remove' : 'revoke';
        const button = node('button', t(method), 'danger');
        action(button, async () => {
          if (!await confirmAction(method, target)) return;
          await call(method, {target});
          notice(isShares ? 'removed' : 'revoked');
          refresh();
        });
        card.append(button);
      }
      content.append(card);
    }
    list.replaceChildren(content);
  }
  function renderLists() {
    renderList($('shareList'), shares, true);
    renderList($('deviceList'), devices, false);
    renderTrash();
  }

  function trashControls() {
    $('recycleAll').disabled = trashBusy || !trash?.length;
    $('pruneTrash').disabled = trashBusy || !trash?.some(item => item.fullPath && !item.exists);
    all('#trashList button').forEach(b => { b.disabled = trashBusy; });
    $('trashList').setAttribute('aria-busy', String(trashBusy));
  }
  async function trashAction(fn) {
    if (trashBusy) return;
    trashBusy = true;
    trashControls();
    try { await fn(); }
    catch (err) { notice(err); }
    finally {
      trashBusy = false;
      trashControls();
      refresh();
    }
  }
  async function recycleItems(items, bulk) {
    const changed = items.filter(x => x.exists && !x.versionMatches).length;
    const target = bulk ? t('reviewCount') + ' ' + items.length : items[0].fullPath || items[0].relativePath;
    const summary = target + (changed ? ' · ' + t('modifiedCount') + ' ' + changed : '');
    if (!await confirmAction(bulk ? 'recycleAll' : 'recycleOne', summary, 'reviewDetail')) return;
    notice('working');
    // Keep each batch of confirmed IDs and review references under 64 KiB.
    let moved = 0, missing = 0, failed = 0, stale = false;
    for (let i = 0; i < items.length; i += 256) {
      const batch = items.slice(i, i + 256);
      const ids = batch.map(item => item.id);
      const reviewRefs = Object.fromEntries(batch.map(item => [item.id, item.reviewRef]));
      const result = await call('recycleTrash', {ids, reviewRefs});
      stale ||= result.code === 'review_stale';
      moved += result.recycled.length;
      missing += result.missing.length;
      failed += result.failed.length;
    }
    notice('recycled', ' ' + moved + ' · ' + t('pruned') + ' ' + missing +
      (failed ? ' · ' + t('failed') + ' ' + failed : '') + (stale ? ' · ' + t('reviewStale') : ''));
  }
  $('recycleAll').onclick = event => {
    if (event.isTrusted && trash?.length) trashAction(() => recycleItems(trash, true));
  };
  $('pruneTrash').onclick = () => trashAction(async () => {
    const result = await call('pruneTrash');
    notice('pruned', ' ' + result.pruned);
  });
  function renderTrash() {
    if (!trash) return;
    const content = document.createDocumentFragment();
    if (!trash.length) content.append(node('article', t('emptyTrash'), 'empty'));
    for (const item of trash) {
      const card = node('article'), info = node('div'), title = node('h2');
      const state = !item.fullPath ? 'unavailable' : !item.exists ? 'missing' : item.versionMatches ? 'present' : 'changed';
      const badge = item.exists ? state : 'off';
      title.append(node('bdi', item.name), node('span', t(state), 'badge ' + badge));
      const path = node('code', item.shareId + ' / ' + item.relativePath);
      path.title = item.fullPath;
      const type = item.isDirectory ? t('directory') : t('file') + ' · ' + BigInt(item.exists ? item.currentSize : item.fileVersion.size).toLocaleString(lang) + ' ' + t('bytes');
      info.append(title, path, node('p', type + ' · ' + t('taggedAt') + ' ' + new Date(item.taggedAt).toLocaleString(lang)));
      if (item.exists) {
        const modified = new Date(Number(BigInt(item.currentMtimeUnixNano) / 1000000n));
        info.append(node('p', t('modifiedAt') + ' ' + modified.toLocaleString(lang)));
      }
      const actions = node('div', null, 'row'), restore = node('button', t('restoreTrash'));
      restore.onclick = () => trashAction(async () => {
        await call('restoreTrash', {target:item.id});
        notice('restored');
      });
      const move = node('button', t('recycleOne'), 'danger');
      move.onclick = event => { if (event.isTrusted) trashAction(() => recycleItems([item], false)); };
      actions.append(restore, move);
      card.append(info, actions);
      content.append(card);
    }
    $('trashList').replaceChildren(content);
    trashControls();
  }
  function suggestedID(selected, items) {
    const slug = selected.split(/[\\/]/).pop().replace(/[^A-Za-z0-9_-]+/g, '_').slice(0,128);
    const used = new Set(items.map(item => item.shareId.toLowerCase()));
    if (/[A-Za-z0-9]/.test(slug) && !used.has(slug.toLowerCase())) return slug;
    let i = 1;
    while (used.has('share-' + i)) i++;
    return 'share-' + i;
  }
  action($('pick'), async () => {
    const selected = await call('pick');
    if (!selected) return;
    $('path').value = selected;
    if (!$('shareID').value) {
      const items = await call('shares');
      if (!$('shareID').value) $('shareID').value = suggestedID(selected, items);
    }
  });
  $('shareForm').onsubmit = async event => {
    event.preventDefault();
    if ($('add').disabled) return;
    $('add').disabled = true;
    const granted = selectedPermissions($('permissions'));
    try {
      await call('add', {target:$('shareID').value.trim(), path:$('path').value, permissions:granted});
      $('shareForm').reset();
      notice('added');
      refresh();
    } catch (err) { notice(err); }
    finally { $('add').disabled = false; }
  };

  let hostRevision = 0;
  async function refreshHost() {
    if (refreshing) { refreshAgain = true; return; }
    refreshing = true;
    const revision = hostRevision;
    try {
      const latest = await call('status');
      if (revision === hostRevision) status = latest;
      else refreshAgain = true;
      connected = true;
    } catch { connected = false; }
    finally {
      refreshing = false;
      renderStatus();
      if (refreshAgain) { refreshAgain = false; refreshHost(); }
    }
  }
  const loading = new Set(), reload = new Set();
  async function refreshPanel() {
    const panel = tab;
    if (loading.has(panel)) { reload.add(panel); return; }
    loading.add(panel);
    try {
      if (tab === 'wan' && !wanBusy) {
        const next = await call('wan.status');
        if (!wanBusy && JSON.stringify(wan) !== JSON.stringify(next)) {
          wan = next;
          renderWAN();
        }
      } else if (tab === 'trash') {
        const items = await call('trash');
        if (JSON.stringify(trash) !== JSON.stringify(items)) {
          trash = items;
          renderTrash();
        }
      } else if (tab === 'shares' || tab === 'devices') {
        const current = tab;
        const items = await call(current);
        if (JSON.stringify(current === 'shares' ? shares : devices) !== JSON.stringify(items)) {
          if (current === 'shares') shares = items;
          else devices = items;
          renderLists();
        }
      }
    } catch (err) {
      if (tab === panel) notice(err);
    } finally {
      loading.delete(panel);
      if (reload.delete(panel) && tab === panel) refreshPanel();
    }
  }
  function refresh() {
    if (!startup?.running) return;
    refreshHost();
    if (!trashBusy && !$('confirm').open) refreshPanel();
  }
  function renderRecovery() {
    const issues = startup.unavailable;
    set('repairHelp', t(issues.length ? 'repairHelp' : 'startupFailed'));
    $('retryStartup').disabled = repairing;
    const content = document.createDocumentFragment();
    for (const issue of issues) {
      const card = node('article'), info = node('div');
      const warning = issue.parentShareId ?
        t('parentWarning') + ' · ' + issue.parentShareId + ' — ' + issue.parentPath : '';
      info.append(node('h2', issue.shareId), node('code', issue.path), node('p', t('root_' + issue.reason)));
      if (warning) info.append(node('p', warning, 'warning'));
      const forget = node('button', t('forgetUnavailable'), 'danger');
      forget.disabled = repairing;
      const digest = startup.review;
      forget.onclick = async event => {
        if (!event.isTrusted || repairing) return;
        const summary = [issue.shareId, issue.path, warning].filter(Boolean).join('\n');
        if (await confirmAction('forgetUnavailable', summary)) {
          await loadStartup('startup.forget', {target:issue.shareId, digest});
        }
      };
      card.append(info, forget);
      content.append(card);
    }
    $('unavailableShares').replaceChildren(content);
  }
  async function loadStartup(method, args) {
    if (repairing) return;
    repairing = true;
    if (startup) renderRecovery();
    try {
      startup = await call(method, args);
    } catch (err) {
      startup ??= {running:false, unavailable:[]};
      notice(err);
    } finally {
      repairing = false;
    }
    connected = startup.running ? undefined : false;
    document.querySelector('nav').hidden = !startup.running;
    if (startup.running) {
      requestUpdate('status');
    }
    navigate(startup.running ? 'home' : 'recovery');
    translate(lang);
  }
  $('retryStartup').onclick = () => loadStartup('startup.retry');
  loadStartup('startup.status').then(() => send('ready'));
  setInterval(() => { countdown(); poll(); }, 500);
  setInterval(() => { if (!document.hidden) refresh(); }, 4000);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
})();
