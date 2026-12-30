package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"encoding/xml"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

func TestEmbeddedPageAndBridge(t *testing.T) {
	for _, zh := range []bool{true, false} {
		key := crypto.Nonce()
		data := page(key, zh)
		if strings.Contains(data, "{{") || !strings.Contains(data, "default-src 'none'") || !strings.Contains(data, "connect-src 'none'") ||
			!strings.Contains(data, `<script nonce="`+key+`">`) || !strings.Contains(data, "prefers-color-scheme:dark") ||
			!strings.Contains(data, "window.chrome.webview") || strings.Contains(data, "https://") || strings.Contains(data, "http://") || strings.Contains(data, "innerHTML") {
			t.Fatal("asset integrity or offline policy")
		}
		if strings.Contains(data, `<html lang="zh-CN">`) != zh || !strings.Contains(data, "确认配对") || !strings.Contains(data, "Confirm Pairing") {
			t.Fatal("missing localization")
		}
		for _, retired := range []string{"智能体中心", "Agent Center", "agentCenter", "agents.", "待审批", "Pending approvals", "activeAgentSessions", "pendingApprovals", "orcaBadge", "agentList"} {
			if strings.Contains(data, retired) {
				t.Errorf("retired desktop asset %q", retired)
			}
		}
		for _, label := range []string{"共享目录", "Shared Folders", "已配对设备", "Paired Devices", "外网直连", "Remote Access", "常规设置", "General", "Sunshine", "sunshineRunning",
			"允许远程控制本机桌面", "Allow remote desktop control", "停止远程控制", "Stop remote control", "remoteControl.update", "remoteControl.stop", "复制局域网服务地址", "Copy LAN service address", "重新检测", "Recheck", "FFprobe", "--ffmpeg-dir", "media.recheck", "bridgeTooLarge", "bridgeTimeout"} {
			if !strings.Contains(data, label) {
				t.Errorf("missing overview label %s", label)
			}
		}
		good := `{"id":1,"method":"state","key":"` + key + `"}`
		if _, ok := parseRequest(good, key); !ok {
			t.Fatal("valid request rejected")
		}
		for _, bad := range []string{strings.ReplaceAll(good, key, "wrong"), strings.Replace(good, "{", `{"token":"x",`, 1), strings.Repeat(" ", 65537) + good} {
			if _, ok := parseRequest(bad, key); ok {
				t.Fatal("unauthorized message accepted")
			}
		}
	}
	c := &Controller{state: PairState{State: "idle"}}
	for _, method := range []string{"pair/decide", "approve", "unknown", "pair/invite", "reject", "agents.overview", "agents.session", "agents.approve", "agents.reject"} {
		if _, err := c.handle(request{Method: method}); err == nil {
			t.Fatal("unsafe call accepted")
		}
	}
}

func TestSharePermissionEditor(t *testing.T) {
	for _, label := range []string{"编辑权限", "Edit permissions", "保存", "Save", "取消", "Cancel", "share.update", "editPermissions", "saveEdit"} {
		if !strings.Contains(page("test", true), label) {
			t.Errorf("missing permission editor asset %q", label)
		}
	}
	dir, root := t.TempDir(), t.TempDir()
	c := launch(t, dir)
	check(t, c.AddShare("music", root, files.Permissions{Browse: true}))
	recycle := files.Permissions{Recycle: true}
	if c.UpdateShare("bad/id", recycle) != errInvalidID || c.UpdateShare("music", files.Permissions{}) != errPermissions ||
		c.UpdateShare("music", recycle) != errPermissions || c.UpdateShare("missing", files.Permissions{Stat: true}) != errAdmin {
		t.Fatal("accepted invalid edit")
	}
	recycle.Stat = true
	check(t, c.UpdateShare("music", recycle))
	list, err := c.ListShares()
	check(t, err)
	if len(list) != 1 || list[0].Permissions != recycle {
		t.Fatal("edit with tagging failed", list)
	}
	req, ok := parseRequest(`{"key":"test","id":1,"method":"share.update","target":"music","permissions":{"preview":true,"stat":true}}`, "test")
	if !ok {
		t.Fatal("bridge rejected valid edit")
	}
	_, err = c.handle(req)
	check(t, err)
	check(t, c.Close())
	list, err = launch(t, dir).ListShares()
	check(t, err)
	if len(list) != 1 || list[0].ID != "music" || list[0].Path != root || list[0].Permissions != (files.Permissions{Stat: true, Preview: true}) {
		t.Fatal("bridge edit not retained across restart", list)
	}
}

func TestIconAndQRCode(t *testing.T) {
	sizes := []int{16, 20, 24, 32, 48, 64, 128, 256}
	if binary.LittleEndian.Uint32(iconData) != 65536 || int(binary.LittleEndian.Uint16(iconData[4:])) != len(sizes) {
		t.Fatal("invalid ico")
	}
	for i := range int(binary.LittleEndian.Uint16(iconData[4:])) {
		e := iconData[6+i*16:]
		start, n := binary.LittleEndian.Uint32(e[12:]), binary.LittleEndian.Uint32(e[8:])
		img, err := png.Decode(bytes.NewReader(iconData[start : start+n]))
		check(t, err)
		w, h := int(e[0]), int(e[1])
		if w == 0 {
			w = 256
		}
		if h == 0 {
			h = 256
		}
		if w != sizes[i] || h != sizes[i] || img.Bounds().Dx() != w || img.Bounds().Dy() != h {
			t.Fatal("icon dimensions")
		}
	}
	svg, err := qrSVG("pane://pair?invite=example")
	check(t, err)
	var code struct {
		Path struct {
			Data string `xml:"d,attr"`
		} `xml:"path"`
	}
	check(t, xml.Unmarshal([]byte(svg), &code))
	if len(code.Path.Data) < 100 || !strings.HasPrefix(code.Path.Data, "M4 4") || strings.Contains(svg, "example") {
		t.Fatal("missing quiet zone or non-geometric QR")
	}
}

func TestSingleInstance(t *testing.T) {
	name := className(t.TempDir())
	first, err := acquireInstance(name)
	check(t, err)
	second, err := acquireInstance(name)
	if err != windows.ERROR_ALREADY_EXISTS || second != 0 {
		t.Fatal("duplicate host")
	}
	check(t, windows.CloseHandle(first))
	again, err := acquireInstance(name)
	check(t, err)
	check(t, windows.CloseHandle(again))
	if className(`C:\Pane`) != className(`c:\pane`) || className("one") == className("two") {
		t.Fatal("mutex scope")
	}
}

func TestPickerResultsWithoutDisplay(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	check(t, initSTA())
	defer windows.CoUninitialize()
	// Stub the modal Show call only. GetDisplayName and Release use a real
	// Windows shell item for the test directory.
	dialog := fileDialog{vtbl: new([30]uintptr)}
	dialog.vtbl[3] = windows.NewCallback(func(*fileDialog, uintptr) uintptr { return cancelled })
	if path, err := dialog.show(0); path != "" || err != nil {
		t.Fatal("picker cancellation should not be an error")
	}
	dialog.vtbl[3] = windows.NewCallback(func(*fileDialog, uintptr) uintptr { return uintptr(windows.E_FAIL) })
	if path, err := dialog.show(0); path != "" || err != errPicker {
		t.Fatal("picker failure should be sanitized")
	}
	root := t.TempDir()
	iid, err := windows.GUIDFromString("{43826D1E-E718-42EE-BC55-A1E261C37BFE}")
	check(t, err)
	create := windows.NewLazySystemDLL("shell32.dll").NewProc("SHCreateItemFromParsingName")
	dialog.vtbl[3] = windows.NewCallback(func(*fileDialog, uintptr) uintptr { return 0 })
	dialog.vtbl[20] = windows.NewCallback(func(_ *fileDialog, out **shellItem) uintptr {
		hr, _, _ := create.Call(uintptr(unsafe.Pointer(wide(root))), 0, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(out)))
		return hr
	})
	path, err := dialog.show(0)
	check(t, err)
	if !strings.EqualFold(path, root) {
		t.Fatal("unexpected picked folder")
	}
}

func TestMediaDirPriority(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "pane-desktop.exe")
	bundle := filepath.Join(root, "ffmpeg", "bin")
	override, onPath := t.TempDir(), t.TempDir()
	t.Setenv("PATH", onPath)
	t.Setenv("PATHEXT", ".EXE")
	tool := func(dir, name string) {
		t.Helper()
		check(t, os.MkdirAll(dir, 0700))
		check(t, os.WriteFile(filepath.Join(dir, name+".exe"), nil, 0600))
	}
	expect := func(explicit, want string, available bool) {
		t.Helper()
		got, found := mediaDir(explicit, exe)
		if got != want || found != available {
			t.Fatalf("mediaDir(%q) = (%q, %t), want (%q, %t)", explicit, got, found, want, available)
		}
	}
	expect("", "", false)
	tool(onPath, "ffmpeg")
	expect("", "", false)
	tool(onPath, "ffprobe")
	expect("", "", true)
	tool(bundle, "ffprobe")
	expect("", "", true)
	tool(bundle, "ffmpeg")
	expect("", bundle, true)
	tool(root, "ffmpeg")
	expect("", bundle, true)
	tool(root, "ffprobe")
	expect("", root, true)
	expect(override, override, false) // Never silently substitute for an explicit directory.
	tool(override, "ffmpeg")
	tool(override, "ffprobe")
	expect(override, override, true)
	if os.Getenv("PATH") != onPath {
		t.Fatal("media discovery changed PATH")
	}
}

func TestNativeErrorMessages(t *testing.T) {
	for _, tc := range []struct {
		err              error
		english, chinese string
	}{
		{errListener, "A Pane listener stopped unexpectedly.", "Pane 的网络监听服务意外停止。"},
		{errExistingWindow, "Pane is already running but its window is unavailable.", "Pane 已在运行，但无法打开现有窗口。"},
		{errShutdown, "Pane could not close all services.", "Pane 未能关闭所有服务。"},
	} {
		if nativeErrorMessage(tc.err, false) != tc.english || nativeErrorMessage(tc.err, true) != tc.chinese {
			t.Errorf("incorrect localization for %v", tc.err)
		}
	}
}

func TestBridgePublicFields(t *testing.T) {
	c := launch(t, t.TempDir())
	_, err := c.handle(request{Method: "add", Target: "media", Path: t.TempDir(), Permissions: files.Permissions{Browse: true}})
	check(t, err)
	for _, method := range []string{"devices", "shares", "state", "status", "update.status"} {
		value, err := c.handle(request{Method: method})
		check(t, err)
		raw, err := json.Marshal(answer(1, value, nil))
		check(t, err)
		if method == "status" {
			for _, field := range []string{`"autostart":`, `"autostartAvailable":`, `"sunshineRunning":`} {
				if !bytes.Contains(raw, []byte(field)) {
					t.Errorf("missing desktop status %s", field)
				}
			}
		}
		for _, s := range []string{"activeagentsessions", "pendingapprovals", "token", "bearer", "secret", "dpapi", "private", "grant", "admin.json"} {
			if strings.Contains(strings.ToLower(string(raw)), `"`+s+`":`) {
				t.Fatal("unsafe response field")
			}
		}
	}
	_, err = c.handle(request{Method: "remove", Target: "media"})
	check(t, err)
	_, err = c.handle(request{Method: "invite"})
	check(t, err)
	if _, err = c.handle(request{Method: "invite"}); err != errPair {
		t.Fatal("overlapping desktop invites")
	}
	_, err = c.handle(request{Method: "cancel"})
	check(t, err)
}

// Opt in to a real, hidden STA/WebView2 round trip on an interactive Windows
// machine. The normal suite needs neither Explorer nor an interactive display.
func TestNativeWebView(t *testing.T) {
	if os.Getenv("PANE_DESKTOP_SMOKE") != "1" {
		t.Skip("set PANE_DESKTOP_SMOKE=1 for the installed WebView2/Explorer test")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	check(t, initSTA())
	defer windows.CoUninitialize()
	d, err := openDialog()
	check(t, err)
	var flags uint32
	hr, _, _ := comProc(d.vtbl[10]).Call(uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(&flags)))
	d.release()
	const want = fosPickFolders | fosForceFileSystem | fosPathMustExist
	if int32(hr) < 0 || flags&want != want {
		t.Fatal("folder picker options")
	}
	cfg := loopback(t.TempDir())
	runKey := new(fakeRunKey)
	cfg.openRunKey = runKey.open
	cfg.StartMinimized = true
	seed := launch(t, cfg.DataDir)
	root := t.TempDir()
	child := filepath.Join(root, "offline")
	check(t, os.Mkdir(child, 0700))
	check(t, seed.AddShare("sample", root, files.Permissions{Preview: true}))
	check(t, seed.AddShare("child", child, files.Permissions{Stat: true}))
	check(t, seed.Close())
	check(t, os.Rename(child, child+"-moved"))
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	original := javascript
	defer func(saved string) { javascript = saved }(original)
	// Exercise actual DOM events, both languages, status and the QR renderer.
	// Never trigger an approval or open an interactive dialog in a test.
	// Check the offline DOM before sending a scoped repair for the scratch
	// child via the bridge. No user gesture or system dialog is simulated.
	original = strings.Replace(original, "loadStartup('startup.status').then(() => send('ready'));", `
 loadStartup('startup.status').then(async () => {
   const issue = startup.unavailable[0];
   if (startup.running || !issue || issue.shareId !== 'child' || issue.parentShareId !== 'sample' ||
       $('recovery').hidden || !document.querySelector('nav').hidden ||
       document.querySelector('#unavailableShares code').textContent !== issue.path) return markFailure();
   translate('zh-CN');
   if ($('retryStartup').textContent !== '重试启动' ||
       !document.querySelector('#unavailableShares .warning').textContent.includes(issue.parentPath) ||
       document.querySelector('#unavailableShares button').textContent !== '移除失效共享') markFailure();
   translate('en');
   if ($('retryStartup').textContent !== 'Retry startup' ||
       !document.querySelector('#unavailableShares .warning').textContent.includes('parent share') ||
       !document.querySelector('#unavailableShares').textContent.includes('Original folder or drive missing') ||
       document.querySelector('#unavailableShares button').textContent !== 'Forget unavailable share') markFailure();
   await loadStartup('startup.retry');
   if (startup.running || $('recovery').hidden) return markFailure();
   await loadStartup('startup.forget', {target:'child',digest:startup.review});
   if (!startup.running || !$('recovery').hidden || document.querySelector('nav').hidden) markFailure();
   send('ready');
 });
`, 1)
	// Exercise the update renderer and slug fallback without a network request,
	// folder dialog or installer. Simulate a delayed, failed secondary panel.
	original = strings.Replace(original, "  requestUpdate('status');", `
 if (suggestedID('D:\\电影', []) !== 'share-1' ||
     suggestedID('D:\\电影', [{shareId:'Share-1'}]) !== 'share-2') markFailure();
 update = {state:'available', currentVersion:'1.1.0', availableVersion:'1.2.0', variant:'Full', notes:'<b>notes</b>'};
 renderUpdate();
 if ($('currentVersion').textContent !== 'v1.1.0' || $('installUpdate').hidden ||
     !$('updateState').textContent.includes('v1.2.0 · Full') || $('releaseNotes').childElementCount) markFailure();
 update = {...update, state:'downloading', downloadedBytes:3, totalBytes:4};
 renderUpdate();
 if ($('updateProgress').hidden || $('updateProgress').position !== 0.75) markFailure();
 update = undefined;
 requestUpdate('status');
 // A multibyte payload over 64 KiB must be rejected before posting.
 const oversize = call('state', {hint:'汉'.repeat(23000)});
 oversize.then(markFailure, reason => { if (reason !== 'bridgeTooLarge') markFailure(); });
 if (calls.has(sequence)) markFailure();
 const originalCall = call;
 let failPanel;
 call = (method, args) => method === 'trash' ? new Promise((_, reject) => {failPanel = reject;}) : originalCall(method, args);
 navigate('trash');
 window.finishPanel = async () => {
   if (!connected) markFailure();
   failPanel('adminFailed');
   await Promise.resolve();
   if (!connected) markFailure();
   call = originalCall;
   navigate('home');
 };
`, 1)
	javascript = `
 let scriptFailed = false;
 const markFailure = () => { scriptFailed = true; };
 window.addEventListener('error', markFailure);
 window.addEventListener('unhandledrejection', markFailure);
 console.error = markFailure;
` + original + `
 const testTimer = setInterval(async () => {
   if (!document.querySelector('#ports').textContent.includes('/')) return;
   clearInterval(testTimer);
   await window.finishPanel();
   const find = selector => document.querySelector(selector);
   const pause = () => new Promise(resolve => setTimeout(resolve, 100));
   document.querySelector('.langs button[lang="zh-CN"]').click();
   if (find('#title').textContent !== '概览' || find('[data-tab="agentCenter"], #agentCenter, #transcript') ||
       !find('#sunshineRunning').getClientRects().length ||
       !['已开启', '未开启'].includes(find('#sunshineRunning').textContent) ||
       find('#shareCount').textContent !== '1' || find('#deviceCount').textContent !== '0') return;
   if (find('#checkUpdate').textContent !== '检查更新' || find('#installUpdate').textContent !== '下载并安装更新') return;
   const remote = find('#remoteEnabled'), input = find('#remoteInput'), clip = find('#remoteClipboard');
   const audio = find('#remoteAudio');
   if (audio.disabled || audio.checked || find('[data-t="remoteAudio"]').textContent !== '允许共享系统音频（默认关闭）') return;
   audio.click();
   while (audio.disabled) await pause();
   if (!audio.checked || remote.checked) return;
   if (remote.disabled || remote.checked || !input.checked || !clip.checked || !find('#remoteSession').hidden ||
       find('[data-t="remoteEnabled"]').textContent !== '允许远程控制本机桌面' ||
       find('#remoteStop').textContent !== '停止远程控制') return;
   input.click();
   while (input.disabled) await pause();
   remote.click();
   while (remote.disabled) await pause();
   if (!remote.checked || input.checked) return;
   const toggle = find('#autostart');
   if (toggle.disabled || toggle.checked || !toggle.getClientRects().length ||
       find('.general h2').textContent !== '常规设置' ||
       find('[data-t="autostart"]').textContent !== '随 Windows 登录静默托盘自启' ||
       find('#autostartHelp').textContent !== '默认关闭；开启后开机直接后台常驻托盘，不弹出主窗口') return;
   toggle.click();
   while (toggle.disabled) await pause();
   if (!toggle.checked) return;
   find('.langs button[lang="en"]').click();
   if (find('#checkUpdate').textContent !== 'Check for updates' || find('#installUpdate').textContent !== 'Download & Install') return;
   if (find('[data-t="remoteEnabled"]').textContent !== 'Allow remote desktop control' ||
       !audio.checked || find('[data-t="remoteAudio"]').textContent !== 'Share system audio (off by default)' ||
       find('#remoteStop').textContent !== 'Stop remote control') return;
   audio.click();
   while (audio.disabled) await pause();
   if (audio.checked || !remote.checked) return;
   find('#remoteStop').click();
   while (find('#remoteStop').disabled) await pause();
   if (!remote.checked) return;
   clip.click();
   while (clip.disabled) await pause();
   remote.click();
   while (remote.disabled) await pause();
   if (remote.checked || input.checked || clip.checked) return;
   if (!['On', 'Off'].includes(find('#sunshineRunning').textContent) || find('.general h2').textContent !== 'General' ||
       find('[data-t="autostart"]').textContent !== 'Start minimized in tray on Windows sign-in' ||
       find('#autostartHelp').textContent !== 'Off by default; runs quietly in the tray without opening a window' ||
       !toggle.checked) return;
   toggle.click();
   while (toggle.disabled) await pause();
   if (toggle.checked) return;
   find('.langs button[lang="zh-CN"]').click();
   if (document.querySelector('#trashCount').textContent !== '0' || !document.querySelector('#trashBadge').hidden) return;
   const recycle = document.querySelector('#permissions input[name="recycle"]');
   if (recycle.disabled || recycle.checked || recycle.nextSibling.textContent !== '标记回收（桌面端复核）') return;
   document.querySelector('[data-go="trash"]').click();
   if (document.querySelector('#title').textContent !== '回收站') return;
   document.querySelector('.langs button[lang="en"]').click();
   if (document.querySelector('#title').textContent !== 'Trash' || recycle.nextSibling.textContent !== 'Tag for trash (PC review)') return;
   find('[data-tab="wan"]').click();
   while (find('#wanEnabled').disabled) await pause();
   if (find('#title').textContent !== 'Remote Access' || find('#wanEnabled').checked ||
       !find('#wanOverlay').disabled || !find('#wanCommand').textContent.startsWith('New-NetFirewallRule ')) return;
   find('#wanEnabled').click();
   while (find('#wanOverlay').disabled) await pause();
   find('#wanOverlay').click();
   while (find('#wanEndpoint').disabled) await pause();
   if (!find('#wanOverlay').checked) return;
   const address = 'home.example.com:45000';
   find('#wanEndpoint').value = address;
   find('#wanEndpoint').dispatchEvent(new Event('input'));
   find('#wanSave').click();
   while (find('#wanEndpoints code')?.textContent !== address) await pause();
   const originalCopy = document.execCommand;
   let copied;
   document.execCommand = command => {
     if (command === 'copy') copied = find('.clipboard').value;
     return true;
   };
   if (find('#copyBusiness').textContent.trim() !== 'Copy LAN service address' || find('#recheck').textContent !== 'Recheck') return;
   find('#copyBusiness').click();
   if (!copied || copied !== find('#businessAddress').textContent || copied === find('#address').textContent) return;
   find('#wanEndpoints button').click();
   if (copied !== address) return;
   find('#copyCommand').click();
   if (copied !== find('#wanCommand').textContent) return;
   document.execCommand = originalCopy;
   find('.langs button[lang="zh-CN"]').click();
   if (find('#title').textContent !== '外网直连' || find('#wanEndpoints button').textContent !== '复制') return;
   find('#wanEnabled').click();
   while (find('#wanEnabled').disabled || find('#wanEndpoints code')) await pause();
   if (find('#wanEnabled').checked || !find('#wanOverlay').disabled) return;
   const fill = find('#wanFillSTUN'), probe = find('#wanProbe'), stun = find('#wanSTUN');
   if (fill.textContent !== '填入推荐 STUN' || probe.textContent !== '检测网络' || stun.value) return;
   fill.click();
   if (stun.value !== 'stun.cloudflare.com:3478, stun.miwifi.com:3478' || find('#wanSave').disabled ||
       find('#wanSavedOnly').hidden || find('#wanEnabled').checked) return;
   probe.click();
   if (!probe.disabled || !fill.disabled || probe.textContent !== '检测中…') return;
   while (probe.disabled) await pause();
   if (!find('#wanLastProbe').textContent || find('#wanSignalStatus').textContent !== '信令已关闭' ||
       find('#wanEnabled').checked || find('#wanSave').disabled || !stun.value) return;
   stun.value = '';
   stun.dispatchEvent(new Event('input'));
   if (!find('#wanSave').disabled) return;
   find('.langs button[lang="en"]').click();
   if (fill.textContent !== 'Fill recommended STUN' || probe.textContent !== 'Test network' ||
       find('#wanSignalStatus').textContent !== 'Signaling off') return;
   find('[data-tab="devices"]').click();
   while (!find('#deviceList .empty')) await pause();
   if (find('#title').textContent !== 'Paired Devices') return;
   find('.langs button[lang="zh-CN"]').click();
   if (find('#title').textContent !== '已配对设备') return;
   find('.langs button[lang="en"]').click();
   find('[data-tab="shares"]').click();
   while (!find('#shareList article button')) await pause();
   const edit = find('#shareList article button');
   if (edit.textContent !== 'Edit permissions') return;
   edit.click();
   const preview = find('#editPermissions input[name="preview"]'), save = find('#saveEdit');
   if (!find('#shareEditor').open || !preview.checked || save.disabled) return;
   preview.click();
   if (!save.disabled) return;
   find('#cancelEdit').click();
   if (find('#shareEditor').open) return;
   edit.click();
   if (!preview.checked) return;
   preview.click();
   find('#editPermissions input[name="recycle"]').click();
   if (!save.disabled || !find('#editError').textContent.includes('besides tagging')) return;
   find('#editPermissions input[name="stat"]').click();
   if (save.disabled) return;
   save.click();
   while (find('#shareEditor').open || find('#shareList article p')?.textContent !== 'Info · Tag for trash (PC review)') await pause();
   document.querySelector('[data-tab="home"]').click();
   if (document.querySelector('#title').textContent !== 'Overview') return;
   document.querySelector('[data-tab="pair"]').click();
   document.querySelector('#qr').onload = () => {
     if (document.querySelector('#uri').value.startsWith('pane://pair?invite=')) {
       setTimeout(() => { if (!scriptFailed) find('#cancel').click(); }, 300);
     }
   };
   document.querySelector('#generate').click();
 }, 100);`
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	var scanned bool
	visible := user32.NewProc("IsWindowVisible")
	foreground := user32.NewProc("GetForegroundWindow")
	for {
		select {
		case err := <-done:
			check(t, err)
			if !scanned || ctx.Err() == context.DeadlineExceeded {
				t.Fatal("missing WebView2 round trip")
			}
			if runKey.creates != 1 || runKey.writes != 1 || runKey.deletes != 1 || runKey.value != "" {
				t.Fatal("expected one explicit opt-in and opt-out")
			}
			// The browser process releases its profile after the controller closes.
			time.Sleep(time.Second)
			return
		case <-time.After(5 * time.Millisecond):
			windowMap.Range(func(_, value any) bool {
				w := value.(*window)
				shown, _, _ := visible.Call(w.hwnd)
				active, _, _ := foreground.Call()
				if shown != 0 || active == w.hwnd {
					t.Error("minimized WebView shown or activated")
					cancel()
				}
				state := w.c.PairingState().State
				if state == "waiting_scan" {
					scanned = true
				}
				if state == "idle" && scanned {
					cancel()
				}
				return true
			})
		}
	}
}
