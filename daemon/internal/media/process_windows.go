package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/winjob"
)

var ErrTool = errors.New("media tool failed")
var ErrLimit = errors.New("media response too large")

type output func(io.Reader) error

// FFmpegAvailable uses the same explicit tool directory or PATH as playback.
func (e *Engine) FFmpegAvailable() bool {
	_, err := exec.LookPath(e.executable("ffmpeg"))
	return err == nil
}

func (e *Engine) executable(program string) string {
	e.toolsMu.RLock()
	defer e.toolsMu.RUnlock()
	if e.config.FFmpegDir != "" {
		return filepath.Join(e.config.FFmpegDir, program+".exe")
	}
	return program
}

// ToolIdentity changes when a configured executable is replaced. Keep these
// local paths out of wire responses and peer-facing errors.
func (e *Engine) ToolIdentity(program string) (string, error) {
	path, err := exec.LookPath(e.executable(program))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%d:%d", path, info.Size(), info.ModTime().UnixNano()), nil
}

// ToolVersion uses the same executable and process job as playback.
func (e *Engine) ToolVersion(ctx context.Context, program string) error {
	var out []byte
	if err := e.run(ctx, program, []string{"-version"}, collect(&out, 64<<10)); err != nil {
		return err
	}
	if !strings.HasPrefix(string(out), program+" version ") {
		return ErrTool
	}
	return nil
}

// RunFFmpeg shares playback's suspended job launch and cancellation handling.
// Optional stdin must be finite or an *os.File so Wait cannot hang copying
// from a live source after the job is terminated.
func (e *Engine) RunFFmpeg(ctx context.Context, args []string, consume func(io.Reader) error, stdin ...io.Reader) error {
	return e.run(ctx, "ffmpeg", args, consume, stdin...)
}

// Never return stderr, the authenticated input URL or a local path to a peer.
// All callbacks must stop on ctx cancellation, including under backpressure.
func (e *Engine) run(ctx context.Context, program string, args []string, consume output, stdin ...io.Reader) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	cmd := exec.Command(e.executable(program), args...)
	if len(stdin) > 1 {
		return ErrTool
	}
	if len(stdin) == 1 {
		cmd.Stdin = stdin[0]
	}
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "FFREPORT", "NO_PROXY":
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.Env = append(cmd.Env, "NO_PROXY=127.0.0.1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ErrTool
	}
	defer stdout.Close()
	job, err := winjob.Start(cmd)
	if err != nil {
		return ErrTool
	}
	defer windows.CloseHandle(job)
	pid := uint32(cmd.Process.Pid)
	killed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = windows.TerminateJobObject(job, 1)
		_ = cmd.Process.Kill()
		close(killed)
	})
	if e.observeProcess != nil {
		e.observeProcess(program, pid)
	}
	err = consume(stdout)
	if err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_ = cmd.Process.Kill()
	}
	wait := cmd.Wait()
	if !stop() {
		<-killed
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil {
		return err
	}
	if wait != nil {
		return ErrTool
	}
	return nil
}

func collect(dst *[]byte, maxBytes int64) output {
	return func(r io.Reader) error {
		data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
		if err != nil {
			return ErrTool
		}
		if int64(len(data)) > maxBytes {
			return ErrLimit
		}
		*dst = data
		return nil
	}
}
