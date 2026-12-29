package desktop

import (
	"testing"

	"pane/daemon/internal/admin"
)

func TestRemoteControlBridge(t *testing.T) {
	c := launch(t, t.TempDir())
	status, err := c.Status()
	check(t, err)
	if status.RemoteControl.Settings.Enabled || status.RemoteControl.Settings.AllowAudio || status.RemoteControl.ActiveSession {
		t.Fatal(status.RemoteControl)
	}
	if _, err := c.handle(request{Method: "remoteControl.update"}); err == nil {
		t.Fatal("missing update accepted")
	}
	for _, raw := range []string{
		`{"id":1,"key":"test","method":"remoteControl.update","remoteControl":{"allowClipboard":false}}`,
		`{"id":2,"key":"test","method":"remoteControl.update","remoteControl":{"enabled":true,"allowAudio":true}}`,
		`{"id":3,"key":"test","method":"remoteControl.stop"}`,
		`{"id":4,"key":"test","method":"remoteControl.update","remoteControl":{"enabled":false,"allowAudio":false}}`,
	} {
		r, ok := parseRequest(raw, "test")
		if !ok {
			t.Fatal(raw)
		}
		response, err := c.handle(r)
		check(t, err)
		state := response.(admin.RemoteControlStatus)
		if state.Settings.Enabled != (r.ID == 2 || r.ID == 3) || state.Settings.AllowAudio != state.Settings.Enabled || state.ActiveSession || state.Settings.AllowClipboard || !state.Settings.AllowInput {
			t.Fatal(state)
		}
	}
}
