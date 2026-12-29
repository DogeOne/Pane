package updater

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func installLocation() string {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall\DogeOne.Pane`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	dir, kind, err := k.GetStringValue("InstallLocation")
	if err != nil || kind != registry.SZ || !filepath.IsAbs(dir) {
		return ""
	}
	return dir
}

func privateDir(root string) (string, error) {
	if !filepath.IsAbs(root) {
		return "", os.ErrInvalid
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	sid := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return "", err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	dir := filepath.Join(root, rand.Text())
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return "", err
	}
	if err = windows.CreateDirectory(name, &sa); err != nil {
		return "", err
	}
	return dir, nil
}

func lockInstaller(path string, original os.FileInfo) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, original) {
		f.Close()
		return nil, errIntegrity
	}
	return f, nil
}

// Check the fixed version and the string table emitted by internal/winres.
// The repository's desktop binary also uses ProductName Pane. Require the
// setup identity so it cannot be substituted for the installer.
func verifyPE(path, ver string) error {
	v, ok := parseVersion(ver)
	n, err := windows.GetFileVersionInfoSize(path, nil)
	if !ok || err != nil || n == 0 || n > 1<<20 {
		return errIntegrity
	}
	buf := make([]byte, n)
	ptr := unsafe.Pointer(&buf[0])
	if windows.GetFileVersionInfo(path, 0, n, ptr) != nil {
		return errIntegrity
	}
	var fixed *windows.VS_FIXEDFILEINFO
	var size uint32
	if windows.VerQueryValue(ptr, "\\", unsafe.Pointer(&fixed), &size) != nil || fixed == nil ||
		uintptr(size) < unsafe.Sizeof(*fixed) || fixed.Signature != 0xfeef04bd ||
		fixed.FileVersionMS != uint32(v[0])<<16|uint32(v[1]) || fixed.FileVersionLS != uint32(v[2])<<16 {
		return errIntegrity
	}
	for key, want := range map[string]string{"FileVersion": ver + ".0", "ProductName": "Pane", "OriginalFilename": "Pane-Setup.exe"} {
		var value *uint16
		if windows.VerQueryValue(ptr, `\StringFileInfo\040904B0\`+key, unsafe.Pointer(&value), &size) != nil ||
			value == nil || int(size) != len(want)+1 || windows.UTF16ToString(unsafe.Slice(value, size)) != want {
			return errIntegrity
		}
	}
	return nil
}

func launchInstaller(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = filepath.Dir(name)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
		_ = os.Remove(name)
		_ = os.Remove(cmd.Dir)
	}()
	return nil
}
