package netguard

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// FWPM_FILTER_ENUM_TEMPLATE0 from fwpmtypes.h. Only ask for the presence
// of a filter, without fetching provider names, paths or condition data.
type filterTemplate struct {
	provider        *windows.GUID
	layer           windows.GUID
	enumType, flags uint32
	providerContext uintptr
	count           uint32
	conditions      uintptr
	actionMask      uint32
	callout         *windows.GUID
}

var (
	wfp         = windows.NewLazySystemDLL("fwpuclnt.dll")
	engineOpen  = wfp.NewProc("FwpmEngineOpen0")
	engineClose = wfp.NewProc("FwpmEngineClose0")
	createEnum  = wfp.NewProc("FwpmFilterCreateEnumHandle0")
	destroyEnum = wfp.NewProc("FwpmFilterDestroyEnumHandle0")
	filterEnum  = wfp.NewProc("FwpmFilterEnum0")
	freeMem     = wfp.NewProc("FwpmFreeMemory0")
)

func redirectFilters() (risk, known bool) {
	for _, proc := range []*windows.LazyProc{engineOpen, engineClose, createEnum, destroyEnum, filterEnum, freeMem} {
		if proc.Find() != nil {
			return false, false
		}
	}
	const rpcAuthWinNT = 10
	var engine uintptr
	if rc, _, _ := engineOpen.Call(0, rpcAuthWinNT, 0, 0, uintptr(unsafe.Pointer(&engine))); rc != 0 {
		return false, false
	}
	defer engineClose.Call(engine)
	// FWPM_LAYER_ALE_{CONNECT,BIND}_REDIRECT_{V4,V6} from fwpmu.h.
	for _, id := range []string{
		"{c6e63c8c-b784-4562-aa7d-0a67cfcaf9a3}", "{587e54a7-8046-42ba-a0aa-b716250fc7fd}",
		"{66978cad-c704-42ac-86ac-7c1a231bd253}", "{bef02c9c-606b-4536-8c26-1c2fc7b631d4}",
	} {
		guid, err := windows.GUIDFromString(id)
		if err != nil {
			return false, false
		}
		template := filterTemplate{layer: guid, actionMask: 0xffffffff}
		var handle uintptr
		if rc, _, _ := createEnum.Call(engine, uintptr(unsafe.Pointer(&template)), uintptr(unsafe.Pointer(&handle))); rc != 0 {
			return false, false
		}
		var items uintptr
		var count uint32
		rc, _, _ := filterEnum.Call(engine, handle, 1, uintptr(unsafe.Pointer(&items)), uintptr(unsafe.Pointer(&count)))
		if items != 0 {
			freeMem.Call(uintptr(unsafe.Pointer(&items)))
		}
		destroyEnum.Call(engine, handle)
		if rc != 0 {
			return false, false
		}
		if count > 0 {
			return true, true
		}
	}
	return false, true
}
