package remotedesktop

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"math/bits"
	"os"
	"runtime"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/media"
)

type AudioCapturer interface {
	Available() bool
	Capture(context.Context, func(AudioFrame) error) error
}

type WASAPIAudioCapturer struct {
	Engine *media.Engine
}

var (
	createAudioInstance = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
	clsidEnumerator, _  = windows.GUIDFromString("{BCDE0395-E52F-467C-8E3D-C4579291692E}")
	iidEnumerator, _    = windows.GUIDFromString("{A95664D2-9614-4F35-A746-DE8DB63617E6}")
	iidAudioClient, _   = windows.GUIDFromString("{1CB9AD4C-DBFA-4C32-B178-C2F568A703B2}")
	iidCaptureClient, _ = windows.GUIDFromString("{C8ADBD64-E71E-48A0-A4DE-185C395CD317}")
)

type audioCOM struct{ vtbl *[15]uintptr }

func (o *audioCOM) release() {
	syscall.SyscallN(o.vtbl[2], uintptr(unsafe.Pointer(o)))
}

// Keep activation, every call on the capture client and all releases in the
// same apartment. A capability probe stops after inspecting the mix format.
func withAudioClient(use func(*audioCOM, *byte, mixFormat) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED); err != nil && err != syscall.Errno(1) {
		return ErrAudioUnavailable
	}
	defer windows.CoUninitialize()
	const clsctxAll = 23
	var enum, device, client *audioCOM
	hr, _, _ := createAudioInstance.Call(uintptr(unsafe.Pointer(&clsidEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidEnumerator)), uintptr(unsafe.Pointer(&enum)))
	if int32(hr) < 0 || enum == nil {
		return ErrAudioUnavailable
	}
	defer enum.release()
	// IMMDeviceEnumerator::GetDefaultAudioEndpoint(eRender, eConsole)
	hr, _, _ = syscall.SyscallN(enum.vtbl[4], uintptr(unsafe.Pointer(enum)), 0, 0, uintptr(unsafe.Pointer(&device)))
	if int32(hr) < 0 || device == nil {
		return ErrAudioUnavailable
	}
	defer device.release()
	hr, _, _ = syscall.SyscallN(device.vtbl[3], uintptr(unsafe.Pointer(device)), uintptr(unsafe.Pointer(&iidAudioClient)),
		clsctxAll, 0, uintptr(unsafe.Pointer(&client))) // Activate
	if int32(hr) < 0 || client == nil {
		return ErrAudioUnavailable
	}
	defer client.release()
	var wave *byte
	hr, _, _ = syscall.SyscallN(client.vtbl[8], uintptr(unsafe.Pointer(client)), uintptr(unsafe.Pointer(&wave))) // GetMixFormat
	if int32(hr) < 0 || wave == nil {
		return ErrAudioUnavailable
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(wave))
	raw := unsafe.Slice(wave, 18)
	if binary.LittleEndian.Uint16(raw[16:]) >= 22 {
		raw = unsafe.Slice(wave, 40)
	}
	mix, err := parseMixFormat(raw)
	if err != nil || use == nil {
		return err
	}
	return use(client, wave, mix)
}

func (c WASAPIAudioCapturer) Available() bool {
	return c.Engine != nil && c.Engine.FFmpegAvailable() && withAudioClient(nil) == nil
}

func (c WASAPIAudioCapturer) Capture(ctx context.Context, emit func(AudioFrame) error) error {
	if c.Engine == nil || ctx.Err() != nil {
		return ErrAudioUnavailable
	}
	return withAudioClient(func(client *audioCOM, wave *byte, mix mixFormat) error {
		const loopbackEvents = 0x00020000 | 0x00040000
		// Shared mode, engine-selected buffer duration and periodicity.
		// Each REFERENCE_TIME occupies two argument slots on 32-bit Windows.
		this := uintptr(unsafe.Pointer(client))
		var hr uintptr
		if unsafe.Sizeof(this) == 4 {
			hr, _, _ = syscall.SyscallN(client.vtbl[3], this, 0, loopbackEvents, 0, 0, 0, 0, uintptr(unsafe.Pointer(wave)), 0)
		} else {
			hr, _, _ = syscall.SyscallN(client.vtbl[3], this, 0, loopbackEvents, 0, 0, uintptr(unsafe.Pointer(wave)), 0)
		}
		if int32(hr) < 0 {
			return ErrAudioUnavailable
		}
		event, err := windows.CreateEvent(nil, 0, 0, nil)
		if err != nil {
			return ErrAudioUnavailable
		}
		defer windows.CloseHandle(event)
		hr, _, _ = syscall.SyscallN(client.vtbl[13], this, uintptr(event)) // SetEventHandle
		if int32(hr) < 0 {
			return ErrAudioUnavailable
		}
		var capture *audioCOM
		hr, _, _ = syscall.SyscallN(client.vtbl[14], this, uintptr(unsafe.Pointer(&iidCaptureClient)), uintptr(unsafe.Pointer(&capture)))
		if int32(hr) < 0 || capture == nil {
			return ErrAudioUnavailable
		}
		defer capture.release()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		hr, _, _ = syscall.SyscallN(client.vtbl[10], this) // Start
		if int32(hr) < 0 {
			return ErrAudioUnavailable
		}
		defer syscall.SyscallN(client.vtbl[11], this) // Stop
		return c.encode(ctx, mix.rate, func(ctx context.Context, w io.Writer) error {
			return capture.pump(ctx, event, mix, w)
		}, emit)
	})
}

func (a *audioCOM) pump(ctx context.Context, event windows.Handle, mix mixFormat, w io.Writer) error {
	this := uintptr(unsafe.Pointer(a))
	for ctx.Err() == nil {
		// Also drain on timeout for endpoints that omit idle event signals.
		if _, err := windows.WaitForSingleObject(event, 50); err != nil {
			return ErrAudioUnavailable
		}
		for ctx.Err() == nil {
			var frames, flags uint32
			hr, _, _ := syscall.SyscallN(a.vtbl[5], this, uintptr(unsafe.Pointer(&frames))) // GetNextPacketSize
			if int32(hr) < 0 {
				return ErrAudioUnavailable
			}
			if frames == 0 {
				break
			}
			var data *byte
			hr, _, _ = syscall.SyscallN(a.vtbl[3], this, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)),
				uintptr(unsafe.Pointer(&flags)), 0, 0) // GetBuffer
			if int32(hr) < 0 {
				return ErrAudioUnavailable
			}
			if frames == 0 { // AUDCLNT_S_BUFFER_EMPTY
				break
			}
			pcm, err := mix.stereo(data, int(frames), flags&2 != 0) // AUDCLNT_BUFFERFLAGS_SILENT
			// Release the WASAPI buffer before any potentially blocking write.
			hr, _, _ = syscall.SyscallN(a.vtbl[4], this, uintptr(frames))
			if int32(hr) < 0 || err != nil {
				return ErrAudioUnavailable
			}
			if _, err := w.Write(pcm); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// Use an OS pipe directly as the child's stdin. Closing the last read end
// when the job exits unblocks even a capture thread stalled in Write.
func (c WASAPIAudioCapturer) encode(ctx context.Context, rate int, pcm func(context.Context, io.Writer) error, emit func(AudioFrame) error) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := []string{"-nostdin", "-hide_banner", "-v", "error", "-f", "s16le", "-ar", strconv.Itoa(rate), "-ac", "2",
		"-probesize", "32", "-analyzeduration", "0", "-i", "pipe:0", "-ar", "48000", "-ac", "2",
		"-c:a", "aac", "-b:a", "128k", "-profile:a", "aac_low", "-flush_packets", "1", "-f", "adts", "pipe:1"}
	done := make(chan error, 1)
	go func() {
		err := c.Engine.RunFFmpeg(ctx, args, func(out io.Reader) error { return SplitADTS(out, emit) }, r)
		cancel()
		r.Close()
		done <- err
	}()
	err = pcm(ctx, w)
	w.Close()
	if err != nil {
		cancel()
	}
	if encodeErr := <-done; encodeErr != nil {
		return encodeErr
	}
	return err
}

type mixFormat struct {
	rate, stride, width int
	weights             [][2]float64
}

// WAVEFORMATEX is packed to 18 bytes. An extensible subtype is the original
// format tag followed by the fixed KSDATAFORMAT_SUBTYPE GUID suffix.
func parseMixFormat(raw []byte) (mixFormat, error) {
	if len(raw) < 18 {
		return mixFormat{}, ErrAudioUnavailable
	}
	le := binary.LittleEndian
	tag := uint32(le.Uint16(raw))
	channels, rate := int(le.Uint16(raw[2:])), int(le.Uint32(raw[4:]))
	stride, depth := int(le.Uint16(raw[12:])), int(le.Uint16(raw[14:]))
	var mask uint32
	if tag == 0xfffe {
		if len(raw) < 40 || le.Uint16(raw[16:]) < 22 ||
			string(raw[28:40]) != "\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71" {
			return mixFormat{}, ErrAudioUnavailable
		}
		mask, tag = le.Uint32(raw[20:]), le.Uint32(raw[24:])
	}
	if channels < 1 || rate <= 0 || rate > 768000 || stride != channels*(depth/8) ||
		!(tag == 1 && depth == 16 || tag == 3 && depth == 32) {
		return mixFormat{}, ErrAudioUnavailable
	}
	m := mixFormat{rate: rate, stride: stride, width: depth / 8, weights: make([][2]float64, channels)}
	// WAVEFORMATEXTENSIBLE orders channels by ascending speaker mask bit.
	// Use conventional interleaving where the endpoint provides no layout.
	var sum [2]float64
	for i := range channels {
		position := i
		if mask != 0 {
			position = bits.TrailingZeros32(mask)
			mask &= mask - 1
		}
		w := [2]float64{0.707, 0.707}
		switch position {
		case 0, 6:
			w = [2]float64{1, 0}
		case 1, 7:
			w = [2]float64{0, 1}
		case 3: // LFE
			w = [2]float64{0.25, 0.25}
		case 4, 9, 12, 15:
			w = [2]float64{0.707, 0}
		case 5, 10, 14, 17:
			w = [2]float64{0, 0.707}
		}
		if channels == 1 {
			w = [2]float64{1, 1}
		}
		m.weights[i] = w
		sum[0] += w[0]
		sum[1] += w[1]
	}
	for i := range m.weights {
		for side := range 2 {
			m.weights[i][side] /= max(1, sum[side])
		}
	}
	return m, nil
}

func (m mixFormat) stereo(data *byte, frames int, silent bool) ([]byte, error) {
	if frames <= 0 || frames > m.rate || frames > math.MaxInt32/m.stride || !silent && data == nil {
		return nil, ErrAudioUnavailable
	}
	out := make([]byte, frames*4)
	if silent {
		return out, nil
	}
	src := unsafe.Slice(data, frames*m.stride)
	le := binary.LittleEndian
	for i := range frames {
		var pair [2]float64
		for _, w := range m.weights {
			var sample float64
			if m.width == 4 {
				sample = float64(math.Float32frombits(le.Uint32(src))) * 32768
				if math.IsNaN(sample) || math.IsInf(sample, 0) {
					sample = 0
				}
			} else {
				sample = float64(int16(le.Uint16(src)))
			}
			src = src[m.width:]
			pair[0] += sample * w[0]
			pair[1] += sample * w[1]
		}
		for side, sample := range pair {
			le.PutUint16(out[i*4+side*2:], uint16(int16(math.Round(max(-32768, min(32767, sample))))))
		}
	}
	return out, nil
}
