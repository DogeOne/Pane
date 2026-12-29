package remotedesktop

import (
	"context"
	"errors"
)

var (
	ErrAudioDisabled    = errors.New("remote_audio_disabled")
	ErrAudioAttached    = errors.New("audio_attached")
	ErrAudioUnavailable = errors.New("audio_unavailable")
)

type AudioStream struct {
	Context context.Context
	Config  <-chan AudioFrame
	Frames  <-chan AudioFrame
	Close   func()
}

type audioAttachment struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Called with the manager lock. Only join the producer, never the HTTP
// writer, which may still be waiting for flow-control credit.
func (s *session) stopAudio() {
	if a := s.audio; a != nil {
		a.cancel()
		<-a.done
		s.audio = nil
	}
}

func (m *Manager) AttachAudio(device, id string) (AudioStream, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.owned(device, id) {
		return AudioStream{}, ErrSession
	}
	s := m.active
	if !m.settings.AllowAudio || !s.audioRequested {
		return AudioStream{}, ErrAudioDisabled
	}
	if !s.info.AllowAudio {
		return AudioStream{}, ErrAudioUnavailable
	}
	if s.audio != nil {
		return AudioStream{}, ErrAudioAttached
	}
	ctx, cancel := context.WithCancel(s.ctx)
	a := &audioAttachment{cancel: cancel, done: make(chan struct{})}
	s.audio = a
	// Keep the config separate so dropping the oldest access unit in the
	// bounded channel can never evict the decoder's initialization data.
	config := make(chan AudioFrame, 1)
	frames := make(chan AudioFrame, 8)
	go func() {
		defer close(a.done)
		defer cancel()
		first := true
		_ = m.desktop.Audio.Capture(ctx, func(f AudioFrame) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !f.valid() || first != (f.Flags == AudioFlagConfig) {
				return errAudioFrame
			}
			if first {
				first = false
				config <- f
				return nil
			}
			select {
			case frames <- f:
			default:
				select {
				case <-frames:
				default:
				}
				frames <- f // single producer, at least one slot free
			}
			return nil
		})
	}()
	return AudioStream{Context: ctx, Config: config, Frames: frames, Close: func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if s.audio == a {
			s.stopAudio()
		}
	}}, nil
}
