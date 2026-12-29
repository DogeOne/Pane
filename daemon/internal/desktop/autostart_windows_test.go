package desktop

import (
	"encoding/json/v2"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// All desktop tests, including the native WebView, use an in-memory key.
type fakeRunKey struct {
	exists                   bool
	value                    string
	creates, writes, deletes int
	access                   uint32
	err                      error
}

func (k *fakeRunKey) open(access uint32, create bool) (runKey, error) {
	if k.err != nil {
		return nil, k.err
	}
	if create {
		k.creates++
		k.exists = true
	}
	if !k.exists {
		return nil, registry.ErrNotExist
	}
	k.access = access
	return k, nil
}

func (k *fakeRunKey) Close() error { k.access = 0; return nil }
func (k *fakeRunKey) GetStringValue(name string) (string, uint32, error) {
	if name != "PaneDesktop" || k.access != registry.QUERY_VALUE {
		return "", 0, os.ErrInvalid
	}
	if k.value == "" {
		return "", 0, registry.ErrNotExist
	}
	return k.value, registry.SZ, nil
}
func (k *fakeRunKey) SetStringValue(name, value string) error {
	if name != "PaneDesktop" || k.access != registry.SET_VALUE {
		return os.ErrInvalid
	}
	k.writes++
	k.value = value
	return nil
}
func (k *fakeRunKey) DeleteValue(name string) error {
	if name != "PaneDesktop" || k.access != registry.SET_VALUE {
		return os.ErrInvalid
	}
	k.deletes++
	if k.value == "" {
		return registry.ErrNotExist
	}
	k.value = ""
	return nil
}

func TestAutostartOptIn(t *testing.T) {
	k := new(fakeRunKey)
	a := autostart{exe: `C:\Program Files\Pane\pane-desktop.exe`, open: k.open}
	const command = `"C:\Program Files\Pane\pane-desktop.exe" --minimized`
	expect := func(enabled bool) {
		t.Helper()
		got, err := a.Enabled()
		if got != enabled || err != nil {
			t.Fatalf("Enabled = %t, %v", got, err)
		}
	}
	set := func(enabled bool) {
		t.Helper()
		got, err := a.SetEnabled(enabled)
		if got != enabled || err != nil {
			t.Fatalf("SetEnabled = %t, %v", got, err)
		}
		expect(enabled)
	}
	expect(false)
	set(false)
	if k.exists || k.creates != 0 || k.writes != 0 || k.deletes != 0 {
		t.Fatal("created a key without consent")
	}
	k.exists = true
	expect(false)
	for _, bad := range []string{`"C:\Old\pane-desktop.exe" --minimized`, "garbage", command + " --other", a.exe, `"C:\Program Files\Pane\pane-desktop.exe" --MINIMIZED`} {
		k.value = bad
		expect(false)
		if k.value != bad || k.creates != 0 || k.writes != 0 || k.deletes != 0 {
			t.Fatal("read changed stale entry")
		}
	}
	set(true)
	if k.value != command || k.writes != 1 {
		t.Fatal("wrong sign-in command", k.value)
	}
	set(false)
	set(false)
	if k.value != "" || k.deletes != 2 || k.creates != 1 {
		t.Fatal("disable recreated or retained value")
	}
	a.exe = "relative.exe"
	if _, err := a.SetEnabled(true); err == nil || k.writes != 1 {
		t.Fatal("accepted relative path")
	}
}

func TestAutostartBridge(t *testing.T) {
	cfg := loopback(t.TempDir())
	k := new(fakeRunKey)
	cfg.openRunKey = k.open
	c, err := Start(cfg)
	check(t, err)
	defer c.Close()
	verify := func(want bool) {
		t.Helper()
		status, err := c.Status()
		check(t, err)
		raw, err := json.Marshal(status)
		check(t, err)
		if status.Autostart != want || !status.AutostartAvailable || !strings.Contains(string(raw), `"autostart":`) {
			t.Fatalf("unexpected status %s", raw)
		}
	}
	verify(false)
	for _, enabled := range []string{"", `,"enabled":null`, `,"enabled":"false"`} {
		r, ok := parseRequest(`{"key":"key","id":1,"method":"setAutostart"`+enabled+`}`, "key")
		if ok {
			if _, err := c.handle(r); err == nil {
				t.Fatal("accepted missing or invalid switch value")
			}
		}
	}
	if k.exists || k.deletes != 0 {
		t.Fatal("startup or invalid request mutated registry")
	}
	for _, val := range []string{"true", "false"} {
		r, ok := parseRequest(`{"key":"key","id":1,"method":"setAutostart","enabled":`+val+`}`, "key")
		if !ok {
			t.Fatal("valid toggle rejected")
		}
		got, err := c.handle(r)
		check(t, err)
		if got != (val == "true") {
			t.Fatalf("toggle returned %v", got)
		}
		verify(val == "true")
	}
	k.err = windows.ERROR_ACCESS_DENIED
	status, err := c.Status()
	check(t, err)
	if status.AutostartAvailable {
		t.Fatal("missing registry error")
	}
	if _, err := c.SetAutostart(true); err == nil || err.Error() != "autostartFailed" {
		t.Fatal("registry error not sanitized")
	}
}

func TestMinimizedSecondLaunchStaysHidden(t *testing.T) {
	cfg := loopback(t.TempDir())
	cfg.StartMinimized = true
	first, err := acquireInstance(className(cfg.DataDir))
	check(t, err)
	defer windows.CloseHandle(first)
	// No window exists. Trying to activate one would return errExistingWindow.
	check(t, Run(t.Context(), cfg))
}
