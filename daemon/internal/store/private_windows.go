package store

import (
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// OpenLedgerDB applies the same dedicated, current-user-only directory policy
// as the identity store. Only one daemon may perform crash recovery. Holding a
// no-share handle to the sidecar also protects against a second live opener.
func OpenLedgerDB(path string) (*sql.DB, func() error, error) {
	abs, err := filepath.Abs(path)
	if err != nil || path == "" {
		return nil, nil, errPrivateStore
	}
	if _, err = prepareAnchor(abs); err != nil {
		return nil, nil, err
	}
	h, err := lockLedger(abs)
	if err != nil {
		return nil, nil, err
	}
	file := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(abs)}
	db, err := sql.Open("sqlite", file.String()+"?_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)&_txlock=immediate")
	if err != nil {
		windows.CloseHandle(h)
		return nil, nil, err
	}
	closeDB := func() error { return errors.Join(db.Close(), windows.CloseHandle(h)) }
	db.SetMaxOpenConns(1)
	var mode string
	if err = db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		closeDB()
		return nil, nil, errors.New("ledger WAL unavailable")
	}
	return db, closeDB, nil
}

// Offline repair must hold exactly the same no-share handle as the daemon,
// without opening the operations database or running its recovery code.
func lockLedger(abs string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(abs + ".lock")
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_ALWAYS,
		windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}
