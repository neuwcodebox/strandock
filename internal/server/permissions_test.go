package server

import (
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

func TestCodexPermissionPresetDispatchAcrossWorkerUpdates(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now().UTC()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	poll := func(supports bool, events ...protocol.Event) protocol.Reply {
		t.Helper()
		now = now.Add(time.Second)
		p := protocol.Provider{Name: "codex", Ready: true}
		if supports {
			p.Capabilities = []string{protocol.CodexPermissionPresetCapability}
		}
		r, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{p}}, Events: events})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if err := c.SetCodexPermissions("danger-full-access"); err == nil {
		t.Fatal("unrecognized preset accepted")
	}
	if err := c.SetCodexPermissions(protocol.CodexPermissionsApproveForMe); err != nil {
		t.Fatal(err)
	}
	poll(false)
	_, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: "old-worker"})
	errorCode(t, err, "unsupported")

	// Offline queue may be accepted, but must not reach an old worker.
	now = now.Add(time.Minute)
	until := now.Add(time.Hour)
	start, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: "offline-queue", OfflineUntil: &until})
	if err != nil {
		t.Fatal(err)
	}
	if r := poll(false); len(r.Commands) != 0 {
		t.Fatal("old worker silently received unsupported preset")
	}
	r := poll(true)
	if len(r.Commands) != 1 || r.Commands[0].Thread.CodexPermissions != protocol.CodexPermissionsApproveForMe {
		t.Fatalf("missing preset: %+v", r.Commands)
	}
	// Changing configured policy cannot mutate the snapshot of an already
	// dispatched command, including a lost poll reply.
	if err := c.SetCodexPermissions(protocol.CodexPermissionsNative); err != nil {
		t.Fatal(err)
	}
	r = poll(true)
	if len(r.Commands) != 1 || r.Commands[0].Thread.CodexPermissions != protocol.CodexPermissionsApproveForMe {
		t.Fatalf("dispatch snapshot changed: %+v", r.Commands)
	}
	now = now.Add(time.Second)
	_, err = c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true, Capabilities: []string{protocol.CodexPermissionPresetCapability}}}}, CommandAcks: []string{r.Commands[0].ID}, Events: []protocol.Event{
		protocol.NewEvent(cred.ID, start.ThreadID, start.ExecutionID, "", "thread.execution.started", map[string]string{"native_id": "native"}),
		protocol.NewEvent(cred.ID, start.ThreadID, start.ExecutionID, "turn", "thread.execution.completed", map[string]string{"result": "verified"}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Resume(ctx, protocol.Control{ThreadID: start.ThreadID, RequestID: "resume-native", Prompt: "continue", AllowMissingFiles: true})
	if err != nil {
		t.Fatal(err)
	}
	r = poll(true)
	if len(r.Commands) != 1 || r.Commands[0].Kind != "resume" || r.Commands[0].Thread.CodexPermissions != "" {
		t.Fatalf("later execution did not use current native policy: %+v", r.Commands)
	}
}

func TestCodexPresetLeavesOtherProvidersNative(t *testing.T) {
	c, ctx := newLimitedCore(t)
	if err := c.SetCodexPermissions(protocol.CodexPermissionsApproveForMe); err != nil {
		t.Fatal(err)
	}
	cred := registeredWorker(t, c, ctx, "other")
	p := protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Providers: []protocol.Provider{{Name: "claude-code", Ready: true}}}}
	now := time.Now().UTC()
	c.now = func() time.Time { return now }
	if _, err := c.Poll(ctx, cred.ID, cred.Token, p); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "claude-code", Prompt: "test", RequestID: "other"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	r, err := c.Poll(ctx, cred.ID, cred.Token, p)
	if err != nil || len(r.Commands) != 1 || r.Commands[0].Thread.CodexPermissions != "" {
		t.Fatalf("non-Codex provider changed: %+v, %v", r.Commands, err)
	}
}
