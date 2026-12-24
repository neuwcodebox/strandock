package worker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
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
