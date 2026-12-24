package worker

import (
	"context"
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
		if !w.claim(ctx, cmd.ID) {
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
	if !w.claim(ctx, cmd.ID) {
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
