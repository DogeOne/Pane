package server

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"pane/daemon/internal/files"
	"pane/daemon/internal/media"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/transfer"
	"pane/daemon/internal/transport/mtls"
)

type client struct {
	server   *Server
	device   string
	media    *media.Peer
	close    func()
	closing  bool // protected by server.mu
	requests sync.WaitGroup

	outputMu   sync.Mutex
	outputs    map[string]*delivery
	cacheEpoch atomic.Uint64

	mu        sync.Mutex
	downloads map[string]*download
	uploads   map[string]*upload
}
type upload struct {
	session *transfer.Session
	expires time.Time
	timer   *time.Timer
}

func (s *Server) client(ctx context.Context) *client {
	binding, _ := mtls.Peer(ctx)
	_, life := mtls.Link(ctx)
	return s.sessionClient(ctx, life, binding.DeviceID)
}

func (s *Server) sessionClient(ctx, life context.Context, device string) *client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if life.Err() != nil || ctx.Err() != nil || s.closed.Load() {
		return nil
	}
	c := s.clients[life]
	if c == nil {
		// Serialize creation with the admin's final sweep after store revocation.
		if _, err := s.db.Peer(device); err != nil {
			return nil
		}
		// LAN admission validates each request. Keep the socket covered in
		// between streams too, while playback and transfers can remain live.
		// WAN already retains its own permit in admitWAN.
		var stopLAN func()
		if path, ok := ctx.Value(pathKey{}).(netguard.Connection); ok && path.State == netguard.LAN {
			conn, _ := mtls.Link(ctx)
			addr := conn.LocalAddr().(*net.TCPAddr).AddrPort().Addr()
			valid, revoke := context.WithCancel(life)
			unsubscribe, err := s.network.Subscribe(netguard.AddressFamily(addr), revoke)
			if err != nil {
				revoke()
				return nil
			}
			context.AfterFunc(valid, func() { _ = conn.Close() })
			stopLAN = func() { unsubscribe(); revoke() }
		}
		c = &client{server: s, device: device, media: s.engine.Connect(life, device, media.Client{}),
			outputs:   make(map[string]*delivery),
			downloads: make(map[string]*download), uploads: make(map[string]*upload)}
		stop, drained := make(chan struct{}), make(chan struct{})
		go c.watchAborts(stop, drained)
		c.close = sync.OnceFunc(func() {
			s.mu.Lock()
			c.closing = true
			s.mu.Unlock()
			if stopLAN != nil {
				stopLAN()
			}
			c.media.Close()
			close(stop)
			<-drained
			c.requests.Wait()
			c.mu.Lock()
			for _, u := range c.uploads {
				u.timer.Stop()
				_ = u.session.Close()
			}
			c.uploads = nil
			c.mu.Unlock()
			for _, d := range c.downloads {
				_ = d.idle.Close()
			}
			s.mu.Lock()
			delete(s.clients, life)
			s.mu.Unlock()
		})
		s.clients[life] = c
		context.AfterFunc(life, c.close)
	}
	if c.closing {
		return nil
	}
	c.requests.Add(1)
	return c
}

func (s *Server) closeClients(device string) {
	s.mu.Lock()
	var active []*client
	for _, c := range s.clients {
		if device == "" || device == c.device {
			active = append(active, c)
		}
	}
	s.mu.Unlock()
	for _, c := range active {
		c.close()
	}
}

func (s *Server) serveBusiness(w http.ResponseWriter, r *http.Request) {
	if !s.direct(w, r, s.businessListener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := s.client(r.Context())
		if c == nil {
			panic(http.ErrAbortHandler)
		}
		defer c.requests.Done()
		c.handle(w, r)
	})) {
		w.WriteHeader(http.StatusForbidden)
	}
}

func (c *client) startUpload(req transfer.Upload) (transfer.Ready, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	active := 0
	for _, u := range c.uploads {
		if u.session.PublishedName() == "" {
			active++
		}
	}
	if active >= 16 || len(c.uploads) >= 256 {
		return transfer.Ready{}, files.AccessDenied
	}
	session, ready, err := transfer.Start(c.server.registry, c.device, req)
	if err != nil {
		return ready, err
	}
	u := &upload{session: session, expires: time.Now().Add(2 * time.Minute)}
	c.uploads[ready.UploadID] = u
	u.timer = time.AfterFunc(2*time.Minute, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.uploads[ready.UploadID] != u {
			return
		}
		if left := time.Until(u.expires); left > 0 {
			u.timer.Reset(left)
			return
		}
		_ = u.session.Close()
		delete(c.uploads, ready.UploadID)
	})
	return ready, nil
}

func (c *client) upload(id string) (*transfer.Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	u := c.uploads[id]
	if u == nil || !u.expires.After(time.Now()) {
		return nil, files.AccessDenied
	}
	u.expires = time.Now().Add(2 * time.Minute)
	return u.session, nil
}
