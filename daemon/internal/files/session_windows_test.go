package files

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func pinned(t *testing.T, r *Registry, id string) *readSession {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.tokens[id].session
	if s == nil {
		t.Fatal("no continuous read session")
	}
	return s
}

func checkRange(t *testing.T, r *Registry, e Entry, want string) {
	t.Helper()
	b := make([]byte, len(want))
	n, err := r.ReadRange(t.Context(), device, e.FileID, e.Version, 0, b)
	must(t, err)
	if n != len(b) || string(b) != want {
		t.Fatalf("got %d bytes %q, want %q", n, b, want)
	}
}

func checkExpired(t *testing.T, r *Registry, e Entry, s *readSession) {
	t.Helper()
	b := []byte("xxxxx")
	n, err := r.ReadRange(t.Context(), device, e.FileID, e.Version, 0, b)
	want(t, err, FileIDExpired)
	if n != 0 || string(b) != "xxxxx" {
		t.Fatalf("retired grant returned %d bytes %q", n, b)
	}
	if _, err := s.target.Stat(); !errors.Is(err, os.ErrClosed) && !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
		t.Fatalf("retired grant still owns a handle: %v", err)
	}
}

// Write through a real local writable view, then unmap and close everything.
// No Go pointer is reconstructed from the system's uintptr mapping address.
func mappedWrite(f *os.File, data []byte) error {
	mapping, err := windows.CreateFileMapping(windows.Handle(f.Fd()), nil, windows.PAGE_READWRITE, 0, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(mapping)
	addr, err := windows.MapViewOfFile(mapping, windows.FILE_MAP_WRITE, 0, 0, uintptr(len(data)))
	if err != nil {
		return err
	}
	defer windows.UnmapViewOfFile(addr)
	var written uintptr
	if err := windows.WriteProcessMemory(windows.CurrentProcess(), addr, &data[0], uintptr(len(data)), &written); err != nil {
		return err
	}
	if written != uintptr(len(data)) {
		return errors.New("short mapped write")
	}
	return windows.FlushViewOfFile(addr, written)
}

// Restore all FILE_BASIC_INFO fields, including NTFS ChangeTime, through
// the writer that made the same-length update.
func basicInfoWrite(f *os.File, data []byte) error {
	h := windows.Handle(f.Fd())
	var info [40]byte
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, &info[0], uint32(len(info))); err != nil {
		return err
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		return err
	}
	return windows.SetFileInformationByHandle(h, windows.FileBasicInfo, &info[0], uint32(len(info)))
}

func restoredMtimeWrite(f *os.File, data []byte) error {
	old, err := f.Stat()
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		return err
	}
	mtime := windows.NsecToFiletime(old.ModTime().UnixNano())
	return windows.SetFileTime(windows.Handle(f.Fd()), nil, nil, &mtime)
}

func TestRangeGrantExcludesUpdatesBetweenCalls(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*os.File, []byte) error
	}{
		{"MappedView", mappedWrite},
		{"PreserveBasicInfo", basicInfoWrite},
		{"RestoreLastWriteTime", restoredMtimeWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, dir := fixture(t)
			name := filepath.Join(dir, "item")
			must(t, os.WriteFile(name, []byte("start"), 0600))
			target := Path("main", "item")
			entry, err := r.Stat(device, target)
			must(t, err)
			checkRange(t, r, entry, "start")
			s := pinned(t, r, entry.FileID)
			update := func() error {
				f, err := os.OpenFile(name, os.O_RDWR, 0)
				if err != nil {
					return err
				}
				err = tc.write(f, []byte("later"))
				return errors.Join(err, f.Close())
			}
			// With no request or stream open, the session still excludes writers.
			if err := update(); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
				t.Fatalf("write between ranges not excluded: %v", err)
			}
			checkRange(t, r, entry, "start")
			if pinned(t, r, entry.FileID) != s {
				t.Fatal("switched data handles between ranges")
			}
			must(t, r.Release(device, entry.FileID))
			must(t, update())
			checkExpired(t, r, entry, s)
			fresh, err := r.Stat(device, target)
			must(t, err)
			checkRange(t, r, fresh, "later")
			now := pinned(t, r, fresh.FileID)
			if fresh.Version != entry.Version {
				t.Fatal("control write did not preserve the wire tuple")
			}
			sameChange := now.target.changeTime == s.target.changeTime
			if tc.name == "PreserveBasicInfo" && !sameChange {
				t.Fatal("control write did not preserve ChangeTime")
			}
			t.Logf("writer blocked between ranges, released ID expired, fresh bytes=later, same wire tuple=true, same ChangeTime=%t", sameChange)
		})
	}
}

func TestExistingWritableMappingRefusesPin(t *testing.T) {
	r, dir := fixture(t)
	path := filepath.Join(dir, "item")
	must(t, os.WriteFile(path, []byte("start"), 0600))
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	mapping, err := windows.CreateFileMapping(windows.Handle(f.Fd()), nil, windows.PAGE_READWRITE, 0, 0, nil)
	must(t, err)
	defer windows.CloseHandle(mapping)
	addr, err := windows.MapViewOfFile(mapping, windows.FILE_MAP_WRITE, 0, 0, 5)
	must(t, err)
	defer windows.UnmapViewOfFile(addr)
	must(t, f.Close()) // only the writable mapping remains
	entry, err := r.Stat(device, Path("main", "item"))
	must(t, err)
	n, err := r.ReadRange(t.Context(), device, entry.FileID, entry.Version, 0, make([]byte, 5))
	want(t, err, AccessDenied)
	if n != 0 {
		t.Fatal("admitted a writable mapping")
	}
}

func TestRangeGrantTeardown(t *testing.T) {
	for _, how := range []string{"Release", "ReaderClose", "CancelRange", "CancelStream", "Expiry", "IdleTimer", "RevokeDevice", "Remove", "Overlap", "RegistryClose"} {
		t.Run(how, func(t *testing.T) {
			r, dir := fixture(t)
			sub := filepath.Join(dir, "sub")
			must(t, os.Mkdir(sub, 0700))
			path := filepath.Join(sub, "item")
			must(t, os.WriteFile(path, []byte("start"), 0600))
			e, err := r.Stat(device, Path("main", "sub/item"))
			must(t, err)
			if how == "IdleTimer" {
				r.mu.Lock()
				tok := r.tokens[e.FileID]
				tok.expires = time.Now().Add(250 * time.Millisecond)
				r.tokens[e.FileID] = tok
				r.mu.Unlock()
			}
			checkRange(t, r, e, "start")
			s := pinned(t, r, e.FileID)
			want(t, r.Release("other", e.FileID), FileIDExpired)
			checkRange(t, r, e, "start")
			switch how {
			case "Release":
				must(t, r.Release(device, e.FileID))
			case "ReaderClose", "CancelStream":
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reader, err := r.OpenVerifiedReader(ctx, device, ID(e.FileID), Download, &e.Version)
				must(t, err)
				if reader.readSession != s {
					t.Fatal("opened a second grant for the same ID")
				}
				if how == "ReaderClose" {
					must(t, reader.Close())
				} else {
					cancel()
				}
			case "CancelRange":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				_, err := r.ReadRange(ctx, device, e.FileID, e.Version, 0, make([]byte, 5))
				want(t, err, AccessDenied)
			case "Expiry":
				r.now = func() time.Time { return e.ExpiresAt }
				_, err := r.Stat(device, ID(e.FileID))
				want(t, err, FileIDExpired)
			case "IdleTimer":
				// No registry operation drives expiry. Wait for the actual timer.
			case "RevokeDevice":
				r.RevokeDevice(device)
			case "Remove":
				must(t, r.Remove("main"))
			case "Overlap":
				must(t, r.Add("restricted", sub, Permissions{}))
			case "RegistryClose":
				must(t, r.Close())
			}
			if how == "IdleTimer" || how == "CancelStream" {
				select {
				case <-s.ctx.Done():
				case <-time.After(3 * time.Second):
					t.Fatal("idle session remained active")
				}
				// Wait for the asynchronous closer to drain in-flight I/O.
				deadline := time.Now().Add(3 * time.Second)
				for {
					r.mu.Lock()
					_, active := r.readers[s]
					r.mu.Unlock()
					if !active {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("asynchronous session handle leaked")
					}
					time.Sleep(time.Millisecond)
				}
			}
			checkExpired(t, r, e, s)
			must(t, os.WriteFile(path, []byte("later"), 0600))
			checkExpired(t, r, e, s)
		})
	}
}

func TestRangeGrantPoolEviction(t *testing.T) {
	r, dir := fixture(t)
	name := filepath.Join(dir, "item")
	must(t, os.WriteFile(name, []byte("start"), 0600))
	var entries []Entry
	var sessions []*readSession
	for i := 0; i <= maxReadSessions; i++ {
		e, err := r.Stat(device, Path("main", "item"))
		must(t, err)
		checkRange(t, r, e, "start")
		entries = append(entries, e)
		sessions = append(sessions, pinned(t, r, e.FileID))
	}
	r.mu.Lock()
	count := len(r.readers)
	r.mu.Unlock()
	if count != maxReadSessions {
		t.Fatalf("pool contains %d sessions, limit %d", count, maxReadSessions)
	}
	checkExpired(t, r, entries[0], sessions[0])
	checkRange(t, r, entries[1], "start")
	must(t, r.Close())
	for i, e := range entries {
		checkExpired(t, r, e, sessions[i])
	}
	must(t, os.WriteFile(name, []byte("later"), 0600))
}

func TestPreviewSnapshotLifetime(t *testing.T) {
	r, root := fixture(t)
	path := filepath.Join(root, "item")
	must(t, os.WriteFile(path, []byte("start"), 0600))
	entry, err := r.Stat(device, Path("main", "item"))
	must(t, err)
	checkRange(t, r, entry, "start")
	player := pinned(t, r, entry.FileID)
	open := func() *VerifiedReader {
		reader, err := r.OpenVerifiedReader(t.Context(), device, SnapshotID(entry.FileID), Preview, &entry.Version)
		must(t, err)
		return reader
	}
	first, second := open(), open()
	must(t, first.Close())
	if _, err := second.ReadAt(nil, 0); err != nil {
		t.Fatal(err)
	}
	checkRange(t, r, entry, "start")
	if pinned(t, r, entry.FileID) != player {
		t.Fatal("snapshot replaced playback pin")
	}
	must(t, r.Release(device, entry.FileID))
	select {
	case <-second.Done():
	default:
		t.Fatal("released grant left snapshot alive")
	}
	must(t, os.WriteFile(path, []byte("later"), 0600))
	must(t, second.Close())
}

func TestConcurrentRangesShareOnePin(t *testing.T) {
	r, dir := fixture(t)
	name := filepath.Join(dir, "item")
	must(t, os.WriteFile(name, []byte("start"), 0600))
	results, err := r.Browse(t.Context(), device, Path("main", ""))
	must(t, err)
	if len(results) != 1 {
		t.Fatal("expected one listing ID")
	}
	entry := results[0]
	const requests = 12
	start, done := make(chan struct{}), make(chan error, requests)
	for range requests {
		go func() {
			<-start
			b := make([]byte, 5)
			n, err := r.ReadRange(t.Context(), device, entry.FileID, entry.Version, 0, b)
			if err == nil && (n != len(b) || string(b) != "start") {
				err = errors.New("range returned unexpected bytes")
			}
			done <- err
		}()
	}
	close(start)
	for range requests {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	s := pinned(t, r, entry.FileID)
	r.mu.Lock()
	count := len(r.readers)
	r.mu.Unlock()
	if count != 1 {
		t.Fatalf("concurrent first reads left %d sessions", count)
	}
	other := entry.Version
	other.Size++
	_, err = r.ReadRange(t.Context(), device, entry.FileID, other, 0, make([]byte, 5))
	want(t, err, VersionMismatch)
	_, err = r.ReadRange(t.Context(), "other", entry.FileID, entry.Version, 0, make([]byte, 5))
	want(t, err, FileIDExpired)
	checkRange(t, r, entry, "start")
	if pinned(t, r, entry.FileID) != s {
		t.Fatal("lost continuous grant")
	}
	must(t, r.Release(device, entry.FileID))
	checkExpired(t, r, entry, s)
	must(t, os.WriteFile(name, []byte("later"), 0600))
}

func TestRangeGrantScopedToDeviceAndPermission(t *testing.T) {
	r, dir := fixture(t)
	must(t, os.WriteFile(filepath.Join(dir, "item"), []byte("start"), 0600))
	must(t, r.Add("narrow", dir, Permissions{Search: true, Preview: true}))
	target := Path("main", "item")
	first, err := r.SearchHit(device, target)
	must(t, err)
	other, err := r.SearchHit("other", target)
	must(t, err)
	checkRange(t, r, first, "start")
	s := pinned(t, r, first.FileID)
	another, err := r.OpenVerifiedReader(t.Context(), "other", ID(other.FileID), Preview, nil)
	must(t, err)
	defer another.Close()
	r.RevokeDevice(device)
	checkExpired(t, r, first, s)
	buf := make([]byte, 5)
	n, err := another.Read(buf)
	must(t, err)
	if n != 5 || string(buf) != "start" {
		t.Fatal("unrelated device lost its session")
	}
	_, err = r.OpenVerifiedReader(t.Context(), "other", ID(other.FileID), Download, nil)
	want(t, err, AccessDenied)
}
