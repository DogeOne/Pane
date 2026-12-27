// Package recycle tests recoverable deletion through the Windows Shell.
// Live shares refuse submission until object and tree binding can be proven.
// There is no permanent-delete or retry path.
package recycle

import (
	"errors"
	"math"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"pane/daemon/internal/files"
)

type policy struct {
	driveType     uint32
	filesystem    string
	nukeOnDelete  bool
	maxCapacityMB uint64
	used          uint64
}

type probe interface {
	inspect(drive, volume string) (policy, error)
}

type quotaTarget interface {
	Path() string
	Volume() string
	PathLength() int
	Size() int64
}

type binKey struct{ sid, volume string }

// Serialize the final quota check and Shell completion for each user's
// volume. Refuse contention instead of waiting on a potentially reentrant
// COM thread. No registry or global mutex is held across the callback.
var activeBins sync.Map

func withReservation(p probe, t quotaTarget, run func() error) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return files.RecycleUnavailable
	}
	key := binKey{user.User.Sid.String(), strings.ToUpper(t.Volume())}
	if _, busy := activeBins.LoadOrStore(key, struct{}{}); busy {
		return files.RecycleUnavailable
	}
	defer activeBins.Delete(key)
	if err := gate(p, t); err != nil {
		return err
	}
	return run()
}

func gate(p probe, t quotaTarget) error {
	if t.PathLength() >= windows.MAX_PATH || t.Size() < 0 {
		return files.RecycleUnavailable
	}
	result, err := p.inspect(t.Path()[:3], t.Volume())
	if err != nil || result.driveType != windows.DRIVE_FIXED || !strings.EqualFold(result.filesystem, "NTFS") ||
		result.nukeOnDelete || result.maxCapacityMB == 0 || result.maxCapacityMB > math.MaxUint64>>20 {
		return files.RecycleUnavailable
	}
	limit := result.maxCapacityMB << 20
	// Do not evict unrelated items just to fit this operation.
	if result.used >= limit || uint64(t.Size()) > limit-result.used {
		return files.RecycleUnavailable
	}
	return nil
}

type systemProbe struct{}

const bitBucket = `Software\Microsoft\Windows\CurrentVersion\Explorer\BitBucket`

func configured(root registry.Key, key, name string) bool {
	k, err := registry.OpenKey(root, key, registry.QUERY_VALUE)
	if err != nil {
		return !errors.Is(err, registry.ErrNotExist)
	}
	defer k.Close()
	value, kind, err := k.GetIntegerValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return false
	}
	return err != nil || kind != registry.DWORD || value != 0
}

var queryBin = windows.NewLazySystemDLL("shell32.dll").NewProc("SHQueryRecycleBinW")

func (systemProbe) inspect(drive, volume string) (policy, error) {
	var p policy
	root, err := windows.UTF16PtrFromString(drive)
	if err != nil {
		return p, err
	}
	p.driveType = windows.GetDriveType(root)
	if p.driveType != windows.DRIVE_FIXED {
		return p, files.RecycleUnavailable
	}
	var guid, fs [64]uint16
	if windows.GetVolumeNameForVolumeMountPoint(root, &guid[0], uint32(len(guid))) != nil ||
		!strings.EqualFold(windows.UTF16ToString(guid[:]), `\\?\`+volume+`\`) ||
		windows.GetVolumeInformation(root, nil, 0, nil, nil, nil, &fs[0], uint32(len(fs))) != nil {
		return p, files.RecycleUnavailable
	}
	p.filesystem = windows.UTF16ToString(fs[:])
	const policies = `Software\Microsoft\Windows\CurrentVersion\Policies\Explorer`
	for _, hive := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		if configured(hive, policies, "NoRecycleFiles") || configured(hive, policies, "RecycleBinSize") {
			return p, files.RecycleUnavailable
		}
	}
	if configured(registry.CURRENT_USER, bitBucket, "NukeOnDelete") || configured(registry.CURRENT_USER, bitBucket, "UseGlobalSettings") {
		return p, files.RecycleUnavailable
	}
	// With no explicit per-volume evidence, refuse rather than guessing a
	// Windows default or computing a percentage of disk capacity.
	k, err := registry.OpenKey(registry.CURRENT_USER, bitBucket+`\Volume\`+strings.TrimPrefix(volume, "Volume"), registry.QUERY_VALUE)
	if err != nil {
		return p, err
	}
	defer k.Close()
	nuke, kind, err := k.GetIntegerValue("NukeOnDelete")
	if err != nil || kind != registry.DWORD {
		return p, files.RecycleUnavailable
	}
	p.nukeOnDelete = nuke != 0
	p.maxCapacityMB, kind, err = k.GetIntegerValue("MaxCapacity")
	if err != nil || kind != registry.DWORD {
		return p, files.RecycleUnavailable
	}
	var info struct {
		Size         uint32
		Bytes, Items int64
	}
	info.Size = uint32(unsafe.Sizeof(info))
	hr, _, _ := queryBin.Call(uintptr(unsafe.Pointer(root)), uintptr(unsafe.Pointer(&info)))
	if int32(hr) != 0 || info.Bytes < 0 || info.Items < 0 {
		return p, files.RecycleUnavailable
	}
	p.used = uint64(info.Bytes)
	return p, nil
}
