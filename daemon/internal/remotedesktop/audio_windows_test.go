package remotedesktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"testing"
	"testing/iotest"
	"time"

	"pane/daemon/internal/lifecycle"
	"pane/daemon/internal/media"
	"pane/daemon/internal/store"
)

func wrapADTS(au []byte, crc bool) []byte {
	h := []byte{0xff, 0xf1, 0x4c, 0x80, 0, 0x1f, 0xfc}
	if crc {
		h[1] = 0xf0
		h = append(h, 0xab, 0xcd)
	}
	n := len(h) + len(au)
	h[3] |= byte(n >> 11)
	h[4] = byte(n >> 3)
	h[5] |= byte(n << 5)
	return append(h, au...)
}

func TestSplitADTS(t *testing.T) {
	first := bytes.Repeat([]byte{0x12, 0x34}, 1500)
	second := []byte{1, 0xff, 0xf1, 4}
	a, b := wrapADTS(first, false), wrapADTS(second, true)
	for _, test := range []struct{ packet, payload []byte }{{a, first}, {b, second}} {
		got, err := ParseADTS(test.packet)
		if err != nil || !bytes.Equal(got, test.payload) {
			t.Fatal("header not stripped", err)
		}
	}
	wire := bytes.Join([][]byte{nil, a, b}, []byte{0xaa, 0xff, 0x00, 0xff, 0xff})
	var frames []AudioFrame
	err := SplitADTS(iotest.OneByteReader(bytes.NewReader(wire)), func(f AudioFrame) error {
		frames = append(frames, f)
		return nil
	})
	if err != nil || len(frames) != 3 || frames[0].Flags != 1 || !bytes.Equal(frames[0].Payload, []byte{0x11, 0x90}) ||
		frames[1].Flags != 2 || !bytes.Equal(frames[1].Payload, first) || frames[1].PTSMicros != 0 ||
		frames[2].Flags != 2 || !bytes.Equal(frames[2].Payload, second) || frames[2].PTSMicros != 21333 {
		t.Fatal("unexpected config, AU or sample clock", err, len(frames))
	}
	for _, bad := range [][]byte{nil, a[:6], a[1:], a[:len(a)-1], wrapADTS(nil, true), wrapADTS(make([]byte, 65537), false)} {
		if _, err := ParseADTS(bad); err == nil {
			t.Fatal("accepted malformed length or sync", len(bad))
		}
	}
	if err := SplitADTS(bytes.NewReader(b[:len(b)-1]), func(AudioFrame) error { return nil }); err == nil {
		t.Fatal("accepted truncated AU")
	}
	if err := SplitADTS(bytes.NewReader(wrapADTS(make([]byte, 65537), false)), func(AudioFrame) error { return nil }); err == nil {
		t.Fatal("accepted oversized ADTS stream")
	}
	var out bytes.Buffer
	if err := WriteAudioPacket(&out, AudioFrame{AudioFlagFrame, 0x0807060504030201, second}); err != nil ||
		!bytes.Equal(out.Bytes(), append([]byte{2, 1, 2, 3, 4, 5, 6, 7, 8, 4, 0, 0, 0}, second...)) {
		t.Fatal(err, out.Bytes())
	}
	for _, bad := range []AudioFrame{{Flags: 0}, {Flags: AudioFlagFrame}, {Flags: AudioFlagFrame, Payload: make([]byte, 65537)},
		{Flags: AudioFlagHeartbeat, Payload: second}, {Flags: AudioFlagConfig, Payload: second}} {
		if WriteAudioPacket(io.Discard, bad) == nil {
			t.Fatal("accepted invalid audio packet")
		}
	}
}

func TestMixFormatAndSilentPackets(t *testing.T) {
	raw := make([]byte, 40)
	le := binary.LittleEndian
	le.PutUint16(raw, 1)
	le.PutUint16(raw[2:], 1)
	le.PutUint32(raw[4:], 44100)
	le.PutUint16(raw[12:], 2)
	le.PutUint16(raw[14:], 16)
	mono, err := parseMixFormat(raw[:18])
	if err != nil || mono.rate != 44100 {
		t.Fatal(mono, err)
	}
	pcm := []byte{0, 0x80, 0xff, 0x7f}
	stereo, err := mono.stereo(&pcm[0], 2, false)
	if err != nil || !bytes.Equal(stereo, []byte{0, 0x80, 0, 0x80, 0xff, 0x7f, 0xff, 0x7f}) {
		t.Fatal(stereo, err)
	}
	for _, data := range []*byte{nil, &pcm[0]} {
		if out, err := mono.stereo(data, 5, true); err != nil || !bytes.Equal(out, make([]byte, 20)) {
			t.Fatal(out, err)
		}
	}
	le.PutUint16(raw, 0xfffe)
	le.PutUint16(raw[2:], 6)
	le.PutUint16(raw[12:], 24)
	le.PutUint16(raw[14:], 32)
	le.PutUint16(raw[16:], 22)
	le.PutUint16(raw[18:], 32)
	le.PutUint32(raw[20:], 0x3f)
	le.PutUint32(raw[24:], 3)
	copy(raw[28:], "\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71")
	surround, err := parseMixFormat(raw)
	if err != nil {
		t.Fatal(err)
	}
	samples := make([]byte, 48)
	le.PutUint32(samples[8:], math.Float32bits(1)) // center feeds both
	le.PutUint32(samples[24:], math.Float32bits(-5))
	le.PutUint32(samples[28:], math.Float32bits(float32(math.NaN())))
	out, err := surround.stereo(&samples[0], 2, false)
	if err != nil || le.Uint16(out) == 0 || le.Uint16(out) != le.Uint16(out[2:]) || le.Uint16(out[4:]) != 0x8000 || le.Uint16(out[6:]) != 0 {
		t.Fatal(out, err)
	}
	raw[39]++
	for _, bad := range [][]byte{raw[:10], raw[:18], raw} {
		if _, err := parseMixFormat(bad); err == nil {
			t.Fatal("accepted malformed extensible format")
		}
	}
}

func TestSyntheticLoopbackAAC(t *testing.T) {
	c := WASAPIAudioCapturer{Engine: media.New(nil, media.Config{})}
	if !c.Engine.FFmpegAvailable() {
		t.Skip("FFmpeg unavailable")
	}
	for _, rate := range []int{44100, 48000} {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		frames := 0
		err := c.encode(ctx, rate, func(_ context.Context, w io.Writer) error {
			pcm := make([]byte, rate*4/2)
			for i := range rate / 2 {
				v := uint16(int16(12000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate))))
				binary.LittleEndian.PutUint16(pcm[i*4:], v)
				binary.LittleEndian.PutUint16(pcm[i*4+2:], v)
			}
			_, err := w.Write(pcm)
			return err
		}, func(f AudioFrame) error {
			if frames == 0 {
				if f.Flags != AudioFlagConfig || !bytes.Equal(f.Payload, []byte{0x11, 0x90}) {
					return errAudioFrame
				}
			} else if f.Flags != AudioFlagFrame || !f.valid() || f.PTSMicros != uint64(frames-1)*1024*1000000/48000 {
				return errAudioFrame
			}
			frames++
			return nil
		})
		cancel()
		if err != nil || frames < 24 || frames > 27 {
			t.Fatal(rate, frames, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := c.encode(ctx, 48000, func(ctx context.Context, w io.Writer) error {
		<-ctx.Done()
		return ctx.Err()
	}, func(AudioFrame) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatal("idle encoder cancellation", err)
	}
}

type burstAudio struct{ sent chan struct{} }

func (burstAudio) Available() bool { return true }
func (b burstAudio) Capture(ctx context.Context, emit func(AudioFrame) error) error {
	if err := emit(AudioFrame{Flags: AudioFlagConfig, Payload: []byte{0x11, 0x90}}); err != nil {
		return err
	}
	for i := range 1000 {
		if err := emit(AudioFrame{Flags: AudioFlagFrame, PTSMicros: uint64(i), Payload: []byte{1}}); err != nil {
			return err
		}
	}
	close(b.sent)
	<-ctx.Done()
	return ctx.Err()
}

func TestAudioQueueDropsOldestWithoutBlockingVideo(t *testing.T) {
	power := lifecycle.NewPowerGuard()
	defer power.Close()
	audio := burstAudio{make(chan struct{})}
	db, err := store.OpenRemoteControl(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := &Manager{db: db, power: power, settings: store.RemoteControlSettings{Enabled: true, AllowAudio: true},
		desktop: Desktop{Screen: idleScreen{}, Audio: audio, Input: new(recordingInput), Operable: func() bool { return true }, Monitors: func() []Monitor { return []Monitor{{Width: 1920, Height: 1080}} }}}
	defer m.Close()
	info, err := m.Start(t.Context(), t.Context(), "phone", Request{MaxWidth: 1280, FPS: 30, BitrateKbps: 4000, EnableAudio: true})
	if err != nil || !info.AllowAudio {
		t.Fatal(info, err)
	}
	stream, err := m.AttachAudio("phone", info.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	select {
	case <-audio.sent:
	case <-time.After(2 * time.Second):
		t.Fatal("producer blocked by stalled audio peer")
	}
	if (<-stream.Config).Flags != AudioFlagConfig || len(stream.Frames) != 8 || (<-stream.Frames).PTSMicros != 992 {
		t.Fatal("queue did not preserve config and newest frames")
	}
	video, err := m.Attach("phone", info.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Update(func(v *store.RemoteControlSettings) { v.AllowAudio = false }); err != nil {
		t.Fatal(err)
	}
	if stream.Context.Err() == nil || video.Context.Err() != nil || power.Active() != 1 {
		t.Fatal("audio revocation did not preserve video")
	}
	if _, err = m.AttachAudio("phone", info.SessionID); err != ErrAudioDisabled {
		t.Fatal(err)
	}
}
