// Package claude uses a separately installed official Agent SDK bridge.
package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/neuwcodebox/strandock/internal/process"
	"io"
	"os/exec"
	"strings"
	"sync"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
)

type Engine struct{ Bridge, Model, Effort string }

func (e Engine) Probe(ctx context.Context) protocol.Provider {
	p := protocol.Provider{Name: "claude", DefaultModel: e.Model, DefaultEffort: e.Effort, Capabilities: []string{"resume", "steer", "interrupt", "questions", "approvals", "background_status"}}
	if _, err := exec.LookPath("node"); err != nil {
		p.Reason = "Node.js runtime required by optional Claude SDK bridge"
		return p
	}
	b, err := process.CommandContext(ctx, "node", e.Bridge, "probe").Output()
	if err != nil {
		p.Reason = "Claude SDK bridge or login unavailable"
		return p
	}
	var out struct {
		Ready  bool `json:"ready"`
		Models []struct {
			Value                 string   `json:"value"`
			ResolvedModel         string   `json:"resolvedModel"`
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
		p.Models = append(p.Models, protocol.Model{ID: m.Value, ResolvedID: m.ResolvedModel, Name: m.DisplayName, Efforts: m.SupportedEffortLevels})
	}
	p.Ready = out.Ready && len(p.Models) > 0
	if !p.Ready {
		p.Reason = "Claude account or model not ready"
	}
	return p
}
func (e Engine) Open(ctx context.Context) (provider.Session, error) {
	cmd := process.CommandContext(ctx, "node", e.Bridge, "run")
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
	return &session{cmd: cmd, in: in, out: out, model: e.Model, effort: e.Effort}, nil
}

type session struct {
	cmd                  *exec.Cmd
	in                   io.WriteCloser
	out                  io.Reader
	mu                   sync.Mutex
	once                 sync.Once
	model, effort        string
	turnID               string
	terminal             bool
	started              bool
	cancelledBeforeStart bool
}

func (s *session) Run(ctx context.Context, r provider.Run, emit provider.Emit) error {
	if r.CancelOnly {
		// The SDK's interrupt/close methods require a live Query object.
		// Resuming with a prompt would start new model work, not verify the
		// old process stopped. The Worker must retain the uncertain status.
		return fmt.Errorf("%w: Claude SDK has no recovered-session interruption handle; inspect the original worker process", provider.ErrCancellationUnconfirmed)
	}
	if r.Thread.NativeID == "" {
		if r.Thread.Model == "" {
			r.Thread.Model = s.model
		}
		if r.Thread.Effort == "" {
			r.Thread.Effort = s.effort
		}
	}
	if r.Recovery {
		if strings.TrimSpace(r.Prompt) == "" {
			return errors.New("original recovery request unavailable; native continuation not authorized")
		}
		r.Prompt = "Recover the previous authorized task. Inspect existing state and avoid duplicating side effects. Continue safe remaining work, or report a genuine blocker. Original request:\n" + r.Prompt
	}
	turn := r.Thread.ExecutionID
	s.mu.Lock()
	if s.cancelledBeforeStart || ctx.Err() != nil {
		s.mu.Unlock()
		return emit("thread.execution.interrupted", turn, map[string]string{"reason": "execution interrupted before native start"})
	}
	s.turnID = turn
	err := json.NewEncoder(s.in).Encode(map[string]any{"type": "start", "cwd": r.Dir, "prompt": r.Prompt, "native_id": r.Thread.NativeID, "model": r.Thread.Model, "effort": r.Thread.Effort})
	s.started = err == nil
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("%w: %v", provider.ErrSessionLost, err)
	}
	scanner := bufio.NewScanner(s.out)
	scanner.Buffer(make([]byte, 64*1024), protocol.MaxMessage)
	terminal, background := false, false
	for scanner.Scan() {
		var m struct {
			Type   string          `json:"type"`
			Kind   string          `json:"kind"`
			TurnID string          `json:"turn_id"`
			Data   json.RawMessage `json:"data"`
		}
		if json.Unmarshal(scanner.Bytes(), &m) != nil || m.Type != "event" {
			continue
		}
		if m.Kind == "turn.started" && m.TurnID != "" {
			turn = m.TurnID
			s.mu.Lock()
			s.turnID = turn
			s.mu.Unlock()
		}
		if m.Kind == "thread.execution.started" {
			if e := emit("turn.started", turn, nil); e != nil {
				return e
			}
		}
		if m.Kind == "thread.input_required" || m.Kind == "thread.approval_required" {
			var v struct {
				Question protocol.Question `json:"question"`
			}
			if err := json.Unmarshal(m.Data, &v); err != nil {
				return err
			}
			v.Question.TurnID = turn
			if b, err := json.Marshal(v); err == nil {
				m.Data = b
			} else {
				return err
			}
		}
		switch m.Kind {
		case "thread.execution.completed", "thread.execution.blocked", "thread.execution.failed", "thread.execution.interrupted":
			s.mu.Lock()
			s.terminal = true
			s.mu.Unlock()
		}
		if e := emit(m.Kind, turn, m.Data); e != nil {
			return e
		}
		switch m.Kind {
		case "thread.background_active":
			background = true
		case "thread.background_finished":
			background = false
		case "thread.execution.completed", "thread.execution.blocked", "thread.execution.failed", "thread.execution.interrupted":
			terminal = true
		}
	}
	if e := scanner.Err(); e != nil {
		return e
	}
	if background {
		return fmt.Errorf("%w: Claude SDK process ended before background termination was verified", provider.ErrSessionLost)
	}
	if !terminal {
		return fmt.Errorf("%w: Claude SDK process ended without a terminal result", provider.ErrSessionLost)
	}
	return nil
}
func (s *session) InterruptExecution(ctx context.Context, c protocol.Command, accept func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Control.TurnID != "" && (!s.started || c.Control.TurnID != s.turnID) {
		return provider.ErrTurnChanged
	}
	if accept != nil {
		if err := accept(); err != nil {
			return err
		}
	}
	if !s.started {
		s.cancelledBeforeStart = true
		return nil
	}
	return json.NewEncoder(s.in).Encode(map[string]any{"type": "interrupt", "scope": "execution"})
}

func (s *session) Control(ctx context.Context, c protocol.Command) error {
	if c.Kind == "interrupt" && c.Control.Scope == "execution" {
		return s.InterruptExecution(ctx, c, nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return errors.New("native session is not ready")
	}
	if c.Control.TurnID != "" && c.Control.TurnID != s.turnID {
		return provider.ErrTurnChanged
	}
	var message map[string]any
	switch c.Kind {
	case "steer":
		if s.terminal {
			return errors.New("execution no longer accepts steering")
		}
		message = map[string]any{"type": "steer", "prompt": c.Control.Prompt}
	case "interrupt":
		message = map[string]any{"type": "interrupt", "scope": c.Control.Scope}
	case "answer", "approve":
		message = map[string]any{"type": "answer", "id": c.Control.QuestionID, "answer": c.Control.Answer}
	default:
		return errors.New("unsupported control")
	}
	return json.NewEncoder(s.in).Encode(message)
}
func (s *session) Close() error {
	s.once.Do(func() { _ = s.in.Close(); _ = s.cmd.Process.Kill(); _ = s.cmd.Wait() })
	return nil
}
