package server

import (
	"context"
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
