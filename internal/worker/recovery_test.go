package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestRecoveryKeepsModifiedAttachment(t *testing.T) {
	root := t.TempDir()
	cfg := config.Defaults(root)
	cfg.ID = "worker"
	dir := filepath.Join(cfg.WorkspaceRoot, protocol.ID())
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "input.txt")
	if err := os.WriteFile(file, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	th := protocol.Thread{ID: filepath.Base(dir), WorkerID: cfg.ID, ExecutionID: "exec", NativeID: "native", State: "running", FilesAvailable: true}
	cmd := protocol.Command{ID: "cmd", Thread: th, Kind: "start", ExecutionID: th.ExecutionID, Files: []protocol.FileInput{{Path: "input.txt", Data: []byte("original")}}}
	if err = db.Update(ctx, func(tx *store.Tx) error {
		if e := tx.Put("local_threads", th.ID, localThread{Thread: th, Path: dir}); e != nil {
			return e
		}
		return tx.Put("commands", cmd.ID, record{Command: cmd, State: "running"})
	}); err != nil {
		t.Fatal(err)
	}
	w := New(cfg, db, nil, "dev", slog.Default())
	if err = w.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var rec record
	if err = db.Update(ctx, func(tx *store.Tx) error { return tx.Get("commands", cmd.ID, &rec) }); err != nil {
		t.Fatal(err)
	}
	if rec.State != "pending" || !rec.Command.Recovery || rec.Command.Kind != "resume" || len(rec.Command.Files) != 0 {
		t.Fatalf("invalid recovery record: %+v", rec)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "modified" {
		t.Fatalf("existing attachment modified: %q %v", b, err)
	}
}

type recoveryEngine struct{ attempts int }
type recoverySession struct {
	engine  *recoveryEngine
	attempt int
}

func (e *recoveryEngine) Probe(context.Context) protocol.Provider {
	return protocol.Provider{Name: "codex", Ready: true}
}
func (e *recoveryEngine) Open(context.Context) (provider.Session, error) {
	e.attempts++
	return &recoverySession{engine: e, attempt: e.attempts}, nil
}
func (s *recoverySession) Close() error                                    { return nil }
func (s *recoverySession) Control(context.Context, protocol.Command) error { return nil }
func (s *recoverySession) Run(ctx context.Context, r provider.Run, emit provider.Emit) error {
	p := filepath.Join(r.Dir, "input.txt")
	if s.attempt == 1 {
		if r.Recovery {
			return errors.New("unexpected initial recovery")
		}
		if b, err := os.ReadFile(p); err != nil || string(b) != "original" {
			return errors.New("initial attachment not fully staged")
		}
		if err := emit("thread.execution.started", "", map[string]string{"native_id": "native"}); err != nil {
			return err
		}
		if err := emit("turn.started", "turn-1", nil); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte("modified by first attempt"), 0600); err != nil {
			return err
		}
		return provider.ErrSessionLost
	}
	if !r.Recovery || r.Thread.NativeID != "native" || r.Thread.TurnID != "turn-1" {
		return fmt.Errorf("missing saved recovery session: %+v", r.Thread)
	}
	content, err := os.ReadFile(p)
	if err != nil || string(content) != "modified by first attempt" {
		return errors.New("recovery replayed attachments")
	}
	return emit("thread.execution.completed", "turn-1", map[string]string{"result": "verified recovered outcome"})
}

func TestProviderExitReconcilesNativeSessionWithoutReplayingFiles(t *testing.T) {
	root := t.TempDir()
	cfg := config.Defaults(root)
	cfg.ID = "worker"
	if err := os.MkdirAll(cfg.WorkspaceRoot, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	engine := &recoveryEngine{}
	w := New(cfg, db, map[string]provider.Engine{"codex": engine}, "test", slog.Default())
	th := protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID, ExecutionID: "exec", Provider: "codex", State: "queued"}
	cmd := protocol.Command{ID: "command", Kind: "start", Thread: th, ExecutionID: th.ExecutionID, Prompt: "fixture", Files: []protocol.FileInput{{Path: "input.txt", Data: []byte("original")}}}
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Put("commands", cmd.ID, record{Command: cmd, State: "running"}) }); err != nil {
		t.Fatal(err)
	}
	r := &running{cmd: cmd, cancel: cancel}
	w.live[th.ID] = r
	w.run(ctx, r)
	if engine.attempts != 2 {
		t.Fatalf("expected one recovery, got %d attempts", engine.attempts)
	}
	var events []protocol.Event
	if err := db.Update(context.Background(), func(tx *store.Tx) error {
		var e error
		events, e = tx.Events(th.ID, 0, 100)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	var completed, recovering bool
	for _, ev := range events {
		switch ev.Type {
		case "thread.execution.recovering":
			recovering = true
		case "thread.execution.completed":
			completed = true
		case "thread.execution.blocked", "thread.execution.failed":
			t.Fatalf("transient exit blocked execution: %s", ev.Data)
		}
	}
	if !completed || !recovering {
		t.Fatalf("missing recovery lifecycle: %+v", events)
	}
}

func TestClaimedResumeDoesNotRecoverPreviousExecution(t *testing.T) {
	root := t.TempDir()
	cfg := config.Defaults(root)
	cfg.ID = "worker"
	db, err := store.Open(filepath.Join(root, "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	id := protocol.ID()
	old := localThread{Thread: protocol.Thread{ID: id, WorkerID: cfg.ID, ExecutionID: "old", NativeID: "native", TurnID: "old-turn", State: "completed", FilesAvailable: true}, Path: filepath.Join(cfg.WorkspaceRoot, id)}
	next := old.Thread
	next.ExecutionID = "new"
	next.State = "queued"
	next.TurnID = ""
	cmd := protocol.Command{ID: "resume", Kind: "resume", Thread: next, ExecutionID: "new", Prompt: "new request"}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.Put("local_threads", id, old); err != nil {
			return err
		}
		return tx.Put("commands", cmd.ID, record{Command: cmd, State: "running"})
	}); err != nil {
		t.Fatal(err)
	}
	w := New(cfg, db, nil, "test", slog.Default())
	if err := w.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var rec record
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Get("commands", cmd.ID, &rec) }); err != nil {
		t.Fatal(err)
	}
	if rec.State != "pending" || rec.Command.Recovery || rec.Command.Thread.ExecutionID != "new" || rec.Command.Thread.TurnID != "" {
		t.Fatalf("claimed resume incorrectly adopted old execution: %+v", rec)
	}
}

func TestQueuedAttachmentStageResumesAfterCrash(t *testing.T) {
	root := t.TempDir()
	cfg := config.Defaults(root)
	cfg.ID = "worker"
	id := protocol.ID()
	path := filepath.Join(cfg.WorkspaceRoot, id)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "input.txt"), []byte("ori"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	th := protocol.Thread{ID: id, WorkerID: cfg.ID, ExecutionID: "exec", Provider: "codex", State: "queued", FilesAvailable: true}
	cmd := protocol.Command{ID: "command", Kind: "start", Thread: th, ExecutionID: th.ExecutionID, Prompt: "fixture", Files: []protocol.FileInput{{Path: "input.txt", Data: []byte("original")}}}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.Put("local_threads", id, localThread{Thread: th, Path: path}); err != nil {
			return err
		}
		return tx.Put("commands", cmd.ID, record{Command: cmd, State: "running"})
	}); err != nil {
		t.Fatal(err)
	}
	engine := &recoveryEngine{}
	w := New(cfg, db, map[string]provider.Engine{"codex": engine}, "test", slog.Default())
	if err := w.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var rec record
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Get("commands", cmd.ID, &rec) }); err != nil {
		t.Fatal(err)
	}
	if rec.State != "pending" || rec.Command.Recovery {
		t.Fatalf("prestart command did not requeue: %+v", rec)
	}
	if !w.claim(ctx, rec.Command.ID) {
		t.Fatal("queued command not claimable")
	}
	r := &running{cmd: rec.Command, cancel: cancel}
	w.live[id] = r
	w.run(ctx, r)
	var loc localThread
	if err := db.Update(context.Background(), func(tx *store.Tx) error { return tx.Get("local_threads", id, &loc) }); err != nil {
		t.Fatal(err)
	}
	if loc.Thread.State != "completed" || engine.attempts != 2 {
		t.Fatalf("staged restart did not complete: %+v attempts=%d", loc.Thread, engine.attempts)
	}
}

type shutdownEngine struct {
	started chan struct{}
}

func (e shutdownEngine) Probe(context.Context) protocol.Provider {
	return protocol.Provider{Name: "codex", Ready: true}
}
func (e shutdownEngine) Open(context.Context) (provider.Session, error) {
	return shutdownSession{e.started}, nil
}

type shutdownSession struct{ started chan struct{} }

func (shutdownSession) Close() error                                    { return nil }
func (shutdownSession) Control(context.Context, protocol.Command) error { return nil }
func (s shutdownSession) Run(ctx context.Context, r provider.Run, emit provider.Emit) error {
	p := filepath.Join(r.Dir, "input.txt")
	if r.Recovery {
		content, err := os.ReadFile(p)
		if err != nil || string(content) != "modified before shutdown" || r.Thread.NativeID != "native" || r.Thread.TurnID != "turn-1" {
			return fmt.Errorf("recovery did not preserve session and workspace: %q, %v", content, err)
		}
		return emit("thread.execution.completed", "turn-1", map[string]string{"result": "verified after restart"})
	}
	if err := emit("thread.execution.started", "", map[string]string{"native_id": "native"}); err != nil {
		return err
	}
	if err := emit("turn.started", "turn-1", nil); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte("modified before shutdown"), 0600); err != nil {
		return err
	}
	close(s.started)
	<-ctx.Done()
	// Some native adapters emit an interruption as they unwind. The
	// Worker lifetime cancellation is not a user request to stop.
	return emit("thread.execution.interrupted", "turn-1", map[string]string{"reason": "context cancelled"})
}

func TestGracefulWorkerShutdownRecoversNativeExecution(t *testing.T) {
	root := t.TempDir()
	cfg := config.Defaults(root)
	cfg.ID = "worker"
	if err := os.MkdirAll(cfg.WorkspaceRoot, 0700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "worker.sqlite")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	workerCtx, shutdown := context.WithCancel(ctx)
	defer shutdown()
	started := make(chan struct{})
	engines := map[string]provider.Engine{"codex": shutdownEngine{started}}
	w := New(cfg, db, engines, "test", slog.Default())
	th := protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID, ExecutionID: "exec", Provider: "codex", State: "queued"}
	cmd := protocol.Command{ID: "command", Kind: "start", Thread: th, ExecutionID: th.ExecutionID, Prompt: "fixture", Files: []protocol.FileInput{{Path: "input.txt", Data: []byte("original")}}}
	if err := w.accept(ctx, protocol.Reply{Commands: []protocol.Command{cmd}}); err != nil {
		t.Fatal(err)
	}
	w.schedule(workerCtx)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("execution did not start")
	}
	shutdown()
	w.wg.Wait()
	var rec record
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Get("commands", cmd.ID, &rec) }); err != nil {
		t.Fatal(err)
	}
	if rec.State != "running" {
		t.Fatalf("shutdown compacted recoverable journal: %+v", rec)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	w = New(cfg, db, engines, "test", slog.Default())
	if err := w.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	w.schedule(ctx)
	w.wg.Wait()
	var evs []protocol.Event
	if err := db.Update(ctx, func(tx *store.Tx) error {
		var err error
		evs, err = tx.Events(th.ID, 0, 100)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	recovering, completed := false, false
	for _, ev := range evs {
		switch ev.Type {
		case "thread.execution.recovering":
			recovering = true
		case "thread.execution.completed":
			completed = true
		case "thread.execution.interrupted", "thread.execution.blocked", "thread.execution.failed":
			t.Fatalf("shutdown lost execution: %s %s", ev.Type, ev.Data)
		}
	}
	if !recovering || !completed {
		t.Fatalf("missing recovery lifecycle: %+v", evs)
	}
}

func TestUserExecutionCancellationDoesNotBecomeRestartRecovery(t *testing.T) {
	root := t.TempDir()
	cfg := config.Defaults(root)
	cfg.ID = "worker"
	if err := os.MkdirAll(cfg.WorkspaceRoot, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := make(chan struct{})
	w := New(cfg, db, map[string]provider.Engine{"codex": shutdownEngine{started}}, "test", slog.Default())
	th := protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID, ExecutionID: "exec", Provider: "codex", State: "queued"}
	cmd := protocol.Command{ID: "command", Kind: "start", Thread: th, ExecutionID: th.ExecutionID, Prompt: "fixture"}
	if err := w.accept(ctx, protocol.Reply{Commands: []protocol.Command{cmd}}); err != nil {
		t.Fatal(err)
	}
	w.schedule(ctx)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("execution did not start")
	}
	w.mu.Lock()
	w.live[th.ID].cancel()
	w.mu.Unlock()
	w.wg.Wait()
	if err := w.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var rec record
	var loc localThread
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.Get("commands", cmd.ID, &rec); err != nil {
			return err
		}
		return tx.Get("local_threads", th.ID, &loc)
	}); err != nil {
		t.Fatal(err)
	}
	if rec.State != "done" || loc.Thread.State != "interrupted" {
		t.Fatalf("explicit execution cancellation lost: %s %s", rec.State, loc.Thread.State)
	}
}
