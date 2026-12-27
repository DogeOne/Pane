package netguard

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// WINHTTP_CURRENT_USER_IE_PROXY_CONFIG and WINHTTP_PROXY_INFO. Keep
// strings in the OS allocation and inspect only whether they are empty.
type userProxyConfig struct {
	autoDetect         uint32
	pac, proxy, bypass *uint16
}

type machineProxyConfig struct {
	accessType    uint32
	proxy, bypass *uint16
}

const winHTTPNoProxy = 1

var (
	winHTTP          = windows.NewLazySystemDLL("winhttp.dll")
	currentUserProxy = winHTTP.NewProc("WinHttpGetIEProxyConfigForCurrentUser")
	defaultProxy     = winHTTP.NewProc("WinHttpGetDefaultProxyConfiguration")
	globalFree       = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalFree")
)

func winHTTPProxy() (risk, known bool) {
	if globalFree.Find() != nil {
		return false, false
	}
	return queryProxyConfigs(func(c *userProxyConfig) bool {
		if currentUserProxy.Find() != nil {
			return false
		}
		ok, _, _ := currentUserProxy.Call(uintptr(unsafe.Pointer(c)))
		return ok != 0
	}, func(c *machineProxyConfig) bool {
		if defaultProxy.Find() != nil {
			return false
		}
		ok, _, _ := defaultProxy.Call(uintptr(unsafe.Pointer(c)))
		return ok != 0
	}, func(p *uint16) {
		globalFree.Call(uintptr(unsafe.Pointer(p)))
	})
}

func queryProxyConfigs(user func(*userProxyConfig) bool, machine func(*machineProxyConfig) bool, free func(*uint16)) (risk, known bool) {
	var u userProxyConfig
	var m machineProxyConfig
	userOK := user(&u)
	machineOK := machine(&m)
	for _, p := range []*uint16{u.pac, u.proxy, u.bypass, m.proxy, m.bypass} {
		if p != nil {
			defer free(p)
		}
	}
	present := func(p *uint16) bool { return p != nil && *p != 0 }
	risk = userOK && (u.autoDetect != 0 || present(u.pac) || present(u.proxy)) ||
		machineOK && (m.accessType != winHTTPNoProxy || present(m.proxy))
	// A bypass list without a corresponding proxy is ambiguous.
	known = userOK && machineOK && !present(u.bypass) && !present(m.bypass)
	return risk, known
}
