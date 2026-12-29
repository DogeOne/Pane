package desktop

import (
	_ "embed"
	"encoding/json/v2"
	"strings"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/files"
	"pane/daemon/internal/store"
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
	Path          string                     `json:"path"`
	Permissions   files.Permissions          `json:"permissions"`
	WAN           *store.WANSettings         `json:"wan"`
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
	case "status":
		return c.Status()
	case "remoteControl.update", "remoteControl.stop":
		var status admin.RemoteControlStatus
		var err error
		if r.Method == "remoteControl.stop" {
			err = c.call("remote-control/stop", nil, &status)
		} else if r.RemoteControl != nil {
			err = c.call("remote-control/update", r.RemoteControl, &status)
		} else {
			return nil, errAdmin
		}
		return status, err
	case "setAutostart":
		if r.Enabled == nil {
			return nil, errAdmin
		}
		return c.SetAutostart(*r.Enabled)
	case "wan.status":
		return c.WANStatus()
	case "wan.update":
		if r.WAN == nil {
			return nil, errAdmin
		}
		if len(r.WAN.STUNServers) > 4 || len(r.WAN.SignalURL) > 512 {
			return nil, errSignalSettings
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
		return c.RecycleTrash(r.IDs)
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

// Serialize mutations off the STA. Only the window thread touches COM.
func (w *window) serveRequests(done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case r := <-w.requests:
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
