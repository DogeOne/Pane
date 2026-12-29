package desktop

import (
	"encoding/base64"
	"encoding/json/v2"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/combridge"
	loader "github.com/wailsapp/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

// Register the four WebView2 IUnknown callbacks once. combridge handles
// QueryInterface and holds each Go target until COM releases its last ref.
type controllerHandler interface {
	created(int32, *browserController)
}
type messageHandler interface {
	receive(*messageArgs)
}
type navigationHandler interface {
	navigate(*navigationArgs)
}
type popupHandler interface {
	popup(*popupArgs)
}

func init() {
	combridge.RegisterVTable[combridge.IUnknown, controllerHandler]("{6c4819f3-c9b7-4260-8127-c9f5bde7f68c}",
		func(this uintptr, hr int32, controller *browserController) uintptr {
			combridge.Resolve[controllerHandler](this).created(hr, controller)
			return 0
		})
	combridge.RegisterVTable[combridge.IUnknown, messageHandler]("{57213f19-00e6-49fa-8e07-898ea01ecbd2}",
		func(this, sender uintptr, args *messageArgs) uintptr {
			combridge.Resolve[messageHandler](this).receive(args)
			return 0
		})
	combridge.RegisterVTable[combridge.IUnknown, navigationHandler]("{9adbe429-f36d-432b-9ddc-f8881fbd76e3}",
		func(this, sender uintptr, args *navigationArgs) uintptr {
			combridge.Resolve[navigationHandler](this).navigate(args)
			return 0
		})
	combridge.RegisterVTable[combridge.IUnknown, popupHandler]("{d4c185fe-c81c-4989-97af-2d3fa7ab5651}",
		func(this, sender uintptr, args *popupArgs) uintptr {
			combridge.Resolve[popupHandler](this).popup(args)
			return 0
		})
}

func (w *window) failBrowser() {
	w.err = errRuntime
	w.quit()
	postMessage.Call(w.hwnd, 0, 0, 0)
}

func (w *window) EnvironmentCompleted(hr loader.HRESULT, env *loader.ICoreWebView2Environment) loader.HRESULT {
	if w.quitting {
		return 0
	}
	if hr < 0 || env == nil {
		w.failBrowser()
		return 0
	}
	handler := combridge.New[controllerHandler](w)
	defer handler.Close()
	e := (*environment)(unsafe.Pointer(env))
	// Use named vtable entries for HWND/BOOL by value and LPWSTR* out
	// parameters. The generated wrappers pass the wrong indirection for these.
	result, _, _ := e.Vtbl.CreateCoreWebView2Controller.Call(uintptr(unsafe.Pointer(e)), w.hwnd, handler.Ref())
	if int32(result) < 0 {
		w.failBrowser()
	}
	return 0
}

func (w *window) created(hr int32, browser *browserController) {
	if w.quitting {
		return
	}
	if hr < 0 || browser == nil {
		w.failBrowser()
		return
	}
	browser.Vtbl.AddRef.Call(uintptr(unsafe.Pointer(browser)))
	w.browser = browser
	var view *webView
	result, _, _ := browser.Vtbl.GetCoreWebView2.Call(uintptr(unsafe.Pointer(browser)), uintptr(unsafe.Pointer(&view)))
	if int32(result) < 0 || view == nil {
		w.failBrowser()
		return
	}
	w.view = view
	var settings *settings
	result, _, _ = view.Vtbl.GetSettings.Call(uintptr(unsafe.Pointer(view)), uintptr(unsafe.Pointer(&settings)))
	if int32(result) < 0 || settings == nil {
		w.failBrowser()
		return
	}
	defer settings.Vtbl.CallRelease(unsafe.Pointer(settings))
	s := settings.Vtbl
	for _, disable := range []comProc{s.PutAreDevToolsEnabled, s.PutAreDefaultContextMenusEnabled, s.PutAreHostObjectsAllowed,
		s.PutIsStatusBarEnabled, s.PutAreDefaultScriptDialogsEnabled, s.PutIsBuiltInErrorPageEnabled} {
		result, _, _ := disable.Call(uintptr(unsafe.Pointer(settings)), 0)
		if int32(result) < 0 {
			w.failBrowser()
			return
		}
	}
	messages := combridge.New[messageHandler](w)
	nav := combridge.New[navigationHandler](w)
	popup := combridge.New[popupHandler](w)
	defer messages.Close()
	defer nav.Close()
	defer popup.Close()
	for _, event := range []struct {
		add     comProc
		handler uintptr
	}{
		{view.Vtbl.AddNavigationStarting, nav.Ref()},
		{view.Vtbl.AddNewWindowRequested, popup.Ref()},
		{view.Vtbl.AddWebMessageReceived, messages.Ref()},
	} {
		var token int64
		result, _, _ := event.add.Call(uintptr(unsafe.Pointer(view)), event.handler, uintptr(unsafe.Pointer(&token)))
		if int32(result) < 0 {
			w.failBrowser()
			return
		}
	}
	w.resize()
	result, _, _ = view.Vtbl.NavigateToString.Call(uintptr(unsafe.Pointer(view)), uintptr(unsafe.Pointer(wide(page(w.key, w.chinese)))))
	if int32(result) < 0 {
		w.failBrowser()
	}
}

func (w *window) closeBrowser() {
	w.quitting = true
	if w.browser != nil {
		w.browser.Vtbl.Close.Call(uintptr(unsafe.Pointer(w.browser)))
		w.browser.Vtbl.CallRelease(unsafe.Pointer(w.browser))
		w.browser = nil
	}
	if w.view != nil {
		w.view.Vtbl.CallRelease(unsafe.Pointer(w.view))
		w.view = nil
	}
}

func (w *window) resize() {
	if w.browser == nil {
		return
	}
	var rect windows.Rect
	user32.NewProc("GetClientRect").Call(w.hwnd, uintptr(unsafe.Pointer(&rect)))
	w.browser.bounds(&rect)
}
func (w *window) focus() {
	if w.browser != nil {
		w.browser.Vtbl.MoveFocus.Call(uintptr(unsafe.Pointer(w.browser)), 0)
	}
}

func webString(get comProc, args unsafe.Pointer) string {
	var value *uint16
	hr, _, _ := get.Call(uintptr(args), uintptr(unsafe.Pointer(&value)))
	if int32(hr) < 0 || value == nil {
		return ""
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(value))
	return windows.UTF16PtrToString(value)
}

func (w *window) navigate(args *navigationArgs) {
	// NavigateToString reports the embedded HTML as a data URI during
	// navigation and about:blank as the WebMessage source. Permit the exact
	// initial page once, blocking reloads, redirects and dropped files.
	if !w.navigated {
		uri := webString(args.Vtbl.GetUri, unsafe.Pointer(args))
		if uri == "about:blank" || uri == "data:text/html;charset=utf-8;base64,"+base64.StdEncoding.EncodeToString([]byte(page(w.key, w.chinese))) {
			w.navigated = true
			return
		}
	}
	args.Vtbl.PutCancel.Call(uintptr(unsafe.Pointer(args)), 1)
}
func (w *window) popup(args *popupArgs) {
	args.Vtbl.PutHandled.Call(uintptr(unsafe.Pointer(args)), 1)
}
func (w *window) receive(args *messageArgs) {
	if w.quitting || !w.navigated || webString(args.Vtbl.GetSource, unsafe.Pointer(args)) != "about:blank" {
		return
	}
	r, ok := parseRequest(webString(args.Vtbl.GetWebMessageAsJson, unsafe.Pointer(args)), w.key)
	if !ok {
		return
	}
	switch r.Method {
	case "ready":
		w.ready = true
		user32.NewProc("KillTimer").Call(w.hwnd, 1)
		w.openPair()
	case "language":
		w.chinese = r.Chinese
		w.tray(nimModify)
	case "pick":
		if !w.c.running.Load() || w.pickID != 0 {
			w.respond(answer(r.ID, nil, errPicker))
			return
		}
		w.pickID = r.ID
		postMessage.Call(w.hwnd, wmPick, 0, 0)
	default:
		select {
		case w.queue(r.Method) <- r:
		default:
			w.respond(answer(r.ID, nil, errAdmin))
		}
	}
}

func (w *window) openPair() {
	if w.ready && w.pairRequested && w.c.running.Load() {
		w.pairRequested = false
		w.view.post(`{"event":"pair"}`)
	}
}
func (w *window) respond(res reply) {
	if w.quitting || w.view == nil {
		return
	}
	data, err := json.Marshal(res)
	if err == nil {
		w.view.post(string(data))
	}
}
func (w *window) drainReplies() {
	for {
		select {
		case res := <-w.replies:
			w.respond(res)
		default:
			return
		}
	}
}
