package admin

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/pairing"
)

type InviteRequest struct {
	TTL  string `json:"ttl"`
	Hint string `json:"lanHint"`
}

type Decision struct {
	Comparison pairing.Comparison `json:"comparison"`
	Approve    bool               `json:"approve"`
}

type pending struct {
	ready    chan struct{}
	display  pairing.Comparison
	decision chan bool
	result   error
	decided  bool
	timer    *time.Timer
	expired  chan struct{}
}

type Pairing struct {
	Host    *pairing.Host
	mu      sync.Mutex
	pending map[string]*pending
	closed  bool
}

func NewPairing(host *pairing.Host) *Pairing {
	return &Pairing{Host: host, pending: make(map[string]*pending)}
}

func (p *Pairing) invite(req InviteRequest) (pairing.Invite, error) {
	var hints []string
	if req.Hint != "" {
		host, port, err := net.SplitHostPort(req.Hint)
		n, e := strconv.ParseUint(port, 10, 16)
		if err != nil || host == "" || e != nil || n == 0 || len(host) > 253 {
			return pairing.Invite{}, pairing.ErrInvite
		}
		hints = []string{req.Hint}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.pending) >= 16 {
		return pairing.Invite{}, pairing.ErrLimited
	}
	ttl, err := time.ParseDuration(req.TTL)
	if err != nil {
		return pairing.Invite{}, pairing.ErrInvite
	}
	i, err := p.Host.CreateInviteTTL(ttl, hints...)
	if err != nil {
		return i, err
	}
	digest, err := crypto.Digest(i)
	if err != nil {
		return i, err
	}
	q := &pending{ready: make(chan struct{}), decision: make(chan bool, 1), result: pairing.ErrInvite, expired: make(chan struct{})}
	p.pending[digest] = q
	until, _ := crypto.ParseUTC(i.ExpiresAt)
	q.timer = time.AfterFunc(time.Until(until), func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.pending[digest] == q {
			delete(p.pending, digest)
			close(q.expired)
		}
	})
	return i, nil
}

// Approve is called only after the two identity proofs have been verified.
// Bind the local decision to both the QR and exact signed transcript.
func (p *Pairing) Approve(ctx context.Context, d pairing.Comparison) (bool, bool) {
	p.mu.Lock()
	q := p.pending[d.InviteDigest]
	if q == nil || q.display.TranscriptDigest != "" {
		p.mu.Unlock()
		return false, false
	}
	q.display = d
	close(q.ready)
	p.mu.Unlock()
	select {
	case yes := <-q.decision:
		return yes, yes
	case <-ctx.Done():
	case <-q.expired:
	}
	return false, false
}

func (p *Pairing) Finished(d pairing.Comparison, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if q := p.pending[d.InviteDigest]; q != nil && q.display == d {
		delete(p.pending, d.InviteDigest)
		q.timer.Stop()
		q.result = err
		close(q.expired)
	}
}

func (p *Pairing) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for id, q := range p.pending {
		q.timer.Stop()
		delete(p.pending, id)
		close(q.expired)
	}
}

func (p *Pairing) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/pair/invite":
		req, err := Read[InviteRequest](r)
		if err == nil {
			i, e := p.invite(req)
			Reply(w, i, e)
			return
		}
	case "/pair/wait":
		req, err := Read[ID](r)
		p.mu.Lock()
		q := p.pending[req.ID]
		p.mu.Unlock()
		if err == nil && q != nil {
			select {
			case <-q.ready:
				Reply(w, q.display, nil)
				return
			case <-q.expired:
			case <-r.Context().Done():
			}
		}
	case "/pair/decide":
		d, err := Read[Decision](r)
		p.mu.Lock()
		q := p.pending[d.Comparison.InviteDigest]
		ok := err == nil && q != nil && !q.decided && q.display == d.Comparison && q.display.TranscriptDigest != ""
		if ok {
			q.decided = true
			q.decision <- d.Approve
		}
		p.mu.Unlock()
		if ok {
			select {
			case <-q.expired:
				result := q.result
				if !d.Approve && result == pairing.ErrApproval {
					result = nil
				}
				Reply(w, struct{}{}, result)
				return
			case <-r.Context().Done():
			}
		}
	}
	w.WriteHeader(http.StatusBadRequest)
}
