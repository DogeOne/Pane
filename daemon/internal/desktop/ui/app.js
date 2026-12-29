(() => {
  'use strict';
  const $ = id => document.getElementById(id);
  const all = selector => document.querySelectorAll(selector);
  const bridge = window.chrome.webview;
  const key = document.currentScript.nonce;
  let sequence = 0;
  const calls = new Map();
  function send(method, args = {}) {
    const id = ++sequence;
    bridge.postMessage({key, id, method, ...args});
    return id;
  }
  function call(method, args) {
    return new Promise((resolve, reject) => calls.set(send(method, args), {resolve, reject}));
  }
  bridge.addEventListener('message', ({data}) => {
    if (data.event === 'pair') {
      navigate('pair');
      return poll();
    }
    const pending = calls.get(data.id);
    if (!pending) return;
    calls.delete(data.id);
    if (data.error) pending.reject(data.error);
    else pending.resolve(data.value);
  });

  const labels = {
    general:['常规设置','General'],
    autostart:['随 Windows 登录静默托盘自启','Start minimized in tray on Windows sign-in'],
    autostartHelp:['默认关闭；开启后开机直接后台常驻托盘，不弹出主窗口','Off by default; runs quietly in the tray without opening a window'],
    autostartFailed:['无法访问 Windows 启动设置。','Could not access Windows startup settings.'],
    wan:['外网直连','Remote Access'],
    wanEnable:['开启外网直连 (仅已配对设备 mTLS)','Enable remote direct access (paired devices only)'],
    wanSecurity:['配对仍需连接同一局域网。关闭后会立即断开所有外网连接。','Pairing still requires the same LAN. Turning this off disconnects all remote devices immediately.'],
    wanMesh:['允许私有组网直连 (Tailscale / WireGuard)','Allow private overlay mesh (Tailscale / WireGuard)'],
    wanCustom:['自定义外网地址 / DDNS (可选)','Custom remote address or DDNS (optional)'],
    wanAddresses:['外网地址','Remote addresses'], wanSaved:['已保存外网直连设置','Remote access settings saved'],
    wanSync:['手机在局域网连上一次后会自动记住这些地址。','Phone learns these addresses automatically on next LAN sync.'],
    wanDisabled:['外网直连已关闭','Remote access is off'], wanEmpty:['未检测到外网地址。可填写公网 IPv4 或 DDNS 和端口。','No remote addresses detected. Enter a public IPv4 address or DDNS name with a port.'],
    custom:['自定义','Custom'], overlay:['私有组网','Overlay'],
    invalidEndpoint:['请输入域名或 IP 地址和端口，例如 home.example.com:44771 或 [240e::1]:44771。','Enter a host and port, such as home.example.com:44771 or [240e::1]:44771.'],
    firewall:['Windows 防火墙','Windows Firewall'], allowed:['已放行','Allowed'], ruleMissing:['未检测到放行规则','No allow rule detected'],
    firewallHelp:['Pane 仅读取本机规则。如需放行，可复制以下命令并在管理员 PowerShell 中运行。','Pane only reads local rules. To add an allow rule, copy this command and run it in PowerShell as administrator.'],
    agentCenter:['智能体中心','Agent Center'], agentSessions:['活跃会话','Active sessions'], approvals:['待审批','Pending approvals'],
    orcaConnected:['已连接本机 Orca','Connected to local Orca'], orcaOffline:['未检测到 Orca','Orca not detected'],
    sessionList:['会话','Sessions'], noSessions:['暂无会话','No sessions yet'], noMessages:['暂无消息','No messages yet'],
    approvalClosed:['该请求已处理或已过期。','This request was resolved or expired.'], allowAction:['批准','Approve'],
    closeTranscript:['关闭','Close'], cliArchive:['本机 CLI · 只读','Local CLI · Read only'], terminal:['终端','Terminal'],
    user:['你','You'], assistant:['助手','Assistant'], system:['系统','System'], thinking:['思考','Thinking'],
    tool:['工具','Tool'], diff:['文件变更','File changes'], agentIdle:['空闲','Idle'], agentFailed:['失败','Failed'],
    running:['运行中','Running'], completed:['已完成','Completed'], stopped:['已停止','Stopped'],
    interrupting:['正在中断','Interrupting'], interrupted:['已中断','Interrupted'], blocked:['受阻','Blocked'], waiting:['等待中','Waiting'],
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
    reviewDetail:['将移入原文件的当前版本及文件夹内的所有内容。原文件已不存在时只清理标签，无法安全移动时保留标签。','Windows will move the current version and all folder contents to the Recycle Bin. Missing items lose their tags. Items that cannot be moved safely keep theirs.'],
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
  let autostartBusy = false;
  let trashBusy = false;
  let state = {state:'idle'}, invite, polling = false, refreshing = false, refreshAgain = false;
  function navigate(next) {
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
    renderPair();
    renderLists();
    renderAgents();
    send('language', {chinese:lang !== 'en'});
  }
  all('.langs button').forEach(b => { b.onclick = () => translate(b.lang); });

  function renderStatus() {
    set('live', t(connected === undefined ? 'checking' : connected ? 'online' : 'unavailable'));
    $('live').classList.toggle('off', !connected);
    if (!status) return;
    const s = status;
    if (!autostartBusy) {
      $('autostart').checked = s.autostart;
      $('autostart').disabled = !connected || !s.autostartAvailable;
      $('autostartError').hidden = s.autostartAvailable;
    }
    set('address', s.lanHint || t('noLAN'));
    $('hint').placeholder = s.lanHint || '192.168.1.10:44772';
    $('copyAddress').disabled = !s.lanHint;
    set('shareCount', s.activeShares);
    set('deviceCount', s.pairedDevices);
    set('trashCount', s.trashCount);
    set('trashBadge', s.trashCount);
    $('trashBadge').hidden = !s.trashCount;
    set('ips', s.lan.join('\n') || t('noLAN'));
    set('ports', s.mtlsPort + ' / ' + s.pairPort);
    set('connections', s.activeConnections);
    set('activeAgentSessions', s.activeAgentSessions);
    set('pendingApprovals', s.pendingApprovals);
    set('sunshineRunning', t(s.sunshineRunning ? 'on' : 'off'));
    set('mdns', t(s.mdns ? 'on' : 'off'));
    set('netguard', t(s.direct ? 'direct' : s.netguard === 'loopback' ? 'loopback' : s.netguard === 'offline' ? 'idle' : 'paused'));
    set('desktop', t(s.lifecycle.desktopOperable ? 'operable' : 'locked'));
    set('leases', s.powerLeases + ' ' + t('leases'));
    set('ffmpeg', t(s.ffmpeg ? 'yes' : 'no'));
    set('nvenc', !s.ffmpeg ? '—' : !s.nvenc ? t('checking') :
      [s.nvenc.h264 && 'H.264', s.nvenc.hevc && 'HEVC'].filter(Boolean).join(' / ') || t('no'));
    set('pin', s.shortFingerprint);
    $('pin').title = s.hostKeyFingerprint;
  }
  $('copyAddress').onclick = () => copy(status?.lanHint);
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

  let wan, wanBusy = false, endpointEdited = false;
  const endpoint = $('wanEndpoint');
  function wanControls() {
    $('wanEnabled').disabled = endpoint.disabled = !wan || wanBusy;
    $('wanOverlay').disabled = !wan?.settings.enabled || wanBusy;
    $('wanSave').disabled = !wan || wanBusy || endpoint.value === wan.settings.customEndpoint;
  }
  function renderWAN() {
    if (!wan) { set('wanFirewall', t('checking')); return; }
    const {settings, endpoints, firewall, port} = wan;
    $('wanEnabled').checked = settings.enabled;
    $('wanOverlay').checked = settings.allowOverlay;
    if (!endpointEdited) endpoint.value = settings.customEndpoint;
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
      // Another local control (panectl) may have disabled access since the last poll.
      const current = await call('wan.status');
      wan = await call('wan.update', {wan:{...current.settings, ...change}});
      if ('customEndpoint' in change) endpointEdited = false;
      set('wanError', '');
      notice('wanSaved');
      refresh();
    } catch (err) { set('wanError', t(err)); }
    finally { wanBusy = false; renderWAN(); }
  }
  $('wanEnabled').onchange = event => updateWAN({enabled:event.target.checked});
  $('wanOverlay').onchange = event => updateWAN({allowOverlay:event.target.checked});
  endpoint.oninput = () => {
    endpointEdited = endpoint.value !== wan.settings.customEndpoint;
    set('wanError', '');
    wanControls();
  };
  $('wanForm').onsubmit = event => {
    event.preventDefault();
    if (!$('wanSave').disabled) updateWAN({customEndpoint:endpoint.value});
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
    // Freeze the confirmed IDs and keep each bridge message under 64 KiB.
    let moved = 0, missing = 0, failed = 0;
    for (let i = 0; i < items.length; i += 256) {
      const ids = items.slice(i, i + 256).map(item => item.id);
      const result = await call('recycleTrash', {ids});
      moved += result.recycled.length;
      missing += result.missing.length;
      failed += result.failed.length;
    }
    notice('recycled', ' ' + moved + ' · ' + t('pruned') + ' ' + missing +
      (failed ? ' · ' + t('failed') + ' ' + failed : ''));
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
      const type = item.isDirectory ? t('directory') : t('file') + ' · ' + BigInt(item.fileVersion.size).toLocaleString(lang) + ' ' + t('bytes');
      info.append(title, path, node('p', type + ' · ' + t('taggedAt') + ' ' + new Date(item.taggedAt).toLocaleString(lang)));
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
  action($('pick'), async () => {
    const selected = await call('pick');
    if (!selected) return;
    $('path').value = selected;
    if (!$('shareID').value) $('shareID').value = selected.split('\\').pop().replace(/[^A-Za-z0-9_-]+/g, '_').slice(0,128);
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

  let dashboard, selectedSession, lastTranscript, approvalKey;
  const agentStatus = state => t(({idle:'agentIdle', working:'running', done:'completed',
    awaiting_approval:'approvals', waiting_approval:'approvals', failed:'agentFailed'})[state] || state);
  function agentLabel(s) {
    const source = s.source === 'pane_managed' ? 'Pane Direct' : s.source === 'cli_discovered' ? t('cliArchive') :
      s.source === 'orca_terminal' ? 'Orca · ' + t('terminal') : 'Orca';
    return [source, s.provider, s.workspaceName || s.cwd, s.branch].filter(Boolean).join('  ·  ');
  }
  function renderAgents() {
    const d = dashboard;
    set('orcaBadge', t(!d ? 'checking' : d.orcaAvailable ? 'orcaConnected' : 'orcaOffline'));
    $('orcaBadge').classList.toggle('off', !d?.orcaAvailable);
    if (!d) return;
    set('agentTotal', d.sessions.filter(s => s.source === 'pane_managed' ? s.writable :
      ['running','working','waiting','blocked','awaiting_approval','waiting_approval'].includes(s.status)).length);
    set('approvalTotal', d.pendingApprovals.length);
    const approvals = $('agentApprovals');
    const nextKey = lang + JSON.stringify(d.pendingApprovals);
    if (nextKey !== approvalKey) {
      approvalKey = nextKey;
      approvals.replaceChildren();
      for (const a of d.pendingApprovals) {
        const card = node('article'), buttons = node('div', null, 'row');
        const session = d.sessions.find(s => s.sessionId === a.sessionId);
        card.append(node('small', session ? agentLabel(session) : a.provider),
          node('h2', a.summary), node('pre', a.detail), buttons);
        for (const choice of ['reject', 'approve']) {
          const button = node('button', t(choice === 'approve' ? 'allowAction' : 'reject'), choice === 'approve' ? 'primary' : 'danger');
          action(button, async () => {
            for (const b of buttons.children) b.disabled = true;
            try { await call(choice === 'approve' ? 'agents.approve' : 'agents.reject', {target:a.approvalId}); }
            finally {
              for (const b of buttons.children) b.disabled = false;
              refresh();
            }
          });
          buttons.append(button);
        }
        approvals.append(card);
      }
    }
    const list = $('agentList');
    list.replaceChildren();
    if (!d.sessions.length) list.append(node('p', t('noSessions')));
    for (const s of d.sessions) {
      const button = node('button'), content = node('div');
      content.append(node('small', agentLabel(s)), node('b', s.title));
      if (s.lastPreview) content.append(node('p', s.lastPreview));
      button.append(content, node('span', agentStatus(s.status), 'badge' + (s.writable ? '' : ' off')));
      button.onclick = () => {
        selectedSession = s.sessionId;
        set('sessionTitle', s.title);
        set('sessionMeta', agentLabel(s));
        set('messageList', t('checking'));
        $('transcript').showModal();
        loadTranscript();
      };
      list.append(button);
    }
  }
  $('closeTranscript').onclick = () => $('transcript').close();
  $('transcript').onclose = () => {
    selectedSession = lastTranscript = null;
    $('messageList').replaceChildren();
  };
  async function loadTranscript() {
    const target = selectedSession;
    if (!target) return;
    const list = $('messageList');
    try {
      const detail = await call('agents.session', {target});
      if (target !== selectedSession) return;
      const key = JSON.stringify(detail);
      if (key === lastTranscript) return;
      const follow = !lastTranscript || list.scrollHeight - list.scrollTop - list.clientHeight < 36;
      lastTranscript = key;
      list.replaceChildren();
      if (!detail.messages.length) list.append(node('p', t('noMessages')));
      for (const m of detail.messages) {
        const row = node('div', null, 'message ' + m.kind);
        const role = m.kind === 'text' ? m.role : m.kind;
        row.append(node('small', [t(role), m.status && agentStatus(m.status)].filter(Boolean).join(' · ')));
        if (m.title && m.kind !== 'thinking') row.append(node('b', m.title));
        if (m.text) row.append(node('pre', m.text));
        if (m.diff) row.append(node('pre', m.diff, 'patch'));
        list.append(row);
      }
      if (follow) list.scrollTop = list.scrollHeight;
    } catch {
      if (target === selectedSession) { lastTranscript = null; set('messageList', t('unavailable')); }
    }
  }

  async function refresh() {
    if (refreshing) { refreshAgain = true; return; }
    refreshing = true;
    try {
      status = await call('status');
      connected = true;
      if (tab === 'wan' && !wanBusy) {
        const next = await call('wan.status');
        if (!wanBusy && JSON.stringify(wan) !== JSON.stringify(next)) {
          wan = next;
          renderWAN();
        }
      } else if (tab === 'agentCenter') {
        const next = await call('agents.overview');
        if (JSON.stringify(dashboard) !== JSON.stringify(next)) {
          dashboard = next;
          renderAgents();
        }
        await loadTranscript();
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
    } catch { connected = false; }
    finally {
      refreshing = false;
      renderStatus();
      if (refreshAgain) { refreshAgain = false; refresh(); }
    }
  }
  translate(lang);
  navigate('home');
  send('ready');
  setInterval(() => { countdown(); poll(); }, 500);
  setInterval(() => { if (!document.hidden && !$('confirm').open && !trashBusy) refresh(); }, 4000);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
})();
