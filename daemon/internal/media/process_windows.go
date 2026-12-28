package media

import (
	"context"
	"errors"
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

// Never return stderr, the authenticated input URL or a local path to a peer.
// All callbacks must stop on ctx cancellation, including under backpressure.
func (e *Engine) run(ctx context.Context, program string, args []string, consume output) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	executable := program
	if e.config.FFmpegDir != "" {
		executable = filepath.Join(e.config.FFmpegDir, program+".exe")
	}
	cmd := exec.Command(executable, args...)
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
