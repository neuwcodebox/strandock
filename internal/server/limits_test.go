package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func newLimitedCore(t *testing.T) (*Core, context.Context) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "server.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewCore(db), context.Background()
}

func registeredWorker(t *testing.T, c *Core, ctx context.Context, name string) protocol.Credentials {
	t.Helper()
	code, err := c.issueCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := c.Register(ctx, protocol.Registration{Code: code, Name: name, Description: "quota test"})
	if err != nil {
		t.Fatal(err)
	}
	return cred
}
func errorCode(t *testing.T, err error, code string) {
	t.Helper()
	var p *Problem
	if !errors.As(err, &p) || p.Code != code {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

func TestDraftQuotasAndExpiry(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.limits.draftCount = 2
	c.limits.draftRate = 1
	d := Draft{Start: &protocol.Start{WorkerID: "w", Provider: "codex", Prompt: "test", RequestID: "req"}}
	first, err := c.createDraft(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.createDraft(ctx, d)
	errorCode(t, err, "rate_limit")
	now = now.Add(time.Minute)
	if _, err = c.createDraft(ctx, d); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	_, err = c.createDraft(ctx, d)
	errorCode(t, err, "capacity")
	now = now.Add(24 * time.Hour)
	if err = c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = c.draft(ctx, first.ID, false); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired draft retained: %v", err)
	}
	if _, err = c.createDraft(ctx, d); err != nil {
		t.Fatal(err)
	}
	c.limits.draftBytes = 1
	now = now.Add(time.Minute)
	_, err = c.createDraft(ctx, d)
	errorCode(t, err, "capacity")
}

func TestWorkerEventRateOwnershipAndIndependentQuotas(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.limits.eventCount = 2
	first := registeredWorker(t, c, ctx, "first")
	second := registeredWorker(t, c, ctx, "second")
	poll := func(w protocol.Credentials, events ...protocol.Event) (protocol.Reply, error) {
		return c.Poll(ctx, w.ID, w.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: w.ID, Name: "worker"}, Events: events})
	}
	ev := protocol.NewEvent(first.ID, "", "", "", "worker.update_failed", map[string]string{"reason": "test"})
	invalid := ev
	invalid.Type = "message.completed"
	_, err := poll(first, invalid)
	errorCode(t, err, "invalid")
	if _, err = poll(first, ev); err != nil {
		t.Fatal(err)
	}
	_, err = poll(first, ev)
	errorCode(t, err, "rate_limit")
	now = now.Add(time.Second)
	if rep, err := poll(first, ev); err != nil || len(rep.EventAcks) != 1 {
		t.Fatalf("duplicate: %+v %v", rep, err)
	}
	now = now.Add(time.Second)
	if _, err = poll(first, protocol.NewEvent(first.ID, "", "", "", "worker.update_failed", nil)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	rep, err := poll(first, protocol.NewEvent(first.ID, "", "", "", "worker.update_failed", nil))
	if err != nil || !rep.EventStorageBlocked || len(rep.EventAcks) != 0 {
		t.Fatalf("quota backpressure not preserved: %+v %v", rep, err)
	}
	if _, err = poll(second, protocol.NewEvent(second.ID, "", "", "", "worker.update_failed", nil)); err != nil {
		t.Fatalf("one worker affected another: %v", err)
	}
}

func TestProgressQuotaPreservesTerminalOutcome(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.limits.eventCount = 3
	cred := registeredWorker(t, c, ctx, "worker")
	poll := func(events ...protocol.Event) error {
		now = now.Add(time.Second)
		_, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, Events: events})
		return err
	}
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	r, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: "key"})
	if err != nil {
		t.Fatal(err)
	}
	event := func(kind string) protocol.Event {
		return protocol.NewEvent(cred.ID, r.ThreadID, r.ExecutionID, "turn", kind, map[string]string{"result": "verified"})
	}
	if err = poll(event("message.delta"), event("message.delta")); err != nil {
		t.Fatal(err)
	}
	if err = poll(event("thread.execution.completed")); err != nil {
		t.Fatal(err)
	}
	v, err := c.read(ctx, r.ThreadID, r.ExecutionID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !v.ProgressHistoryTruncated || v.Execution.State != "completed" || v.Execution.Result != "verified" {
		t.Fatalf("terminal record lost: %+v", v)
	}
}

func TestEventQuotaBackpressureDoesNotPreventInterrupt(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.limits.eventCount = 1
	cred := registeredWorker(t, c, ctx, "worker")
	poll := func(events ...protocol.Event) (protocol.Reply, error) {
		now = now.Add(time.Second)
		return c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, Events: events})
	}
	if _, err := poll(); err != nil {
		t.Fatal(err)
	}
	r, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: "key"})
	if err != nil {
		t.Fatal(err)
	}
	ctl := protocol.Control{ThreadID: r.ThreadID, ExecutionID: r.ExecutionID, Scope: "execution", RequestID: "interrupt"}
	if err = c.Control(ctx, "interrupt", ctl, false); err != nil {
		t.Fatal(err)
	}
	e := protocol.NewEvent(cred.ID, r.ThreadID, r.ExecutionID, "", "thread.execution.started", map[string]string{"native_id": "native"})
	rep, err := poll(e)
	if err != nil || !rep.EventStorageBlocked || len(rep.EventAcks) != 0 {
		t.Fatalf("invalid backpressure reply: %+v %v", rep, err)
	}
	for _, cmd := range rep.Commands {
		if cmd.Kind == "interrupt" {
			return
		}
		if cmd.Kind == "start" || cmd.Kind == "resume" {
			t.Fatal("new work dispatched during event backpressure")
		}
	}
	t.Fatal("urgent interrupt was blocked by event quota")
}

func TestFollowupTurnRestoresRunningState(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	poll := func(events ...protocol.Event) error {
		now = now.Add(time.Second)
		_, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, Events: events})
		return err
	}
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	r, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: "key"})
	if err != nil {
		t.Fatal(err)
	}
	event := func(kind, turn string) protocol.Event {
		return protocol.NewEvent(cred.ID, r.ThreadID, r.ExecutionID, turn, kind, nil)
	}
	if err = poll(event("turn.started", "first"), event("thread.background_active", "first"), event("thread.background_finished", "first"), event("turn.started", "followup")); err != nil {
		t.Fatal(err)
	}
	v, err := c.read(ctx, r.ThreadID, r.ExecutionID, 0, 100)
	if err != nil || v.Thread.State != "running" || v.Execution.State != "running" || v.Thread.TurnID != "followup" {
		t.Fatalf("followup not running: %+v %v", v, err)
	}
	if err = c.Control(ctx, "steer", protocol.Control{ThreadID: r.ThreadID, ExecutionID: r.ExecutionID, TurnID: "followup", RequestID: "steer", Prompt: "additional instruction"}, false); err != nil {
		t.Fatal(err)
	}
}

func TestMaterializedQuestionsCountTowardWorkerStorage(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "quota")
	poll := func(events ...protocol.Event) (protocol.Reply, error) {
		now = now.Add(time.Second)
		return c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, Events: events})
	}
	if _, err := poll(); err != nil {
		t.Fatal(err)
	}
	r, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: "entry"})
	if err != nil {
		t.Fatal(err)
	}
	event := func(id, payload string) protocol.Event {
		q := protocol.Question{ID: id, Method: "fixture", Kind: "question", Params: json.RawMessage(`"` + payload + `"`)}
		return protocol.NewEvent(cred.ID, r.ThreadID, r.ExecutionID, "turn", "thread.input_required", map[string]any{"question": q})
	}
	if _, err = poll(event("q1", strings.Repeat("x", 30<<10))); err != nil {
		t.Fatal(err)
	}
	if err = c.db.Update(ctx, func(t *store.Tx) error {
		_, journal, e := t.EventUsage(cred.ID)
		if e != nil {
			return e
		}
		derived, e := t.WorkerMaterializedUsage(cred.ID)
		if e != nil {
			return e
		}
		if derived < 30<<10 {
			panic("question not counted as materialized data")
		}
		c.limits.eventBytes = journal + derived + 1024
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rep, err := poll(event("q2", strings.Repeat("y", 4096)))
	if err != nil || !rep.EventStorageBlocked || len(rep.EventAcks) != 0 {
		t.Fatalf("materialized quota missed: %+v %v", rep, err)
	}
	v, err := c.read(ctx, r.ThreadID, r.ExecutionID, 0, 100)
	if err != nil || len(v.Thread.Questions) != 1 {
		t.Fatalf("unaccepted question materialized: %+v %v", v.Thread.Questions, err)
	}
}

func TestWorkerStatusLimitsProtectPriorHeartbeatAndOtherWorkers(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	first, second := registeredWorker(t, c, ctx, "first"), registeredWorker(t, c, ctx, "second")
	poll := func(cred protocol.Credentials, w protocol.Worker) error {
		w.ID = cred.ID
		_, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: w})
		return err
	}
	valid := protocol.Worker{Name: "first", Description: "normal", Slots: 32, Providers: []protocol.Provider{{Name: "codex", Ready: true, Models: []protocol.Model{{ID: "example", Efforts: []string{"medium"}}}}}}
	if err := poll(first, valid); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	wide := valid
	wide.Description = strings.Repeat("x", 1<<20)
	errorCode(t, poll(first, wide), "invalid")
	wide = valid
	wide.Providers = make([]protocol.Provider, 17)
	errorCode(t, poll(first, wide), "invalid")
	wide = valid
	catalog := make([]protocol.Model, 256)
	for i := range catalog {
		catalog[i] = protocol.Model{ID: strings.Repeat("m", 512), Name: strings.Repeat("n", 512)}
	}
	wide.Providers = []protocol.Provider{{Name: "codex", Ready: true, Models: catalog}}
	errorCode(t, poll(first, wide), "invalid")
	workers, err := c.workers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range workers {
		if w.ID == first.ID && w.Description != "normal" {
			t.Fatalf("oversized report replaced valid state: %+v", w)
		}
	}
	if err := poll(second, protocol.Worker{Name: "second", Description: "unrelated worker", Slots: 32}); err != nil {
		t.Fatal(err)
	}
	// Rejected invalid reports must not update the previous worker's rate window.
	if err := poll(first, valid); err != nil {
		t.Fatal(err)
	}
}

func TestThreadSearchFiltersAndPagesBeforeMaterializing(t *testing.T) {
	c, ctx := newLimitedCore(t)
	threads := []protocol.Thread{
		{ID: "1", WorkerID: "worker", State: "completed", Title: "ÉTÉ 한국 1"},
		{ID: "2", WorkerID: "other", State: "completed", Title: "ÉTÉ 한국 2"},
		{ID: "3", WorkerID: "worker", State: "running", Title: "ÉTÉ 한국 3"},
		{ID: "4", WorkerID: "worker", State: "completed", Title: "ÉTÉ 한국 4"},
		{ID: "5", WorkerID: "worker", State: "completed", Title: "unrelated"},
	}
	if err := c.db.Update(ctx, func(tx *store.Tx) error {
		for _, th := range threads {
			if err := tx.Put("threads", th.ID, th); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	filter := ListFilter{WorkerID: "worker", Status: "completed", Query: "été 한국", Limit: 1}
	first, err := c.threads(ctx, filter)
	if err != nil || len(first.Threads) != 1 || first.Threads[0].ID != "1" || first.NextCursor != "1" {
		t.Fatalf("first page: %+v %v", first, err)
	}
	filter.After = first.NextCursor
	last, err := c.threads(ctx, filter)
	if err != nil || len(last.Threads) != 1 || last.Threads[0].ID != "4" || last.NextCursor != "" {
		t.Fatalf("last page: %+v %v", last, err)
	}
	for _, filter := range []ListFilter{{Query: strings.Repeat("x", 513)}, {WorkerID: strings.Repeat("x", 129)}, {Status: strings.Repeat("x", 33)}, {After: strings.Repeat("x", 129)}} {
		_, err := c.threads(ctx, filter)
		errorCode(t, err, "invalid")
	}
}

func TestThreadDeliverySummariesUseBoundedPages(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	if err := c.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.Put("threads", "thread", protocol.Thread{ID: "thread", ExecutionID: "exec", State: "completed"}); err != nil {
			return err
		}
		if err := tx.Put("executions", "exec", protocol.Execution{ID: "exec", ThreadID: "thread", State: "completed"}); err != nil {
			return err
		}
		for i := 0; i < 202; i++ {
			id := fmt.Sprintf("delivery-%03d", i)
			ev := protocol.NewEvent("worker", "thread", "exec", "turn", "thread.execution.completed", map[string]string{"result": strings.Repeat("x", 1024)})
			if err := tx.Put("outbox", id, Delivery{ID: id, HookID: "default", Event: ev, Next: now, Delivered: i < 201}); err != nil {
				return err
			}
		}
		return tx.Put("outbox", "unrelated", Delivery{ID: "unrelated", Event: protocol.NewEvent("worker", "other", "other", "turn", "thread.execution.completed", nil), Next: now.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	view, err := c.read(ctx, "thread", "exec", 0, 1)
	if err != nil || len(view.Deliveries) != 200 || view.DeliveryNextCursor != "delivery-199" {
		t.Fatalf("first delivery page: %d %q %v", len(view.Deliveries), view.DeliveryNextCursor, err)
	}
	last, err := c.readWithDeliveries(ctx, "thread", "exec", 0, 1, view.DeliveryNextCursor)
	if err != nil || len(last.Deliveries) != 2 || last.DeliveryNextCursor != "" || last.Deliveries[1].ID != "delivery-201" {
		t.Fatalf("last delivery page: %+v %v", last.Deliveries, err)
	}
	if err := c.db.Update(ctx, func(tx *store.Tx) error {
		due, err := store.DueDeliveries[Delivery](tx, now, 10)
		if err != nil {
			return err
		}
		if len(due) != 1 || due[0].ID != "delivery-201" {
			t.Fatalf("unexpected due batch: %+v", due)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestServerRejectsDocumentedPlaceholderCredentials(t *testing.T) {
	c, _ := newLimitedCore(t)
	valid := HTTPConfig{PublicURL: "https://example.invalid", AdminToken: strings.Repeat("a", 32), ClientToken: strings.Repeat("b", 32), DraftToken: strings.Repeat("c", 32)}
	placeholders := []string{
		"replace-me-with-random-at-least-32-characters",
		"replace-me-with-different-random-token",
		"replace-me-with-another-random-token",
		"",
	}
	for _, placeholder := range placeholders {
		for role := 0; role < 3; role++ {
			cfg := valid
			switch role {
			case 0:
				cfg.AdminToken = placeholder
			case 1:
				cfg.ClientToken = placeholder
			case 2:
				cfg.DraftToken = placeholder
			}
			if _, err := NewHTTP(c, cfg, slog.Default()); err == nil {
				t.Fatalf("accepted example credential for role %d", role)
			}
		}
	}
	if _, err := NewHTTP(c, valid, slog.Default()); err != nil {
		t.Fatal(err)
	}
}

func TestQuestionNormalizationMatchesMaterializedLimit(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	poll := func(events ...protocol.Event) (protocol.Reply, error) {
		now = now.Add(time.Second)
		return c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, Events: events})
	}
	if _, err := poll(); err != nil {
		t.Fatal(err)
	}
	r, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: "request"})
	if err != nil {
		t.Fatal(err)
	}
	turn := protocol.ID()
	q := protocol.Question{ID: "q", Kind: "approval", Method: "item/commandExecution/requestApproval", ExecutionID: r.ExecutionID, TurnID: turn, Params: json.RawMessage(`""`)}
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	q.Params = json.RawMessage(`"` + strings.Repeat("x", protocol.MaxQuestionBytes-len(raw)) + `"`)
	q.ExecutionID, q.TurnID, q.Kind = "", "", "question"
	ev := protocol.NewEvent(cred.ID, r.ThreadID, r.ExecutionID, turn, "thread.input_required", map[string]any{"question": q})
	// The final normalized question is exactly the limit, including kind
	// and both IDs. Local and central limits use the same representation.
	normalized, err := protocol.NormalizeQuestionEvent(&ev)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(normalized)
	if err != nil || len(b) != protocol.MaxQuestionBytes {
		t.Fatalf("boundary fixture %d %v", len(b), err)
	}
	if rep, err := poll(ev); err != nil || len(rep.EventAcks) != 1 {
		t.Fatalf("valid boundary question poisoned poll: %+v %v", rep, err)
	}
	view, err := c.read(ctx, r.ThreadID, r.ExecutionID, 0, 100)
	if err != nil || view.Thread.State != "waiting_approval" || len(view.Thread.Questions) != 1 || view.Thread.Questions[0].ExecutionID != r.ExecutionID {
		t.Fatalf("invalid question materialization: %v", err)
	}
}

func TestAttachmentFanoutRejectedForStartAndDraft(t *testing.T) {
	c, ctx := newLimitedCore(t)
	x := protocol.Start{WorkerID: "worker", Provider: "codex", Prompt: "test", RequestID: "request"}
	for i := 0; i <= protocol.MaxAttachmentFiles; i++ {
		x.Files = append(x.Files, protocol.FileInput{Path: fmt.Sprintf("empty-%d", i)})
	}
	_, err := c.Start(ctx, x)
	errorCode(t, err, "invalid")
	_, err = c.createDraft(ctx, Draft{Start: &x})
	errorCode(t, err, "invalid")
	// A preexisting draft must not bypass the execution-time check.
	d := Draft{ID: "legacy", Start: &x, Expires: time.Now().Add(time.Hour)}
	if err := c.db.Update(ctx, func(tx *store.Tx) error { return tx.Put("drafts", d.ID, d) }); err != nil {
		t.Fatal(err)
	}
	_, err = c.draft(ctx, d.ID, true)
	errorCode(t, err, "invalid")
}

func TestWorkerHeartbeatIncludesEmergencyCleanupCapacity(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	poll := func(w protocol.Worker) error {
		now = now.Add(time.Second)
		w.ID = cred.ID
		_, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: w})
		return err
	}
	w := protocol.Worker{Name: "worker", Slots: protocol.MaxWorkerSlots, Running: protocol.MaxWorkerSlots + protocol.EmergencyCleanupSlots}
	if err := poll(w); err != nil {
		t.Fatalf("cleanup heartbeat rejected: %v", err)
	}
	w.Running++
	errorCode(t, poll(w), "invalid")
	w.Slots = 32
	w.Running = 32 + protocol.EmergencyCleanupSlots
	if err := poll(w); err != nil {
		t.Fatalf("configured cleanup allowance rejected: %v", err)
	}
	w.Running++
	errorCode(t, poll(w), "invalid")
}
