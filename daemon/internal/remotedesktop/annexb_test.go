package remotedesktop

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"testing"
	"testing/iotest"
	"time"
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
	q := newFrameQueue()
	put := func(i uint64, key bool) {
		f := Frame{PTSUs: i}
		if key {
			f.Flags = FlagKeyframe
		}
		q.enqueue(f)
	}
	for i := range uint64(6) {
		put(i, i == 0)
	}
	if f, ok := q.next(); !ok || f.PTSUs != 0 {
		t.Fatal("lost queued IDR", f)
	}
	put(6, false)
	if _, ok := q.next(); ok {
		t.Fatal("sent broken delta chain")
	}
	put(7, true)
	put(8, false)
	put(9, false)
	put(10, true)
	put(11, false)
	for _, want := range []uint64{10, 11} {
		if f, ok := q.next(); !ok || f.PTSUs != want {
			t.Fatal(f, want)
		}
	}
}

func TestFFmpegOverflowPictures(t *testing.T) {
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	run := func(in []byte, args ...string) []byte {
		cmd := exec.CommandContext(ctx, path, append([]string{"-v", "error", "-xerror"}, args...)...)
		cmd.Stdin = bytes.NewReader(in)
		var diag bytes.Buffer
		cmd.Stderr = &diag
		b, err := cmd.Output()
		if err != nil || diag.Len() != 0 {
			t.Fatalf("ffmpeg: %v %s", err, &diag)
		}
		return b
	}
	src := run(nil, "-f", "lavfi", "-i", "testsrc2=size=160x96:rate=15", "-frames:v", "50", "-c:v", "libx264", "-g", "10", "-bf", "0", "-sc_threshold", "0", "-f", "h264", "pipe:1")
	decode := func(in []byte) []byte {
		return run(in, "-f", "h264", "-i", "pipe:0", "-fps_mode", "passthrough", "-pix_fmt", "yuv420p", "-f", "rawvideo", "pipe:1")
	}
	ref := decode(src)
	const size = 160 * 96 * 3 / 2
	if len(ref) != 50*size {
		t.Fatal(len(ref))
	}
	q := newFrameQueue()
	var wire, want []byte
	drain := func() {
		for {
			f, ok := q.next()
			if !ok {
				return
			}
			wire = append(wire, f.Payload...)
			want = append(want, ref[f.PTSUs*size:(f.PTSUs+1)*size]...)
		}
	}
	var i uint64
	err = SplitAnnexB(bytes.NewReader(src), func(f Frame) error {
		f.PTSUs = i
		q.enqueue(f)
		if i < 2 || i >= 7 && i < 20 || i >= 25 {
			drain()
		}
		i++
		return nil
	})
	if err != nil || i != 50 || len(want) >= len(ref) || len(want) < 25*size {
		t.Fatal(i, len(want)/size, err)
	}
	if got := decode(wire); !bytes.Equal(got, want) {
		t.Fatalf("decoded pictures differ after overflow: got %d, want %d", len(got)/size, len(want)/size)
	}
	t.Logf("compared %d decoded pictures across two overflows", len(want)/size)
}
