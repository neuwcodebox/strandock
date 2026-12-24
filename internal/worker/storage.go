package worker

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func dirSize(root string) (int64, error) {
	var size int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type().IsRegular() {
			x, e := d.Info()
			if e != nil {
				return e
			}
			size += x.Size()
		}
		return nil
	})
	return size, err
}

// cleanInactive only considers directories linked to a known terminal, acknowledged local thread.
func (w *Worker) cleanInactive(ctx context.Context, needed string) (retErr error) {
	w.storageMu.Lock()
	defer w.storageMu.Unlock()
	var size int64
	defer func() {
		w.mu.Lock()
		w.storageBytes = size
		w.storageReason = ""
		if retErr != nil {
			w.storageReason = retErr.Error()
		}
		w.mu.Unlock()
	}()

	root, e := filepath.EvalSymlinks(w.cfg.WorkspaceRoot)
	if e != nil {
		return e
	}
	anchor, e := os.OpenRoot(root)
	if e != nil {
		return e
	}
	defer anchor.Close()
	size, e = dirSize(root)
	if e != nil {
		return e
	}
	var ts []localThread
	if e = w.db.Update(ctx, func(t *store.Tx) error {
		var e error
		ts, e = store.List[localThread](t, "local_threads")
		return e
	}); e != nil {
		return e
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].Thread.UpdatedAt.Before(ts[j].Thread.UpdatedAt) })
	cutoff := time.Now().Add(-time.Duration(w.cfg.RetentionDays) * 24 * time.Hour)
	for _, loc := range ts {
		id := loc.Thread.ID
		if id == needed || loc.Pinned || protocol.Active(loc.Thread.State) || loc.Thread.Background || !loc.Thread.FilesAvailable {
			continue
		}
		if size < w.cfg.CapacityBytes && loc.Thread.UpdatedAt.After(cutoff) {
			continue
		}
		w.mu.Lock()
		_, busy := w.live[id]
		if busy || w.controls[id] {
			w.mu.Unlock()
			continue
		}
		// Check the latest persisted state under the same lock used by
		// acceptance and claim, not the retention scan's earlier snapshot.
		var protected bool
		if e := w.db.Update(ctx, func(t *store.Tx) error {
			if e := t.Get("local_threads", id, &loc); e != nil {
				return e
			}
			var err error
			protected, err = t.WorkspaceWorkPending(id)
			return err
		}); e != nil {
			w.mu.Unlock()
			return e
		}
		if protected || loc.Pinned || protocol.Active(loc.Thread.State) || loc.Thread.Background || !loc.Thread.FilesAvailable ||
			size < w.cfg.CapacityBytes && loc.Thread.UpdatedAt.After(cutoff) {
			w.mu.Unlock()
			continue
		}
		// Exact owned path and no symlink/junction traversal; do not remove externally managed worktrees.
		p := filepath.Join(root, id)
		resolved, e := filepath.EvalSymlinks(loc.Path)
		if e != nil || resolved != p || filepath.Dir(resolved) != root {
			w.mu.Unlock()
			continue
		}
		meta, e := os.Lstat(p)
		if e != nil || !meta.IsDir() || meta.Mode()&os.ModeSymlink != 0 {
			w.mu.Unlock()
			continue
		}
		// Git worktree metadata may refer to an external repository; require explicit cleanup.
		if _, e = os.Stat(filepath.Join(p, ".git")); e == nil {
			if g, e := os.Stat(filepath.Join(p, ".git")); e == nil && !g.IsDir() {
				w.mu.Unlock()
				continue
			}
		}
		n, e := dirSize(p)
		if e != nil {
			w.mu.Unlock()
			continue
		}
		if e = anchor.RemoveAll(id); e == nil {
			loc.Thread.FilesAvailable = false
			e = w.db.Update(ctx, func(t *store.Tx) error {
				if e := t.Put("local_threads", id, loc); e != nil {
					return e
				}
				_, e := t.Append(protocol.NewEvent(w.cfg.ID, id, loc.Thread.ExecutionID, "", "thread.workspace_cleaned", map[string]string{"reason": "workspace retention policy"}))
				return e
			})
			size -= n
			if e != nil {
				w.mu.Unlock()
				return e
			}
		}
		w.mu.Unlock()
	}
	if size >= w.cfg.CapacityBytes {
		return errors.New("workspace capacity exceeded; no eligible inactive workspace can be safely cleaned")
	}
	return nil
}
func (w *Worker) Pin(ctx context.Context, thread string, pin bool) error {
	w.storageMu.Lock()
	defer w.storageMu.Unlock()

	return w.db.Update(ctx, func(t *store.Tx) error {
		var loc localThread
		if e := t.Get("local_threads", thread, &loc); e != nil {
			return e
		}
		loc.Pinned = pin
		return t.Put("local_threads", thread, &loc)
	})
}
