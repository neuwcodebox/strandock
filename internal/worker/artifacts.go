package worker

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func safeName(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\:\x00") {
		return false
	}
	for _, x := range strings.Split(p, "/") {
		if x == "" || x == "." || x == ".." {
			return false
		}
	}
	return true
}
func writeAttachments(dir string, files []protocol.FileInput) error {
	if len(files) == 0 {
		return nil
	}
	root, e := os.OpenRoot(dir)
	if e != nil {
		return e
	}
	defer root.Close()
	total := 0
	for _, v := range files {
		if !safeName(v.Path) || len(v.Data) > 1<<20 {
			return errors.New("unsafe attachment")
		}
		total += len(v.Data)
		if total > 2<<20 {
			return errors.New("attachments exceed limit")
		}
		path := filepath.FromSlash(v.Path)
		if e = root.MkdirAll(filepath.Dir(path), 0700); e != nil {
			return e
		}
		f, e := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		_, e = f.Write(v.Data)
		ce := f.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
	}
	return nil
}

// Open an owned thread directory through the configured root, never through a
// path that the local provider could replace with an external symlink.
func openOwnedWorkspace(rootPath, id string) (*os.Root, error) {
	if decoded, err := hex.DecodeString(id); err != nil || len(decoded) != 16 {
		return nil, errors.New("invalid thread ID")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	st, err := root.Lstat(id)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("thread workspace is not an owned directory")
	}
	return root.OpenRoot(id)
}

func (w *Worker) artifact(ctx context.Context, c protocol.Command) {
	w.storageMu.Lock()
	defer w.storageMu.Unlock()

	fail := func(e error) {
		_ = w.emit(c, "thread.artifact_failed", "", map[string]string{"id": c.Control.RequestID, "command_id": c.ID, "reason": e.Error()})
	}
	if !safeName(c.Control.FilePath) {
		fail(errors.New("unsafe relative path"))
		return
	}
	var loc localThread
	if e := w.db.Update(ctx, func(t *store.Tx) error { return t.Get("local_threads", c.Thread.ID, &loc) }); e != nil {
		fail(e)
		return
	}
	w.mu.Lock()
	_, busy := w.live[c.Thread.ID]
	w.mu.Unlock()
	if busy || !loc.Thread.FilesAvailable || loc.Thread.Background {
		fail(errors.New("thread active or workspace unavailable"))
		return
	}
	if filepath.Clean(loc.Path) != filepath.Join(w.cfg.WorkspaceRoot, c.Thread.ID) {
		fail(errors.New("workspace identity mismatch"))
		return
	}
	root, e := openOwnedWorkspace(w.cfg.WorkspaceRoot, c.Thread.ID)
	if e != nil {
		fail(e)
		return
	}
	defer root.Close()
	name := filepath.FromSlash(c.Control.FilePath)
	st, e := root.Lstat(name)
	if e != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
		fail(errors.New("artifact must be a regular file at most 1 MiB"))
		return
	}
	f, e := root.Open(name)
	if e != nil {
		fail(e)
		return
	}
	defer f.Close()
	st, e = f.Stat()
	if e != nil || !st.Mode().IsRegular() {
		fail(errors.New("not a regular file"))
		return
	}
	b, e := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if e != nil || len(b) > 1<<20 {
		fail(errors.New("artifact size limit exceeded"))
		return
	}
	_ = w.emit(c, "thread.artifact_ready", "", map[string]any{"id": c.Control.RequestID, "command_id": c.ID, "name": name, "data": b})
}
