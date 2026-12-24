// Package claude uses a separately installed official Agent SDK bridge.
package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"io"
	"os/exec"
	"sync"
)

type Engine struct{ Bridge, Model, Effort string }

func (e Engine) Probe(ctx context.Context) protocol.Provider {
	p := protocol.Provider{Name: "claude", DefaultModel: e.Model, DefaultEffort: e.Effort, Capabilities: []string{"resume", "steer", "interrupt", "questions", "approvals", "background_status"}}
	if _, err := exec.LookPath("node"); err != nil {
		p.Reason = "Node.js runtime required by optional Claude SDK bridge"
		return p
	}
	b, err := exec.CommandContext(ctx, "node", e.Bridge, "probe").Output()
	if err != nil {
		p.Reason = "Claude SDK bridge or login unavailable"
		return p
	}
	var out struct {
		Ready  bool `json:"ready"`
		Models []struct {
			Value                 string   `json:"value"`
			DisplayName           string   `json:"displayName"`
			Description           string   `json:"description"`
			SupportedEffortLevels []string `json:"supportedEffortLevels"`
		} `json:"models"`
	}
	if json.Unmarshal(b, &out) != nil {
		p.Reason = "Claude model catalog unavailable"
		return p
	}
	for _, m := range out.Models {
		p.Models = append(p.Models, protocol.Model{ID: m.Value, Name: m.DisplayName, Efforts: m.SupportedEffortLevels})
	}
	p.Ready = out.Ready && len(p.Models) > 0
	return p
}
func (e Engine) Open(ctx context.Context) (provider.Session, error) {
	cmd := exec.CommandContext(ctx, "node", e.Bridge, "run")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	return &session{cmd: cmd, in: in, out: out}, nil
}

type session struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  io.Reader
	mu   sync.Mutex
	once sync.Once
}

func (s *session) send(v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return json.NewEncoder(s.in).Encode(v)
}
func (s *session) Run(ctx context.Context, r provider.Run, emit provider.Emit) error {
	if e := s.send(map[string]any{"type": "start", "cwd": r.Dir, "prompt": r.Prompt, "native_id": r.Thread.NativeID, "model": r.Thread.Model, "effort": r.Thread.Effort}); e != nil {
		return e
	}
	scanner := bufio.NewScanner(s.out)
	scanner.Buffer(make([]byte, 64*1024), protocol.MaxMessage)
	turn := r.Thread.ExecutionID
	terminal := false
	for scanner.Scan() {
		var m struct {
			Type string          `json:"type"`
			Kind string          `json:"kind"`
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(scanner.Bytes(), &m) != nil || m.Type != "event" {
			continue
		}
		if m.Kind == "thread.execution.started" {
			if e := emit("turn.started", turn, nil); e != nil {
				return e
			}
		}
		if e := emit(m.Kind, turn, m.Data); e != nil {
			return e
		}
		switch m.Kind {
		case "thread.execution.completed", "thread.execution.blocked", "thread.execution.failed", "thread.execution.interrupted":
			terminal = true
		}
	}
	if e := scanner.Err(); e != nil {
		return e
	}
	if !terminal {
		return errors.New("Claude SDK process ended without a terminal result")
	}
	return nil
}
func (s *session) Control(ctx context.Context, c protocol.Command) error {
	switch c.Kind {
	case "steer":
		return s.send(map[string]any{"type": "steer", "prompt": c.Control.Prompt})
	case "interrupt":
		return s.send(map[string]any{"type": "interrupt", "scope": c.Control.Scope})
	case "answer", "approve":
		return s.send(map[string]any{"type": "answer", "id": c.Control.QuestionID, "answer": c.Control.Answer})
	}
	return errors.New("unsupported control")
}
func (s *session) Close() error {
	s.once.Do(func() { _ = s.in.Close(); _ = s.cmd.Process.Kill(); _ = s.cmd.Wait() })
	return nil
}
