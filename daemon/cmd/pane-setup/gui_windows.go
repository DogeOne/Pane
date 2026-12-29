package main

import (
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32       = windows.NewLazySystemDLL("user32.dll")
	kernel32     = windows.NewLazySystemDLL("kernel32.dll")
	gdi          = windows.NewLazySystemDLL("gdi32.dll")
	send         = user32.NewProc("SendMessageW")
	setText      = user32.NewProc("SetWindowTextW")
	createWindow = user32.NewProc("CreateWindowExW")
)

func localized(en, zh string) string {
	lang, _, _ := kernel32.NewProc("GetUserDefaultUILanguage").Call()
	if lang&0x3ff == 4 {
		return zh
	}
	return en
}

func alert(owner uintptr, text string, icon uint32) {
	windows.MessageBox(windows.HWND(owner), wide(text), wide("Pane"), icon)
}

type windowClass struct {
	size, style                        uint32
	proc                               uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menu, name                         *uint16
	smallIcon                          uintptr
}

type message struct {
	hwnd    uintptr
	id      uint32
	w, l    uintptr
	time    uint32
	x, y    int32
	private uint32
}

const (
	idApply   = 1
	idCancel  = 2
	idBrowse  = 3
	idPath    = 4
	idDesktop = 5
	idMenu    = 6
	idLaunch  = 7
	idData    = 8
	idStatus  = 9
	idLogo    = 10
	idHeading = 11
	wmDone    = 0x8001
	style     = 0x00c80000 // caption and system menu
)

type control struct {
	id         int
	hwnd       uintptr
	x, y, w, h int
}

type dialog struct {
	s                   *setup
	o                   options
	hwnd, instance      uintptr
	controls            []control
	font, heading, logo uintptr
	height              int
	result              chan error
	busy, done          bool
}

func (d *dialog) handle(id int) uintptr {
	for _, c := range d.controls {
		if c.id == id {
			return c.hwnd
		}
	}
	return 0
}

func (d *dialog) controlsForMode() error {
	var err error
	add := func(id int, class, text string, flags uintptr, x, y, w, h int) {
		if err != nil {
			return
		}
		hwnd, _, e := createWindow.Call(0, uintptr(unsafe.Pointer(wide(class))), uintptr(unsafe.Pointer(wide(text))),
			0x50000000|flags, 0, 0, 0, 0, d.hwnd, uintptr(id), d.instance, 0) // WS_CHILD | WS_VISIBLE
		if hwnd == 0 {
			err = e
			return
		}
		d.controls = append(d.controls, control{id, hwnd, x, y, w, h})
	}
	button := func(id int, text string, on bool, y int) {
		add(id, "BUTTON", text, 0x10003, 26, y, 455, 26) // WS_TABSTOP | BS_AUTOCHECKBOX
		if on {
			send.Call(d.handle(id), 0xf1, 1, 0)
		}
	}
	add(idLogo, "STATIC", "", 0x103, 24, 21, 52, 52) // SS_ICON | SS_REALSIZECONTROL
	action, title, sub := localized("Install", "安装"), localized("Install Pane", "安装 Pane"), localized("Set up Pane for your Windows account.", "为当前 Windows 账户安装 Pane。")
	if d.o.uninstall {
		action, title = localized("Uninstall", "卸载"), localized("Uninstall Pane", "卸载 Pane")
		sub = localized("Close Pane and remove it from this computer?", "要关闭 Pane 并从这台电脑上卸载吗？")
	}
	add(idHeading, "STATIC", title, 0, 92, 17, 395, 34)
	add(0, "STATIC", sub, 0, 93, 53, 395, 25)
	if d.o.uninstall {
		d.height = 252
		add(0, "STATIC", d.o.dir, 0x8080, 26, 94, 455, 25) // SS_PATHELLIPSIS | SS_NOPREFIX
		button(idData, localized("Also remove pairings and settings", "同时删除配对记录和设置"), d.o.removeData, 132)
	} else {
		d.height = 364
		add(0, "STATIC", localized("Installation folder", "安装位置"), 0, 26, 94, 450, 22)
		add(idPath, "EDIT", d.o.dir, 0x00810080, 26, 120, 349, 30) // border, tab stop, horizontal scroll
		add(idBrowse, "BUTTON", localized("Browse…", "浏览…"), 0x10000, 383, 119, 95, 32)
		button(idDesktop, localized("Create Desktop shortcut", "创建桌面快捷方式"), d.o.desktop, 169)
		button(idMenu, localized("Create Start Menu shortcut", "创建开始菜单快捷方式"), d.o.menu, 201)
		button(idLaunch, localized("Launch Pane after installation", "安装完成后启动 Pane"), d.o.launch, 233)
	}
	add(idStatus, "STATIC", "", 0, 26, d.height-91, 455, 25)
	add(idApply, "BUTTON", action, 0x10001, 250, d.height-58, 110, 34)
	add(idCancel, "BUTTON", localized("Cancel", "取消"), 0x10000, 368, d.height-58, 110, 34)
	return err
}

func (d *dialog) icon(size uintptr) uintptr {
	h, _, _ := user32.NewProc("LoadImageW").Call(d.instance, 1, 1, size, size, 0)
	return h
}

func (d *dialog) freeGraphics() {
	gdi.NewProc("DeleteObject").Call(d.font)
	gdi.NewProc("DeleteObject").Call(d.heading)
	user32.NewProc("DestroyIcon").Call(d.logo)
}

func (d *dialog) layout(dpi uintptr, position uintptr) {
	scale := func(x int) uintptr { return (uintptr(x)*dpi + 48) / 96 }
	rect := windows.Rect{Right: int32(scale(504)), Bottom: int32(scale(d.height))}
	user32.NewProc("AdjustWindowRectExForDpi").Call(uintptr(unsafe.Pointer(&rect)), style, 0, 0, dpi)
	width, height := uintptr(rect.Right-rect.Left), uintptr(rect.Bottom-rect.Top)
	var x, y uintptr
	if position != 0 {
		var suggested windows.Rect
		kernel32.NewProc("RtlMoveMemory").Call(uintptr(unsafe.Pointer(&suggested)), position, unsafe.Sizeof(suggested))
		x, y = uintptr(suggested.Left), uintptr(suggested.Top)
	} else {
		var work windows.Rect
		user32.NewProc("SystemParametersInfoW").Call(0x30, 0, uintptr(unsafe.Pointer(&work)), 0)
		x = uintptr(work.Left + max(0, (work.Right-work.Left-int32(width))/2))
		y = uintptr(work.Top + max(0, (work.Bottom-work.Top-int32(height))/2))
	}
	user32.NewProc("SetWindowPos").Call(d.hwnd, 0, x, y, width, height, 0x14)
	font := func(size int, weight uintptr) uintptr {
		h, _, _ := gdi.NewProc("CreateFontW").Call(-scale(size), 0, 0, 0, weight, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(wide(localized("Segoe UI", "Microsoft YaHei UI")))))
		return h
	}
	body, title, logo := font(15, 400), font(23, 600), d.icon(scale(52))
	for _, c := range d.controls {
		f := body
		if c.id == idHeading {
			f = title
		}
		send.Call(c.hwnd, 0x30, f, 1) // WM_SETFONT
		user32.NewProc("MoveWindow").Call(c.hwnd, scale(c.x), scale(c.y), scale(c.w), scale(c.h), 1)
	}
	send.Call(d.handle(idLogo), 0x170, logo, 0) // STM_SETICON
	d.freeGraphics()
	d.font, d.heading, d.logo = body, title, logo
}

func (d *dialog) start() {
	checked := func(id int) bool {
		v, _, _ := send.Call(d.handle(id), 0xf0, 0, 0)
		return v == 1
	}
	if d.o.uninstall {
		d.o.removeData = checked(idData)
	} else {
		buf := make([]uint16, 32768)
		user32.NewProc("GetWindowTextW").Call(d.handle(idPath), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		d.o.dir = windows.UTF16ToString(buf)
		d.o.desktop, d.o.menu, d.o.launch = checked(idDesktop), checked(idMenu), checked(idLaunch)
	}
	d.busy = true
	for _, c := range d.controls {
		if c.id >= idApply && c.id <= idData {
			user32.NewProc("EnableWindow").Call(c.hwnd, 0)
		}
	}
	setText.Call(d.handle(idStatus), uintptr(unsafe.Pointer(wide(localized("Working…", "正在处理，请稍候…")))))
	go func(o options) {
		d.result <- d.s.apply(o)
		user32.NewProc("PostMessageW").Call(d.hwnd, wmDone, 0, 0)
	}(d.o)
}

func (d *dialog) finish() {
	err := <-d.result
	if err != nil {
		d.busy = false
		for _, c := range d.controls {
			user32.NewProc("EnableWindow").Call(c.hwnd, 1)
		}
		setText.Call(d.handle(idStatus), uintptr(unsafe.Pointer(wide(localized("Could not finish. Please try again.", "操作失败，请重试。")))))
		alert(d.hwnd, localized("Setup failed. ", "操作失败。")+err.Error(), windows.MB_ICONERROR)
		return
	}
	text := localized("Pane is ready.", "Pane 安装完成。")
	if d.o.uninstall {
		text = localized("Pane has been uninstalled.", "Pane 已卸载。")
	} else if !hasFFmpeg(d.o.dir, os.Getenv("PATH")) {
		text += localized("\n\nFor media playback, run winget install Gyan.FFmpeg or put ffmpeg.exe and ffprobe.exe in\n", "\n\n若要播放媒体，请运行 winget install Gyan.FFmpeg，或将 ffmpeg.exe 和 ffprobe.exe 放入\n") + filepath.Join(d.o.dir, "ffmpeg", "bin")
	}
	alert(d.hwnd, text, windows.MB_ICONINFORMATION)
	d.done = true
}

func (d *dialog) dispatch(hwnd uintptr, msg uint32, w, l uintptr) uintptr {
	switch msg {
	case 0x10: // WM_CLOSE
		if !d.busy {
			d.done = true
		}
		return 0
	case 0x111: // WM_COMMAND
		if d.busy || w>>16 != 0 {
			return 0
		}
		switch uint16(w) {
		case idCancel:
			d.done = true
		case idApply:
			d.start()
		case idBrowse:
			path, err := browse(hwnd)
			if err != nil {
				alert(hwnd, err.Error(), windows.MB_ICONERROR)
			} else if path != "" {
				setText.Call(d.handle(idPath), uintptr(unsafe.Pointer(wide(path))))
			}
		}
		return 0
	case 0x2e0: // WM_DPICHANGED
		if d.hwnd != 0 && d.height != 0 {
			d.layout(w&0xffff, l)
		}
		return 0
	case wmDone:
		d.finish()
		return 0
	}
	r, _, _ := user32.NewProc("DefWindowProcW").Call(hwnd, uintptr(msg), w, l)
	return r
}

func (s *setup) dialog(o options) error {
	d := dialog{s: s, o: o, result: make(chan error, 1)}
	d.instance, _, _ = kernel32.NewProc("GetModuleHandleW").Call(0)
	cursor, _, _ := user32.NewProc("LoadCursorW").Call(0, 32512)
	wc := windowClass{instance: d.instance, proc: windows.NewCallback(d.dispatch), cursor: cursor, background: 16, name: wide("DogeOne.Pane.Setup"), icon: d.icon(32), smallIcon: d.icon(16)}
	defer user32.NewProc("DestroyIcon").Call(wc.icon)
	defer user32.NewProc("DestroyIcon").Call(wc.smallIcon)
	wc.size = uint32(unsafe.Sizeof(wc))
	atom, _, err := user32.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(&wc)))
	if atom == 0 {
		return err
	}
	defer user32.NewProc("UnregisterClassW").Call(atom, d.instance)
	d.hwnd, _, err = createWindow.Call(0, atom, uintptr(unsafe.Pointer(wide(localized("Pane Setup", "Pane 安装程序")))), style, 0, 0, 0, 0, 0, 0, d.instance, 0)
	if d.hwnd == 0 {
		return err
	}
	defer d.freeGraphics()
	defer user32.NewProc("DestroyWindow").Call(d.hwnd)
	if err = d.controlsForMode(); err != nil {
		return err
	}
	dpi, _, _ := user32.NewProc("GetDpiForWindow").Call(d.hwnd)
	d.layout(dpi, 0)
	user32.NewProc("ShowWindow").Call(d.hwnd, 5)
	user32.NewProc("SetFocus").Call(d.handle(idApply))
	var m message
	for !d.done {
		r, _, _ := user32.NewProc("GetMessageW").Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return errors.New("setup message loop ended")
		}
		if handled, _, _ := user32.NewProc("IsDialogMessageW").Call(d.hwnd, uintptr(unsafe.Pointer(&m))); handled == 0 {
			user32.NewProc("TranslateMessage").Call(uintptr(unsafe.Pointer(&m)))
			user32.NewProc("DispatchMessageW").Call(uintptr(unsafe.Pointer(&m)))
		}
	}
	return nil
}
