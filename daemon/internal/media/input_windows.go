package media

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"pane/daemon/internal/files"
)

// Each invocation has a fresh secret and an independent seek cursor per HTTP
// request. ServeContent implements HEAD, suffix, open and closed byte ranges.
type feeder struct {
	url, address string
	server       *http.Server
	stopped      chan struct{}
	handlers     sync.RWMutex
	closed       bool
}

type inputReader interface {
	io.ReaderAt
	Version() files.FileVersion
	Done() <-chan struct{}
}

func newFeeder(ctx context.Context, pin inputReader) (*feeder, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, ErrTool
	}
	path := "/" + rand.Text()
	f := &feeder{address: ln.Addr().String(), url: "http://" + ln.Addr().String() + path, stopped: make(chan struct{})}
	f.server = &http.Server{
		ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8192,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.RequestURI), []byte(path)) != 1 || (r.Method != http.MethodHead && r.Method != http.MethodGet) {
				http.NotFound(w, r)
				return
			}
			f.handlers.RLock()
			defer f.handlers.RUnlock()
			if f.closed || ctx.Err() != nil {
				return
			}
			select {
			case <-pin.Done():
				return
			default:
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Cache-Control", "no-store")
			http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(pin, 0, pin.Version().Size))
		}),
	}
	go func() {
		defer close(f.stopped)
		_ = f.server.Serve(ln)
	}()
	return f, nil
}

func (f *feeder) close() {
	_ = f.server.Close()
	<-f.stopped
	f.handlers.Lock()
	f.closed = true
	f.handlers.Unlock()
}

// One verified endpoint may serve independent concurrent input seeks.
func (e *Engine) withFeeder(ctx context.Context, reader inputReader, run func(*feeder) error) error {
	f, err := newFeeder(ctx, reader)
	if err != nil {
		return err
	}
	if e.observeListener != nil {
		e.observeListener(f.address)
	}
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { f.close(); close(closed) })
	defer func() {
		if stop() {
			f.close()
		} else {
			<-closed
		}
	}()
	return run(f)
}

const playbackFormats = "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,mpegts,avi,flv"

// The only input builder for shared media. Restrict both protocols AND
// demuxers, so a playlist/concat file cannot direct a tool to another URL,
// device or local file. MOV external data references remain disabled.
func (f *feeder) args(formats string, before, after []string) []string {
	args := []string{"-hide_banner", "-v", "error"}
	args = append(args, before...)
	return append(f.appendInput(args, formats), after...)
}

func (f *feeder) appendInput(args []string, formats string) []string {
	return append(args, "-protocol_whitelist", "http,tcp", "-format_whitelist", formats, "-i", f.url)
}

func (e *Engine) input(ctx context.Context, src *source, program string, before, after []string, consume output) error {
	return e.feed(ctx, src, src.reader, program, before, after, consume)
}

func (e *Engine) feed(ctx context.Context, src *source, reader inputReader, program string, before, after []string, consume output) error {
	if err := src.check(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	detach := context.AfterFunc(src.ctx, func() { cancel(context.Cause(src.ctx)) })
	defer detach()
	err := e.withFeeder(ctx, reader, func(f *feeder) error {
		return e.run(ctx, program, f.args(playbackFormats, before, after), consume)
	})
	if changed := src.check(ctx); changed != nil {
		return changed
	}
	return err
}
