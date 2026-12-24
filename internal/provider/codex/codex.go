// Package codex adapts the documented Codex App Server JSON-RPC over local stdio.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
)

type Engine struct{ Binary, Model, Effort string }

func (e Engine) Probe(ctx context.Context) protocol.Provider {
	p := protocol.Provider{Name: "codex", DefaultModel: e.Model, DefaultEffort: e.Effort, Capabilities: []string{"resume", "steer", "interrupt", "questions", "approvals", "background_status"}}
	path, err := exec.LookPath(e.Binary)
	if err != nil {
		p.Reason = "codex executable not found"
		return p
	}
	if b, x := exec.CommandContext(ctx, path, "--version").Output(); x == nil {
		p.Version = strings.TrimSpace(string(b))
	}
	s, err := e.Open(ctx)
	if err != nil {
		p.Reason = "app server initialization failed"
		return p
	}
	defer s.Close()
	native := s.(*session)
	var out struct {
		Data []struct {
			ID            string `json:"id"`
			Model         string `json:"model"`
			DisplayName   string `json:"displayName"`
			Hidden        bool   `json:"hidden"`
			IsDefault     bool   `json:"isDefault"`
			DefaultEffort string `json:"defaultReasoningEffort"`
			Supported     []struct {
				Effort string `json:"reasoningEffort"`
			} `json:"supportedReasoningEfforts"`
		} `json:"data"`
	}
	if err = native.rpc.call(ctx, "model/list", map[string]any{}, &out); err != nil {
		p.Reason = "model catalog unavailable"
		return p
	}
	for _, m := range out.Data {
		if m.Hidden {
			continue
		}
		id := m.Model
		if id == "" {
			id = m.ID
		}
		v := protocol.Model{ID: id, Name: m.DisplayName}
		for _, x := range m.Supported {
			v.Efforts = append(v.Efforts, x.Effort)
		}
		p.Models = append(p.Models, v)
		if m.IsDefault && p.DefaultModel == "" {
			p.DefaultModel = id
			if p.DefaultEffort == "" {
				p.DefaultEffort = m.DefaultEffort
			}
		}
	}
	var account struct {
		Account  json.RawMessage `json:"account"`
		Requires bool            `json:"requiresOpenaiAuth"`
	}
	if err = native.rpc.call(ctx, "account/read", map[string]any{"refreshToken": false}, &account); err == nil && account.Requires && (len(account.Account) == 0 || string(account.Account) == "null") {
		p.Reason = "Codex login required"
		return p
	}
	p.Ready = len(p.Models) > 0
	if !p.Ready {
		p.Reason = "no accessible model"
	}
	return p
}
func (e Engine) Open(ctx context.Context) (provider.Session, error) {
	r, err := openRPC(ctx, e.Binary)
	if err != nil {
		return nil, err
	}
	init, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err = r.call(init, "initialize", map[string]any{"clientInfo": map[string]string{"name": "strandock", "title": "Strandock", "version": "0.1.0"}, "capabilities": map[string]bool{"experimentalApi": true}}, nil); err != nil {
		r.close()
		return nil, err
	}
	if err = r.notify("initialized", map[string]any{}); err != nil {
		r.close()
		return nil, err
	}
	return &session{rpc: r, engine: e, requests: map[string]provider.NativeRequest{}}, nil
}

type session struct {
	rpc              *rpc
	engine           Engine
	mu               sync.Mutex
	nativeID, turnID string
	requests         map[string]provider.NativeRequest
}

func (s *session) Close() error { return s.rpc.close() }
func (s *session) native() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nativeID, s.turnID
}
func (s *session) setTurn(id string) { s.mu.Lock(); s.turnID = id; s.mu.Unlock() }

type rawThread struct {
	Thread struct {
		ID string `json:"id"`
	} `json:"thread"`
	Model  string `json:"model"`
	Effort string `json:"reasoningEffort"`
}

func (s *session) Run(ctx context.Context, r provider.Run, emit provider.Emit) error {
	setup, cancel := context.WithTimeout(ctx, 60*time.Second)
	params := map[string]any{"cwd": r.Dir}
	if r.Thread.Model != "" {
		params["model"] = r.Thread.Model
	}
	if r.Thread.Effort != "" {
		params["config"] = map[string]any{"model_reasoning_effort": r.Thread.Effort}
	}
	// Preserve configured native policy. Only the local worker's default working directory is provided.
	var th rawThread
	method := "thread/start"
	if r.Thread.NativeID != "" {
		method = "thread/resume"
		params["threadId"] = r.Thread.NativeID
		params["excludeTurns"] = true
	}
	err := s.rpc.call(setup, method, params, &th)
	cancel()
	if err != nil {
		return fmt.Errorf("native thread %s: %w", method, err)
	}
	if th.Thread.ID == "" {
		return errors.New("provider did not return thread ID")
	}
	s.mu.Lock()
	s.nativeID = th.Thread.ID
	s.mu.Unlock()
	if err = emit("thread.execution.started", "", map[string]string{"native_id": th.Thread.ID, "model": th.Model, "effort": th.Effort}); err != nil {
		return err
	}
	prompt := r.Prompt + "\n\nComplete the requested outcome and verify it when possible. Resolve routine decisions within the user's scope; ask only for truly necessary information or permission. Report what was done, evidence and any remaining blocker. Do not claim completion of unfinished work."
	turnParams := map[string]any{"threadId": th.Thread.ID, "cwd": r.Dir, "input": []map[string]string{{"type": "text", "text": prompt}}, "clientUserMessageId": r.Thread.ExecutionID}
	if r.Thread.Model != "" {
		turnParams["model"] = r.Thread.Model
	}
	if r.Thread.Effort != "" {
		turnParams["effort"] = r.Thread.Effort
	}
	var tr struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	err = s.rpc.call(call, "turn/start", turnParams, &tr)
	cancel()
	if err != nil {
		return fmt.Errorf("start turn (execution may be uncertain): %w", err)
	}
	if tr.Turn.ID == "" {
		return errors.New("missing turn ID")
	}
	s.setTurn(tr.Turn.ID)
	if err = emit("turn.started", tr.Turn.ID, map[string]string{"native_id": th.Thread.ID}); err != nil {
		return err
	}
	return s.observe(ctx, th.Thread.ID, emit)
}

type notice struct {
	ThreadID  string          `json:"threadId"`
	TurnID    string          `json:"turnId"`
	RequestID json.RawMessage `json:"requestId"`
	Delta     string          `json:"delta"`
	Turn      struct {
		ID     string          `json:"id"`
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
	} `json:"turn"`
	Item struct {
		ID     string `json:"id"`
		Type   string `json:"type"`
		Status string `json:"status"`
		Text   string `json:"text"`
	} `json:"item"`
	Goal struct {
		Status string `json:"status"`
	} `json:"goal"`
}

func (s *session) observe(ctx context.Context, thread string, emit provider.Emit) error {
	var result string
	var terminal string
	var goal string
	var terminalAt time.Time
	outstanding := map[string]bool{}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	// The same event stream is authoritative even after turn completion.
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m, ok := <-s.rpc.events:
			if !ok {
				return errors.New("provider stream ended before outcome was verified")
			}
			var n notice
			_ = json.Unmarshal(m.Params, &n)
			if len(m.ID) > 0 {
				if err := s.handleNativeRequest(m, n, emit); err != nil {
					return err
				}
				continue
			}
			if n.ThreadID != "" && n.ThreadID != thread {
				continue
			}
			_, active := s.native()
			switch m.Method {
			case "turn/started":
				if n.Turn.ID != "" {
					s.setTurn(n.Turn.ID)
					terminal = ""
					terminalAt = time.Time{}
					if err := emit("turn.started", n.Turn.ID, map[string]string{}); err != nil {
						return err
					}
				}
			case "item/started":
				if n.Item.Type == "commandExecution" || n.Item.Type == "mcpToolCall" || n.Item.Type == "collabAgentToolCall" {
					outstanding[n.Item.ID] = true
				}
			case "item/completed":
				delete(outstanding, n.Item.ID)
				if n.Item.Type == "agentMessage" && n.Item.Text != "" {
					result = n.Item.Text
					if len(result) > 512*1024 {
						result = result[:512*1024]
					}
				}
				if n.Item.Type == "agentMessage" {
					if err := emit("message.completed", n.TurnID, map[string]string{"text": n.Item.Text}); err != nil {
						return err
					}
				}
			case "item/agentMessage/delta": // progress without rewriting final outcome; bounded event chunks.
				if n.Delta != "" {
					if err := emit("message.delta", n.TurnID, map[string]string{"text": n.Delta}); err != nil {
						return err
					}
				}
			case "thread/goal/updated":
				goal = n.Goal.Status
			case "serverRequest/resolved":
				id := string(n.RequestID)
				s.mu.Lock()
				delete(s.requests, id)
				s.mu.Unlock()
				if err := emit("thread.request_resolved", active, map[string]string{"question_id": id}); err != nil {
					return err
				}
			case "turn/completed":
				if n.Turn.ID == active {
					terminal = n.Turn.Status
					terminalAt = time.Now()
					if terminal == "failed" {
						result = string(n.Turn.Error)
					}
				}
			}
		case <-tick.C:
			if terminal == "" || time.Since(terminalAt) < time.Second {
				continue
			}
			_, active := s.native()
			qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			var g struct {
				Goal *struct {
					Status string `json:"status"`
				} `json:"goal"`
			}
			if s.rpc.call(qctx, "thread/goal/get", map[string]string{"threadId": thread}, &g) == nil && g.Goal != nil {
				goal = g.Goal.Status
			}
			cancel()
			if goal == "active" {
				continue
			}
			if goal == "usageLimited" || goal == "budgetLimited" || goal == "paused" || goal == "blocked" {
				return emit("thread.execution.blocked", active, map[string]string{"reason": "provider goal " + goal, "result": result})
			}
			qctx, cancel = context.WithTimeout(ctx, 5*time.Second)
			var bg struct {
				Data []json.RawMessage `json:"data"`
			}
			be := s.rpc.call(qctx, "thread/backgroundTerminals/list", map[string]string{"threadId": thread}, &bg)
			cancel()
			if len(outstanding) > 0 || be == nil && len(bg.Data) > 0 {
				if err := emit("thread.background_active", active, map[string]any{"background_active": true}); err != nil {
					return err
				}
				continue
			}
			// On older app-server versions an item lifecycle can still establish finite completion.
			// A supported query returned empty or there are no observed unfinished items.
			if err := emit("thread.background_finished", active, map[string]bool{"background_active": false}); err != nil {
				return err
			}
			kind := "thread.execution.completed"
			switch terminal {
			case "completed":
				if strings.TrimSpace(result) == "" {
					kind = "thread.execution.blocked"
				}
			case "interrupted":
				kind = "thread.execution.interrupted"
			default:
				kind = "thread.execution.failed"
			}
			return emit(kind, active, map[string]string{"result": result, "reason": func() string {
				if kind == "thread.execution.completed" {
					return ""
				}
				return "provider terminal state: " + terminal
			}()})
		}
	}
}
func (s *session) handleNativeRequest(m message, n notice, emit provider.Emit) error {
	// Approval-like prompts are always routed to the authenticated operator, including MCP elicitation and
	// request_user_input prompts whose options contain consent rather than ordinary information.
	known := false
	approval := true
	switch m.Method {
	case "item/tool/requestUserInput", "tool/requestUserInput":
		known = true
		approval = false
		var q struct {
			Questions []struct {
				Question string `json:"question"`
				Header   string `json:"header"`
				Options  []struct {
					Label string `json:"label"`
				} `json:"options"`
			} `json:"questions"`
		}
		if json.Unmarshal(m.Params, &q) != nil {
			approval = true
		}
		for _, x := range q.Questions {
			for _, o := range x.Options {
				l := strings.ToLower(o.Label)
				if l == "accept" || l == "approve" || l == "allow" || l == "decline" || l == "cancel" {
					approval = true
				}
			}
		}
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval", "mcpServer/elicitation/request":
		known = true
	}
	if !known {
		return s.rpc.reject(m.ID)
	}
	id := string(m.ID)
	s.mu.Lock()
	s.requests[id] = provider.NativeRequest{Method: m.Method, ID: m.ID, Params: m.Params, Approval: approval}
	active := s.turnID
	s.mu.Unlock()
	kind := "question"
	event := "thread.input_required"
	if approval {
		kind = "approval"
		event = "thread.approval_required"
	}
	return emit(event, active, map[string]any{"question": protocol.Question{ID: id, TurnID: active, Kind: kind, Method: m.Method, Params: m.Params}})
}
func (s *session) Control(ctx context.Context, cmd protocol.Command) error {
	native, turn := s.native()
	if native == "" {
		return errors.New("native thread is not ready")
	}
	x := cmd.Control
	switch cmd.Kind {
	case "steer":
		if turn == "" || x.TurnID != turn {
			return errors.New("turn changed")
		}
		return s.rpc.call(ctx, "turn/steer", map[string]any{"threadId": native, "expectedTurnId": turn, "input": []map[string]string{{"type": "text", "text": x.Prompt}}}, nil)
	case "interrupt":
		if x.TurnID != "" && x.TurnID != turn {
			return errors.New("turn changed")
		}
		if turn != "" {
			if e := s.rpc.call(ctx, "turn/interrupt", map[string]string{"threadId": native, "turnId": turn}, nil); e != nil && x.Scope != "execution" {
				return e
			}
		}
		if x.Scope == "execution" {
			return s.rpc.call(ctx, "thread/backgroundTerminals/clean", map[string]string{"threadId": native}, nil)
		}
		return nil
	case "answer", "approve":
		s.mu.Lock()
		r, ok := s.requests[x.QuestionID]
		s.mu.Unlock()
		if !ok {
			return errors.New("native request already resolved or missing")
		}
		if r.Approval && cmd.Kind != "approve" {
			return errors.New("owner approval required")
		}
		if !json.Valid(x.Answer) {
			return errors.New("invalid answer")
		}
		if r.Approval && (r.Method == "item/commandExecution/requestApproval" || r.Method == "item/fileChange/requestApproval") {
			var v struct {
				Decision string `json:"decision"`
			}
			if json.Unmarshal(x.Answer, &v) != nil || (v.Decision != "accept" && v.Decision != "decline" && v.Decision != "cancel") {
				return errors.New("explicit one-time approval decision required")
			}
		}
		return s.rpc.respond(r.ID, x.Answer)
	}
	return errors.New("unsupported control")
}
