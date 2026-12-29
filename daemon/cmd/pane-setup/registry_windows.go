package main

import (
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"pane/daemon/internal/version"
)

const (
	appID        = "DogeOne.Pane"
	uninstallKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\` + appID
	runKey       = `Software\Microsoft\Windows\CurrentVersion\Run`
	runName      = "PaneDesktop"
)

// The release smoke install and tests never instantiate the HKCU store.
type registryStore interface {
	register(map[string]string, map[string]uint32) error
	location() (string, error)
	unregister() error
	runCommand() (string, error)
	deleteRun() error
}

type currentUser struct{}

type memoryRegistry struct {
	values  map[string]string
	numbers map[string]uint32
	run     string
}

func (m *memoryRegistry) register(values map[string]string, numbers map[string]uint32) error {
	m.values, m.numbers = values, numbers
	return nil
}
func (m *memoryRegistry) location() (string, error)   { return m.values["InstallLocation"], nil }
func (m *memoryRegistry) unregister() error           { m.values, m.numbers = nil, nil; return nil }
func (m *memoryRegistry) runCommand() (string, error) { return m.run, nil }
func (m *memoryRegistry) deleteRun() error            { m.run = ""; return nil }

func (currentUser) register(values map[string]string, numbers map[string]uint32) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, uninstallKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	for name, value := range values {
		if err = key.SetStringValue(name, value); err != nil {
			return err
		}
	}
	for name, value := range numbers {
		if err = key.SetDWordValue(name, value); err != nil {
			return err
		}
	}
	return nil
}

func readValue(path, name string) (string, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, path, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer key.Close()
	value, kind, err := key.GetStringValue(name)
	if errors.Is(err, registry.ErrNotExist) || errors.Is(err, registry.ErrUnexpectedType) {
		return "", nil
	}
	if err == nil && kind == registry.EXPAND_SZ {
		return registry.ExpandString(value)
	}
	return value, err
}

func (currentUser) location() (string, error)   { return readValue(uninstallKey, "InstallLocation") }
func (currentUser) runCommand() (string, error) { return readValue(runKey, runName) }
func (currentUser) deleteRun() error {
	key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.DeleteValue(runName)
}
func (currentUser) unregister() error { return registry.DeleteKey(registry.CURRENT_USER, uninstallKey) }

func (s *setup) register(dir string, bytes int64) error {
	return s.reg.register(map[string]string{
		"DisplayName": "Pane", "DisplayVersion": version.Version, "Publisher": "DogeOne",
		"URLInfoAbout": "https://github.com/DogeOne/Pane",
		"DisplayIcon":  filepath.Join(dir, "Pane.exe") + ",0", "InstallLocation": dir,
		"UninstallString": `"` + filepath.Join(dir, uninstaller) + `" --uninstall`,
	}, map[string]uint32{"EstimatedSize": uint32((bytes + 1023) / 1024), "NoModify": 1, "NoRepair": 1})
}

func (s *setup) unregister(dir string) error {
	command, err := s.reg.runCommand()
	if err != nil {
		return err
	}
	if command != "" {
		args, err := windows.DecomposeCommandLine(command)
		if err == nil && len(args) > 0 && directChild(dir, args[0]) {
			if err = s.reg.deleteRun(); err != nil && !errors.Is(err, registry.ErrNotExist) {
				return err
			}
		}
	}
	location, err := s.reg.location()
	if err != nil {
		return err
	}
	if strings.EqualFold(filepath.Clean(location), dir) {
		if err = s.reg.unregister(); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
	}
	return nil
}
