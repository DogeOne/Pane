package store

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/crypto"
)

// The anchor holds a sealed host public key outside SQLite. Never adopt a key,
// owner or access policy from the database, including during first startup.
type trustAnchor struct {
	path string
	user *windows.SID
}

var errPrivateStore = errors.New("store requires a dedicated private directory and a current-user identity file")

func (a trustAnchor) security(directory bool) (*windows.SecurityAttributes, error) {
	flags := ""
	if directory {
		flags = "OICI" // SQLite, WAL and SHM inherit only the account's ACE.
	}
	sid := a.user.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;" + flags + ";FA;;;" + sid + ")")
	if err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}, nil
}

// Check the object we actually opened, including its owner. A directory or
// anchor planted by another account must never become trusted via ACL repair.
func (a trustAnchor) private(h windows.Handle, directory bool) (bool, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return false, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory ||
		(!directory && info.NumberOfLinks != 1) {
		return false, errPrivateStore
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !a.user.Equals(owner) {
		return false, errPrivateStore
	}
	control, _, err := sd.Control()
	if err != nil {
		return false, err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return false, err
	}
	if control&windows.SE_DACL_PROTECTED == 0 || acl == nil || acl.AceCount != 1 {
		return false, nil
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(acl, 0, &ace); err != nil {
		return false, err
	}
	var flags uint8
	if directory {
		flags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	}
	const fileAllAccess = 0x1f01ff
	return ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE && ace.Header.AceFlags == flags &&
		ace.Mask == fileAllAccess && a.user.Equals((*windows.SID)(unsafe.Pointer(&ace.SidStart))), nil
}

func (a trustAnchor) prepareDirectory(create bool) error {
	dir := filepath.Dir(a.path)
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	sa, err := a.security(true)
	if err != nil {
		return err
	}
	if create {
		if err := windows.CreateDirectory(path, sa); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return err
		}
	}
	h, err := windows.CreateFile(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES|windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	d := os.NewFile(uintptr(h), dir)
	defer d.Close()
	if ok, err := a.private(h, true); err != nil || ok {
		return err
	}
	if !create {
		return errPrivateStore
	}
	// Only take ownership of the ACL of an empty, already user-owned
	// directory. Never propagate permissions into unrelated existing files.
	if _, err := d.Readdirnames(1); !errors.Is(err, io.EOF) {
		return errPrivateStore
	}
	acl, _, err := sa.SecurityDescriptor.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		return err
	}
	if ok, err := a.private(h, true); err != nil || !ok {
		return errPrivateStore
	}
	return nil
}

func prepareAnchor(db string) (trustAnchor, error) {
	a, err := userAnchor(db)
	if err != nil {
		return trustAnchor{}, err
	}
	return a, a.prepareDirectory(true)
}

func userAnchor(db string) (trustAnchor, error) {
	if strings.Contains(filepath.Base(db), ":") {
		return trustAnchor{}, errPrivateStore
	}
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return trustAnchor{}, err
	}
	a := trustAnchor{path: db + ".identity", user: token.User.Sid}
	return a, nil
}

// CREATE_NEW and the protected security descriptor apply from the first
// instant the anchor exists. On reopen read its bytes via the checked handle.
func (a trustAnchor) file(create bool) (*os.File, error) {
	path, err := windows.UTF16PtrFromString(a.path)
	if err != nil {
		return nil, err
	}
	var sa *windows.SecurityAttributes
	access, share, disposition := uint32(windows.GENERIC_READ), uint32(windows.FILE_SHARE_READ), uint32(windows.OPEN_EXISTING)
	if create {
		sa, err = a.security(false)
		if err != nil {
			return nil, err
		}
		access |= windows.GENERIC_WRITE
		share, disposition = 0, windows.CREATE_NEW
	}
	h, err := windows.CreateFile(path, access, share, sa, disposition, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	if ok, err := a.private(h, false); err != nil || !ok {
		windows.CloseHandle(h)
		return nil, errPrivateStore
	}
	return os.NewFile(uintptr(h), a.path), nil
}

func (a trustAnchor) staged() trustAnchor {
	a.path += ".pending"
	return a
}

func (a trustAnchor) exists() (bool, error) {
	_, err := os.Lstat(a.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Only an empty database under an immediate transaction can discard an
// interrupted write. Never remove the final pin, a link or an untrusted file.
func (a trustAnchor) stage(id string, public []byte) (string, error) {
	if exists, err := a.exists(); err != nil || exists {
		return "", errPrivateStore
	}
	tmp := a.staged()
	if old, err := tmp.file(false); err == nil {
		if err = old.Close(); err != nil {
			return "", err
		}
		if err = os.Remove(tmp.path); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	sealed, err := crypto.Seal("anchor/"+id, public)
	if err != nil {
		return "", err
	}
	f, err := tmp.file(true)
	if err != nil {
		return "", err
	}
	if _, err = f.Write(sealed); err == nil {
		err = f.Sync()
	}
	return crypto.SHA256(sealed), errors.Join(err, f.Close())
}

func (a trustAnchor) publish() error {
	src, err := windows.UTF16PtrFromString(a.staged().path)
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(a.path)
	if err != nil {
		return err
	}
	// Same directory, no MOVEFILE_REPLACE_EXISTING or cross-volume copy.
	return windows.MoveFileEx(src, dst, windows.MOVEFILE_WRITE_THROUGH)
}

func (a trustAnchor) load(id string, public, sealedPrivate []byte, digest string) (*crypto.Identity, error) {
	f, err := a.file(false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sealed, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil {
		return nil, err
	}
	if digest != "" && crypto.SHA256(sealed) != digest {
		return nil, crypto.ErrProtection
	}
	trusted, err := crypto.Unseal("anchor/"+id, sealed)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(trusted, public) {
		return nil, crypto.ErrIdentity
	}
	// OpenIdentity also checks that the sealed seed derives the trusted SPKI.
	return crypto.OpenIdentity(id, trusted, sealedPrivate)
}
