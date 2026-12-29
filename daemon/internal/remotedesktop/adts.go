package remotedesktop

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
)

const (
	AudioFlagConfig    = 0x01
	AudioFlagFrame     = 0x02
	AudioFlagHeartbeat = 0x04
	MaxAudioPayload    = 65536
)

type AudioFrame struct {
	Flags     byte
	PTSMicros uint64
	Payload   []byte
}

var errAudioFrame = errors.New("invalid AAC frame")

func (f AudioFrame) valid() bool {
	switch f.Flags {
	case AudioFlagConfig:
		return bytes.Equal(f.Payload, []byte{0x11, 0x90})
	case AudioFlagFrame:
		return len(f.Payload) != 0 && len(f.Payload) <= MaxAudioPayload
	case AudioFlagHeartbeat:
		return len(f.Payload) == 0
	}
	return false
}

// Audio uses a flags-first, little-endian header independent of video.
func WriteAudioPacket(w io.Writer, f AudioFrame) error {
	if !f.valid() {
		return errAudioFrame
	}
	var h [13]byte
	h[0] = f.Flags
	binary.LittleEndian.PutUint64(h[1:9], f.PTSMicros)
	binary.LittleEndian.PutUint32(h[9:], uint32(len(f.Payload)))
	for _, b := range [][]byte{h[:], f.Payload} {
		if len(b) == 0 {
			continue
		}
		if n, err := w.Write(b); err != nil {
			return err
		} else if n != len(b) {
			return io.ErrShortWrite
		}
	}
	return nil
}

// ADTS has a 13-bit total length (including the optional two-byte CRC).
// Accept only one AAC-LC raw_data_block at 48 kHz stereo per frame so the
// fixed AudioSpecificConfig and the 1024-sample presentation clock agree.
func adtsHeader(h []byte) (header, total int, ok bool) {
	if len(h) < 7 || h[0] != 0xff || h[1]&0xf6 != 0xf0 ||
		h[2]&0xfd != 0x4c || h[3]&0xc0 != 0x80 || h[6]&3 != 0 {
		return 0, 0, false
	}
	header = 7
	if h[1]&1 == 0 {
		header = 9
	}
	total = int(h[3]&3)<<11 | int(h[4])<<3 | int(h[5])>>5
	return header, total, total > header && total-header <= MaxAudioPayload
}

// ParseADTS strips exactly one complete frame without copying its payload.
func ParseADTS(packet []byte) ([]byte, error) {
	header, total, ok := adtsHeader(packet)
	if !ok || total != len(packet) {
		return nil, errAudioFrame
	}
	return packet[header:], nil
}

func SplitADTS(r io.Reader, emit func(AudioFrame) error) error {
	// Publish the decoder config even if loopback starts on an idle endpoint.
	if err := emit(AudioFrame{Flags: AudioFlagConfig, Payload: []byte{0x11, 0x90}}); err != nil {
		return err
	}
	br := bufio.NewReader(r)
	var samples uint64
	for {
		h, err := br.Peek(7)
		if err == io.EOF {
			if len(h) != 0 {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
		header, total, ok := adtsHeader(h)
		if !ok {
			_, _ = br.Discard(1)
			continue
		}
		if _, err := br.Discard(header); err != nil {
			return err
		}
		au := make([]byte, total-header)
		if _, err := io.ReadFull(br, au); err != nil {
			return err
		}
		if err := emit(AudioFrame{Flags: AudioFlagFrame, PTSMicros: samples * 1000000 / 48000, Payload: au}); err != nil {
			return err
		}
		samples += 1024
	}
}
