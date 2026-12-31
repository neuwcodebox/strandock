// Package codex adapts the documented Codex App Server JSON-RPC over local stdio.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/neuwcodebox/strandock/internal/process"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
)

type Engine struct{ Binary, Model, Effort, Home string }

func (e Engine) Probe(ctx context.Context) protocol.Provider {
	p := protocol.Provider{Name: "codex", DefaultModel: e.Model, DefaultEffort: e.Effort, Capabilities: []string{"resume", "steer", "interrupt", "questions", "approvals", "background_status", protocol.CodexPermissionPresetCapability}}
	path, err := exec.LookPath(e.Binary)
	if err != nil {
		p.Reason = "codex executable not found"
		return p
	}
	if b, x := process.CommandContext(ctx, path, "--version").Output(); x == nil {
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
	if err = native.rpc.call(ctx, "account/read", map[string]any{"refreshToken": false}, &account); err != nil {
		p.Reason = "account readiness unavailable"
		return p
	}
	if account.Requires && (len(account.Account) == 0 || string(account.Account) == "null") {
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
	binary, err := exec.LookPath(e.Binary)
	if err != nil {
		return nil, err
	}
	r, err := openRPC(ctx, binary, e.Home)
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
	return &session{rpc: r, engine: e, requests: map[string]provider.NativeRequest{}, ownedItems: map[string]bool{}, descendants: map[string]bool{}}, nil
}

type session struct {
	rpc              *rpc
	engine           Engine
	mu               sync.Mutex
	launchMu         sync.Mutex
	nativeID, turnID string
	requests         map[string]provider.NativeRequest
	ownedItems       map[string]bool
	descendants      map[string]bool
	cancelled        bool
}

func (s *session) Close() error { return s.rpc.close() }
func (s *session) native() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nativeID, s.turnID
}
func (s *session) setTurn(id string) { s.mu.Lock(); s.turnID = id; s.mu.Unlock() }
func (s *session) setObservedTurn(id string) {
	s.launchMu.Lock()
	s.setTurn(id)
	s.launchMu.Unlock()
}
func (s *session) wasCancelled() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.cancelled }
func (s *session) cancelExecution()   { s.mu.Lock(); s.cancelled = true; s.mu.Unlock() }

// Descendant identities come only from collaboration items of the owned
// native thread (or a previously identified descendant). Retain the identity
// after quiescence so later activity can re-enter supervision.
func (s *session) trackChild(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	if id != s.nativeID {
		s.descendants[id] = true
	}
	s.mu.Unlock()
}

// Restored child histories can contain additional spawned agents. Discover
// recursively without resurrecting a descendant already verified quiescent.
func (s *session) discoverDescendants(turns []recoveredTurn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range turns {
		for _, item := range turn.Items {
			for id := range item.Agents {
				if id == "" || id == s.nativeID {
					continue
				}
				if _, known := s.descendants[id]; !known {
					s.descendants[id] = true
				}
			}
		}
	}
}
func (s *session) knownChild(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.descendants[id]
	return ok
}
func (s *session) childFinished(id string) {
	s.mu.Lock()
	s.descendants[id] = false
	s.mu.Unlock()
}
func (s *session) activeChildren() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, active := range s.descendants {
		if active {
			ids = append(ids, id)
		}
	}
	return ids
}

type recoveredItem struct {
	ID       string                     `json:"id"`
	ClientID string                     `json:"clientId"`
	Type     string                     `json:"type"`
	Text     string                     `json:"text"`
	Phase    string                     `json:"phase"`
	Status   string                     `json:"status"`
	ExitCode *int                       `json:"exitCode"`
	Agents   map[string]json.RawMessage `json:"agentsStates"`
}
type recoveredTurn struct {
	ID         string          `json:"id"`
	RootTurnID string          `json:"rootTurnId"`
	ItemsView  string          `json:"itemsView"`
	Status     string          `json:"status"`
	Error      json.RawMessage `json:"error"`
	Items      []recoveredItem `json:"items"`
}

type recoveredThread struct {
	Thread struct {
		Status struct {
			Type string `json:"type"`
		} `json:"status"`
		Turns []recoveredTurn `json:"turns"`
	} `json:"thread"`
}

func (s *session) restoreOwnedItems(turn recoveredTurn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range turn.Items {
		if item.Type == "commandExecution" && item.ID != "" {
			s.ownedItems[item.ID] = true
		}
		for id := range item.Agents {
			if id != "" && id != s.nativeID {
				if _, known := s.descendants[id]; !known {
					s.descendants[id] = true
				}
			}
		}
	}
}

// Codex's turn/start clientUserMessageId is persisted on the userMessage
// item as clientId. It identifies a Turn even when its start response was lost.
func (t recoveredTurn) hasExecutionInput(execution string) bool {
	if execution == "" {
		return false
	}
	for _, item := range t.Items {
		if item.Type == "userMessage" && (item.ClientID == execution || strings.HasPrefix(item.ClientID, execution+":")) {
			return true
		}
	}
	return false
}

func recoveredTurnOwned(turns []recoveredTurn, latest *recoveredTurn, th protocol.Thread) bool {
	if latest == nil || latest.ID == "" {
		return false
	}
	if latest.ID == th.TurnID || latest.hasExecutionInput(th.ExecutionID) {
		return true
	}
	if latest.RootTurnID == "" {
		return false
	}
	// Automatic continuation Turns may use the root of the authorized
	// execution's chain rather than repeating its client message ID.
	for _, turn := range turns {
		if turn.ID == th.TurnID || turn.hasExecutionInput(th.ExecutionID) {
			root := turn.RootTurnID
			if root == "" {
				root = turn.ID
			}
			if latest.RootTurnID == root {
				return true
			}
		}
	}
	return false
}

// Older App Servers omitted client message and root identities. Only an
// immediate successor of this execution's already journaled Turn can be
// observed under that legacy contract, and no explicit foreign client/chain
// identity or partially loaded item list may contradict the association.
func legacyActiveTurnOwned(turns []recoveredTurn, latest *recoveredTurn, th protocol.Thread) bool {
	if th.TurnID == "" || latest == nil || latest.ID == "" || len(turns) < 2 || turns[len(turns)-2].ID != th.TurnID || latest.RootTurnID != "" || latest.ItemsView != "" && latest.ItemsView != "full" {
		return false
	}
	for _, item := range latest.Items {
		if item.Type == "userMessage" && item.ClientID != "" {
			return false
		}
	}
	return true
}

func prelaunchConfirmed(live recoveredThread, latest *recoveredTurn, r provider.Run) bool {
	if live.Thread.Status.Type != "idle" {
		return false
	}
	if r.LaunchNotAttempted && (r.PreviousTurnID == "" || latest != nil && latest.ID == r.PreviousTurnID) {
		// The Worker persisted the pre-dispatch boundary. An idle, previous
		// native Turn cannot contain this request's side effects.
		return true
	}
	// includeTurns=true must supply the native turn list. An explicitly empty
	// list on an idle thread with no prior/current Turn to lose proves the
	// session never executed a Turn; omitted history is not empty history.
	return latest == nil && live.Thread.Turns != nil && r.Thread.TurnID == "" && r.PreviousTurnID == ""
}

func (t recoveredTurn) finalText() string {
	result := ""
	for _, item := range t.Items {
		if item.Type == "agentMessage" && (item.Phase == "" || item.Phase == "final_answer") {
			result = item.Text
		}
	}
	return result
}

type rawThread struct {
	ApprovalPolicy    json.RawMessage `json:"approvalPolicy"`
	ApprovalsReviewer string          `json:"approvalsReviewer"`
	Sandbox           struct {
		Type string `json:"type"`
	} `json:"sandbox"`
	Thread struct {
		ID     string `json:"id"`
		Status struct {
			Type string `json:"type"`
		} `json:"status"`
	} `json:"thread"`
	Model  string `json:"model"`
	Effort string `json:"reasoningEffort"`
}

func applyPermissionsPreset(params map[string]any, preset string) error {
	switch preset {
	case "", protocol.CodexPermissionsNative:
		return nil
	case protocol.CodexPermissionsApproveForMe:
		params["approvalPolicy"] = "on-request"
		params["approvalsReviewer"] = "auto_review"
		params["sandbox"] = "workspace-write"
		return nil
	default:
		return fmt.Errorf("unsupported Codex permissions preset %q", preset)
	}
}

// Codex on Windows projects legacy workspace-write to read-only when no
// native Windows sandbox is selected. Supply its official non-admin backend
// only for a managed preset without a configured backend. Preserve existing
// Windows settings, including the supported legacy opt-in keys. The
// provider still enforces any managed requirements and reports effective policy.
type windowsSandboxConfig struct {
	Windows struct {
		Sandbox string `json:"sandbox"`
	} `json:"windows"`
	Features struct {
		Elevated         bool `json:"elevated_windows_sandbox"`
		Unelevated       bool `json:"experimental_windows_sandbox"`
		LegacyUnelevated bool `json:"enable_experimental_windows_sandbox"`
	} `json:"features"`
}

func (c windowsSandboxConfig) hasBackend() bool {
	return c.Windows.Sandbox != "" || c.Features.Elevated || c.Features.Unelevated || c.Features.LegacyUnelevated
}

func (s *session) prepareWindowsSandbox(ctx context.Context, workspace string, overrides map[string]any) error {
	// Decode only the sandbox-selection fields; never expose config contents.
	var out struct {
		Config windowsSandboxConfig `json:"config"`
	}
	if err := s.rpc.call(ctx, "config/read", map[string]any{"cwd": workspace, "includeLayers": false, "excludeOrigins": true}, &out); err != nil {
		return fmt.Errorf("read native Windows sandbox selection: %w", err)
	}
	if !out.Config.hasBackend() {
		overrides["windows.sandbox"] = "unelevated"
	}
	return nil
}

func (th rawThread) hasApproveForMe() bool {
	var approval string
	return json.Unmarshal(th.ApprovalPolicy, &approval) == nil &&
		approval == "on-request" && (th.ApprovalsReviewer == "auto_review" || th.ApprovalsReviewer == "guardian_subagent") &&
		th.Sandbox.Type == "workspaceWrite"
}

func (s *session) Run(ctx context.Context, r provider.Run, emit provider.Emit) error {
	if r.CancelOnly {
		if !r.Recovery || r.Thread.NativeID == "" {
			return fmt.Errorf("%w: no owned native session", provider.ErrCancellationUnconfirmed)
		}
		if r.CancelTurnID == "" {
			s.cancelExecution()
		}
	}
	if r.Thread.NativeID == "" {
		if r.Thread.Model == "" {
			r.Thread.Model = s.engine.Model
		}
		if r.Thread.Effort == "" {
			r.Thread.Effort = s.engine.Effort
		}
	}

	setup, cancel := context.WithTimeout(ctx, 60*time.Second)
	workspace, err := filepath.EvalSymlinks(r.Dir)
	if err != nil {
		cancel()
		return err
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		cancel()
		return err
	}
	// Use the native Codex project trust and permission settings. The worker
	// allocates and verifies the dedicated thread workspace.
	overrides := map[string]any{}
	params := map[string]any{"cwd": workspace, "config": overrides}
	if r.Thread.Model != "" {
		params["model"] = r.Thread.Model
	}
	if r.Thread.Effort != "" {
		overrides["model_reasoning_effort"] = r.Thread.Effort
	}
	// Use the provider's native policy unless the server operator selected a
	// preset. The official thread start/resume arguments override only these
	// three settings, leaving local config, identity and trust unchanged.
	if err := applyPermissionsPreset(params, r.Thread.CodexPermissions); err != nil {
		cancel()
		return err
	}
	if runtime.GOOS == "windows" && r.Thread.CodexPermissions == protocol.CodexPermissionsApproveForMe {
		if err := s.prepareWindowsSandbox(setup, workspace, overrides); err != nil {
			cancel()
			return err
		}
	}
	var th rawThread
	method := "thread/start"
	if r.Thread.NativeID != "" {
		method = "thread/resume"
		params["threadId"] = r.Thread.NativeID
		params["excludeTurns"] = true
	}
	err = s.rpc.call(setup, method, params, &th)
	cancel()
	if err != nil {
		return fmt.Errorf("native thread %s: %w", method, err)
	}
	if !r.CancelOnly && r.Thread.CodexPermissions == protocol.CodexPermissionsApproveForMe &&
		!th.hasApproveForMe() {
		// Report only the three policy fields, not configuration or credentials.
		var actualApproval string
		_ = json.Unmarshal(th.ApprovalPolicy, &actualApproval)
		return fmt.Errorf("Codex did not apply the configured approve-for-me permissions preset (approvalPolicy=%q, approvalsReviewer=%q, sandbox=%q)", actualApproval, th.ApprovalsReviewer, th.Sandbox.Type)
	}
	if th.Thread.ID == "" {
		return errors.New("provider did not return thread ID")
	}
	if r.Thread.NativeID != "" && th.Thread.ID != r.Thread.NativeID {
		return errors.New("provider resumed a different native thread")
	}
	if !r.Recovery && r.Thread.NativeID != "" && th.Thread.Status.Type == "active" {
		// turn/start can add input to a native Turn that is already active.
		// A new Strandock execution must not silently become that Turn's input.
		return errors.New("native thread already has an active Turn; inspect its existing work before resuming")
	}
	s.mu.Lock()
	s.nativeID = th.Thread.ID
	s.mu.Unlock()
	started := map[string]string{"native_id": th.Thread.ID, "model": th.Model, "effort": th.Effort}
	if r.Thread.CodexPermissions == protocol.CodexPermissionsApproveForMe && th.hasApproveForMe() {
		started["codex_permissions"] = protocol.CodexPermissionsApproveForMe
	}
	if err = emit("thread.execution.started", "", started); err != nil {
		return err
	}
	if r.Recovery && r.Thread.NativeID != "" {
		qctx, qcancel := context.WithTimeout(ctx, 10*time.Second)
		var live recoveredThread
		err := s.rpc.call(qctx, "thread/read", map[string]any{"threadId": th.Thread.ID, "includeTurns": true}, &live)
		qcancel()
		if err != nil {
			return fmt.Errorf("cannot reconcile recovered thread: %w", err)
		}
		var latest *recoveredTurn
		for i := range live.Thread.Turns {
			t := &live.Thread.Turns[i]
			if t.ID == r.Thread.TurnID {
				s.restoreOwnedItems(*t)
			}
			if i == len(live.Thread.Turns)-1 {
				latest = t
			}
		}
		owned := recoveredTurnOwned(live.Thread.Turns, latest, r.Thread)
		if !owned && live.Thread.Status.Type == "active" && !r.LaunchNotAttempted {
			owned = legacyActiveTurnOwned(live.Thread.Turns, latest, r.Thread)
		}
		if r.CancelOnly && r.CancelTurnID != "" && (latest == nil || latest.ID != r.CancelTurnID) {
			if r.RejectCancellation == nil {
				return provider.ErrTurnChanged
			}
			prompt, err := r.RejectCancellation()
			if err != nil {
				return err
			}
			if prompt == "" {
				return provider.ErrTurnChanged // no authority to launch a continuation
			}
			r.CancelOnly, r.CancelTurnID, r.Prompt = false, "", prompt
			// The original active Turn can be observed on this connection;
			// closing the app server just to reject a stop would risk losing it.
		}
		if r.CancelOnly {
			if r.CancelTurnID != "" {
				if r.AcceptCancellation != nil {
					if err := r.AcceptCancellation(); err != nil {
						return err
					}
				}
				s.cancelExecution()
			}
			// This mode is recovered from a durable stop marker. It must
			// never issue turn/start or interrupt work of another execution.
			if !owned {
				if r.LaunchNotAttempted || prelaunchConfirmed(live, latest, r) {
					return emit("thread.execution.interrupted", "", map[string]string{"reason": "execution interrupted before native launch"})
				}
				return fmt.Errorf("%w: native Turn could not be attributed to this execution", provider.ErrCancellationUnconfirmed)
			}
			if latest != nil {
				s.restoreOwnedItems(*latest)
				s.setObservedTurn(latest.ID)
				if latest.ID != r.Thread.TurnID {
					if err := emit("turn.started", latest.ID, map[string]string{"native_id": th.Thread.ID}); err != nil {
						return err
					}
				}
			}
			return s.finishRecoveredCancellation(ctx, th.Thread.ID, emit)
		}
		if live.Thread.Status.Type == "active" {
			if !owned {
				return errors.New("active native Turn cannot be attributed to this execution; inspect existing work before resuming")
			}
			s.restoreOwnedItems(*latest)
			s.setObservedTurn(latest.ID)
			if latest.ID != r.Thread.TurnID {
				// A native start may have succeeded just before the Worker
				// lost its transport. Persist its identity before forwarding
				// replayed questions, controls, or completion notifications.
				if err := emit("turn.started", latest.ID, map[string]string{"native_id": th.Thread.ID}); err != nil {
					return err
				}
			}
			if err := s.applyRecoveredCancellation(ctx); err != nil {
				return err
			}
			return s.observe(ctx, th.Thread.ID, r.Thread.ExecutionID, emit, latest)
		}
		// The start response can be lost even when the native Turn already
		// finished. Recover the recorded outcome (including an interrupted or
		// failed Turn) and its background ownership without replaying the input.
		if owned &&
			(latest.Status == "completed" || latest.Status == "failed" || latest.Status == "interrupted") {
			s.restoreOwnedItems(*latest)
			s.setObservedTurn(latest.ID)
			if latest.ID != r.Thread.TurnID {
				if err := emit("turn.started", latest.ID, map[string]string{"native_id": th.Thread.ID}); err != nil {
					return err
				}
			}
			if err := s.applyRecoveredCancellation(ctx); err != nil {
				return err
			}
			return s.observe(ctx, th.Thread.ID, r.Thread.ExecutionID, emit, latest)
		}
		if owned || !prelaunchConfirmed(live, latest, r) {
			// Even a fully loaded prior Turn does not establish that an
			// attempted new request never had an external effect before the
			// native transport failed. Do not infer absence from missing history.
			if latest != nil && r.PreviousTurnID != "" && latest.ID == r.PreviousTurnID {
				return errors.New("native history ends at the previous execution but dispatch of this request was not ruled out; inspect existing work before resuming")
			}
			return errors.New("native execution outcome could not be attributed safely; inspect existing work before resuming")
		}
		if strings.TrimSpace(r.Prompt) == "" {
			return errors.New("original request unavailable for prelaunch recovery")
		}
	}
	prompt := r.Prompt + "\n\nComplete the requested outcome and verify it when possible. Resolve routine decisions within the user's scope; ask only for truly necessary information or permission. Report what was done, evidence and any remaining blocker. Do not claim completion of unfinished work. The final report must include status, summary (return the requested actual answer here), evidence (what was actually verified), and retained_background (true only when the user requested a continuing service and you verified readiness)."
	turnParams := map[string]any{"threadId": th.Thread.ID, "cwd": r.Dir, "input": []map[string]string{{"type": "text", "text": prompt}}, "clientUserMessageId": r.Thread.ExecutionID}
	if r.Thread.Model != "" {
		turnParams["model"] = r.Thread.Model
	}
	if r.Thread.Effort != "" {
		turnParams["effort"] = r.Thread.Effort
	}
	turnParams["outputSchema"] = completionSchema()
	var tr struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	s.launchMu.Lock()
	if s.wasCancelled() {
		s.launchMu.Unlock()
		return emit("thread.execution.interrupted", "", map[string]string{"reason": "execution interrupted before turn start"})
	}
	if r.BeforeLaunch != nil {
		if err := r.BeforeLaunch(); err != nil {
			s.launchMu.Unlock()
			return fmt.Errorf("persist native launch intent: %w", err)
		}
	}
	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	err = s.rpc.call(call, "turn/start", turnParams, &tr)
	cancel()
	if err == nil && tr.Turn.ID != "" {
		s.setTurn(tr.Turn.ID)
	}
	s.launchMu.Unlock()
	if err != nil {
		return fmt.Errorf("start turn (execution may be uncertain): %w", err)
	}
	if tr.Turn.ID == "" {
		return errors.New("missing turn ID")
	}
	if err = emit("turn.started", tr.Turn.ID, map[string]string{"native_id": th.Thread.ID}); err != nil {
		return err
	}
	s.launchMu.Lock()
	var goalErr error
	if !s.wasCancelled() && r.Thread.Persistent {
		gctx, gcancel := context.WithTimeout(ctx, 10*time.Second)
		goalErr = s.rpc.call(gctx, "thread/goal/set", map[string]any{"threadId": th.Thread.ID, "objective": r.Prompt, "status": "active", "origin": "automatic"}, nil)
		gcancel()
	}
	s.launchMu.Unlock()
	if goalErr != nil {
		if err := emit("thread.execution.warning", tr.Turn.ID, map[string]string{"reason": "Native persistent goal could not be confirmed; continuing the current turn: " + bounded(goalErr.Error())}); err != nil {
			return err
		}
	}
	return s.observe(ctx, th.Thread.ID, r.Thread.ExecutionID, emit, nil)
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
		ID       string `json:"id"`
		Type     string `json:"type"`
		Status   string `json:"status"`
		Text     string `json:"text"`
		Phase    string `json:"phase"`
		ExitCode *int   `json:"exitCode"`
		Agents   map[string]struct {
			Status string `json:"status"`
		} `json:"agentsStates"`
	} `json:"item"`
	Goal struct {
		Status string `json:"status"`
	} `json:"goal"`
}

type completionReport struct {
	Status             string `json:"status"`
	Summary            string `json:"summary"`
	Evidence           string `json:"evidence"`
	RetainedBackground bool   `json:"retained_background"`
}

func completionSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"status", "summary", "evidence", "retained_background"}, "properties": map[string]any{
		"status":  map[string]any{"type": "string", "enum": []string{"completed", "blocked", "incomplete"}},
		"summary": map[string]string{"type": "string"}, "evidence": map[string]string{"type": "string"}, "retained_background": map[string]string{"type": "boolean"}}}
}
func lateCommandFailure(id, kind, status string, exitCode *int) string {
	if kind != "commandExecution" && kind != "mcpToolCall" {
		return ""
	}
	if status != "failed" && status != "interrupted" && status != "declined" && (exitCode == nil || *exitCode == 0) {
		return ""
	}
	reason := fmt.Sprintf("background %s %s ended with status %s", kind, id, status)
	if exitCode != nil {
		reason += fmt.Sprintf(" (exit %d)", *exitCode)
	}
	return bounded(reason)
}

func (s *session) observe(ctx context.Context, thread, execution string, emit provider.Emit, initial *recoveredTurn) error {
	var result, terminal, goal string
	_, announcedTurn := s.native()
	var terminalAt time.Time
	if initial != nil && (initial.Status == "completed" || initial.Status == "failed" || initial.Status == "interrupted") {
		terminal = initial.Status
		result = initial.finalText()
		if terminal == "failed" && len(initial.Error) > 0 && string(initial.Error) != "null" {
			result = string(initial.Error)
		}
		terminalAt = time.Now()
	}
	var lastIncomplete string
	var failures []string
	reconciledFailure := false
	outstanding := map[string]bool{}
	// A known descendant remains tracked until its thread and terminals are
	// independently quiescent. Turn completion alone is not a process exit.
	if initial != nil {
		for _, item := range initial.Items {
			if reason := lateCommandFailure(item.ID, item.Type, item.Status, item.ExitCode); reason != "" && len(failures) < 16 {
				// The recovered item list does not preserve completion timing.
				// Reconcile any failed command against a saved final report.
				failures = append(failures, reason)
			}
			for id := range item.Agents {
				s.trackChild(id)
			}
		}
	}
	backgroundReported, finishedReported := false, false
	retainedProcesses := map[string]bool{}
	seenChildTurns := map[string]bool{}
	recordLateFailure := func(reason string) error {
		if reason == "" || (result == "" && terminal == "") || s.wasCancelled() {
			return nil
		}
		if finishedReported {
			_, active := s.native()
			return emit("thread.background_failed", active, map[string]string{"reason": reason})
		}
		if len(failures) < 16 {
			failures = append(failures, reason)
		}
		return nil
	}
	recordChildTurn := func(child, turn, status string) error {
		if turn == "" || status != "completed" && status != "failed" && status != "interrupted" {
			return nil
		}
		key := child + "\x00" + turn
		if seenChildTurns[key] {
			return nil
		}
		seenChildTurns[key] = true
		if status == "failed" || status == "interrupted" {
			return recordLateFailure(bounded(fmt.Sprintf("background child %s turn %s ended with status %s", child, turn, status)))
		}
		return nil
	}
	nativeBackgroundObserved := false
	var usage usageRecovery
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m, ok := <-s.rpc.events:
			if !ok {
				return fmt.Errorf("%w: app server stream ended before outcome was verified", provider.ErrSessionLost)
			}
			var n notice
			_ = json.Unmarshal(m.Params, &n)
			if len(m.ID) > 0 {
				if err := s.handleNativeRequest(m, n, emit); err != nil {
					return err
				}
				continue
			}
			if n.ThreadID != "" && n.ThreadID != thread && !s.knownChild(n.ThreadID) {
				continue
			}
			if m.Method == "item/completed" {
				if err := recordLateFailure(lateCommandFailure(n.Item.ID, n.Item.Type, n.Item.Status, n.Item.ExitCode)); err != nil {
					return err
				}
			}
			if n.ThreadID != "" && n.ThreadID != thread {
				if m.Method == "turn/completed" {
					if err := recordChildTurn(n.ThreadID, n.Turn.ID, n.Turn.Status); err != nil {
						return err
					}
				}
				if m.Method == "turn/started" || m.Method == "item/started" {
					s.trackChild(n.ThreadID)
				}
				if m.Method == "item/started" || m.Method == "item/completed" {
					if n.Item.Type == "collabAgentToolCall" {
						for id := range n.Item.Agents {
							s.trackChild(id)
						}
					}
				}
				if m.Method != "serverRequest/resolved" {
					continue
				}
			}
			_, active := s.native()
			switch m.Method {
			case "turn/started":
				if n.Turn.ID != "" && n.Turn.ID != announcedTurn {
					s.setObservedTurn(n.Turn.ID)
					announcedTurn = n.Turn.ID
					terminal = ""
					result = ""
					terminalAt = time.Time{}
					if err := emit("turn.started", n.Turn.ID, map[string]string{}); err != nil {
						return err
					}
				}
			case "item/started", "item/completed":
				if m.Method == "item/started" && (n.Item.Type == "commandExecution" || n.Item.Type == "mcpToolCall" || n.Item.Type == "collabAgentToolCall") {
					outstanding[n.Item.ID] = true
					s.mu.Lock()
					s.ownedItems[n.Item.ID] = true
					s.mu.Unlock()
				}
				if m.Method == "item/completed" {
					delete(outstanding, n.Item.ID)
				}
				if n.Item.Type == "collabAgentToolCall" {
					for id := range n.Item.Agents {
						s.trackChild(id)
					}
				}
				if m.Method == "item/completed" && n.Item.Type == "agentMessage" && n.Item.Text != "" {
					if n.Item.Phase == "" || n.Item.Phase == "final_answer" {
						result = n.Item.Text
					}
					if err := emit("message.completed", n.TurnID, map[string]string{"text": bounded(n.Item.Text)}); err != nil {
						return err
					}
				}
			case "item/agentMessage/delta": // final text is retained; deltas are best-effort progress.
				if n.Delta != "" {
					if err := emit("message.delta", n.TurnID, map[string]string{"text": bounded(n.Delta)}); err != nil {
						return err
					}
				}
			case "thread/goal/updated":
				goal = n.Goal.Status
			case "thread/goal/cleared":
				goal = ""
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
			s.mu.Lock()
			pending := len(s.requests)
			s.mu.Unlock()
			if pending > 0 {
				continue
			}
			qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			var g struct {
				Goal *struct {
					Status string `json:"status"`
				} `json:"goal"`
			}
			if s.rpc.call(qctx, "thread/goal/get", map[string]string{"threadId": thread}, &g) == nil {
				goal = ""
				if g.Goal != nil {
					goal = g.Goal.Status
				}
			}
			cancel()
			if !s.wasCancelled() && terminal != "interrupted" && goal == "active" {
				continue
			}
			if !s.wasCancelled() && goal == "usageLimited" {
				waiting, err := s.recoverUsage(ctx, thread, active, &usage, emit)
				if err != nil {
					return err
				}
				if waiting {
					continue
				}
			} else {
				usage = usageRecovery{}
			}
			goalBlocked := !s.wasCancelled() && (goal == "usageLimited" || goal == "budgetLimited" || goal == "paused" || goal == "blocked")
			goalBlockReason := "provider goal " + goal
			if usage.block != "" {
				goalBlockReason = usage.block
			}
			for _, id := range s.activeChildren() {
				var state struct {
					Thread struct {
						Status struct {
							Type string `json:"type"`
						} `json:"status"`
						Turns []recoveredTurn `json:"turns"`
					} `json:"thread"`
				}
				qctx, cancel = context.WithTimeout(ctx, 5*time.Second)
				err := s.rpc.call(qctx, "thread/read", map[string]any{"threadId": id, "includeTurns": true}, &state)
				cancel()
				if err != nil {
					continue
				}
				s.discoverDescendants(state.Thread.Turns)
				if state.Thread.Status.Type != "idle" && state.Thread.Status.Type != "notLoaded" {
					continue
				}
				// Terminal notifications can be lost during reconnect; reconcile
				// the last native child turn before releasing supervision.
				if turns := state.Thread.Turns; len(turns) > 0 {
					last := turns[len(turns)-1]
					if err := recordChildTurn(id, last.ID, last.Status); err != nil {
						return err
					}
				}
				qctx, cancel = context.WithTimeout(ctx, 5*time.Second)
				var terminals struct {
					Data []json.RawMessage `json:"data"`
				}
				err = s.rpc.call(qctx, "thread/backgroundTerminals/list", map[string]string{"threadId": id}, &terminals)
				cancel()
				if err == nil && len(terminals.Data) == 0 {
					s.childFinished(id)
				}
			}
			qctx, cancel = context.WithTimeout(ctx, 5*time.Second)
			var bg struct {
				Data []struct {
					ItemID    string `json:"itemId"`
					ProcessID string `json:"processId"`
				} `json:"data"`
			}
			be := s.rpc.call(qctx, "thread/backgroundTerminals/list", map[string]string{"threadId": thread}, &bg)
			cancel()
			var report completionReport
			structured := json.Unmarshal([]byte(result), &report) == nil && report.Status != ""
			if be == nil && len(bg.Data) > 0 {
				nativeBackgroundObserved = true
			}
			if be != nil {
				var rpcErr *rpcError
				unsupported := errors.As(be, &rpcErr) && rpcErr.Code == -32601
				// A transient failure, even the first, is not evidence that nothing is running.
				// Older providers lacking this method can use item/child lifecycle only for non-retained work.
				if !unsupported || nativeBackgroundObserved || report.RetainedBackground {
					if !backgroundReported {
						if err := emit("thread.background_active", active, map[string]any{"background_active": true, "reason": "background status temporarily unknown"}); err != nil {
							return err
						}
						backgroundReported = true
					}
					if goalBlocked && !finishedReported {
						if err := emit("thread.execution.blocked", active, map[string]string{"reason": goalBlockReason, "result": bounded(result)}); err != nil {
							return err
						}
						finishedReported = true
					}
					continue
				}
			}
			// The RPC reader queues notifications preceding the status reply.
			// Apply them before deriving a final result from an empty terminal list.
			if len(s.rpc.events) > 0 {
				continue
			}
			running := len(outstanding) > 0 || len(s.activeChildren()) > 0 || be == nil && len(bg.Data) > 0
			if running {
				if !backgroundReported {
					if err := emit("thread.background_active", active, map[string]any{"background_active": true}); err != nil {
						return err
					}
					backgroundReported = true
				}
				// Retained services must not prevent reconciliation of failed
				// required work. A blocked goal can be reported independently
				// of still-running descendants and terminals.
				if structured && report.RetainedBackground && report.Evidence != "" && be == nil {
					for _, process := range bg.Data {
						if process.ProcessID != "" {
							retainedProcesses[process.ProcessID] = true
						}
					}
				}
				onlyRetained := be == nil && len(bg.Data) > 0
				retainedItems := map[string]bool{}
				for _, process := range bg.Data {
					if !retainedProcesses[process.ProcessID] {
						onlyRetained = false
						break
					}
					retainedItems[process.ItemID] = true
				}
				for item := range outstanding {
					if !retainedItems[item] {
						onlyRetained = false
						break
					}
				}
				if finishedReported || (!goalBlocked && (s.wasCancelled() || !onlyRetained || len(s.activeChildren()) > 0)) {
					continue
				}
			}
			if !running && backgroundReported {
				if err := emit("thread.background_finished", active, map[string]bool{"background_active": false}); err != nil {
					return err
				}
				backgroundReported = false
				nativeBackgroundObserved = false
			}
			if finishedReported {
				return nil
			}
			// Derive the same execution outcome whether all terminals have
			// ended or a verified, intentionally retained service remains.
			kind, summary, reason := "", result, ""
			switch {
			case goalBlocked:
				kind, reason = "thread.execution.blocked", goalBlockReason
			case terminal == "interrupted" || s.wasCancelled():
				kind = "thread.execution.interrupted"
			case terminal != "completed":
				kind, reason = "thread.execution.failed", "provider terminal state: "+terminal
			case !structured:
				kind, reason = "thread.execution.blocked", "provider did not return structured outcome; completion unverified"
			case len(failures) > 0 && report.Status == "blocked":
				kind, summary, reason = "thread.execution.blocked", report.Summary, strings.Join(failures, "\n")
			case len(failures) > 0 && reconciledFailure:
				kind, summary, reason = "thread.execution.failed", report.Summary, strings.Join(failures, "\n")
			case report.Status == "incomplete" && len(failures) == 0 && report.Summary == lastIncomplete:
				kind, summary, reason = "thread.execution.blocked", report.Summary, "repeated identical incomplete outcome"
			case report.Status == "incomplete" || len(failures) > 0:
				// Continue below, even with an intentionally retained service.
			case report.Status != "completed" || report.Evidence == "":
				kind, summary, reason = "thread.execution.blocked", report.Summary, "provider reported blocked or unverified outcome"
			default:
				kind, summary = "thread.execution.completed", report.Summary+"\nVerification: "+report.Evidence
			}
			if kind != "" {
				payload := map[string]string{"result": bounded(summary)}
				if reason != "" {
					payload["reason"] = bounded(reason)
				}
				if err := emit(kind, active, payload); err != nil {
					return err
				}
				if !running {
					return nil
				}
				finishedReported = true
				continue
			}
			lastIncomplete = report.Summary
			var next struct {
				Turn struct {
					ID string `json:"id"`
				} `json:"turn"`
			}
			msg := "Continue the original request, using existing work and avoiding duplicate side effects. Finish remaining work or report a real blocker. Return the same result schema."
			if len(failures) > 0 {
				msg += " A background command failed or a child turn did not complete after the earlier report. Inspect its outcome and reconcile the actual result before claiming success:\n" + bounded(strings.Join(failures, "\n"))
				failures = nil
				reconciledFailure = true
			}
			s.launchMu.Lock()
			if s.wasCancelled() {
				s.launchMu.Unlock()
				if running {
					continue
				}
				return emit("thread.execution.interrupted", active, map[string]string{"reason": "execution interrupted before continuation"})
			}
			qctx, cancel = context.WithTimeout(ctx, 60*time.Second)
			err := s.rpc.call(qctx, "turn/start", map[string]any{"threadId": thread, "input": []map[string]string{{"type": "text", "text": msg}}, "outputSchema": completionSchema(), "clientUserMessageId": execution + ":" + protocol.ID()}, &next)
			cancel()
			if err == nil && next.Turn.ID != "" {
				s.setTurn(next.Turn.ID)
			}
			s.launchMu.Unlock()
			if err != nil {
				return fmt.Errorf("continuation failed: %w", err)
			}
			if next.Turn.ID == "" {
				return errors.New("provider omitted continuation turn ID")
			}
			announcedTurn = next.Turn.ID
			if err := emit("turn.started", announcedTurn, map[string]string{}); err != nil {
				return err
			}
			terminal = ""
			result = ""
			terminalAt = time.Time{}
			continue
		}
	}
}
func bounded(s string) string {
	if len(s) > 128*1024 {
		return strings.ToValidUTF8(s[:128*1024], "") + " [truncated]"
	}
	return s
}
func (s *session) handleNativeRequest(m message, n notice, emit provider.Emit) error {
	known := protocol.NativeRequestMethod(m.Method)
	approval := protocol.OperatorQuestionMethod(m.Method, m.Params)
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

// An interrupt RPC error is harmless only when the provider independently
// confirms that the exact target Turn has already reached a terminal state.
func (s *session) turnEnded(ctx context.Context, threadID, turnID string) bool {
	var response struct {
		Thread struct {
			Turns []recoveredTurn `json:"turns"`
		} `json:"thread"`
	}
	if err := s.rpc.call(ctx, "thread/read", map[string]any{"threadId": threadID, "includeTurns": true}, &response); err != nil {
		return false
	}
	for _, t := range response.Thread.Turns {
		if t.ID == turnID {
			return t.Status == "completed" || t.Status == "failed" || t.Status == "interrupted"
		}
	}
	return false
}

func (s *session) clearGoal(ctx context.Context, native string) error {
	err := s.rpc.call(ctx, "thread/goal/clear", map[string]string{"threadId": native}, nil)
	if err == nil {
		return nil
	}
	var rpcErr *rpcError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32601 {
		return nil
	}
	var state struct {
		Goal *struct {
			Status string `json:"status"`
		} `json:"goal"`
	}
	if getErr := s.rpc.call(ctx, "thread/goal/get", map[string]string{"threadId": native}, &state); getErr == nil && (state.Goal == nil || state.Goal.Status == "complete") {
		return nil
	}
	return fmt.Errorf("native goal clearance failed: %w", err)
}

func (s *session) stopBackground(ctx context.Context, native string, descendant bool) error {
	var bg struct {
		Data []struct {
			ItemID    string `json:"itemId"`
			ProcessID string `json:"processId"`
		} `json:"data"`
	}
	if err := s.rpc.call(ctx, "thread/backgroundTerminals/list", map[string]string{"threadId": native}, &bg); err != nil {
		return err
	}
	var result error
	unknown := 0
	for _, item := range bg.Data {
		s.mu.Lock()
		owned := s.ownedItems[item.ItemID]
		s.mu.Unlock()
		// Each identified child is a separate native session owned by this
		// execution, unlike the resumed parent whose older items are unrelated.
		if !owned && !descendant {
			unknown++
			continue
		}
		var stopped struct {
			Terminated bool `json:"terminated"`
		}
		if err := s.rpc.call(ctx, "thread/backgroundTerminals/terminate", map[string]string{"threadId": native, "processId": item.ProcessID}, &stopped); err != nil {
			result = errors.Join(result, err)
			continue
		}
		if !stopped.Terminated {
			result = errors.Join(result, errors.New("provider did not confirm background termination"))
		}
	}
	if unknown > 0 {
		result = errors.Join(result, fmt.Errorf("%d background terminals could not be safely attributed to this execution", unknown))
	}
	return result
}

func (s *session) interruptChild(ctx context.Context, id string) error {
	if !s.knownChild(id) {
		return errors.New("unknown descendant")
	}
	var live struct {
		Thread struct {
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
			Turns []recoveredTurn `json:"turns"`
		} `json:"thread"`
	}
	var result error
	if err := s.rpc.call(ctx, "thread/read", map[string]any{"threadId": id, "includeTurns": true}, &live); err != nil {
		result = err
	} else {
		s.discoverDescendants(live.Thread.Turns)
	}
	if live.Thread.Status.Type == "active" {
		found := false
		for _, turn := range live.Thread.Turns {
			if turn.Status != "inProgress" {
				continue
			}
			found = true
			if err := s.rpc.call(ctx, "turn/interrupt", map[string]string{"threadId": id, "turnId": turn.ID}, nil); err != nil && !s.turnEnded(ctx, id, turn.ID) {
				result = errors.Join(result, err)
			}
		}
		if !found {
			result = errors.Join(result, errors.New("active descendant turn could not be identified"))
		}
	}
	return errors.Join(result, s.clearGoal(ctx, id), s.stopBackground(ctx, id, true))
}

// finishRecoveredCancellation never starts a new Turn. Native interruption
// acknowledgement is followed by explicit Turn/terminal/descendant checks;
// a timeout or unsupported query is reported as uncertainty, not success.
func (s *session) finishRecoveredCancellation(ctx context.Context, thread string, emit provider.Emit) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var last error
	for attempt := 0; attempt < 4 && ctx.Err() == nil; attempt++ {
		// Discard replayed output and reject stale requests instead of asking
		// the operator for input on an execution they have already stopped.
		for drained := 0; drained < cap(s.rpc.events) && len(s.rpc.events) > 0 && ctx.Err() == nil; drained++ {
			m := <-s.rpc.events
			if len(m.ID) > 0 {
				if err := s.rpc.reject(m.ID); err != nil {
					return errors.Join(provider.ErrCancellationUnconfirmed, err)
				}
			}
		}
		stopErr := s.Control(ctx, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution"}})
		quiet, readErr := s.cancelledQuiescent(ctx, thread, false)
		for _, child := range s.activeChildren() {
			childQuiet, childErr := s.cancelledQuiescent(ctx, child, true)
			readErr = errors.Join(readErr, childErr)
			if childQuiet && childErr == nil {
				s.childFinished(child)
			}
		}
		if stopErr == nil && readErr == nil && quiet && len(s.activeChildren()) == 0 {
			_, turn := s.native()
			if err := emit("thread.background_finished", turn, map[string]bool{"background_active": false}); err != nil {
				return err
			}
			return emit("thread.execution.interrupted", turn, map[string]string{"reason": "native execution and owned background termination verified"})
		}
		last = errors.Join(stopErr, readErr)
		if last == nil {
			last = errors.New("native work is still active")
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	return errors.Join(provider.ErrCancellationUnconfirmed, last, ctx.Err())
}

func (s *session) cancelledQuiescent(ctx context.Context, id string, child bool) (bool, error) {
	var state recoveredThread
	if err := s.rpc.call(ctx, "thread/read", map[string]any{"threadId": id, "includeTurns": true}, &state); err != nil {
		return false, err
	}
	if child {
		s.discoverDescendants(state.Thread.Turns)
	} else {
		// A still-running Turn may have started additional owned jobs
		// before the stop took effect. Restore only the identified Turn.
		_, active := s.native()
		for _, turn := range state.Thread.Turns {
			if turn.ID == active {
				s.restoreOwnedItems(turn)
			}
		}
		if turns := state.Thread.Turns; state.Thread.Status.Type == "active" && len(turns) > 0 {
			latest := turns[len(turns)-1]
			if latest.Status == "inProgress" && latest.ID != active {
				s.setObservedTurn(latest.ID)
				s.restoreOwnedItems(latest)
			}
		}
	}
	if state.Thread.Status.Type != "idle" && state.Thread.Status.Type != "notLoaded" {
		return false, nil
	}
	for _, turn := range state.Thread.Turns {
		if turn.Status == "inProgress" {
			return false, nil
		}
	}
	var terminals struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := s.rpc.call(ctx, "thread/backgroundTerminals/list", map[string]string{"threadId": id}, &terminals); err != nil {
		return false, err
	}
	return len(terminals.Data) == 0, nil
}

// An execution stop can be accepted before the recovered native turn and its
// owned descendants are known. Reapply it after restoring their identities.
func (s *session) applyRecoveredCancellation(ctx context.Context) error {
	if !s.wasCancelled() {
		return nil
	}
	stop, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := s.Control(stop, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution"}}); err != nil {
		return fmt.Errorf("recovered execution interruption failed: %w", err)
	}
	return nil
}

func (s *session) InterruptExecution(ctx context.Context, cmd protocol.Command, accept func() error) error {
	s.launchMu.Lock()
	native, turn := s.native()
	if expected := cmd.Control.TurnID; expected != "" {
		if expected != turn || native == "" {
			s.launchMu.Unlock()
			return provider.ErrTurnChanged
		}
		// A provider-driven continuation may have started before its
		// notification was consumed. Verify the authoritative native turn.
		var live recoveredThread
		err := s.rpc.call(ctx, "thread/read", map[string]any{"threadId": native, "includeTurns": true}, &live)
		if err != nil {
			s.launchMu.Unlock()
			return err
		}
		turns := live.Thread.Turns
		if len(turns) == 0 || turns[len(turns)-1].ID != expected {
			s.launchMu.Unlock()
			return provider.ErrTurnChanged
		}
	}
	if accept != nil {
		if err := accept(); err != nil {
			s.launchMu.Unlock()
			return err
		}
	}
	s.cancelExecution()
	s.launchMu.Unlock()
	if native == "" || turn == "" {
		// Setup/recovery has not established a Turn belonging to the
		// execution. Keep the accepted stop and let Run verify ownership
		// before touching any native goal, Turn or background process.
		return nil
	}
	return s.interruptNative(ctx, native, turn, true)
}

func (s *session) interruptNative(ctx context.Context, native, turn string, execution bool) error {
	var interruptErr error
	if turn != "" {
		if e := s.rpc.call(ctx, "turn/interrupt", map[string]string{"threadId": native, "turnId": turn}, nil); e != nil && !s.turnEnded(ctx, native, turn) {
			interruptErr = fmt.Errorf("native turn interruption failed: %w", e)
			if !execution {
				return interruptErr
			}
		}
	}
	if execution {
		interruptErr = errors.Join(interruptErr, s.clearGoal(ctx, native), s.stopBackground(ctx, native, false))
		visited := map[string]bool{}
		for {
			advanced := false
			for _, child := range s.activeChildren() {
				if visited[child] {
					continue
				}
				if ctx.Err() != nil {
					return errors.Join(interruptErr, ctx.Err())
				}
				visited[child] = true
				advanced = true
				interruptErr = errors.Join(interruptErr, s.interruptChild(ctx, child))
			}
			if !advanced {
				break
			}
		}
	}
	return interruptErr
}

func (s *session) Control(ctx context.Context, cmd protocol.Command) error {
	x := cmd.Control
	if cmd.Kind == "interrupt" && x.Scope == "execution" {
		return s.InterruptExecution(ctx, cmd, nil)
	}
	native, turn := s.native()
	if native == "" {
		return errors.New("native thread is not ready")
	}
	switch cmd.Kind {
	case "steer":
		if turn == "" || x.TurnID != turn {
			return provider.ErrTurnChanged
		}
		return s.rpc.call(ctx, "turn/steer", map[string]any{"threadId": native, "expectedTurnId": turn, "input": []map[string]string{{"type": "text", "text": x.Prompt}}}, nil)
	case "interrupt":
		if x.TurnID != "" && x.TurnID != turn {
			return provider.ErrTurnChanged
		}
		return s.interruptNative(ctx, native, turn, false)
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
		if err := protocol.ValidateQuestionResponse(r.Method, r.Params, x.Answer); err != nil {
			return err
		}
		return s.rpc.respond(r.ID, x.Answer)
	}
	return errors.New("unsupported control")
}
