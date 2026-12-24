package server

import (
	"context"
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
	poll := func(cred protocol.Credentials, e protocol.Event) error {
		now = now.Add(time.Second)
		_, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID}, Events: []protocol.Event{e}})
		return err
	}
	forged := protocol.NewEvent(second.ID, b.ThreadID, b.ExecutionID, "", "thread.artifact_ready", map[string]any{"id": ctl.RequestID, "name": ctl.FilePath, "data": []byte("forged")})
	errorCode(t, poll(second, forged), "invalid")
	actual := protocol.NewEvent(first.ID, a.ThreadID, a.ExecutionID, "", "thread.artifact_ready", map[string]any{"id": ctl.RequestID, "name": ctl.FilePath, "data": []byte("verified")})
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
