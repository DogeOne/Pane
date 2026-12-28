package desktop

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	qr "github.com/skip2/go-qrcode"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/pairing"
)

var (
	errPair  = errors.New("pairFailed")
	errHint  = errors.New("invalidHint")
	errStale = errors.New("stalePair")
)

type Invite struct {
	InviteURI string `json:"inviteUri"`
	QRSVG     string `json:"qrSvg"`
	LANHint   string `json:"lanHint"`
	ExpiresAt string `json:"expiresAt"`
}

type PairState struct {
	State            string `json:"state"`
	ExpiresAt        string `json:"expiresAt,omitempty"`
	SAS              string `json:"sas,omitempty"`
	PhoneDeviceID    string `json:"phoneDeviceId,omitempty"`
	TranscriptDigest string `json:"transcriptDigest,omitempty"`
}

type attempt struct {
	id         admin.ID
	expires    time.Time
	comparison pairing.Comparison
	cancel     context.CancelFunc
}

// reset is called with pairMu held. Only the current attempt can publish
// results, even if an old long poll returns after the next invite starts.
func (c *Controller) reset(state string) {
	if c.pending != nil {
		c.pending.cancel()
		c.pending = nil
	}
	c.state = PairState{State: state}
}

func (c *Controller) StartPairing(ttl time.Duration, lanHint string) (Invite, error) {
	c.pairMu.Lock()
	defer c.pairMu.Unlock()
	if c.pending != nil || ttl <= 0 || ttl > pairing.MaxLifetime || c.ctx.Err() != nil {
		return Invite{}, errPair
	}
	lanHint = strings.TrimSpace(lanHint)
	if lanHint == "" {
		s, err := c.Status()
		if err != nil {
			return Invite{}, err
		}
		lanHint = s.LANHint
	}
	if lanHint != "" {
		a, err := netip.ParseAddrPort(lanHint)
		if err != nil || a.Port() == 0 || a.Addr().Zone() != "" || (!a.Addr().IsPrivate() && !a.Addr().IsLoopback()) {
			return Invite{}, errHint
		}
	}
	var i pairing.Invite
	req := admin.InviteRequest{TTL: ttl.String(), Hint: lanHint}
	if c.call("pair/invite", req, &i) != nil {
		return Invite{}, errPair
	}
	data, err := crypto.Canonical(i)
	if err != nil {
		return Invite{}, errPair
	}
	expires, err := crypto.ParseUTC(i.ExpiresAt)
	if err != nil {
		return Invite{}, errPair
	}
	uri := "pane://pair?invite=" + crypto.Encode(data)
	svg, err := qrSVG(uri)
	if err != nil {
		return Invite{}, errPair
	}
	ctx, cancel := context.WithDeadline(c.ctx, expires)
	a := &attempt{id: admin.ID{ID: crypto.SHA256(data)}, expires: expires, cancel: cancel}
	c.pending = a
	c.state = PairState{State: "waiting_scan", ExpiresAt: i.ExpiresAt}
	c.wg.Go(func() { c.awaitPhone(ctx, a) })
	return Invite{uri, svg, lanHint, i.ExpiresAt}, nil
}

func (c *Controller) awaitPhone(ctx context.Context, a *attempt) {
	var d pairing.Comparison
	err := c.client.Call(ctx, "pair/wait", a.id, &d)
	c.pairMu.Lock()
	if c.pending != a {
		c.pairMu.Unlock()
		return
	}
	if err == nil && ctx.Err() == nil && d.InviteDigest == a.id.ID && crypto.ValidDigest(d.TranscriptDigest) && len(d.SAS) == 6 {
		a.comparison = d
		c.state = PairState{State: "confirm_sas", ExpiresAt: c.state.ExpiresAt, SAS: d.SAS, PhoneDeviceID: d.PhoneDeviceID, TranscriptDigest: d.TranscriptDigest}
		select {
		case c.compare <- struct{}{}:
		default:
		}
		c.pairMu.Unlock()
		_ = c.client.Call(ctx, "pair/closed", a.id, nil)
		c.pairMu.Lock()
	}
	if c.pending == a {
		c.pairFailed()
	}
	c.pairMu.Unlock()
}

func (c *Controller) pairFailed() {
	if time.Now().Before(c.pending.expires) {
		c.reset("error")
	} else {
		c.reset("expired")
	}
}

func (c *Controller) PairingState() PairState {
	c.pairMu.Lock()
	defer c.pairMu.Unlock()
	if c.pending != nil && !time.Now().Before(c.pending.expires) {
		c.reset("expired")
	}
	return c.state
}

func (c *Controller) DecidePairing(approve bool) error {
	return c.decide(approve, c.PairingState().TranscriptDigest)
}

// The WebView must echo the digest displayed with the clicked SAS. The
// remainder of the comparison always comes from the signed exchange.
func (c *Controller) decide(approve bool, digest string) error {
	c.pairMu.Lock()
	defer c.pairMu.Unlock()
	a := c.pending
	if a == nil || c.state.State != "confirm_sas" || digest == "" || digest != a.comparison.TranscriptDigest {
		return errStale
	}
	if !time.Now().Before(a.expires) {
		c.reset("expired")
		return errStale
	}
	if c.call("pair/decide", admin.Decision{Comparison: a.comparison, Approve: approve}, nil) != nil {
		c.pairFailed()
		return errPair
	}
	if approve {
		c.reset("succeeded")
	} else {
		c.reset("rejected")
	}
	return nil
}

func (c *Controller) CancelPairing() error {
	c.pairMu.Lock()
	defer c.pairMu.Unlock()
	defer c.reset("idle")
	if c.pending != nil {
		return c.call("pair/cancel", c.pending.id, nil)
	}
	return nil
}

// Keep the encoder's four-module quiet zone and merge horizontal runs.
func qrSVG(uri string) (string, error) {
	code, err := qr.New(uri, qr.Medium)
	if err != nil {
		return "", err
	}
	bits := code.Bitmap()
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges"><rect width="100%%" height="100%%" fill="white"/><path d="`, len(bits), len(bits))
	for y, row := range bits {
		for x := 0; x < len(row); {
			if !row[x] {
				x++
				continue
			}
			start := x
			for x < len(row) && row[x] {
				x++
			}
			fmt.Fprintf(&b, "M%d %dh%dv1H%dz", start, y, x-start, start)
		}
	}
	b.WriteString(`"/></svg>`)
	return b.String(), nil
}
