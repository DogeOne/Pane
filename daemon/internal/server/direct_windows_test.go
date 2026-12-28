package server

import (
	"net"
	"net/netip"
	"testing"
)

func TestSocketEvidence(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	peer, err := net.Dial("tcp4", l.Addr().String())
	must(t, err)
	defer peer.Close()
	conn, err := l.Accept()
	must(t, err)
	defer conn.Close()
	local := endpoint(peer.RemoteAddr().(*net.TCPAddr).AddrPort())
	remote := endpoint(peer.LocalAddr().(*net.TCPAddr).AddrPort())
	if !socketMatches(conn, local, remote) || socketMatches(conn, remote, local) || socketMatches(conn, local, netip.AddrPort{}) {
		t.Fatal("Winsock endpoint mismatch")
	}
	must(t, conn.Close())
	if socketMatches(conn, local, remote) {
		t.Fatal("closed socket accepted")
	}
}
