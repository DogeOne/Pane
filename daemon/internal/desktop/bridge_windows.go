package desktop

import (
	_ "embed"
	"encoding/json/v2"
	"strings"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/files"
)

//go:embed ui/index.html
var html string

//go:embed ui/app.css
var css string

//go:embed ui/app.js
var javascript string

func page(key string, chinese bool) string {
	lang := "en"
	if chinese {
		lang = "zh-CN"
	}
	return strings.NewReplacer("{{lang}}", lang, "{{nonce}}", key, "{{style}}", css, "{{script}}", javascript).Replace(html)
}

type request struct {
	Key           string                     `json:"key"`
	ID            uint32                     `json:"id"`
	Method        string                     `json:"method"`
	Chinese       bool                       `json:"chinese"`
	Enabled       *bool                      `json:"enabled"`
	Hint          string                     `json:"hint"`
	Digest        string                     `json:"digest"`
	Target        string                     `json:"target"`
	IDs           []string                   `json:"ids"`
	ReviewRefs    map[string]string          `json:"reviewRefs"`
	Path          string                     `json:"path"`
	Permissions   files.Permissions          `json:"permissions"`
	WAN           *admin.WANUpdate           `json:"wan"`
	RemoteControl *admin.RemoteControlUpdate `json:"remoteControl"`
}
type reply struct {
	ID    uint32 `json:"id"`
	Value any    `json:"value"`
	Error string `json:"error,omitempty"`
}

func parseRequest(input, key string) (request, bool) {
	var r request
	if len(input) > 64<<10 || json.Unmarshal([]byte(input), &r, json.RejectUnknownMembers(true)) != nil || r.ID == 0 || r.Key != key || key == "" {
		return request{}, false
	}
	return r, true
}

func answer(id uint32, value any, err error) reply {
	if err != nil {
		return reply{ID: id, Error: err.Error()}
	}
	return reply{ID: id, Value: value}
}

// Explicit allowlist. The optional signal origin is a WAN setting only.
// It never selects the admin host or a WebView navigation target.
func (c *Controller) handle(r request) (any, error) {
	switch r.Method {
	case "startup.status", "startup.retry", "startup.forget":
		return c.recoverStartup(r)
	}
	if !c.running.Load() {
		return nil, errAdmin
	}
	switch r.Method {
	case "status":
		return c.Status()
	case "media.recheck":
		return c.checkMedia(true), nil
	case "update.status", "update.check", "update.install":
		status, err := c.client.Update(c.ctx, strings.TrimPrefix(r.Method, "update."))
		if err != nil {
			return nil, errAdmin
		}
		return status, nil
	case "remoteControl.stop":
		return c.host.StopRemoteControl(), nil
	case "remoteControl.update":
		var status admin.RemoteControlStatus
		if r.RemoteControl == nil {
			return nil, errAdmin
		}
		err := c.call("remote-control/update", r.RemoteControl, &status)
		return status, err
	case "setAutostart":
		if r.Enabled == nil {
			return nil, errAdmin
		}
		return c.SetAutostart(*r.Enabled)
	case "wan.status":
		return c.WANStatus()
	case "wan.probe":
		status, err := c.client.ProbeWAN(c.ctx)
		if err != nil {
			return nil, errAdmin
		}
		return status, nil
	case "wan.update":
		if r.WAN == nil || *r.WAN == (admin.WANUpdate{}) {
			return nil, errAdmin
		}
		return c.UpdateWAN(*r.WAN)
	case "shares":
		return c.ListShares()
	case "add":
		return nil, c.AddShare(r.Target, r.Path, r.Permissions)
	case "share.update":
		return nil, c.UpdateShare(r.Target, r.Permissions)
	case "remove":
		return nil, c.RemoveShare(r.Target)
	case "trash":
		return c.ListTrash()
	case "restoreTrash":
		return nil, c.RestoreTrash(r.Target)
	case "recycleTrash":
		return c.RecycleTrash(r.IDs, r.ReviewRefs)
	case "pruneTrash":
		return c.PruneTrash()
	case "devices":
		return c.ListDevices()
	case "revoke":
		return nil, c.RevokeDevice(r.Target)
	case "invite":
		return c.StartPairing(5*time.Minute, r.Hint)
	case "state":
		return c.PairingState(), nil
	case "approve", "reject":
		return nil, c.decide(r.Method == "approve", r.Digest)
	case "cancel":
		return nil, c.CancelPairing()
	}
	return nil, errAdmin
}

// Separate bounded queues prevent slow panel work (including shell recycle)
// from delaying host status or an emergency stop. COM stays on the STA.
func (w *window) queue(method string) chan request {
	switch method {
	case "remoteControl.stop":
		return w.stops
	case "status", "media.recheck", "setAutostart", "remoteControl.update":
		return w.hostRequests
	case "update.status", "update.install", "update.check":
		return w.updates
	default:
		return w.requests
	}
}

func (w *window) serveRequests(done <-chan struct{}, requests <-chan request) {
	for {
		select {
		case <-done:
			return
		case r := <-requests:
			value, err := w.c.handle(r)
			select {
			case <-done:
				return
			case w.replies <- answer(r.ID, value, err):
				postMessage.Call(w.hwnd, wmReply, 0, 0)
			}
		}
	}
}
