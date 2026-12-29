package files

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	shareRead = windows.FILE_SHARE_READ
	shareRW   = shareRead | windows.FILE_SHARE_WRITE
	shareAll  = shareRW | windows.FILE_SHARE_DELETE
	list      = windows.FILE_LIST_DIRECTORY
	read      = windows.FILE_READ_DATA
	del       = windows.DELETE
)

type state struct {
	path       string // normalized \\?\Volume{GUID}\... without a trailing separator
	version    FileVersion
	attrs      uint32
	changeTime int64 // NTFS metadata change stamp, never part of the wire tuple
}

func (s state) dir() bool { return s.attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 }
func (s state) readOnlyFile() bool {
	return !s.dir() && s.attrs&windows.FILE_ATTRIBUTE_READONLY != 0
}
func (s state) samePlace(t state) bool {
	return s.path == t.path && s.version.sameObject(t.version)
}

type node struct {
	*os.File
	state
}

// Use the normalized (long-name) result, not FILE_NAME_OPENED. GUID paths
// eliminate drive-letter and mount-point ambiguity, including for whole drives.
func finalName(h windows.Handle) (string, error) {
	const volumeNameGUID = 1
	b := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &b[0], uint32(len(b)), volumeNameGUID)
		if err != nil || n == 0 || n > 32768 {
			return "", AccessDenied
		}
		if int(n) < len(b) {
			p := windows.UTF16ToString(b[:n])
			if !strings.HasPrefix(p, `\\?\Volume{`) {
				return "", AccessDenied
			}
			return strings.TrimSuffix(p, `\`), nil
		}
		b = make([]uint16, n+1)
	}
}

func inspect(f *os.File) (state, error) {
	defer runtime.KeepAlive(f)
	h := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil {
		return state{}, AccessDenied
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return state{}, ReparsePoint
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		if info.NumberOfLinks > 1 {
			return state{}, MultiHardlink
		}
		if info.NumberOfLinks == 0 {
			return state{}, VersionMismatch
		}
	}
	var id struct {
		VolumeSerial uint64
		FileID       [16]byte
	}
	if windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))) != nil ||
		id.FileID == [16]byte{} {
		return state{}, AccessDenied
	}
	// LastWriteTime can be restored independently of FileBasicInfo.ChangeTime.
	var basic struct {
		Creation, Access, Write, Change int64
		Attributes                      uint32
		_                               uint32
	}
	if windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))) != nil || basic.Change == 0 {
		return state{}, AccessDenied
	}
	name, err := finalName(h)
	if err != nil {
		return state{}, err
	}
	v := FileVersion{id.VolumeSerial, hex.EncodeToString(id.FileID[:]), int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow), info.LastWriteTime.Nanoseconds()}
	if v.Size < 0 {
		return state{}, AccessDenied
	}
	return state{name, v, info.FileAttributes, basic.Change}, nil
}

func checked(f *os.File) (*node, error) {
	s, err := inspect(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &node{f, s}, nil
}

// An operation owns all the directory handles along its route. Keep them
// without FILE_SHARE_DELETE through the last relative create or rename.
type route struct {
	nodes []*node
}

// PinWorkspace validates a local working directory against the private tree
// by volume and normalized long name. Hold the route until the CLI exits so
// a replacement directory cannot redirect later tool calls.
func PinWorkspace(path, private string) (release func(), err error) {
	var pins route
	defer func() {
		if err != nil {
			pins.close()
		}
	}()
	d, err := pins.root(path)
	if err != nil {
		return nil, err
	}
	host, err := pins.root(private)
	if err != nil || within(d.path, host.path) {
		return nil, AccessDenied
	}
	return pins.close, nil
}

func (r *route) close() {
	for i := len(r.nodes) - 1; i >= 0; i-- {
		r.nodes[i].Close()
	}
	r.nodes = nil
}

func (r *route) detach(n *node) {
	for i, p := range r.nodes {
		if n == p {
			r.nodes = append(r.nodes[:i], r.nodes[i+1:]...)
			return
		}
	}
}

func (r *route) hold(n *node) *node {
	r.nodes = append(r.nodes, n)
	return n
}

func (r *route) stable() error {
	for _, n := range r.nodes {
		s, err := inspect(n.File)
		if err != nil {
			return err
		}
		if s.readOnlyFile() {
			return AccessDenied
		}
		if !s.samePlace(n.state) {
			return VersionMismatch
		}
	}
	return nil
}

func (r *route) root(path string) (*node, error) {
	path = filepath.FromSlash(path)
	if len(path) < 3 || path[1:3] != `:\` || (path[0]|32) < 'a' || (path[0]|32) > 'z' {
		return nil, InvalidPath
	}
	rel := filepath.ToSlash(strings.TrimSuffix(path[3:], `\`))
	if err := validate(rel, false); err != nil {
		return nil, err
	}
	drive, _ := windows.UTF16PtrFromString(path[:3])
	h, err := windows.CreateFile(drive, windows.FILE_READ_ATTRIBUTES|list, shareRW, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || err == windows.ERROR_NOT_READY || err == windows.ERROR_INVALID_DRIVE || err == windows.ERROR_DEVICE_NOT_CONNECTED {
			return nil, os.ErrNotExist
		}
		return nil, AccessDenied
	}
	root, err := checked(os.NewFile(uintptr(h), "volume"))
	if err != nil {
		return nil, err
	}
	r.hold(root)
	// A substituted drive that points into another directory is not a drive root.
	if !root.dir() || strings.Contains(root.path[len(`\\?\Volume{`):], `\`) {
		return nil, AccessDenied
	}
	d, err := r.walk(root, rel, list, shareRW)
	if err != nil {
		return nil, err
	}
	if !d.dir() {
		return nil, InvalidPath
	}
	return d, nil
}

func (r *route) walk(d *node, rel string, access, share uint32) (*node, error) {
	return r.walkChecked(d, rel, access, share, nil)
}

func (r *route) walkChecked(d *node, rel string, access, share uint32, before func(*node) error) (*node, error) {
	for rel != "" {
		if before != nil {
			if err := before(d); err != nil {
				return nil, err
			}
		}
		seg, rest, more := strings.Cut(rel, "/")
		a, s := access, share
		if more {
			a, s = windows.FILE_TRAVERSE, shareRW
		}
		next, err := d.open(seg, a, s, windows.FILE_OPEN, 0)
		if err != nil {
			return nil, err
		}
		d = r.hold(next)
		rel = rest
	}
	return d, nil
}

// NtCreateFile with a single component and a RootDirectory handle is the
// Windows equivalent of openat. Never follow the leaf or reopen an absolute
// path assembled from client input. FILE_CREATE is exclusive.
func (d *node) open(name string, access, share, disposition, options uint32) (*node, error) {
	return d.openWithACL(name, access, share, disposition, options, nil)
}

func (d *node) openWithACL(name string, access, share, disposition, options uint32, sd *windows.SECURITY_DESCRIPTOR) (*node, error) {
	if !d.dir() || strings.Contains(name, "/") {
		return nil, InvalidPath
	}
	if err := validate(name, true); err != nil {
		return nil, err
	}
	str, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, InvalidPath
	}
	defer runtime.KeepAlive(d)
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(d.Fd()), ObjectName: str, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE, SecurityDescriptor: sd}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var h windows.Handle
	err = windows.NtCreateFile(&h, access|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, &oa, &windows.IO_STATUS_BLOCK{}, nil,
		windows.FILE_ATTRIBUTE_NORMAL, share, disposition, options|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		if err == windows.STATUS_REPARSE_POINT_ENCOUNTERED {
			return nil, ReparsePoint
		}
		if err == windows.STATUS_OBJECT_NAME_NOT_FOUND || err == windows.STATUS_OBJECT_PATH_NOT_FOUND {
			return nil, os.ErrNotExist
		}
		return nil, AccessDenied
	}
	n, err := checked(os.NewFile(uintptr(h), "component"))
	if err != nil {
		return nil, err
	}
	// Matching just a string prefix is insufficient (siblings, case-sensitive
	// directories and 8.3 aliases). Require the immediate canonical parent.
	parent, leaf := split(n.path)
	if parent != d.path || d.version.VolumeSerial != n.version.VolumeSerial {
		n.Close()
		return nil, AccessDenied
	}
	if err := validate(leaf, true); err != nil {
		n.Close()
		return nil, err
	}
	return n, nil
}

func split(full string) (string, string) {
	i := strings.LastIndexByte(full, '\\')
	return full[:i], full[i+1:]
}

// File publication must never accept a staging directory.
func (n *node) rename(parent *node, name string) error {
	if n.dir() {
		return AccessDenied
	}
	return wire(n.renameHandle(parent, name))
}

var errNameCollision = errors.New("destination name already exists")

// FILE_RENAME_INFORMATION with ReplaceIfExists=false. Directory callers
// must guard the original tree or verify a recovery receipt separately.
func (n *node) renameHandle(parent *node, name string) error {
	return n.renameChecked(parent, name, nil)
}

func (n *node) renameChecked(parent *node, name string, unchanged func() bool) error {
	if strings.Contains(name, "/") || validate(name, true) != nil {
		return InvalidPath
	}
	current, err := inspect(n.File)
	if err != nil {
		return err
	}
	if current.readOnlyFile() {
		return AccessDenied
	}
	if !current.samePlace(n.state) {
		return VersionMismatch
	}
	u, err := windows.UTF16FromString(name)
	if err != nil || len(u) > 256 {
		return InvalidPath
	}
	var info struct {
		Replace uint32
		Parent  windows.Handle
		Length  uint32
		Name    [255]uint16
	}
	info.Parent = windows.Handle(parent.Fd())
	info.Length = uint32(copy(info.Name[:], u[:len(u)-1]) * 2)
	defer runtime.KeepAlive(parent)
	defer runtime.KeepAlive(n)
	if unchanged != nil && (current.attrs&windows.FILE_ATTRIBUTE_READONLY != 0 || current.changeTime != n.changeTime || !unchanged()) {
		return AccessDenied
	}
	// The kernel requires at least sizeof(FILE_RENAME_INFORMATION), including
	// padding after FileName[1], even for a single UTF-16 code unit.
	err = windows.NtSetInformationFile(windows.Handle(n.Fd()), &windows.IO_STATUS_BLOCK{}, (*byte)(unsafe.Pointer(&info)),
		uint32(unsafe.Offsetof(info.Name))+max(info.Length, 4), windows.FileRenameInformation)
	switch err {
	case nil:
		return nil
	case windows.STATUS_OBJECT_NAME_COLLISION, windows.ERROR_FILE_EXISTS, windows.ERROR_ALREADY_EXISTS:
		return errNameCollision
	default:
		return AccessDenied
	}
}

// Only for private, unpublished staging files, verified cross-volume file move
// sources, and the matched bin metadata after successful restoration.
func (n *node) dispose() error {
	current, err := inspect(n.File)
	if err != nil {
		return err
	}
	if current.readOnlyFile() {
		return AccessDenied
	}
	if !current.samePlace(n.state) {
		return VersionMismatch
	}
	defer runtime.KeepAlive(n)
	flag := byte(1)
	if windows.SetFileInformationByHandle(windows.Handle(n.Fd()), windows.FileDispositionInfo, &flag, 1) != nil {
		return AccessDenied
	}
	return nil
}
