package desktop

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const (
	runPath  = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue = "PaneDesktop"
)

type runKey interface {
	GetStringValue(string) (string, uint32, error)
	SetStringValue(string, string) error
	DeleteValue(string) error
	Close() error
}

type openRunKey func(access uint32, create bool) (runKey, error)

func currentUserRunKey(access uint32, create bool) (runKey, error) {
	if create {
		key, _, err := registry.CreateKey(registry.CURRENT_USER, runPath, access)
		return key, err
	}
	return registry.OpenKey(registry.CURRENT_USER, runPath, access)
}

type autostart struct {
	exe  string
	open openRunKey
}

func (a autostart) command() (string, error) {
	if !filepath.IsAbs(a.exe) || !strings.EqualFold(filepath.Ext(a.exe), ".exe") || strings.ContainsAny(a.exe, "\"\x00") {
		return "", os.ErrInvalid
	}
	return `"` + a.exe + `" --minimized`, nil
}

// Enabled is read-only, including when the executable has moved. Only an
// explicit opt-in can create or replace our entry.
func (a autostart) Enabled() (bool, error) {
	key, err := a.open(registry.QUERY_VALUE, false)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer key.Close()
	value, typ, err := key.GetStringValue(runValue)
	if errors.Is(err, registry.ErrNotExist) || errors.Is(err, registry.ErrUnexpectedType) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	command, err := a.command()
	if err != nil {
		return false, err
	}
	// Paths are case-insensitive, Go flag names are case-sensitive.
	return typ == registry.SZ && strings.HasSuffix(value, " --minimized") && strings.EqualFold(value, command), nil
}

func (a autostart) SetEnabled(enable bool) (bool, error) {
	if enable {
		command, err := a.command()
		if err != nil {
			return false, err
		}
		key, err := a.open(registry.SET_VALUE, true)
		if err != nil {
			return false, err
		}
		defer key.Close()
		err = key.SetStringValue(runValue, command)
		return err == nil, err
	}
	key, err := a.open(registry.SET_VALUE, false)
	if err == nil {
		defer key.Close()
		err = key.DeleteValue(runValue)
	}
	if errors.Is(err, registry.ErrNotExist) {
		err = nil
	}
	return false, err
}
