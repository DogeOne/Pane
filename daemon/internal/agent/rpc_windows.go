package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/events"
	"pane/daemon/internal/winjob"
)

// Command constructs an unstarted command. Only the provider selects the
// executable and arguments. The working directory is validated separately.
type Command func(provider string) *exec.Cmd

func localCommand(provider string) *exec.Cmd {
	if provider == Codex {
		return exec.Command("codex.exe", "app-server", "--stdio")
	}
	return exec.Command("agy.exe", "acp", "--stdio")
}

type object = map[string]any
type packet struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type rpc struct {
	ctx   context.Context
	stdin io.Writer
	scan  *bufio.Scanner
	close func()
}

// Own the read end independently of Cmd.Wait so buffered final responses
// survive root exit. Cancel and spontaneous exit both tear down the tree.
func startRPC(ctx context.Context, cmd *exec.Cmd, cwd string) (*rpc, error) {
	if ctx.Err() != nil || cmd == nil {
		return nil, ErrUnavailable
	}
	cmd.Dir = cwd
	cmd.Stderr = nil
	out, child, err := os.Pipe()
	if err != nil {
		return nil, ErrUnavailable
	}
	defer child.Close()
	cmd.Stdout = child
	in, err := cmd.StdinPipe()
	if err != nil {
		out.Close()
		return nil, ErrUnavailable
	}
	job, err := winjob.Start(cmd)
	if err != nil {
		in.Close()
		out.Close()
		return nil, ErrUnavailable
	}
	terminate := sync.OnceFunc(func() { winjob.Terminate(job); _ = windows.CloseHandle(job) })
	stop := context.AfterFunc(ctx, terminate)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
		terminate()
	}()
	r := &rpc{ctx: ctx, stdin: in, scan: bufio.NewScanner(out)}
	r.scan.Buffer(nil, 4<<20)
	r.close = func() {
		stop()
		terminate()
		<-done
		out.Close()
	}
	return r, nil
}

func (r *rpc) read() (packet, bool) {
	var p packet
	// Codex omits the JSON-RPC version on outbound frames. ACP sends it.
	ok := r.ctx.Err() == nil && r.scan.Scan() && json.Unmarshal(r.scan.Bytes(), &p) == nil && (p.JSONRPC == "" || p.JSONRPC == "2.0")
	return p, ok
}

func (r *rpc) write(msg object) bool {
	msg["jsonrpc"] = "2.0"
	raw, err := json.Marshal(msg)
	if err != nil || r.ctx.Err() != nil {
		return false
	}
	_, err = r.stdin.Write(append(raw, '\n'))
	return err == nil
}

func request(id int, method string, params object) object {
	return object{"id": id, "method": method, "params": params}
}

func unsupported(id json.RawMessage) object {
	return object{"id": id, "error": object{"code": -32601, "message": "Unsupported request"}}
}

// Only startup is synchronous. In particular ACP's prompt response arrives
// *after* all streaming notifications and permission requests.
func (r *rpc) call(id int, method string, params object, result any) bool {
	if !r.write(request(id, method, params)) {
		return false
	}
	for {
		p, ok := r.read()
		if !ok {
			return false
		}
		if p.Method != "" {
			if len(p.ID) > 0 && !r.write(unsupported(p.ID)) {
				return false
			}
			continue
		}
		return string(p.ID) == strconv.Itoa(id) && len(p.Error) == 0 && json.Unmarshal(p.Result, result) == nil
	}
}

func (r *rpc) initialize(provider string) bool {
	client := object{"name": "pane", "version": "1.0.0"}
	if provider == Codex {
		var result struct{ UserAgent string }
		return r.call(1, "initialize", object{"clientInfo": client, "capabilities": object{}}, &result) && result.UserAgent != "" && r.write(object{"method": "initialized"})
	}
	var result struct{ ProtocolVersion int }
	return r.call(1, "initialize", object{"clientInfo": client, "protocolVersion": 1, "clientCapabilities": object{}}, &result) && result.ProtocolVersion == 1
}

func (s *managed) serve(r *rpc) {
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-s.ctx.Done():
				return
			case msg := <-s.out:
				timer := time.AfterFunc(10*time.Second, s.cancel)
				ok := r.write(msg)
				timer.Stop()
				if !ok {
					s.cancel()
					return
				}
			}
		}
	}()
	for {
		p, ok := r.read()
		if !ok {
			break
		}
		s.manager.mu.Lock()
		var event *events.Event
		if s.Provider == Codex {
			event = s.codex(p)
		} else {
			event = s.acp(p)
		}
		s.manager.mu.Unlock()
		s.manager.emit(event)
	}
	s.cancel()
	<-writerDone
	s.manager.disconnected(s)
}

// Called under the manager lock. No I/O or unbounded waits on a stuck CLI.
func (s *managed) queue(msg object) bool {
	if s.ctx.Err() != nil {
		return false
	}
	select {
	case s.out <- msg:
		return true
	default:
		s.cancel()
		return false
	}
}
