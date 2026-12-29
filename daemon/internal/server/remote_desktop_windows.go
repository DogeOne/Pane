package server

import (
	"net/http"

	"pane/daemon/internal/remotedesktop"
	"pane/daemon/internal/transport/mtls"
)

func (c *client) remoteDesktop(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	peer, ok := mtls.Peer(ctx)
	if !ok || !peer.MutualVerification || peer.DeviceID != c.device {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	// The business listener cancels the request on revocation or loss of
	// path admission, including while the loopback probe is in flight.
	info := remotedesktop.ProbeRemote(ctx)
	if ctx.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	send(w, http.StatusOK, info)
}
