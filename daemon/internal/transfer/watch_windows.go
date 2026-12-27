package transfer

import (
	"encoding/binary"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/files"
)

// A malformed, empty or excessive notification batch is equivalent to an
// overflow. Periodic enumeration also covers half-delivered renames.
func changes(buf []byte) []string {
	var out []string
	seen := make(map[string]bool)
	for len(buf) >= 12 {
		next := int(binary.LittleEndian.Uint32(buf))
		action := binary.LittleEndian.Uint32(buf[4:])
		n := int(binary.LittleEndian.Uint32(buf[8:]))
		if action < 1 || action > 5 || n <= 0 || n%2 != 0 || n > len(buf)-12 {
			return nil
		}
		units := make([]uint16, n/2)
		for j := range units {
			units[j] = binary.LittleEndian.Uint16(buf[12+2*j:])
		}
		name := strings.ReplaceAll(string(utf16.Decode(units)), `\`, "/")
		if strings.ContainsAny(name, "\x00\ufffd") || len(out) >= 512 {
			return nil
		}
		if !seen[name] {
			out = append(out, name)
			seen[name] = true
		}
		if next == 0 {
			return out
		}
		if next < n+12 || next%4 != 0 || next > len(buf) {
			return nil
		}
		buf = buf[next:]
	}
	return nil
}

func (i *Index) watch(h windows.Handle, ready chan<- error, period time.Duration) {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		ready <- files.AccessDenied
		return
	}
	defer windows.CloseHandle(event)
	buf := make([]byte, 64<<10)
	ov := &windows.Overlapped{HEvent: event}
	var pin runtime.Pinner
	pin.Pin(&buf[0])
	pin.Pin(ov)
	defer pin.Unpin()
	const mask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_ATTRIBUTES | windows.FILE_NOTIFY_CHANGE_SECURITY
	var pending bool
	var n uint32
	defer func() {
		if pending {
			windows.CancelIoEx(h, ov)
			windows.GetOverlappedResult(h, ov, &n, true)
		}
	}()
	arm := func() error {
		if windows.ResetEvent(event) != nil {
			return files.AccessDenied
		}
		*ov = windows.Overlapped{HEvent: event}
		err := windows.ReadDirectoryChanges(h, &buf[0], uint32(len(buf)), true, mask, nil, ov, 0)
		if err == windows.ERROR_NOTIFY_ENUM_DIR {
			return err
		}
		if err != nil && err != windows.ERROR_IO_PENDING {
			return files.AccessDenied
		}
		pending = true
		return nil
	}
	// Subscribe before enumeration, and re-arm before doing any SQLite work.
	if err = arm(); err == windows.ERROR_NOTIFY_ENUM_DIR {
		err = arm()
	}
	if err == nil {
		err = i.Rescan()
	}
	ready <- err
	if err != nil {
		return
	}
	deadline := time.Now().Add(period)
	for i.ctx.Err() == nil {
		status, err := windows.WaitForSingleObject(event, 50)
		if err != nil {
			return
		}
		var paths []string
		switch status {
		case windows.WAIT_OBJECT_0:
			err = windows.GetOverlappedResult(h, ov, &n, true)
			pending = false
			if err == nil && n > 0 && n <= uint32(len(buf)) {
				paths = changes(buf[:n])
			}
			if err = arm(); err == windows.ERROR_NOTIFY_ENUM_DIR {
				paths = nil
				err = arm()
			}
			if err != nil {
				return
			}
		case uint32(windows.WAIT_TIMEOUT):
			if time.Now().Before(deadline) {
				continue
			}
		default:
			return
		}
		if !time.Now().Before(deadline) {
			paths = nil
		}
		if err = i.refresh(paths); err != nil {
			if i.ctx.Err() != nil || i.Rescan() != nil {
				return
			}
		}
		if len(paths) == 0 {
			deadline = time.Now().Add(period)
		}
	}
}
