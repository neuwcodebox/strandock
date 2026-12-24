package worker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
				cfg.CapacityBytes = 3 * (2*workspaceEntryCharge + 4)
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
				w.cfg.CapacityBytes = 2 * (2*workspaceEntryCharge + 4)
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

func TestUnreadableWorkspaceDoesNotBlockUnrelatedAdmission(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires non-root Linux filesystem permissions")
	}
	ctx := context.Background()
	root := t.TempDir()
	cfg := config.Defaults(root)
	cfg.ID = "worker"
	db, err := store.Open(filepath.Join(root, "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := New(cfg, db, nil, "test", slog.Default())
	id := protocol.ID()
	path := filepath.Join(cfg.WorkspaceRoot, id)
	inaccessible := filepath.Join(path, "private")
	if err := os.MkdirAll(inaccessible, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inaccessible, "data"), []byte("fixture retained"), 0600); err != nil {
		t.Fatal(err)
	}
	loc := localThread{Thread: protocol.Thread{ID: id, WorkerID: cfg.ID, ExecutionID: "old", State: "completed", FilesAvailable: true, UpdatedAt: time.Now().Add(-90 * 24 * time.Hour)}, Path: path}
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Put("local_threads", id, loc) }); err != nil {
		t.Fatal(err)
	}
	// First establish a size estimate while the old workspace is readable.
	if err := w.cleanInactive(ctx, id); err != nil {
		t.Fatal(err)
	}
	prior := w.storageBytes
	if prior == 0 {
		t.Fatal("workspace size not measured")
	}
	if err := os.Chmod(inaccessible, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(inaccessible, 0700)
	next := protocol.Thread{ID: protocol.ID(), WorkerID: cfg.ID, ExecutionID: "new", State: "queued"}
	opened, err := w.space(ctx, protocol.Command{ID: "new-command", Kind: "start", Thread: next, ExecutionID: next.ExecutionID})
	if err != nil {
		t.Fatalf("unrelated admission blocked: %v", err)
	}
	if _, err := os.Stat(opened.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(inaccessible); err != nil {
		t.Fatalf("unreadable workspace was removed: %v", err)
	}
	if w.storageBytes < prior || !strings.Contains(w.storageReason, "size incomplete") {
		t.Fatalf("uncertainty not preserved: %d %q", w.storageBytes, w.storageReason)
	}
}

func TestDisappearingWorkspaceDoesNotFailSizeScan(t *testing.T) {
	n, err := dirSize(filepath.Join(t.TempDir(), "already-gone"))
	if err != nil || n != 0 {
		t.Fatalf("missing entry: %d %v", n, err)
	}
}

func TestEmptyFilesAndDirectoriesCountTowardWorkspaceStorage(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "empty-dir"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty-file"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := dirSize(dir)
	if err != nil || got < 3*workspaceEntryCharge {
		t.Fatalf("metadata footprint omitted: %d %v", got, err)
	}
	if !(diskSpace{Bytes: 1 << 30, HasInodes: true, Inodes: 1}).low() {
		t.Fatal("inode exhaustion not detected")
	}
	if (diskSpace{Bytes: 1 << 30, HasInodes: false}).low() {
		t.Fatal("filesystem without inode limit considered full")
	}
}
