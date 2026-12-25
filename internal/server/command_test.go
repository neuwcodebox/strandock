package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/neuwcodebox/strandock/internal/store"
	"strings"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

func readyAndComplete(t *testing.T, c *Core, ctx context.Context, cred protocol.Credentials, now *time.Time, key string) StartResult {
	t.Helper()
	poll := func(events ...protocol.Event) error {
		*now = now.Add(time.Second)
		_, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, Events: events})
		return err
	}
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	r, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: key})
	if err != nil {
		t.Fatal(err)
	}
	started := protocol.NewEvent(cred.ID, r.ThreadID, r.ExecutionID, "", "thread.execution.started", map[string]string{"native_id": "native-" + key})
	completed := protocol.NewEvent(cred.ID, r.ThreadID, r.ExecutionID, "turn", "thread.execution.completed", map[string]string{"result": "verified"})
	if err = poll(started, completed); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestArtifactResponseMustMatchIssuedCommand(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	first, second := registeredWorker(t, c, ctx, "first"), registeredWorker(t, c, ctx, "second")
	a, b := readyAndComplete(t, c, ctx, first, &now, "first-task"), readyAndComplete(t, c, ctx, second, &now, "second-task")
	ctl := protocol.Control{ThreadID: a.ThreadID, RequestID: "artifact-first", FilePath: "report.txt"}
	if err := c.Control(ctx, "artifact", ctl, false); err != nil {
		t.Fatal(err)
	}
	var req artifactRequest
	if err := c.db.Update(ctx, func(tx *store.Tx) error { return tx.Get("artifact_requests", ctl.RequestID, &req) }); err != nil {
		t.Fatal(err)
	}
	poll := func(cred protocol.Credentials, e protocol.Event) error {
		now = now.Add(time.Second)
		_, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID}, Events: []protocol.Event{e}})
		return err
	}
	forged := protocol.NewEvent(second.ID, b.ThreadID, b.ExecutionID, "", "thread.artifact_ready", map[string]any{"id": ctl.RequestID, "command_id": req.CommandID, "name": ctl.FilePath, "data": []byte("forged")})
	errorCode(t, poll(second, forged), "invalid")
	actual := protocol.NewEvent(first.ID, a.ThreadID, a.ExecutionID, "", "thread.artifact_ready", map[string]any{"id": ctl.RequestID, "command_id": req.CommandID, "name": ctl.FilePath, "data": []byte("verified")})
	if err := poll(first, actual); err != nil {
		t.Fatal(err)
	}
	returned, err := c.artifact(ctx, ctl.RequestID)
	if err != nil || returned.ID != actual.ID {
		t.Fatalf("artifact response %v %v", returned, err)
	}
	errorCode(t, poll(second, forged), "invalid")
	returned, err = c.artifact(ctx, ctl.RequestID)
	if err != nil || returned.ID != actual.ID {
		t.Fatal("existing result replaced")
	}
}

func TestOversizedControlCannotBlockOtherCommands(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	r := readyAndComplete(t, c, ctx, cred, &now, "task")
	oversized := protocol.Control{ThreadID: r.ThreadID, RequestID: "large-artifact", FilePath: "report.txt", Prompt: strings.Repeat("x", 6<<20)}
	errorCode(t, c.Control(ctx, "artifact", oversized, false), "invalid")
	ctl := protocol.Control{ThreadID: r.ThreadID, RequestID: "good-artifact", FilePath: "report.txt", Prompt: "irrelevant"}
	if err := c.Control(ctx, "artifact", ctl, false); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	rep, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID}})
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range rep.Commands {
		if cmd.Kind == "artifact" && cmd.Control.RequestID == ctl.RequestID {
			if cmd.Control.Prompt != "" {
				t.Fatal("irrelevant prompt persisted")
			}
			return
		}
	}
	t.Fatal("valid artifact command was not delivered")
}

func TestArtifactQuotaOfflineAndReclamation(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.limits.artifactCount = 1
	c.limits.artifactRate = 1
	cred := registeredWorker(t, c, ctx, "worker")
	r := readyAndComplete(t, c, ctx, cred, &now, "task")
	ctl := protocol.Control{ThreadID: r.ThreadID, RequestID: "artifact1", FilePath: "report.txt"}
	if err := c.Control(ctx, "artifact", ctl, false); err != nil {
		t.Fatal(err)
	}
	ctl.RequestID = "artifact2"
	errorCode(t, c.Control(ctx, "artifact", ctl, false), "rate_limit")
	now = now.Add(time.Minute)
	errorCode(t, c.Control(ctx, "artifact", ctl, false), "offline")
	heartbeat := func() {
		now = now.Add(time.Second)
		if _, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID}}); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat()
	errorCode(t, c.Control(ctx, "artifact", ctl, false), "capacity")
	now = now.Add(requestRetention + time.Minute)
	if err := c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	heartbeat()
	if err := c.Control(ctx, "artifact", ctl, false); err != nil {
		t.Fatal(err)
	}
}

func TestCommandAcknowledgementsReclaimRecords(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	poll := func(acks ...string) protocol.Reply {
		now = now.Add(time.Second)
		rep, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, CommandAcks: acks})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	poll()
	if _, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: "key"}); err != nil {
		t.Fatal(err)
	}
	rep := poll()
	if len(rep.Commands) != 1 {
		t.Fatalf("expected one command: %+v", rep)
	}
	id := rep.Commands[0].ID
	for i := 0; i < 2; i++ {
		rep = poll(id)
		if len(rep.CommandAcks) != 1 || rep.CommandAcks[0] != id || len(rep.Commands) != 0 {
			t.Fatalf("ack not idempotent: %+v", rep)
		}
	}
	if err := c.db.Update(ctx, func(tx *store.Tx) error {
		n, e := tx.PendingCommandCount(cred.ID)
		if e != nil {
			return e
		}
		if n != 0 {
			t.Fatalf("pending=%d", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestModelResumeAcceptsProviderResolvedID(t *testing.T) {
	p := protocol.Provider{Name: "claude", Models: []protocol.Model{{ID: "opus", ResolvedID: "claude-opus", Efforts: []string{"medium", "high"}}}}
	if err := validateModel(p, "claude-opus", "high"); err != nil {
		t.Fatal(err)
	}
	errorCode(t, validateModel(p, "claude-opus", "unsupported"), "unsupported")
}

func TestEmergencyInterruptQueueIsBoundedAndCoalesces(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.limits.pendingCommands = 3
	c.limits.pendingInterrupts = 1
	c.limits.interruptCount = 2
	cred := registeredWorker(t, c, ctx, "worker")
	poll := func(acks ...string) protocol.Reply {
		now = now.Add(time.Second)
		rep, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, CommandAcks: acks})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	poll()
	a, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "first", RequestID: "start-first"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "second", RequestID: "start-second"})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	x := protocol.Control{ThreadID: a.ThreadID, ExecutionID: a.ExecutionID, Scope: "execution", RequestID: "stop1"}
	if err := c.Control(ctx, "interrupt", x, false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		x.RequestID = fmt.Sprintf("duplicate-%d", i)
		if err := c.Control(ctx, "interrupt", x, false); err != nil {
			t.Fatal(err)
		}
	}
	y := protocol.Control{ThreadID: b.ThreadID, ExecutionID: b.ExecutionID, Scope: "execution", RequestID: "stop2"}
	errorCode(t, c.Control(ctx, "interrupt", y, false), "capacity")
	rep := poll()
	var id string
	for _, cmd := range rep.Commands {
		if cmd.Kind == "interrupt" {
			if id != "" {
				t.Fatal("duplicate interrupt persisted")
			}
			id = cmd.ID
		}
	}
	if id == "" {
		t.Fatal("interrupt not delivered")
	}
	poll(id)
	if err := c.Control(ctx, "interrupt", y, false); err != nil {
		t.Fatal(err)
	}
	if err := c.db.Update(ctx, func(tx *store.Tx) error {
		n, e := tx.RetainedControlCount(cred.ID, true)
		if e == nil && n != 2 {
			t.Fatalf("retained interrupt records=%d", n)
		}
		return e
	}); err != nil {
		t.Fatal(err)
	}
}

func TestInputControlSurvivesFullExecutionQueue(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.limits.pendingCommands = 1
	cred := registeredWorker(t, c, ctx, "worker")
	poll := func(acks []string, events ...protocol.Event) protocol.Reply {
		now = now.Add(time.Second)
		rep, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, CommandAcks: acks, Events: events})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	poll(nil)
	first, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "question", RequestID: "question-task"})
	if err != nil {
		t.Fatal(err)
	}
	rep := poll(nil)
	if len(rep.Commands) != 1 {
		t.Fatal(rep.Commands)
	}
	q := protocol.Question{ID: "q", Kind: "question", Method: "item/tool/requestUserInput", Params: json.RawMessage(`{"questions":[{"id":"q","question":"Continue?"}]}`)}
	poll([]string{rep.Commands[0].ID}, protocol.NewEvent(cred.ID, first.ThreadID, first.ExecutionID, "turn", "turn.started", nil),
		protocol.NewEvent(cred.ID, first.ThreadID, first.ExecutionID, "turn", "thread.input_required", map[string]any{"question": q}))
	_, err = c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "queued", RequestID: "queued-task"})
	if err != nil {
		t.Fatal(err)
	}
	answer := protocol.Control{ThreadID: first.ThreadID, ExecutionID: first.ExecutionID, TurnID: "turn", QuestionID: "q", RequestID: "answer", Answer: json.RawMessage(`{"answers":{"q":{"answers":["yes"]}}}`)}
	if err = c.Control(ctx, "answer", answer, false); err != nil {
		t.Fatal(err)
	}
	rep = poll(nil)
	if len(rep.Commands) != 2 || rep.Commands[0].Kind != "answer" || rep.Commands[1].Kind != "start" {
		t.Fatalf("input control not prioritized: %+v", rep.Commands)
	}
}

func TestRetainedBackgroundFailureNotifiesWithoutRewritingOutcome(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	if err := c.saveHook(ctx, Hook{ID: "default", URL: "https://example.invalid/hooks", Secret: strings.Repeat("s", 32)}); err != nil {
		t.Fatal(err)
	}
	poll := func(events ...protocol.Event) {
		now = now.Add(time.Second)
		_, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "claude", Ready: true}}}, Events: events})
		if err != nil {
			t.Fatal(err)
		}
	}
	poll()
	r, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "claude", Prompt: "start service", RequestID: "service", Notify: "default"})
	if err != nil {
		t.Fatal(err)
	}
	ev := func(kind string, data any) protocol.Event {
		return protocol.NewEvent(cred.ID, r.ThreadID, r.ExecutionID, "turn", kind, data)
	}
	failed := ev("thread.background_failed", map[string]string{"reason": "service exited with error"})
	poll(ev("thread.execution.started", map[string]string{"native_id": "native"}), ev("thread.background_active", map[string]bool{"background_active": true}), ev("thread.execution.completed", map[string]string{"result": "service ready"}), failed, ev("thread.background_finished", map[string]bool{"background_active": false}))
	view, err := c.read(ctx, r.ThreadID, r.ExecutionID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if view.Execution.State != "completed" || view.Execution.Result != "service ready" || view.Thread.Background || view.Thread.Reason != "service exited with error" {
		t.Fatalf("unexpected retained service state: %+v", view)
	}
	if err := c.db.Update(ctx, func(tx *store.Tx) error {
		var d Delivery
		if err := tx.Get("outbox", failed.ID, &d); err != nil {
			return err
		}
		if d.Event.Type != "thread.background_failed" || d.HookID != "default" {
			t.Fatalf("unexpected notification: %+v", d)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCentralCommandByteQuotasReserveEmergencyCapacity(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.limits.commandBytes["regular"] = commandBudget{worker: 4096, global: 7000}
	first, second, third := registeredWorker(t, c, ctx, "first"), registeredWorker(t, c, ctx, "second"), registeredWorker(t, c, ctx, "third")
	for _, w := range []protocol.Credentials{first, second, third} {
		if _, err := c.Poll(ctx, w.ID, w.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: w.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}}); err != nil {
			t.Fatal(err)
		}
	}
	start := func(w protocol.Credentials, id string) (StartResult, error) {
		return c.Start(ctx, protocol.Start{WorkerID: w.ID, Provider: "codex", Prompt: strings.Repeat("x", 2500), RequestID: id})
	}
	a, err := start(first, "first")
	if err != nil {
		t.Fatal(err)
	}
	_, err = start(first, "first-over-budget")
	errorCode(t, err, "capacity")
	if _, err := start(second, "second"); err != nil {
		t.Fatal(err)
	}
	_, err = start(third, "third-global-limit")
	errorCode(t, err, "capacity")
	if err := c.Control(ctx, "interrupt", protocol.Control{ThreadID: a.ThreadID, ExecutionID: a.ExecutionID, Scope: "execution", RequestID: "urgent"}, false); err != nil {
		t.Fatal(err)
	}
}

func TestArtifactResponseCapacityIsReservedUntilDurableAndBackpressureStopsDispatch(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	r := readyAndComplete(t, c, ctx, cred, &now, "task")
	c.limits.eventBytes = 8 * artifactResponseReserve // room for two worst-case artifact responses
	poll := func(acks []string, events ...protocol.Event) protocol.Reply {
		t.Helper()
		now = now.Add(time.Second)
		rep, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, CommandAcks: acks, Events: events})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	request := func(id string) error {
		return c.Control(ctx, "artifact", protocol.Control{ThreadID: r.ThreadID, RequestID: id, FilePath: "report.txt"}, false)
	}
	if err := request("one"); err != nil {
		t.Fatal(err)
	}
	if err := request("two"); err != nil {
		t.Fatal(err)
	}
	errorCode(t, request("three"), "capacity")
	rep := poll(nil)
	commands := map[string]string{}
	var acks []string
	for _, cmd := range rep.Commands {
		if cmd.Kind == "artifact" {
			commands[cmd.Control.RequestID] = cmd.ID
			acks = append(acks, cmd.ID)
		}
	}
	if len(commands) != 2 {
		t.Fatalf("wanted two reserved requests: %+v", rep.Commands)
	}
	poll(acks)
	errorCode(t, request("three"), "capacity") // ACK does not release the reservation.
	ev := func(id string) protocol.Event {
		return protocol.NewEvent(cred.ID, r.ThreadID, r.ExecutionID, "", "thread.artifact_ready", map[string]any{"id": id, "command_id": commands[id], "name": "report.txt", "data": make([]byte, 1<<20)})
	}
	first := ev("one")
	if rep := poll(nil, first); len(rep.EventAcks) != 1 || rep.EventStorageBlocked {
		t.Fatalf("reserved response blocked: %+v", rep)
	}
	// A repeated response under a different event ID cannot add a second
	// journal copy; the original result stays available.
	dup := first
	dup.ID = protocol.ID()
	if rep := poll(nil, dup); len(rep.EventAcks) != 1 {
		t.Fatal("duplicate not acknowledged")
	}
	errorCode(t, request("three"), "capacity")
	if rep := poll(nil, ev("two")); len(rep.EventAcks) != 1 || rep.EventStorageBlocked {
		t.Fatalf("second reserved response blocked: %+v", rep)
	}
	if err := request("three"); err != nil {
		t.Fatal(err)
	}
	limit := c.limits.eventCount
	c.limits.eventCount = 1
	rep = poll(nil, protocol.NewEvent(cred.ID, "", "", "", "worker.update_failed", nil))
	if !rep.EventStorageBlocked {
		t.Fatal("fixture did not induce backpressure")
	}
	for _, cmd := range rep.Commands {
		if cmd.Kind == "artifact" {
			t.Fatal("artifact dispatched during event backpressure")
		}
	}
	errorCode(t, request("four"), "capacity")
	c.limits.eventCount = limit
	now = now.Add(requestRetention + time.Minute)
	if err := c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	poll(nil, protocol.NewEvent(cred.ID, "", "", "", "worker.update_failed", nil))
	if err := request("four"); err != nil {
		t.Fatalf("expired responses did not release capacity: %v", err)
	}
	var pending int
	var used int64
	if err := c.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		pending, used, err = tx.ArtifactStorageUsage(cred.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if pending != 1 || used != 0 {
		t.Fatalf("expired artifact contents retained: pending=%d used=%d", pending, used)
	}
}
