// Package server handles authenticated orchestration, independent of any AI runtime.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

type Problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Problem) Error() string     { return e.Message }
func problem(code, msg string) error { return &Problem{code, msg} }

type Core struct {
	db               *store.DB
	binary           *binaryStore
	now              func() time.Time
	limits           resourceLimits
	codexPermissions string
}

func NewCore(db *store.DB) *Core {
	return &Core{db: db, binary: newBinaryStore(db), now: func() time.Time { return time.Now().UTC() }, limits: defaultResourceLimits()}
}

// SetCodexPermissions configures the operator's policy before serving requests.
// Native is the default; the explicit preset is snapshotted per execution.
func (c *Core) SetCodexPermissions(preset string) error {
	switch preset {
	case "", protocol.CodexPermissionsNative:
		c.codexPermissions = ""
	case protocol.CodexPermissionsApproveForMe:
		c.codexPermissions = preset
	default:
		return fmt.Errorf("invalid Codex permissions preset %q: use native or approve-for-me", preset)
	}
	return nil
}

func (c *Core) codexPreset(provider string) string {
	if provider == "codex" {
		return c.codexPermissions
	}
	return ""
}

func (c *Core) checkCodexPreset(w protocol.Worker, provider string) error {
	if c.codexPreset(provider) != "" && !protocol.SupportsCodexPermissionPreset(w) {
		return problem("unsupported", "worker must be updated for the configured Codex permissions preset")
	}
	return nil
}

type registrationCode struct {
	Expires time.Time
	Used    bool
}
type workerRecord struct {
	Info      protocol.Worker
	TokenHash string
	Revoked   bool
}
type requestRecord struct {
	Fingerprint string
	ThreadID    string
	ExecutionID string
}
type Draft struct {
	ID          string            `json:"id"`
	Start       *protocol.Start   `json:"start,omitempty"`
	Resume      *protocol.Control `json:"resume,omitempty"`
	Expires     time.Time         `json:"expires_at"`
	ThreadID    string            `json:"thread_id,omitempty"`
	ExecutionID string            `json:"execution_id,omitempty"`
}
type NotificationSummary struct {
	Delivered int `json:"delivered"`
	Pending   int `json:"pending"`
	Retrying  int `json:"retrying"`
}

type MessagePreview struct {
	Cursor    int64     `json:"cursor"`
	At        time.Time `json:"at"`
	Text      string    `json:"text"`
	Truncated bool      `json:"truncated,omitempty"`
}

type ThreadView struct {
	LatestMessage            *MessagePreview      `json:"latest_message,omitempty"`
	Notifications            *NotificationSummary `json:"notification_summary,omitempty"`
	Thread                   protocol.Thread      `json:"thread"`
	Execution                *protocol.Execution  `json:"execution,omitempty"`
	Events                   []protocol.Event     `json:"events"`
	NextCursor               int64                `json:"next_cursor"`
	Deliveries               []DeliveryStatus     `json:"notification_deliveries,omitempty"`
	DeliveryNextCursor       string               `json:"notification_next_cursor,omitempty"`
	ProgressHistoryTruncated bool                 `json:"progress_history_truncated,omitempty"`
}
type StartResult struct {
	ThreadID    string `json:"thread_id"`
	ExecutionID string `json:"execution_id"`
	State       string `json:"state"`
}
type ListFilter struct {
	WorkerID string `json:"worker_id,omitempty"`
	Status   string `json:"status,omitempty"`
	Query    string `json:"query,omitempty"`
	After    string `json:"after,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}
type ListResult struct {
	Threads    []protocol.Thread `json:"threads"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

func digest(s string) string   { b := sha256.Sum256([]byte(s)); return hex.EncodeToString(b[:]) }
func fingerprint(v any) string { b, _ := json.Marshal(v); return digest(string(b)) }
func same(a, b string) bool    { return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// Allocate within the same transaction which creates the object. An existing
// identifier is never overwritten, even in the unlikely event of a collision.
func allocateID(t *store.Tx, kind string, generate func() string) (string, error) {
	for {
		id := generate()
		var prior json.RawMessage
		err := t.Get(kind, id, &prior)
		if errors.Is(err, store.ErrNotFound) {
			return id, nil
		}
		if err != nil {
			return "", err
		}
	}
}
func (c *Core) issueCode(ctx context.Context) (string, error) {
	code := protocol.ID()
	err := c.db.Update(ctx, func(t *store.Tx) error {
		return t.Put("codes", digest(code), registrationCode{Expires: c.now().Add(15 * time.Minute)})
	})
	return code, err
}
func (c *Core) Register(ctx context.Context, r protocol.Registration) (protocol.Credentials, error) {
	if len(r.Code) != 32 {
		return protocol.Credentials{}, problem("unauthorized", "registration code invalid or expired")
	}
	if _, err := hex.DecodeString(r.Code); err != nil {
		return protocol.Credentials{}, problem("unauthorized", "registration code invalid or expired")
	}
	if len(r.Name) > 80 || len(r.Description) > 1000 || strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.Description) == "" {
		return protocol.Credentials{}, problem("invalid", "name and description required")
	}
	cred := protocol.Credentials{Token: protocol.ID() + protocol.ID()}
	err := c.db.Update(ctx, func(t *store.Tx) error {
		var code registrationCode
		if e := t.Get("codes", digest(r.Code), &code); e != nil || code.Used || !c.now().Before(code.Expires) {
			return problem("unauthorized", "registration code invalid or expired")
		}
		id, e := allocateID(t, "workers", protocol.ShortID)
		if e != nil {
			return e
		}
		cred.ID = id
		code.Used = true
		if e := t.Put("codes", digest(r.Code), code); e != nil {
			return e
		}
		return t.Put("workers", cred.ID, workerRecord{Info: protocol.Worker{ID: cred.ID, Name: r.Name, Description: r.Description}, TokenHash: digest(cred.Token)})
	})
	return cred, err
}
func (c *Core) AuthenticateWorker(ctx context.Context, id, token string) error {
	return c.db.Update(ctx, func(t *store.Tx) error {
		var w workerRecord
		if e := t.Get("workers", id, &w); e != nil || w.Revoked || !same(w.TokenHash, digest(token)) {
			return problem("unauthorized", "worker credential invalid")
		}
		return nil
	})
}
func (c *Core) workers(ctx context.Context) ([]protocol.Worker, error) {
	var out = []protocol.Worker{}
	err := c.db.Update(ctx, func(t *store.Tx) error {
		ws, e := store.List[workerRecord](t, "workers")
		if e != nil {
			return e
		}
		for _, w := range ws {
			if w.Revoked {
				continue
			}
			v := w.Info
			v.Online = c.now().Sub(v.SeenAt) < 45*time.Second && !v.SeenAt.IsZero()
			for i := range v.Providers {
				p := &v.Providers[i]
				p.PermissionPreset = c.codexPreset(p.Name)
				if p.Name == "codex" && p.PermissionPreset == "" {
					p.PermissionPreset = protocol.CodexPermissionsNative
				}
				if p.Name == "codex" && c.codexPermissions != "" && !protocol.SupportsCodexPermissionPreset(v) {
					p.Ready = false
					p.Reason = "worker must be updated for the configured Codex permissions preset"
				}
			}
			out = append(out, v)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, err
}
func (c *Core) revoke(ctx context.Context, id string) error {
	return c.db.Update(ctx, func(t *store.Tx) error {
		var w workerRecord
		if e := t.Get("workers", id, &w); e != nil {
			return e
		}
		w.Revoked = true
		return t.Put("workers", id, w)
	})
}
func validateStart(x protocol.Start) error {
	if _, err := protocol.ValidateAttachments(x.Files); err != nil {
		return problem("invalid", err.Error())
	}
	if x.WorkerID == "" || x.Provider == "" || strings.TrimSpace(x.Prompt) == "" || len(x.Prompt) > 1<<20 || x.RequestID == "" || len(x.RequestID) > 128 {
		return problem("invalid", "worker_id, provider, prompt and request_id are required")
	}
	return nil
}
func (c *Core) Start(ctx context.Context, x protocol.Start) (StartResult, error) {
	if e := validateStart(x); e != nil {
		return StartResult{}, e
	}
	var ret StartResult
	err := c.db.Update(ctx, func(t *store.Tx) error { var e error; ret, e = c.startTx(t, x); return e })
	return ret, err
}
func (c *Core) checkRequest(t *store.Tx, id, fp string) (StartResult, bool, error) {
	var prior requestRecord
	e := t.Get("requests", id, &prior)
	if errors.Is(e, store.ErrNotFound) {
		return StartResult{}, false, nil
	}
	if e != nil {
		return StartResult{}, false, e
	}
	if prior.Fingerprint != fp {
		return StartResult{}, true, problem("conflict", "request_id reused with different input")
	}
	var ex protocol.Execution
	if e = t.Get("executions", prior.ExecutionID, &ex); e != nil {
		return StartResult{}, true, e
	}
	return StartResult{prior.ThreadID, prior.ExecutionID, ex.State}, true, nil
}
func (c *Core) startTx(t *store.Tx, x protocol.Start) (StartResult, error) {
	return c.startTxForDraft(t, x, "")
}
func (c *Core) startTxForDraft(t *store.Tx, x protocol.Start, draftID string) (StartResult, error) {
	// Revalidate stored drafts at execution time as well as direct requests.
	if err := validateStart(x); err != nil {
		return StartResult{}, err
	}
	fp := fingerprint(x)
	if ret, exists, e := c.checkRequest(t, x.RequestID, fp); exists || e != nil {
		return ret, e
	}
	var w workerRecord
	if e := t.Get("workers", x.WorkerID, &w); e != nil || w.Revoked {
		return StartResult{}, problem("not_found", "worker not registered")
	}
	if w.Info.EventStorageBlocked {
		return StartResult{}, problem("capacity", "worker event storage quota exhausted")
	}
	online := !w.Info.SeenAt.IsZero() && c.now().Sub(w.Info.SeenAt) < 45*time.Second
	if !online && (x.OfflineUntil == nil || !c.now().Before(*x.OfflineUntil)) {
		return StartResult{}, problem("offline", "worker offline; specify offline_until to queue explicitly")
	}
	if online && !w.Info.Draining {
		if e := c.checkCodexPreset(w.Info, x.Provider); e != nil {
			return StartResult{}, e
		}
		var found bool
		for _, p := range w.Info.Providers {
			if p.Name != x.Provider {
				continue
			}
			found = true
			if !p.Ready {
				return StartResult{}, problem("unavailable", p.Reason)
			}
			if e := validateModel(p, x.Model, x.Effort); e != nil {
				return StartResult{}, e
			}
		}
		if !found {
			return StartResult{}, problem("unsupported", "provider not available on worker")
		}
	}
	if x.Notify != "" {
		var hook Hook
		if e := t.Get("hooks", x.Notify, &hook); e != nil {
			return StartResult{}, problem("invalid", "notification target not configured")
		}
	}
	now := c.now()
	// During rolling upgrades, old workers still require 32-hex workspace
	// names. Generate compact thread IDs only after a worker advertises support.
	generateThreadID := protocol.ID
	if w.Info.ShortThreadIDs {
		generateThreadID = protocol.ShortID
	}
	id, err := allocateID(t, "threads", generateThreadID)
	if err != nil {
		return StartResult{}, err
	}
	exec, err := allocateID(t, "executions", protocol.ShortID)
	if err != nil {
		return StartResult{}, err
	}
	title := strings.TrimSpace(strings.Split(x.Prompt, "\n")[0])
	if utf8.RuneCountInString(title) > 100 {
		title = string([]rune(title)[:100])
	}
	th := protocol.Thread{ID: id, WorkerID: x.WorkerID, Provider: x.Provider, Persistent: x.Persistent, Title: title, Model: x.Model, Effort: x.Effort, State: "queued", ExecutionID: exec, CreatedAt: now, UpdatedAt: now}
	ctl := protocol.Control{}
	for _, f := range x.Files {
		if f.BlobID != "" && !w.Info.FileTransfer {
			return StartResult{}, problem("unsupported", "worker must be updated for streamed attachments")
		}
	}
	if e := bindAttachments(t, x.Files, x.WorkerID, exec, draftID); e != nil {
		return StartResult{}, e
	}
	return c.queue(t, th, x.RequestID, fp, x.Prompt, "start", ctl, x.Notify, x.OfflineUntil, x.Files)
}
func validateModel(p protocol.Provider, model, effort string) error {
	if model == "" && effort == "" {
		return nil
	}
	actual := model
	if actual == "" {
		actual = p.DefaultModel
	}
	if actual == "" {
		return nil
	}
	for _, m := range p.Models {
		if m.ID != actual && m.ResolvedID != actual {
			continue
		}
		if effort != "" && len(m.Efforts) > 0 {
			for _, x := range m.Efforts {
				if x == effort {
					return nil
				}
			}
			return problem("unsupported", "effort not supported by model")
		}
		return nil
	}
	if len(p.Models) > 0 {
		return problem("unsupported", "model not in provider catalog")
	}
	return nil
}
func (c *Core) queue(t *store.Tx, th protocol.Thread, key, fp, prompt, kind string, ctl protocol.Control, notify string, expires *time.Time, files []protocol.FileInput) (StartResult, error) {
	// Persist the policy of each newly accepted execution and keep it unchanged
	// for delivery retries and recovery; unrelated providers remain native.
	th.CodexPermissions = c.codexPreset(th.Provider)
	if e := c.checkPending(t, th.WorkerID); e != nil {
		return StartResult{}, e
	}
	count, bytes, e := workerEventUsage(t, th.WorkerID)
	if e != nil {
		return StartResult{}, e
	}
	for count >= c.limits.eventCount || bytes+8192 > c.limits.eventBytes {
		removed, err := t.TrimProgress(th.WorkerID, 1000)
		if err != nil {
			return StartResult{}, err
		}
		if removed == 0 {
			return StartResult{}, problem("capacity", "worker retained-state quota reached")
		}
		var w workerRecord
		if err = t.Get("workers", th.WorkerID, &w); err != nil {
			return StartResult{}, err
		}
		w.Info.ProgressHistoryTruncated = true
		if err = t.Put("workers", th.WorkerID, w); err != nil {
			return StartResult{}, err
		}
		count, bytes, err = workerEventUsage(t, th.WorkerID)
		if err != nil {
			return StartResult{}, err
		}
	}

	if notify == "" {
		var h Hook
		if t.Get("hooks", "default", &h) == nil {
			notify = "default"
		}
	}
	ex := protocol.Execution{ID: th.ExecutionID, ThreadID: th.ID, WorkerID: th.WorkerID, State: "queued", Notify: notify, UpdatedAt: c.now()}
	if kind == "resume" {
		ctl = protocol.Control{AllowMissingFiles: ctl.AllowMissingFiles}
	}
	cmd := protocol.Command{ID: protocol.ID(), Thread: commandThread(th), Kind: kind, ExecutionID: ex.ID, Prompt: prompt, Control: ctl, ExpiresAt: expires, CreatedAt: c.now(), Files: files}
	if e := c.checkCommandBudget(t, cmd); e != nil {
		return StartResult{}, e
	}
	for _, x := range []struct {
		k, id string
		v     any
	}{{"threads", th.ID, th}, {"executions", ex.ID, ex}, {"commands", cmd.ID, cmd}, {"requests", key, requestRecord{fp, th.ID, ex.ID}}} {
		if e := t.Put(x.k, x.id, x.v); e != nil {
			return StartResult{}, e
		}
	}
	event := protocol.NewEvent(th.WorkerID, th.ID, ex.ID, "", "thread.execution.queued", map[string]string{"state": "queued"})
	if _, err := t.Append(event); err != nil {
		return StartResult{}, err
	}
	return StartResult{th.ID, ex.ID, "queued"}, nil
}
func (c *Core) Resume(ctx context.Context, x protocol.Control) (StartResult, error) {
	if x.RequestID == "" || len(x.RequestID) > 128 || strings.TrimSpace(x.Prompt) == "" || len(x.Prompt) > 1<<20 {
		return StartResult{}, problem("invalid", "prompt and request_id required")
	}
	var ret StartResult
	err := c.db.Update(ctx, func(t *store.Tx) error { var e error; ret, e = c.resumeTx(t, x); return e })
	return ret, err
}
func (c *Core) resumeTx(t *store.Tx, x protocol.Control) (StartResult, error) {
	fp := fingerprint(x)
	if ret, exists, e := c.checkRequest(t, x.RequestID, fp); exists || e != nil {
		return ret, e
	}
	var th protocol.Thread
	if e := t.Get("threads", x.ThreadID, &th); e != nil {
		return StartResult{}, problem("not_found", "thread not found")
	}
	if protocol.Active(th.State) {
		return StartResult{}, problem("conflict", "thread has active execution")
	}
	if th.Background {
		return StartResult{}, problem("conflict", "thread retains background work; interrupt the retained execution before resuming")
	}
	if !th.FilesAvailable && th.NativeID != "" && !x.AllowMissingFiles {
		return StartResult{}, problem("files_missing", "thread files unavailable; acknowledge loss to resume")
	}
	var w workerRecord
	if e := t.Get("workers", th.WorkerID, &w); e != nil || w.Revoked || c.now().Sub(w.Info.SeenAt) >= 45*time.Second {
		return StartResult{}, problem("offline", "original worker not available")
	}
	if w.Info.EventStorageBlocked {
		return StartResult{}, problem("capacity", "worker event storage quota exhausted")
	}
	if x.Notify != "" {
		var h Hook
		if e := t.Get("hooks", x.Notify, &h); e != nil {
			return StartResult{}, problem("invalid", "notification target not configured")
		}
	}
	if e := c.checkCodexPreset(w.Info, th.Provider); e != nil {
		return StartResult{}, e
	}
	if x.Persistent != nil {
		th.Persistent = *x.Persistent
	}
	if x.Model != "" {
		th.Model = x.Model
	}
	if x.Effort != "" {
		th.Effort = x.Effort
	}
	for _, p := range w.Info.Providers {
		if p.Name == th.Provider {
			if e := validateModel(p, th.Model, th.Effort); e != nil {
				return StartResult{}, e
			}
		}
	}
	id, err := allocateID(t, "executions", protocol.ShortID)
	if err != nil {
		return StartResult{}, err
	}
	th.ExecutionID = id
	th.TurnID = ""
	th.State = "queued"
	th.Questions = nil
	th.Result = ""
	th.Reason = ""
	th.UpdatedAt = c.now()
	return c.queue(t, th, x.RequestID, fp, x.Prompt, "resume", x, x.Notify, nil, nil)
}
func (c *Core) Control(ctx context.Context, kind string, x protocol.Control, owner bool) error {
	if x.ThreadID == "" || x.RequestID == "" || len(x.RequestID) > 128 ||
		len(x.Prompt) > 1<<20 || len(x.Answer) > 1<<20 || len(x.FilePath) > 4096 {
		return problem("invalid", "thread_id and request_id required")
	}
	return c.db.Update(ctx, func(t *store.Tx) error {
		fp := fingerprint(struct {
			Kind string
			Ctl  protocol.Control
		}{kind, x})
		var existing controlRecord
		if e := t.Get("control_requests", x.RequestID, &existing); e == nil {
			if existing.Fingerprint != fp {
				return problem("conflict", "request_id reused")
			}
			return nil
		} else if !errors.Is(e, store.ErrNotFound) {
			return e
		}
		var th protocol.Thread
		if e := t.Get("threads", x.ThreadID, &th); e != nil {
			return problem("not_found", "thread not found")
		}
		if x.ExecutionID != "" && x.ExecutionID != th.ExecutionID {
			return problem("conflict", "execution changed")
		}
		if x.TurnID != "" && x.TurnID != th.TurnID {
			return problem("conflict", "turn changed")
		}
		switch kind {
		case "steer":
			if x.TurnID == "" || th.TurnID == "" || th.State != "running" || strings.TrimSpace(x.Prompt) == "" {
				return problem("conflict", "active turn and prompt required")
			}
		case "interrupt":
			if x.Scope != "" && x.Scope != "execution" && x.Scope != "turn" {
				return problem("invalid", "scope must be execution or turn")
			}
			if x.Scope == "turn" && x.TurnID == "" {
				return problem("invalid", "turn_id required")
			}
			if x.Scope == "" {
				x.Scope = "execution"
			}
			if x.ExecutionID == "" && x.TurnID == "" {
				return problem("invalid", "execution_id or turn_id required")
			}
			if !protocol.Active(th.State) && !th.Background {
				return problem("conflict", "no active execution")
			}
		// A not-yet-acknowledged start may have been sent; cancellation is an ordered command, not a blind rewrite.
		case "artifact":
			var w workerRecord
			if err := t.Get("workers", th.WorkerID, &w); err != nil || w.Revoked || w.Info.SeenAt.IsZero() || c.now().Sub(w.Info.SeenAt) >= 45*time.Second {
				return problem("offline", "artifact worker is offline")
			}
			if w.Info.EventStorageBlocked {
				return problem("capacity", "worker retained-event storage quota exceeded")
			}
			if x.ArtifactMode != "" {
				if x.ArtifactMode != "download" && x.ArtifactMode != "archive" || !protocol.ValidTransferID(x.RequestID) {
					return problem("invalid", "invalid streamed artifact mode or request ID")
				}
				if !w.Info.FileTransfer {
					return problem("unsupported", "worker must be updated for streamed artifacts")
				}
			}
			if !(safeRelative(x.FilePath) || x.ArtifactMode == "archive" && x.FilePath == ".") || protocol.Active(th.State) || th.Background || !th.FilesAvailable {
				return problem("invalid", "artifact requires an existing inactive thread and safe relative file path")
			}
		case "answer", "approve":
			var q *protocol.Question
			for i := range th.Questions {
				if th.Questions[i].ID == x.QuestionID {
					q = &th.Questions[i]
					break
				}
			}
			if q == nil {
				return problem("conflict", "request is no longer pending")
			}
			if x.ExecutionID == "" || x.ExecutionID != q.ExecutionID || q.TurnID != "" && x.TurnID != q.TurnID {
				return problem("conflict", "exact execution and request turn required")
			}
			if q.Kind == "approval" && (!owner || kind != "approve") {
				return problem("forbidden", "owner approval required")
			}
			if q.Kind != "approval" && kind == "approve" {
				return problem("invalid", "not an approval request")
			}
			if err := protocol.ValidateQuestionResponse(q.Method, q.Params, x.Answer); err != nil {
				return problem("invalid", err.Error())
			}
		default:
			return problem("invalid", "unknown control")
		}
		if kind == "interrupt" {
			// An already queued equivalent interruption needs no new command
			// or alias record. This also bounds repeated requests while offline.
			pending, err := t.PendingInterrupts(th.WorkerID)
			if err != nil {
				return err
			}
			for _, cmd := range pending {
				if cmd.Thread.ID == th.ID && cmd.ExecutionID == th.ExecutionID && cmd.Control.Scope == x.Scope && cmd.Control.TurnID == x.TurnID {
					return nil
				}
			}
			if len(pending) >= c.limits.pendingInterrupts {
				return problem("capacity", "worker emergency command queue is full")
			}
			count, err := t.RetainedControlCount(th.WorkerID, true)
			if err != nil {
				return err
			}
			if count >= c.limits.interruptCount {
				return problem("capacity", "worker emergency control retention limit reached")
			}
		}
		if kind == "answer" || kind == "approve" {
			pending, err := t.PendingInputCommandCount(th.WorkerID)
			if err != nil {
				return err
			}
			retained, err := t.RetainedInputControlCount(th.WorkerID)
			if err != nil {
				return err
			}
			if pending >= c.limits.pendingInputs || retained >= c.limits.inputCount {
				return problem("capacity", "worker input control queue is full")
			}
		} else if kind != "interrupt" {
			if e := c.checkPending(t, th.WorkerID); e != nil {
				return e
			}
		}
		if e := c.checkRate(t, "control:"+th.WorkerID+":"+kind, c.limits.controlRate); e != nil {
			return e
		}
		if kind == "artifact" || kind == "steer" {
			count, e := t.RetainedControlCount(th.WorkerID, false)
			if e != nil {
				return e
			}
			if count >= c.limits.controlCount {
				return problem("capacity", "worker retained-control limit reached")
			}
		}
		x = relevantControl(kind, x)
		cmd := protocol.Command{ID: protocol.ID(), Thread: commandThread(th), Kind: kind, ExecutionID: th.ExecutionID, Control: x, CreatedAt: c.now()}
		if e := c.checkCommandBudget(t, cmd); e != nil {
			return e
		}
		if kind == "artifact" {
			if e := c.createArtifactRequest(t, cmd); e != nil {
				return e
			}
		}
		if e := t.Put("control_requests", x.RequestID, controlRecord{ID: x.RequestID, WorkerID: th.WorkerID, Kind: kind, Fingerprint: fp, CommandID: cmd.ID, CreatedAt: c.now()}); e != nil {
			return e
		}
		return t.Put("commands", cmd.ID, cmd)
	})
}
func (c *Core) read(ctx context.Context, id, execution string, after int64, limit int) (ThreadView, error) {
	return c.readWithDeliveries(ctx, id, execution, after, limit, "")
}
func (c *Core) readWithDeliveries(ctx context.Context, id, execution string, after int64, limit int, deliveryAfter string) (ThreadView, error) {
	return c.readView(ctx, id, execution, after, limit, deliveryAfter, true, true)
}

func (c *Core) readView(ctx context.Context, id, execution string, after int64, limit int, deliveryAfter string, includeEvents, includeDeliveries bool) (ThreadView, error) {
	var view ThreadView
	if len(deliveryAfter) > 128 || len(id) > 128 || len(execution) > 128 {
		return view, problem("invalid", "thread read filter exceeds size limit")
	}
	err := c.db.Update(ctx, func(t *store.Tx) error {
		if e := t.Get("threads", id, &view.Thread); e != nil {
			return problem("not_found", "thread not found")
		}
		exID := execution
		if exID == "" {
			exID = view.Thread.ExecutionID
		}
		var ex protocol.Execution
		if e := t.Get("executions", exID, &ex); e != nil || ex.ThreadID != id {
			return problem("not_found", "execution not found")
		}
		view.Execution = &ex
		var w workerRecord
		if t.Get("workers", view.Thread.WorkerID, &w) == nil {
			view.ProgressHistoryTruncated = w.Info.ProgressHistoryTruncated
		}
		if includeDeliveries {
			const deliveryLimit = 200
			deliveries, e := store.DeliverySummaries[DeliveryStatus](t, exID, deliveryAfter, deliveryLimit+1)
			if e != nil {
				return e
			}
			if len(deliveries) > deliveryLimit {
				view.DeliveryNextCursor = deliveries[deliveryLimit-1].ID
				deliveries = deliveries[:deliveryLimit]
			}
			view.Deliveries = deliveries
		} else if ex.Notify != "" {
			delivered, pending, retrying, err := t.DeliveryCounts(exID)
			if err != nil {
				return err
			}
			view.Notifications = &NotificationSummary{Delivered: delivered, Pending: pending, Retrying: retrying}
		}
		view.NextCursor = after
		if includeEvents {
			events, e := t.ExecutionEvents(id, execution, after, limit)
			if e != nil {
				return e
			}
			view.Events = events
			if len(events) > 0 {
				view.NextCursor = events[len(events)-1].Cursor
			}
		} else {
			// The selected execution owns its result. Avoid repeating it or
			// showing stale questions from a different execution.
			view.Thread.Result = ""
			view.Thread.NativeID = ""
			if exID != view.Thread.ExecutionID {
				view.Thread.Questions = nil
				view.Thread.Reason = ""
			} else if view.Thread.Reason == ex.Reason {
				view.Thread.Reason = ""
			}
		}
		return nil
	})
	return view, err
}

// Read the latest completed assistant message once for an active execution's
// compact response. Deltas and terminal transcripts remain in event history.
func (c *Core) addLatestMessage(ctx context.Context, view *ThreadView) error {
	if view.Execution == nil || !protocol.Active(view.Execution.State) {
		return nil
	}
	return c.db.Update(ctx, func(t *store.Tx) error {
		event, err := t.LatestCompletedMessage(view.Thread.ID, view.Execution.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var payload struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(event.Data, &payload); err != nil || payload.Text == "" {
			return nil
		}
		const previewRunes = 1024
		runes := []rune(payload.Text)
		truncated := len(runes) > previewRunes
		if truncated {
			runes = runes[:previewRunes]
		}
		view.LatestMessage = &MessagePreview{Cursor: event.Cursor, At: event.At, Text: string(runes), Truncated: truncated}
		return nil
	})
}
func (c *Core) threads(ctx context.Context, x ListFilter) (ListResult, error) {
	out := ListResult{Threads: []protocol.Thread{}}
	// Shared validation covers both the HTTP and MCP entry points.
	if len(x.WorkerID) > 128 || len(x.Status) > 32 || len(x.After) > 128 || len(x.Query) > 512 {
		return out, problem("invalid", "thread filter exceeds size limit")
	}
	if x.Limit < 1 || x.Limit > 200 {
		x.Limit = 50
	}
	query := strings.ToLower(x.Query)
	err := c.db.Update(ctx, func(t *store.Tx) error {
		threads, err := t.ThreadPage(x.WorkerID, x.Status, query, x.After, x.Limit+1)
		if err != nil {
			return err
		}
		if len(threads) > x.Limit {
			out.NextCursor = threads[x.Limit-1].ID
			threads = threads[:x.Limit]
		}
		out.Threads = threads
		return nil
	})
	return out, err
}
func (c *Core) Poll(ctx context.Context, id, token string, p protocol.Poll) (protocol.Reply, error) {
	rep := protocol.Reply{Protocol: protocol.Version}
	if p.Protocol != protocol.Version {
		return rep, problem("unsupported", "incompatible worker protocol")
	}
	if p.Worker.ID != id || len(p.Events) > 100 || len(p.CommandAcks) > 500 {
		return rep, problem("invalid", "invalid poll")
	}
	// Validate untrusted status before entering the shared SQLite transaction.
	if e := protocol.ValidateWorkerStatus(p.Worker); e != nil {
		return rep, problem("invalid", e.Error())
	}
	for _, ack := range p.CommandAcks {
		if len(ack) > 128 || ack == "" {
			return rep, problem("invalid", "invalid command acknowledgement")
		}
	}
	err := c.db.Update(ctx, func(t *store.Tx) error {
		var w workerRecord
		if e := t.Get("workers", id, &w); e != nil || w.Revoked || !same(w.TokenHash, digest(token)) {
			return problem("unauthorized", "worker credential invalid")
		}
		if !w.Info.SeenAt.IsZero() && c.now().Sub(w.Info.SeenAt) < 250*time.Millisecond {
			return problem("rate_limit", "worker polling too frequently")
		}
		reportedReason := p.Worker.Reason
		p.Worker.SeenAt = c.now()
		p.Worker.Online = true
		p.Worker.ProgressHistoryTruncated = w.Info.ProgressHistoryTruncated
		p.Worker.EventStorageBlocked = w.Info.EventStorageBlocked
		if w.Info.EventStorageBlocked {
			p.Worker.Reason = w.Info.Reason
		}
		w.Info = p.Worker
		if e := t.Put("workers", id, w); e != nil {
			return e
		}
		for _, ack := range p.CommandAcks {
			var cmd protocol.Command
			if e := t.Get("commands", ack, &cmd); errors.Is(e, store.ErrNotFound) {
				// Acknowledgement of an already reclaimed command is idempotent.
				rep.CommandAcks = append(rep.CommandAcks, ack)
				continue
			} else if e != nil {
				return e
			}
			if cmd.Thread.WorkerID != id {
				continue
			}
			if e := t.Delete("commands", ack); e != nil {
				return e
			}
			rep.CommandAcks = append(rep.CommandAcks, ack)
		}
		wasBlocked := w.Info.EventStorageBlocked
		blocked, e := c.acceptWorkerEvents(t, id, p.Events, &w, &rep)
		if e != nil {
			return e
		}
		if blocked {
			w.Info.EventStorageBlocked = true
			w.Info.Reason = "worker retained-event storage quota exceeded; archive before continuing"
			if !wasBlocked {
				var hook Hook
				if t.Get("hooks", "default", &hook) == nil {
					ev := protocol.NewEvent(id, "", "", "", "worker.storage_blocked", map[string]string{"reason": w.Info.Reason})
					key := "storage_blocked:" + id
					if e := t.Put("outbox", key, Delivery{ID: key, HookID: "default", Event: ev, Next: c.now()}); e != nil {
						return e
					}
				}
			}
		} else if len(p.Events) > 0 {
			w.Info.EventStorageBlocked = false
			w.Info.Reason = reportedReason
		}
		rep.EventStorageBlocked = w.Info.EventStorageBlocked

		if e := t.Put("workers", id, w); e != nil {
			return e
		}
		cs, e := t.PendingCommands(id)
		if e != nil {
			return e
		}
		sort.SliceStable(cs, func(i, j int) bool {
			a, b := commandPriority(cs[i].Kind), commandPriority(cs[j].Kind)
			if a != b {
				return a < b
			}
			return cs[i].CreatedAt.Before(cs[j].CreatedAt)
		})
		commandBytes := 0
		artifactCapacityChecked, artifactCapacity := false, false
		for _, cmd := range cs {
			if cmd.Delivered || cmd.Thread.WorkerID != id {
				continue
			}
			if !cmd.Dispatched && cmd.ExpiresAt != nil && !c.now().Before(*cmd.ExpiresAt) {
				if e = c.expireCommand(t, cmd); e != nil {
					return e
				}
				continue
			}
			// A rolling-update worker must not silently ignore an explicit preset.
			// Preserve the queued request until a compatible worker connects.
			if (cmd.Kind == "start" || cmd.Kind == "resume") && cmd.Thread.CodexPermissions != "" && !protocol.SupportsCodexPermissionPreset(p.Worker) {
				continue
			}
			if !p.Worker.FileTransfer && requiresFileTransfer(cmd) {
				continue
			}
			if (p.Worker.Draining || w.Info.EventStorageBlocked) && (cmd.Kind == "start" || cmd.Kind == "resume" || cmd.Kind == "artifact") {
				continue
			}
			if cmd.Kind == "artifact" && !cmd.Dispatched {
				if !artifactCapacityChecked {
					err := c.checkArtifactCapacity(t, id, 0)
					if err != nil {
						var p *Problem
						if !errors.As(err, &p) || p.Code != "capacity" {
							return err
						}
					}
					artifactCapacityChecked, artifactCapacity = true, err == nil
				}
				if !artifactCapacity {
					continue
				}
			}
			b, _ := json.Marshal(cmd)
			if len(b) > protocol.MaxCommandBytes {
				if e := c.rejectOversizedCommand(t, cmd); e != nil {
					return e
				}
				continue
			}
			if commandBytes+len(b) > protocol.MaxCommandBytes {
				break
			}
			commandBytes += len(b)
			// Persist dispatch before sending. A lost reply may still be executed by the Worker.
			if !cmd.Dispatched {
				cmd.Dispatched = true
				if e = t.Put("commands", cmd.ID, cmd); e != nil {
					return e
				}
			}
			rep.Commands = append(rep.Commands, cmd)
			if len(rep.Commands) >= 20 {
				break
			}
		}
		return nil
	})
	if err != nil {
		return protocol.Reply{}, err
	}
	return rep, nil
}
func (c *Core) expireCommand(t *store.Tx, cmd protocol.Command) error {
	if err := t.Delete("commands", cmd.ID); err != nil {
		return err
	}
	ev := protocol.NewEvent(cmd.Thread.WorkerID, cmd.Thread.ID, cmd.ExecutionID, "", "thread.execution.failed", map[string]string{"reason": "offline queue expired"})
	if _, err := t.Append(ev); err != nil {
		return err
	}
	return c.applyEvent(t, ev)
}

// Sweep expires work that has never left the server, even when a worker never connects.
func (c *Core) Sweep(ctx context.Context) error {
	err := c.db.Update(ctx, func(t *store.Tx) error {
		if _, err := reclaimDrafts(t, c.now()); err != nil {
			return err
		}
		if e := c.reclaimRequests(t); e != nil {
			return e
		}
		cs, err := store.List[protocol.Command](t, "commands")
		if err != nil {
			return err
		}
		for _, cmd := range cs {
			if cmd.Delivered {
				if e := t.Delete("commands", cmd.ID); e != nil {
					return e
				}
				continue
			}
			if !cmd.Delivered && !cmd.Dispatched && cmd.ExpiresAt != nil && !c.now().Before(*cmd.ExpiresAt) {
				if err := c.expireCommand(t, cmd); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return c.reclaimBinary(ctx)
}

func (c *Core) applyEvent(t *store.Tx, e protocol.Event) error {
	if e.ThreadID == "" {
		var hook Hook
		if t.Get("hooks", "default", &hook) == nil && e.Type == "worker.update_failed" {
			return t.Put("outbox", e.ID, Delivery{ID: e.ID, HookID: "default", Event: e, Next: c.now()})
		}
		return nil
	}
	var th protocol.Thread
	if err := t.Get("threads", e.ThreadID, &th); err != nil {
		return err
	}
	var ex protocol.Execution
	if e.ExecutionID != "" {
		if err := t.Get("executions", e.ExecutionID, &ex); err != nil || ex.ThreadID != th.ID {
			return problem("invalid", "execution event mismatch")
		}
	}
	if e.Type == "thread.artifact_ready" || e.Type == "thread.artifact_failed" {
		if err := c.storeArtifactEvent(t, e); err != nil {
			return err
		}
	}
	current := e.ExecutionID == th.ExecutionID
	var v struct {
		State      string             `json:"state"`
		Result     string             `json:"result"`
		Reason     string             `json:"reason"`
		NativeID   string             `json:"native_id"`
		Model      string             `json:"model"`
		Effort     string             `json:"effort"`
		Question   *protocol.Question `json:"question"`
		QuestionID string             `json:"question_id"`
		Background bool               `json:"background_active"`
	}
	_ = json.Unmarshal(e.Data, &v)
	state := ""
	switch e.Type {
	case "thread.execution.started", "turn.started":
		state = "running"
	case "thread.execution.recovering":
		state = "recovering"
	case "thread.execution.retry_wait":
		state = "retry_wait"
	case "thread.execution.completed":
		state = "completed"
	case "thread.execution.failed":
		state = "failed"
	case "thread.execution.blocked":
		state = "blocked"
	case "thread.execution.interrupted":
		state = "interrupted"
	case "thread.input_required":
		state = "waiting_input"
	case "thread.approval_required":
		state = "waiting_approval"
	case "thread.background_active":
		state = "background_active"
	}
	if e.ExecutionID != "" && state != "" && !protocol.Active(ex.State) && ex.State != "" {
		// A late event must not rewrite a durable terminal outcome.
		state = ""
	}
	if e.ExecutionID != "" && state != "" {
		ex.State = state
		ex.Result = v.Result
		ex.Reason = v.Reason
		ex.UpdatedAt = c.now()
		if err := t.Put("executions", ex.ID, ex); err != nil {
			return err
		}
	}
	if current {
		if state != "" {
			th.State = state
			th.Reason = v.Reason
			th.Result = v.Result
		}
		if e.TurnID != "" && e.Type == "turn.started" {
			th.TurnID = e.TurnID
		}
		if e.Type == "thread.execution.started" {
			if v.NativeID != "" {
				th.NativeID = v.NativeID
				th.FilesAvailable = true
			}
			if v.Model != "" {
				th.Model = v.Model
			}
			if v.Effort != "" {
				th.Effort = v.Effort
			}
		}
		if e.Type == "thread.background_active" {
			th.Background = true
		}
		if e.Type == "thread.background_finished" {
			th.Background = false
		}
		if e.Type == "thread.background_unknown" {
			th.Background = true
			th.Reason = v.Reason
		}
		if e.Type == "thread.background_failed" {
			th.Reason = v.Reason
		}
		if v.Question != nil && (state == "waiting_input" || state == "waiting_approval") {
			// Ingestion already bound and classified the question using
			// the same protocol normalization as the Worker.
			questions, err := protocol.AddPendingQuestion(th.Questions, *v.Question)
			if err != nil {
				return problem("invalid", err.Error())
			}
			th.Questions = questions
		}
		if e.Type == "thread.request_resolved" {
			qs := []protocol.Question{}
			for _, q := range th.Questions {
				if q.ID != v.QuestionID {
					qs = append(qs, q)
				}
			}
			th.Questions = qs
			if len(qs) == 0 && (th.State == "waiting_input" || th.State == "waiting_approval") {
				th.State = "running"
				ex.State = "running"
				ex.UpdatedAt = c.now()
				if err := t.Put("executions", ex.ID, ex); err != nil {
					return err
				}
			}
		}
		if e.Type == "thread.workspace_cleaned" {
			th.FilesAvailable = false
		}
		if state != "" && !protocol.Active(state) {
			th.Questions = nil
		}
		th.UpdatedAt = c.now()
		if err := t.Put("threads", th.ID, th); err != nil {
			return err
		}
	}
	if ex.Notify != "" && (state == "completed" || state == "failed" || state == "blocked" || state == "interrupted" || state == "waiting_input" || state == "waiting_approval" || e.Type == "thread.background_unknown" || e.Type == "thread.background_failed" || e.Type == "thread.control_failed") {
		return t.Put("outbox", e.ID, Delivery{ID: e.ID, HookID: ex.Notify, Event: e, Next: c.now()})
	}
	return nil
}
func (c *Core) createDraft(ctx context.Context, d Draft) (Draft, error) {
	if (d.Start == nil) == (d.Resume == nil) {
		return Draft{}, problem("invalid", "choose start or resume")
	}
	if d.Start != nil {
		if e := validateStart(*d.Start); e != nil {
			return Draft{}, e
		}
	}
	if d.Resume != nil && (d.Resume.ThreadID == "" || d.Resume.RequestID == "" || len(d.Resume.RequestID) > 128 || len(d.Resume.Prompt) > 1<<20 || strings.TrimSpace(d.Resume.Prompt) == "") {
		return Draft{}, problem("invalid", "resume fields required")
	}
	d.Expires = c.now().Add(24 * time.Hour)
	d.ThreadID = ""
	d.ExecutionID = ""
	e := c.db.Update(ctx, func(t *store.Tx) error {
		id, err := allocateID(t, "drafts", protocol.ShortID)
		if err != nil {
			return err
		}
		d.ID = id
		if d.Start != nil {
			if err := bindAttachments(t, d.Start.Files, d.Start.WorkerID, "", d.ID); err != nil {
				return err
			}
		}
		return c.storeDraft(t, d)
	})
	return d, e
}
func (c *Core) draft(ctx context.Context, id string, execute bool) (Draft, error) {
	return c.accessDraft(ctx, id, execute, "")
}

// The draft is immutable. Its approval revision covers the stored request and
// deadline, excluding the thread and execution IDs assigned at submission.
func (d Draft) revision() string {
	d.ThreadID, d.ExecutionID = "", ""
	return fingerprint(d)
}

func (c *Core) reviewedDraft(ctx context.Context, id, revision string) (Draft, error) {
	if revision == "" {
		return Draft{}, problem("conflict", "draft revision missing; reopen the review")
	}
	return c.accessDraft(ctx, id, true, revision)
}

func (c *Core) accessDraft(ctx context.Context, id string, execute bool, revision string) (Draft, error) {
	var d Draft
	e := c.db.Update(ctx, func(t *store.Tx) error {
		if err := t.Get("drafts", id, &d); err != nil {
			return err
		}
		if revision != "" && !same(revision, d.revision()) {
			return problem("conflict", "draft revision changed; reopen the review")
		}
		if !execute || d.ExecutionID != "" {
			return nil
		}
		if !c.now().Before(d.Expires) {
			return problem("expired", "draft expired")
		}
		var ret StartResult
		var err error
		if d.Start != nil {
			ret, err = c.startTxForDraft(t, *d.Start, d.ID)
		} else {
			ret, err = c.resumeTx(t, *d.Resume)
		}
		if err != nil {
			return err
		}
		d.ThreadID = ret.ThreadID
		d.ExecutionID = ret.ExecutionID
		return t.Put("drafts", d.ID, d)
	})
	return d, e
}
func (c *Core) String() string { return fmt.Sprintf("Strandock protocol %d", protocol.Version) }

func safeRelative(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.ContainsAny(s, "\\:\x00") {
		return false
	}
	for _, x := range strings.Split(s, "/") {
		if x == "" || x == "." || x == ".." {
			return false
		}
	}
	return true
}
func (c *Core) artifact(ctx context.Context, id string) (protocol.Event, error) {
	var e protocol.Event
	err := c.db.Update(ctx, func(t *store.Tx) error { return t.Get("artifacts", id, &e) })
	return e, err
}
