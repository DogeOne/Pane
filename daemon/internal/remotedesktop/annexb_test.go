package remotedesktop

import (
	"bytes"
	"io"
	"testing"
	"testing/iotest"
)

func nal(parts ...byte) []byte {
	return append([]byte{0, 0, 0, 1}, parts...)
}

func TestSplitAnnexB(t *testing.T) {
	sps, pps := nal(0x67, 0x11), nal(0x68, 0x22)
	aud, sei := nal(9, 0xf0), nal(6, 0x80)
	idr, p, extra := nal(0x65, 0x80), nal(0x41, 0x80, 0, 0, 3, 1), nal(0x41, 0x40)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	changed := nal(0x68, 0x33)
	src := join(aud, sps[1:], pps, sei[1:], idr, p[1:], extra, idr[1:], changed, p, idr)
	want := []Frame{
		{Payload: join(aud, sei, sps, pps, idr), Flags: FlagKeyframe},
		{Payload: join(p, extra)},
		{Payload: join(sps, pps, idr), Flags: FlagKeyframe},
		{Payload: join(sps, changed, p)},
		{Payload: join(sps, changed, idr), Flags: FlagKeyframe},
	}
	for _, rd := range []io.Reader{bytes.NewReader(src), iotest.OneByteReader(bytes.NewReader(src)), iotest.DataErrReader(bytes.NewReader(src))} {
		i := 0
		err := SplitAnnexB(rd, func(f Frame) error {
			if i >= len(want) || f.Flags != want[i].Flags || !bytes.Equal(f.Payload, want[i].Payload) {
				t.Fatalf("frame %d: %+v", i, f)
			}
			i++
			return nil
		})
		if err != nil || i != len(want) {
			t.Fatal(i, err)
		}
	}
	for _, bad := range [][]byte{{1, 2, 3}, idr, nal(0x41), join(nal(0x41, 0x80), bytes.Repeat([]byte{2}, MaxPayload))} {
		if err := SplitAnnexB(bytes.NewReader(bad), func(Frame) error { return nil }); err == nil {
			t.Fatal("bad NAL accepted")
		}
	}
}

func TestPacketCodec(t *testing.T) {
	var b bytes.Buffer
	f := Frame{Payload: nal(7, 8), Flags: FlagConfig, PTSUs: 0x0102030405060708}
	if err := WritePacket(&b, f); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b.Bytes(), []byte{0, 0, 0, 6, 2, 1, 2, 3, 4, 5, 6, 7, 8, 0, 0, 0, 1, 7, 8}) {
		t.Fatal(b.Bytes())
	}
	if err := WritePacket(&b, Frame{PTSUs: 31}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadPacket(&b)
	if err != nil || got.Flags != f.Flags || got.PTSUs != f.PTSUs || !bytes.Equal(f.Payload, got.Payload) {
		t.Fatal(got, err)
	}
	heartbeat, err := ReadPacket(&b)
	if err != nil || len(heartbeat.Payload) != 0 || heartbeat.Flags != 0 || heartbeat.PTSUs != 31 || b.Len() != 0 {
		t.Fatal(heartbeat, err)
	}
	for _, bad := range [][]byte{{1}, {0, 32, 0, 1}, {0, 0, 0, 0, 1}, {0, 0, 0, 1, 4}, {0, 0, 0, 5, 1}} {
		if _, err := ReadPacket(bytes.NewReader(append(bad, make([]byte, 10)...))); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	if WritePacket(io.Discard, Frame{Payload: make([]byte, MaxPayload+1)}) == nil {
		t.Fatal("oversized")
	}
}

func TestBackpressure(t *testing.T) {
	q := make(chan Frame, 3)
	for i, flag := range []byte{FlagConfig, FlagKeyframe, 0, 0, 0, FlagKeyframe, 0, 0, 0} {
		enqueue(q, Frame{Payload: nal(byte(i)), Flags: flag, PTSUs: uint64(i)})
	}
	for _, pts := range []uint64{0, 5, 8} {
		select {
		case f := <-q:
			if f.PTSUs != pts {
				t.Fatal(f)
			}
		default:
			t.Fatal("missing", pts)
		}
	}
}
