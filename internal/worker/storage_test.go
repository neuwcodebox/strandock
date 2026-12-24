package worker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestQueuedWorkspaceWorkSurvivesCleanup(t *testing.T) {
	for _, capacityPressure := range []bool{false, true} {
		name := "retention"
		if capacityPressure {
			name = "capacity"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			cfg := config.Defaults(root)
			cfg.ID = "worker"
			cfg.Slots = 1
			if capacityPressure {
				cfg.CapacityBytes = 12
			}
			db, err := store.Open(filepath.Join(root, "worker.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			w := New(cfg, db, nil, "test", slog.Default())
			makeThread := func() localThread {
				id := protocol.ID()
				path := filepath.Join(cfg.WorkspaceRoot, id)
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "result.txt"), []byte("data"), 0600); err != nil {
					t.Fatal(err)
				}
				date := time.Now().Add(-90 * 24 * time.Hour)
				if capacityPressure {
					date = time.Now()
				}
				loc := localThread{Thread: protocol.Thread{ID: id, WorkerID: cfg.ID, ExecutionID: protocol.ID(), State: "completed", NativeID: "native", FilesAvailable: true, UpdatedAt: date}, Path: path}
				if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Put("local_threads", id, loc) }); err != nil {
					t.Fatal(err)
				}
				return loc
			}
			resuming, artifact, eligible := makeThread(), makeThread(), makeThread()
			if err := w.accept(ctx, protocol.Reply{Commands: []protocol.Command{
				{ID: "resume", Kind: "resume", Thread: resuming.Thread, ExecutionID: protocol.ID()},
				{ID: "file", Kind: "artifact", Thread: artifact.Thread, ExecutionID: artifact.Thread.ExecutionID},
			}}); err != nil {
				t.Fatal(err)
			}
			if err := w.cleanInactive(ctx, ""); err != nil {
				t.Fatal(err)
			}
			for _, loc := range []localThread{resuming, artifact} {
				b, err := os.ReadFile(filepath.Join(loc.Path, "result.txt"))
				if err != nil || string(b) != "data" {
					t.Fatalf("accepted work lost workspace: %q %v", b, err)
				}
			}
			if _, err := os.Stat(eligible.Path); !os.IsNotExist(err) {
				t.Fatalf("eligible workspace was not cleaned: %v", err)
			}
			// Once the command is complete, its old retained files may be cleaned.
			w.done(ctx, "resume")
			if capacityPressure {
				w.cfg.CapacityBytes = 8
			}
			if err := w.cleanInactive(ctx, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(resuming.Path); !os.IsNotExist(err) {
				t.Fatalf("completed queued workspace not cleaned: %v", err)
			}
		})
	}
}
