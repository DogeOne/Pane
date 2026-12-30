package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/windows"
)

const manifestName = "pane-install.json"

type ownedFile struct {
	SHA256       string `json:"sha256"`
	VolumeSerial uint32 `json:"volumeSerial"`
	FileIndex    uint64 `json:"fileIndex"`
}

type installManifest map[string]ownedFile

// Never use names supplied by the manifest to construct paths. Legacy or
// damaged manifests provide no authority to manage optional files.
func readManifest(dir string) installManifest {
	path := filepath.Join(dir, manifestName)
	if !directChild(dir, path) {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := singleFileIdentity(f); err != nil {
		return nil
	}
	const limit = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	var m installManifest
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)) != nil {
		return nil
	}
	for name, entry := range m {
		if name != uninstaller && !slices.Contains(payloadNames, name) && !slices.Contains(ffmpegNames, name) {
			return nil
		}
		if sum, err := hex.DecodeString(entry.SHA256); err != nil || len(sum) != sha256.Size {
			return nil
		}
	}
	return m
}

func singleFileIdentity(f *os.File) (ownedFile, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return ownedFile{}, err
	}
	if info.NumberOfLinks != 1 || info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return ownedFile{}, errDir
	}
	return ownedFile{VolumeSerial: info.VolumeSerialNumber, FileIndex: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}, nil
}

// Hash during extraction. Same-volume publication retains this file identity.
func (m installManifest) stageFile(stage, name string, src io.ReadCloser) (int64, error) {
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(stage, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), src)
	entry, statErr := singleFileIdentity(dst)
	if err = errors.Join(err, statErr, dst.Close()); err != nil {
		return 0, err
	}
	entry.SHA256 = hex.EncodeToString(h.Sum(nil))
	m[name] = entry
	return n, nil
}

var errBundleConflict = errors.New("FFmpeg conflict")

type bundleConflictError struct{ name string }

func (e bundleConflictError) Error() string {
	return localized(
		fmt.Sprintf("Existing user-managed FFmpeg file found (%s). Move it before upgrading with Full setup, or use the Slim installer.", e.name),
		fmt.Sprintf("检测到已有非安装程序托管的 FFmpeg 文件（%s），请先移走已有文件后再用完整版升级，或改用精简版安装程序。", e.name),
	)
}

func (bundleConflictError) Is(target error) bool {
	return target == errBundleConflict || target == errDir
}

func bundleConflict(name string) error {
	return bundleConflictError{name: name}
}

// Deny writers and renames until the verified handle is closed. Uninstall
// marks that same handle for deletion, never a subsequently resolved name.
func (m installManifest) checkBundle(path, name string, remove bool) error {
	want, ok := m[name]
	if !ok {
		return bundleConflict(name)
	}
	access := uint32(windows.GENERIC_READ)
	if remove {
		access |= windows.DELETE
	}
	h, err := windows.CreateFile(wide(path), access, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	got, err := singleFileIdentity(f)
	if err != nil || got.VolumeSerial != want.VolumeSerial || got.FileIndex != want.FileIndex {
		return bundleConflict(name)
	}
	sum := sha256.New()
	if _, err = io.Copy(sum, f); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != want.SHA256 {
		return bundleConflict(name)
	}
	if remove {
		// Recheck link count after hashing a potentially large tool.
		if _, err := singleFileIdentity(f); err != nil {
			return err
		}
		dispose := byte(1)
		return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &dispose, 1)
	}
	return nil
}
