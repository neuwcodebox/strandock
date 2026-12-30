package codex

import (
	"bufio"
	"context"
	"encoding/json"

	"fmt"
	"github.com/neuwcodebox/strandock/internal/process"
	"github.com/neuwcodebox/strandock/internal/provider"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
)

type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("app server %d: %s", e.Code, e.Message) }

type rpc struct {
	process   *exec.Cmd
	in        io.WriteCloser
	writes    sync.Mutex
	pendingMu sync.Mutex
	pending   map[string]chan message
	serial    atomic.Int64
	events    chan message
	done      chan struct{}
	stop      chan struct{}
	closeOnce sync.Once
}

func openRPC(ctx context.Context, binary, home string) (*rpc, error) {
	cmd := process.CommandContext(ctx, binary, "app-server", "--listen", "stdio://")
	if home != "" {
		if err := os.MkdirAll(home, 0700); err != nil {
			return nil, fmt.Errorf("create Codex home: %w", err)
		}
		// Keep all native session and SQLite state in the provider's own home.
		// os/exec uses the last value for duplicate keys, including on Windows.
		cmd.Env = append(cmd.Environ(), "CODEX_HOME="+home, "CODEX_SQLITE_HOME="+home)
	}
	in, e := cmd.StdinPipe()
	if e != nil {
		return nil, e
	}
	out, e := cmd.StdoutPipe()
	if e != nil {
		return nil, e
	}
	cmd.Stderr = io.Discard
	if e = cmd.Start(); e != nil {
		return nil, e
	}
	c := &rpc{process: cmd, in: in, pending: map[string]chan message{}, events: make(chan message, 4096), done: make(chan struct{}), stop: make(chan struct{})}
	go c.read(out)
	return c, nil
}
func (c *rpc) read(out io.Reader) {
	defer close(c.done)
	defer close(c.events)
	defer func() { _ = c.process.Process.Kill(); _ = c.process.Wait() }()
	scan := bufio.NewScanner(out)
	scan.Buffer(make([]byte, 64*1024), 8<<20)
	for scan.Scan() {
		var m message
		if json.Unmarshal(scan.Bytes(), &m) != nil {
			continue
		}
		if m.Method == "" && len(m.ID) > 0 {
			c.pendingMu.Lock()
			ch := c.pending[string(m.ID)]
			c.pendingMu.Unlock()
			if ch != nil {
				select {
				case ch <- m:
				default:
				}
			}
			continue
		}
		if len(m.ID) == 0 {
			switch m.Method {
			case "turn/started", "turn/completed", "item/started", "item/completed", "thread/goal/updated", "thread/goal/cleared", "serverRequest/resolved":
			case "item/agentMessage/delta":
				if len(c.events) >= cap(c.events)-512 {
					continue
				}
			default:
				continue // Do not buffer notifications that the adapter does not consume.
			}
		}
		select {
		case c.events <- m:
		case <-c.stop:
			return
		}
	}
}
func (c *rpc) send(v any) error {
	c.writes.Lock()
	defer c.writes.Unlock()
	if err := json.NewEncoder(c.in).Encode(v); err != nil {
		return fmt.Errorf("%w: %v", provider.ErrSessionLost, err)
	}
	return nil
}
func (c *rpc) call(ctx context.Context, method string, params any, out any) error {
	id := c.serial.Add(1)
	key := fmt.Sprint(id)
	ch := make(chan message, 1)
	c.pendingMu.Lock()
	c.pending[key] = ch
	c.pendingMu.Unlock()
	defer func() { c.pendingMu.Lock(); delete(c.pending, key); c.pendingMu.Unlock() }()
	if e := c.send(map[string]any{"id": id, "method": method, "params": params}); e != nil {
		return e
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return fmt.Errorf("%w: app server connection closed", provider.ErrSessionLost)
	case m := <-ch:
		if m.Error != nil {
			return m.Error
		}
		if out != nil {
			return json.Unmarshal(m.Result, out)
		}
		return nil
	}
}
func (c *rpc) notify(method string, params any) error {
	return c.send(map[string]any{"method": method, "params": params})
}
func (c *rpc) respond(id json.RawMessage, result json.RawMessage) error {
	return c.send(map[string]any{"id": id, "result": result})
}
func (c *rpc) reject(id json.RawMessage) error {
	return c.send(map[string]any{"id": id, "error": map[string]any{"code": -32601, "message": "unsupported client request"}})
}
func (c *rpc) close() error {
	c.closeOnce.Do(func() { close(c.stop); _ = c.in.Close(); _ = c.process.Process.Kill() })
	<-c.done
	return nil
}
