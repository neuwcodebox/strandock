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
