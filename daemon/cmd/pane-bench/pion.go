package main

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
)

func exchange(ctx context.Context, from, to *webrtc.PeerConnection, desc webrtc.SessionDescription) error {
	gathered := webrtc.GatheringCompletePromise(from)
	if err := from.SetLocalDescription(desc); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-gathered:
		return to.SetRemoteDescription(*from.LocalDescription())
	}
}

func (b *benchmark) pion() (link, error) {
	var settings webrtc.SettingEngine
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.LoggerFactory = &logging.DefaultLoggerFactory{DefaultLogLevel: logging.LogLevelDisabled}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(settings))
	from, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return link{}, err
	}
	to, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		from.Close()
		return link{}, err
	}
	closeLink := func() { from.Close(); to.Close() }
	success := false
	defer func() {
		if !success {
			closeLink()
		}
	}()
	ctx, cancel := context.WithTimeout(b.ctx, 10*time.Second)
	defer cancel()
	ready := make(chan struct{}, 2)
	to.OnDataChannel(func(dc *webrtc.DataChannel) {
		dc.OnMessage(func(m webrtc.DataChannelMessage) {
			reply, err := b.receive(m.Data)
			if err == nil && len(reply) > 0 {
				err = dc.Send(reply)
			}
			b.fail(err)
		})
		dc.OnOpen(func() { ready <- struct{}{} })
	})
	dc, err := from.CreateDataChannel("pane", nil)
	if err != nil {
		return link{}, err
	}
	dc.OnMessage(func(m webrtc.DataChannelMessage) { b.fail(b.pong(m.Data)) })
	dc.OnOpen(func() { ready <- struct{}{} })
	dc.SetBufferedAmountLowThreshold(low)
	dc.OnBufferedAmountLow(b.lowWater)
	offer, err := from.CreateOffer(nil)
	if err != nil {
		return link{}, err
	}
	if err = exchange(ctx, from, to, offer); err != nil {
		return link{}, err
	}
	answer, err := to.CreateAnswer(nil)
	if err != nil {
		return link{}, err
	}
	if err = exchange(ctx, to, from, answer); err != nil {
		return link{}, err
	}
	for range 2 {
		select {
		case <-ready:
		case <-ctx.Done():
			return link{}, ctx.Err()
		}
	}
	for _, peer := range []*webrtc.PeerConnection{from, to} {
		pair, err := peer.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
		if err != nil || pair == nil || pair.Local.Typ != webrtc.ICECandidateTypeHost || pair.Remote.Typ != webrtc.ICECandidateTypeHost ||
			!net.ParseIP(pair.Local.Address).IsLoopback() || !net.ParseIP(pair.Remote.Address).IsLoopback() {
			return link{}, errors.New("expected loopback host pair")
		}
	}
	success = true
	return link{send: dc.Send, buffered: dc.BufferedAmount, close: closeLink}, nil
}
