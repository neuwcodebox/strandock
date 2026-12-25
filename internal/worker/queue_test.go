package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestQueueQuotaDefersUnacceptedCommandsAndReservesControls(t *testing.T) {
	ctx := context.Background()
	cfg := config.Defaults(t.TempDir())
	cfg.ID = "worker"
	db, err := store.Open(filepath.Join(cfg.WorkspaceRoot, "..", "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	makeWorker := func() *Worker {
		w := New(cfg, db, nil, "test", slog.Default())
		w.queueLimits["execution"] = queueBudget{count: 2, bytes: 4096}
		return w
	}
	w := makeWorker()
	cmd := func(id, kind string, size int) protocol.Command {
		return protocol.Command{ID: id, Kind: kind, ExecutionID: id, Thread: protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID}, Prompt: strings.Repeat("x", size)}
	}
	first, second, third, stop := cmd("first", "start", 2500), cmd("second", "resume", 2500), cmd("third", "start", 10), cmd("stop", "interrupt", 0)
	if err := w.accept(ctx, protocol.Reply{Commands: []protocol.Command{first, second, third, stop}}); err != nil {
		t.Fatal(err)
	}
	checkACK := func(w *Worker, present, absent []string) {
		t.Helper()
		p, e := w.poll(ctx)
		if e != nil {
			t.Fatal(e)
		}
		acks := map[string]bool{}
		for _, id := range p.CommandAcks {
			acks[id] = true
		}
		for _, id := range present {
			if !acks[id] {
				t.Fatalf("accepted command %s not acknowledged: %v", id, acks)
			}
		}
		for _, id := range absent {
			if acks[id] {
				t.Fatalf("unaccepted command %s acknowledged", id)
			}
		}
	}
	checkACK(w, []string{"first", "third", "stop"}, []string{"second"})
	// Restarting the process does not reset the durable budget.
	w = makeWorker()
	if err := w.accept(ctx, protocol.Reply{Commands: []protocol.Command{second, first}}); err != nil {
		t.Fatal(err)
	}
	checkACK(w, []string{"first", "third", "stop"}, []string{"second"})
	// Once execution finishes, the central retry can be accepted.
	w.done(ctx, "first")
	if err := w.accept(ctx, protocol.Reply{Commands: []protocol.Command{second}}); err != nil {
		t.Fatal(err)
	}
	checkACK(w, []string{"first", "second", "third", "stop"}, nil)
	// Even small commands cannot exceed the execution count limit.
	fourth := cmd("fourth", "start", 1)
	if err := w.accept(ctx, protocol.Reply{Commands: []protocol.Command{fourth}}); err != nil {
		t.Fatal(err)
	}
	checkACK(w, []string{"second", "third"}, []string{"fourth"})
}

func TestArtifactWaitsDuringBackpressureButInterruptStillRuns(t *testing.T) {
	ctx := context.Background()
	cfg := config.Defaults(t.TempDir())
	cfg.ID = "worker"
	db, err := store.Open(filepath.Join(cfg.WorkspaceRoot, "..", "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := New(cfg, db, nil, "test", slog.Default())
	artifact := protocol.Command{ID: "artifact", Kind: "artifact", ExecutionID: "a", Thread: protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID}}
	stop := protocol.Command{ID: "stop", Kind: "interrupt", ExecutionID: "b", Thread: protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID}, Control: protocol.Control{Scope: "execution"}}
	if err := w.accept(ctx, protocol.Reply{EventStorageBlocked: true, Commands: []protocol.Command{artifact, stop}}); err != nil {
		t.Fatal(err)
	}
	w.schedule(ctx)
	w.wg.Wait()
	state := func(id string) string {
		t.Helper()
		var r record
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Get("commands", id, &r) }); err != nil {
			t.Fatal(err)
		}
		return r.State
	}
	if state(artifact.ID) != "pending" || state(stop.ID) != "done" {
		t.Fatal("artifact not deferred or interrupt starved")
	}
	if err := w.accept(ctx, protocol.Reply{EventStorageBlocked: false}); err != nil {
		t.Fatal(err)
	}
	w.schedule(ctx)
	w.wg.Wait()
	if state(artifact.ID) != "done" {
		t.Fatal("artifact did not resume after backpressure cleared")
	}
}

func TestRestartOnlyReplaysSafeControls(t *testing.T) {
	ctx := context.Background()
	cfg := config.Defaults(t.TempDir())
	cfg.ID = "worker"
	db, err := store.Open(filepath.Join(cfg.WorkspaceRoot, "..", "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := New(cfg, db, nil, "test", slog.Default())
	th := protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID, ExecutionID: "exec"}
	commands := []protocol.Command{
		{ID: "artifact", Kind: "artifact", Thread: th, ExecutionID: th.ExecutionID},
		{ID: "stop", Kind: "interrupt", Thread: th, ExecutionID: th.ExecutionID, Control: protocol.Control{Scope: "execution"}},
		{ID: "answer", Kind: "answer", Thread: th, ExecutionID: th.ExecutionID, Control: protocol.Control{QuestionID: "old"}},
	}
	if err := w.accept(ctx, protocol.Reply{Commands: commands}); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range commands {
		if _, ok := w.claimRecord(ctx, cmd.ID); !ok {
			t.Fatal("claim failed")
		}
	}
	if err := w.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		for _, cmd := range commands {
			var r record
			if err := tx.Get("commands", cmd.ID, &r); err != nil {
				return err
			}
			want := "pending"
			if cmd.Kind == "answer" {
				want = "done"
			}
			if r.State != want {
				t.Errorf("%s: got %s want %s", cmd.Kind, r.State, want)
			}
		}
		evs, err := tx.Events(th.ID, 0, 100)
		if err != nil {
			return err
		}
		if len(evs) != 1 || evs[0].Type != "thread.control_failed" {
			t.Errorf("uncertain control silently forgotten: %+v", evs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRestartDoesNotReadArtifactAgainWhenResponseIsDurable(t *testing.T) {
	ctx := context.Background()
	cfg := config.Defaults(t.TempDir())
	cfg.ID = "worker"
	db, err := store.Open(filepath.Join(cfg.WorkspaceRoot, "..", "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := New(cfg, db, nil, "test", slog.Default())
	cmd := protocol.Command{ID: "artifact", Kind: "artifact", ExecutionID: "exec", Thread: protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID}, Control: protocol.Control{RequestID: "request", FilePath: "result.txt"}}
	if err := w.accept(ctx, protocol.Reply{Commands: []protocol.Command{cmd}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.claimRecord(ctx, cmd.ID); !ok {
		t.Fatal("claim failed")
	}
	if err := w.emit(cmd, "thread.artifact_ready", "", map[string]any{"id": "request", "command_id": cmd.ID, "name": "result.txt", "data": []byte("result")}); err != nil {
		t.Fatal(err)
	}
	if err := w.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	w.schedule(ctx)
	w.wg.Wait()
	p, err := w.poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Events) != 1 || p.Events[0].Type != "thread.artifact_ready" {
		t.Fatalf("artifact response replayed: %+v", p.Events)
	}
}

func TestQuestionQuotaUsesAuthoritativeIdentityBeforeJournaling(t *testing.T) {
	ctx := context.Background()
	cfg := config.Defaults(t.TempDir())
	cfg.ID = "worker"
	db, err := store.Open(filepath.Join(cfg.WorkspaceRoot, "..", "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := New(cfg, db, nil, "test", slog.Default())
	th := protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID, ExecutionID: protocol.ID(), TurnID: protocol.ID(), State: "running"}
	cmd := protocol.Command{Thread: th, ExecutionID: th.ExecutionID, ID: "run", Kind: "start"}
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Put("local_threads", th.ID, localThread{Thread: th}) }); err != nil {
		t.Fatal(err)
	}
	q := protocol.Question{ID: "near-limit", Kind: "question", Method: "fixture", Params: json.RawMessage(`""`)}
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	q.Params = json.RawMessage(`"` + strings.Repeat("x", protocol.MaxQuestionBytes-len(raw)-16) + `"`)
	if _, err := protocol.AddPendingQuestion(nil, q); err != nil {
		t.Fatalf("fixture was already oversized before final identities: %v", err)
	}
	if err := w.emit(cmd, "thread.input_required", th.TurnID, map[string]any{"question": q}); err == nil {
		t.Fatal("event exceeded normalized limit but was accepted")
	}
	p, err := w.poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Events) != 0 {
		t.Fatalf("oversized event poisoned journal: %d", len(p.Events))
	}
	q = protocol.Question{ID: "valid", ExecutionID: "spoofed-execution", TurnID: "spoofed-turn", ReviewURL: "https://invalid.example", Kind: "question", Method: "item/commandExecution/requestApproval", Params: json.RawMessage(`{}`)}
	if err := w.emit(cmd, "thread.input_required", th.TurnID, map[string]any{"question": q}); err != nil {
		t.Fatal(err)
	}
	p, err = w.poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Events) != 1 || p.Events[0].Type != "thread.approval_required" {
		t.Fatalf("normalized question event: %+v", p.Events)
	}
	ev := p.Events[0]
	canonical, err := protocol.NormalizeQuestionEvent(&ev)
	if err != nil {
		t.Fatal(err)
	}
	if canonical.ExecutionID != th.ExecutionID || canonical.TurnID != th.TurnID || canonical.Kind != "approval" || canonical.ReviewURL != "" {
		t.Fatalf("non-authoritative question: %+v", canonical)
	}
	var loc localThread
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Get("local_threads", th.ID, &loc) }); err != nil {
		t.Fatal(err)
	}
	if loc.Thread.State != "waiting_approval" || len(loc.Thread.Questions) != 1 || loc.Thread.Questions[0].ExecutionID != th.ExecutionID {
		t.Fatalf("inconsistent local question: %+v", loc.Thread)
	}
}

func TestPollPreservesHeartbeatWhenEmergencySlotsAreFull(t *testing.T) {
	ctx := context.Background()
	cfg := config.Defaults(t.TempDir())
	cfg.ID = "worker"
	cfg.Slots = protocol.MaxWorkerSlots
	db, err := store.Open(filepath.Join(cfg.WorkspaceRoot, "..", "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := New(cfg, db, nil, "test", slog.Default())
	for i := 0; i < cfg.Slots+protocol.EmergencyCleanupSlots; i++ {
		w.live[protocol.ID()] = &running{cancelOnly: i >= cfg.Slots}
	}
	p, err := w.poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.ValidateWorkerStatus(p.Worker); err != nil {
		t.Fatalf("valid scheduler capacity disconnected worker: %v", err)
	}
	if p.Worker.Running != cfg.Slots+protocol.EmergencyCleanupSlots {
		t.Fatalf("running count hidden: %+v", p.Worker)
	}
}
