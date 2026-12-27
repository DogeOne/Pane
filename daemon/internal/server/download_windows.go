package server

import (
	"context"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/transfer"
)

// Each request holds its own reader until Flush. One successful chunk also
// keeps the handle pinned between requests on this connection. A late chunk
// must not reinstall that idle reference after a concurrent finish.
type download struct {
	active   int
	finished bool
	idle     *files.VerifiedReader
}

func (c *client) beginDownload(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, d := range c.downloads {
		if d.active == 0 {
			select {
			case <-d.idle.Done():
				delete(c.downloads, key)
			default:
			}
		}
	}
	d := c.downloads[id]
	if d == nil {
		d = &download{}
		c.downloads[id] = d
	}
	d.active++
}

func (c *client) endDownload(id string, src *files.VerifiedReader, terminal, delivered bool) {
	c.mu.Lock()
	d := c.downloads[id]
	d.active--
	d.finished = d.finished || terminal
	if delivered && !d.finished && d.idle == nil {
		d.idle, src = src, nil
	}
	var idle *files.VerifiedReader
	if d.active == 0 && (d.finished || d.idle == nil) {
		delete(c.downloads, id)
		idle = d.idle
	}
	c.mu.Unlock()
	if idle != nil {
		idle.Close()
	}
	if src != nil {
		src.Close()
	}
}

func (c *client) download(ctx context.Context, op string, data []byte, interrupt func()) (any, func(bool), error) {
	var id string
	var src *files.VerifiedReader
	var result any
	var err error
	terminal := op == "files/download/finish"
	if terminal {
		var req transfer.FinishDownload
		if parse(data, &req) != nil {
			return nil, nil, crypto.ErrWire
		}
		id = req.FileID
		c.beginDownload(id)
		result, src, err = req.FinishForDelivery(ctx, c.server.registry, c.device)
	} else {
		var req transfer.Download
		if parse(data, &req) != nil {
			return nil, nil, crypto.ErrWire
		}
		id = req.FileID
		c.beginDownload(id)
		result, src, err = req.ReadForDelivery(c.server.registry, c.device)
	}
	if err != nil {
		c.endDownload(id, nil, terminal, false)
		return nil, nil, err
	}

	// A timestamp change or grant loss can occur while HTTP/2 waits for
	// credit, even after playback has stopped monitoring this file.
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-src.Done():
				interrupt()
				return
			case <-tick.C:
				if _, err := src.ReadAt(nil, 0); err != nil {
					interrupt()
					return
				}
			}
		}
	}()
	return result, func(delivered bool) {
		close(stop)
		<-done
		c.endDownload(id, src, terminal, delivered)
	}, nil
}
