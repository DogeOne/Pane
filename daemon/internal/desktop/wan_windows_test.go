package desktop

import (
	"strings"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/store"
)

func TestWANPanel(t *testing.T) {
	for _, label := range []string{"外网直连", "Remote Access", "已配对设备 mTLS", "paired devices only", "Tailscale / WireGuard",
		"自定义外网地址", "Custom remote address", "未检测到放行规则", "No allow rule detected", "wan.update", "wan.status", "copyCommand", "wanEndpoints"} {
		if !strings.Contains(page("test", true), label) {
			t.Errorf("missing %q", label)
		}
	}
	c := launch(t, t.TempDir())
	raw := `{"key":"test","id":1,"method":"wan.update","wan":{"enabled":true,"allowOverlay":false,"customEndpoint":"example.net:4343"}}`
	r, ok := parseRequest(raw, "test")
	if !ok {
		t.Fatal("bridge rejected valid request")
	}
	if _, ok = parseRequest(raw, "other"); ok {
		t.Fatal("accepted invalid bridge key")
	}
	var expected store.WANSettings
	r.WAN.Apply(&expected)
	got, err := c.handle(r)
	check(t, err)
	if !got.(admin.WANStatus).Settings.Equal(expected) {
		t.Fatal(got)
	}
	for _, invalid := range []request{{Method: "wan.update"}, {Method: "wan.update", WAN: &admin.WANUpdate{CustomEndpoint: new("invalid")}}} {
		if _, err = c.handle(invalid); err == nil {
			t.Fatal("invalid update accepted")
		}
	}
	got, err = c.handle(request{Method: "wan.status"})
	check(t, err)
	if !got.(admin.WANStatus).Settings.Equal(expected) {
		t.Fatal("invalid edit changed state")
	}
	r.WAN.Enabled = new(false)
	r.WAN.SignalURL = new("https://relay.example")
	r.WAN.STUNServers = &[]string{"stun:stun.example:3478"}
	got, err = c.handle(r)
	check(t, err)
	r.WAN.Apply(&expected)
	status := got.(admin.WANStatus)
	if !status.Settings.Equal(expected) || status.SignalConnected || status.NATType != "unknown" {
		t.Fatal(status)
	}
	got, err = c.handle(request{Method: "wan.probe"})
	check(t, err)
	if st := got.(admin.WANStatus); st.LastProbeUTC == "" || st.SignalHealth != "off" || st.P2PReady || !st.Settings.Equal(expected) {
		t.Fatal(st)
	}
	r.WAN.STUNServers = &[]string{"turn:relay.example:443"}
	if _, err = c.handle(r); err != errSignalSettings {
		t.Fatal("expected invalidSignal", err)
	}
	for _, label := range []string{"wanSignalURL", "wanSTUN", "wanSignalStatus", "自托管信令", "Self-hosted signaling", "signalConnected", "natType", "const ready = wan.p2pReady;"} {
		if !strings.Contains(page("test", false), label) {
			t.Error(label)
		}
	}
}
