package server

import (
	"encoding/json/v2"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/media"
)

// Peer.Handle tracks computation. A delivery also covers encoding, a blocked
// HTTP/2 flow-control window and the final Flush. outputMu synchronizes the
// last call to interrupt with removal before the ResponseWriter is returned.
type delivery struct {
	fileID    string
	interrupt func()
	writing   bool
	abort     *media.Abort
}

func (c *client) track(id string, payload []byte, interrupt func()) (*delivery, error) {
	var ref struct {
		FileID    string `json:"fileId"`
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(payload, &ref) != nil {
		return nil, crypto.ErrWire
	}
	c.outputMu.Lock()
	defer c.outputMu.Unlock()
	if c.outputs[id] != nil {
		return nil, crypto.ErrWire
	}
	if ref.SessionID != "" {
		ref.FileID = c.media.SourceID(player, ref.SessionID)
	}
	d := &delivery{fileID: ref.FileID, interrupt: interrupt}
	c.outputs[id] = d
	return d, nil
}

func (c *client) untrack(id string) {
	c.outputMu.Lock()
	delete(c.outputs, id)
	c.outputMu.Unlock()
}

func (c *client) beginWrite(d *delivery) *media.Abort {
	c.outputMu.Lock()
	defer c.outputMu.Unlock()
	d.writing = true
	return d.abort
}

func (c *client) cancelMedia(id string) {
	c.outputMu.Lock()
	defer c.outputMu.Unlock()
	if d := c.outputs[id]; d != nil {
		d.interrupt()
	}
	c.media.Cancel(id)
}

func (c *client) watchAborts(stop <-chan struct{}, drained chan<- struct{}) {
	defer close(drained)
	for {
		select {
		case <-stop:
			return
		case a := <-c.media.Aborts():
			// Idle readers may have no response to reset. The next response
			// on this connection also signals that cached data is stale.
			c.cacheEpoch.Add(1)
			c.outputMu.Lock()
			for _, d := range c.outputs {
				if d.fileID == a.FileID {
					// Never append an abort to a partial JSON document. Reset
					// that stream so the receiver discards the incomplete body.
					if d.writing {
						d.interrupt()
					} else {
						d.abort = &a
					}
				}
			}
			c.outputMu.Unlock()
		}
	}
}
