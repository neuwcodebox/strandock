package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

const (
	workspaceEntryCharge int64 = 4096
	minFreeDisk          int64 = 64 << 20
	minFreeInodes        int64 = 4096
)

type diskSpace struct {
	Bytes     uint64
	Inodes    uint64
	HasInodes bool
}

func (d diskSpace) low() bool {
	return d.Bytes < uint64(minFreeDisk) || d.HasInodes && d.Inodes < uint64(minFreeInodes)
}

func dirSize(root string) (int64, error) {
	var size int64
	var incomplete error
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, e error) error {
		if e != nil {
			// Concurrent build outputs can disappear between listing and stat.
			// Keep scanning siblings; an unreadable subtree makes only this
			// workspace's size estimate incomplete.
			if !errors.Is(e, os.ErrNotExist) && incomplete == nil {
				incomplete = e
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		// Directories, empty files and links consume filesystem metadata,
		// even when their logical payload is zero.
		size += workspaceEntryCharge
		if d.Type().IsRegular() {
			x, e := d.Info()
			if e != nil {
				if !errors.Is(e, os.ErrNotExist) && incomplete == nil {
					incomplete = e
				}
				return nil
			}
			size += x.Size()
		}
		return nil
	})
	return size, errors.Join(incomplete, err)
}

func (w *Worker) scanWorkspaceRoot(root string) (int64, map[string]bool, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, nil, err
	}
	current := make(map[string]int64, len(entries))
	uncertain := map[string]bool{}
	var total int64
	for _, entry := range entries {
		name := entry.Name()
		n, err := dirSize(filepath.Join(root, name))
		if err != nil {
			uncertain[name] = true
			// Retain the last measured size when a task makes part of its
			// workspace unreadable, instead of pretending it occupies zero.
			n = max(n, w.workspaceSizes[name])
		}
		current[name] = n
		total += n
	}
	w.workspaceSizes = current
	return total, uncertain, nil
}

// cleanInactive only considers directories linked to a known terminal, acknowledged local thread.
func (w *Worker) cleanInactive(ctx context.Context, needed string) (retErr error) {
	w.storageMu.Lock()
	defer w.storageMu.Unlock()
	var size int64
	var warning string
	defer func() {
		w.mu.Lock()
		w.storageBytes = size
		w.storageReason = warning
		if retErr != nil {
			w.storageReason = strings.Trim(strings.Join([]string{warning, retErr.Error()}, "; "), "; ")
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
	var uncertain map[string]bool
	size, uncertain, e = w.scanWorkspaceRoot(root)
	if e != nil {
		return e
	}
	if len(uncertain) > 0 {
		warning = fmt.Sprintf("workspace size incomplete for %d entries; last known sizes retained where available", len(uncertain))
	}
	free, freeErr := availableDisk(root)
	lowDisk := freeErr == nil && free.low()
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
		if id == needed || uncertain[id] || loc.Pinned || protocol.Active(loc.Thread.State) || loc.Thread.Background || !loc.Thread.FilesAvailable {
			continue
		}
		if size < w.cfg.CapacityBytes && !lowDisk && loc.Thread.UpdatedAt.After(cutoff) {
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
			size < w.cfg.CapacityBytes && !lowDisk && loc.Thread.UpdatedAt.After(cutoff) {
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
		_, e = dirSize(p)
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
			size = max(0, size-w.workspaceSizes[id])
			delete(w.workspaceSizes, id)
			if lowDisk {
				if remaining, err := availableDisk(root); err == nil {
					lowDisk = remaining.low()
				}
			}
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
	// A partially measured workspace is not a reason to block unrelated
	// work, but a verified lack of real disk space is.
	if free, e := availableDisk(root); e == nil && free.low() {
		if free.Bytes < uint64(minFreeDisk) {
			return errors.New("workspace filesystem has less than 64 MiB free")
		}
		return errors.New("workspace filesystem has fewer than 4096 free inodes")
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
