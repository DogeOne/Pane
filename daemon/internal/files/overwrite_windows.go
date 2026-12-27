package files

import (
	"context"
	"errors"
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ktm              = windows.NewLazySystemDLL("ktmw32.dll")
	startTx          = ktm.NewProc("CreateTransaction")
	finishTx         = ktm.NewProc("CommitTransaction")
	rollbackTx       = ktm.NewProc("RollbackTransaction")
	openTx           = windows.NewLazySystemDLL("kernel32.dll").NewProc("CreateFileTransactedW")
	ErrCommitUnknown = errors.New("overwrite outcome uncertain")
)

// A replace-by-name would require allowing deletion of the checked target.
// Instead, update that exact object in an isolated NTFS transaction. No
// nontransactional fallback on systems/volumes without TxF support.
func (u *UploadStage) overwrite(ctx context.Context, v *view, size int64, expected [32]byte, confirm func(context.Context, FileVersion) bool) error {
	for _, p := range []*windows.LazyProc{startTx, finishTx, rollbackTx, openTx} {
		if p.Find() != nil {
			return AccessDenied
		}
	}
	// The parent route remains pinned. Check the normalized name, including
	// the long leaf, and open existing only. No truncation before verification.
	original, err := v.target(u.dest, upload, 0, shareAll)
	if err != nil {
		return err
	}
	if original.state != *u.replace {
		return VersionMismatch
	}
	name, err := windows.UTF16PtrFromString(original.path)
	if err != nil {
		return InvalidPath
	}
	tx, _, _ := startTx.Call(0, 0, 0, 0, 0, 0, 0)
	if windows.Handle(tx) == windows.InvalidHandle {
		return AccessDenied
	}
	defer windows.CloseHandle(windows.Handle(tx))
	committed := false
	defer func() {
		if !committed {
			rollbackTx.Call(tx)
		}
	}()
	h, _, _ := openTx.Call(uintptr(unsafe.Pointer(name)), windows.GENERIC_READ|windows.GENERIC_WRITE, 0,
		0, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0, tx, 0, 0)
	if windows.Handle(h) == windows.InvalidHandle {
		return AccessDenied
	}
	dest, err := checked(os.NewFile(h, "overwrite"))
	if err != nil {
		return err
	}
	defer dest.Close()
	if dest.state != *u.replace || dest.dir() || !dest.singleStream() {
		return VersionMismatch
	}
	if dest.Truncate(0) != nil {
		return AccessDenied
	}
	src := io.NewSectionReader(u.tmp.File, 0, size)
	if err = v.stage(dest, src, size, &expected); err != nil {
		return err
	}
	if ctx.Err() != nil || u.grant.Err() != nil || !v.current() || !confirm(ctx, u.replace.version) {
		return AccessDenied
	}
	return v.commit(func() error {
		if ctx.Err() != nil || u.grant.Err() != nil {
			return AccessDenied
		}
		if err := dest.Close(); err != nil {
			return AccessDenied
		}
		if ok, _, _ := finishTx.Call(tx); ok == 0 {
			return ErrCommitUnknown
		}
		committed = true
		return nil
	})
}
