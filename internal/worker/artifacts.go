package worker

import (
	"bytes"
	"context"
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
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeAttachmentFiles(root, files, false)
}

const attachmentStageDir = protocol.AttachmentStageDir

func writeAttachmentFiles(root *os.Root, files []protocol.FileInput, prestartReplay bool) (retErr error) {
	if _, err := protocol.ValidateAttachments(files); err != nil {
		return err
	}
	if prestartReplay {
		// Any staging debris belongs to this not-yet-started workspace. A
		// failed replacement can be retried without exposing temporary files.
		if err := root.RemoveAll(attachmentStageDir); err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, root.RemoveAll(attachmentStageDir)) }()
	}
	for _, v := range files {
		name := filepath.FromSlash(v.Path)
		if err := root.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		if v.BlobID != "" {
			return errors.New("streamed attachments require a transfer-enabled worker")
		}
		if err := writeAttachment(root, name, v.Data, prestartReplay); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) stageAttachments(ctx context.Context, cmd protocol.Command, replay bool) error {
	plan, err := protocol.ValidateAttachments(cmd.Files)
	if err != nil {
		return err
	}
	// Reserve remaining storage without holding a worker-wide lock across
	// the network transfer. The active Thread prevents retention cleanup.
	entries := int64(plan.Entries + 2)
	reserve := plan.Bytes + entries*workspaceEntryCharge
	w.storageMu.Lock()
	w.mu.Lock()
	remaining := w.cfg.CapacityBytes - w.storageBytes - w.storageReserved
	if reserve > remaining {
		w.mu.Unlock()
		w.storageMu.Unlock()
		return errors.New("attachment staging exceeds remaining workspace capacity")
	}
	if free, err := availableDisk(w.cfg.WorkspaceRoot); err == nil {
		if free.Bytes < uint64(minFreeDisk+reserve+w.storageReserved) || free.HasInodes && free.Inodes < uint64(minFreeInodes+entries) {
			w.mu.Unlock()
			w.storageMu.Unlock()
			return errors.New("attachment staging exceeds available filesystem capacity")
		}
	}
	w.storageReserved += reserve
	w.mu.Unlock()
	w.storageMu.Unlock()
	defer func() {
		w.storageMu.Lock()
		w.mu.Lock()
		w.storageReserved -= reserve
		// A concurrent scan may already count part of the staging bytes.
		// Reconcile the exact owned workspace size instead of counting again.
		if size, err := dirSize(filepath.Join(w.cfg.WorkspaceRoot, cmd.Thread.ID)); err == nil {
			if w.workspaceSizes == nil {
				w.workspaceSizes = map[string]int64{}
			}
			w.storageBytes = max(0, w.storageBytes+size-w.workspaceSizes[cmd.Thread.ID])
			w.workspaceSizes[cmd.Thread.ID] = size
		} else {
			w.storageBytes += reserve
		}
		w.mu.Unlock()
		w.storageMu.Unlock()
	}()
	root, err := openOwnedWorkspace(w.cfg.WorkspaceRoot, cmd.Thread.ID)
	if err != nil {
		return err
	}
	defer root.Close()
	if replay {
		if err := root.RemoveAll(attachmentStageDir); err != nil {
			return err
		}
	}
	defer root.RemoveAll(attachmentStageDir)
	for _, f := range cmd.Files {
		name := filepath.FromSlash(f.Path)
		if err := root.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		if f.BlobID != "" {
			if err := w.downloadAttachment(ctx, root, cmd, f, replay); err != nil {
				return err
			}
		} else if err := writeAttachment(root, name, f.Data, replay); err != nil {
			return err
		}
	}
	return nil
}

// Only a durably queued, never-started Thread may replay attachment staging.
// An interrupted write can leave an exact prefix, but not unrelated content.
// Replace the verified partial file atomically rather than writing through a
// potentially hard-linked existing file.
func writeAttachment(root *os.Root, name string, data []byte, prestartReplay bool) error {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		return writeAndSync(f, data)
	}
	if !errors.Is(err, os.ErrExist) || !prestartReplay {
		return err
	}
	st, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() > int64(len(data)) {
		return errors.New("existing attachment is not a matching regular file")
	}
	f, err = root.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	actual, err := f.Stat()
	if err != nil || !actual.Mode().IsRegular() || !os.SameFile(st, actual) {
		f.Close()
		return errors.New("attachment changed during staging")
	}
	prefix, err := io.ReadAll(io.LimitReader(f, int64(len(data))+1))
	if err != nil {
		return errors.Join(err, f.Close())
	}
	if len(prefix) > len(data) || !bytes.Equal(prefix, data[:len(prefix)]) {
		_ = f.Close()
		return errors.New("existing attachment differs from staged input")
	}
	if len(prefix) == len(data) {
		return errors.Join(f.Sync(), f.Close())
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err := root.MkdirAll(attachmentStageDir, 0700); err != nil {
		return err
	}
	temp := filepath.Join(attachmentStageDir, protocol.ID())
	staged, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := writeAndSync(staged, data); err != nil {
		return err
	}
	current, err := root.Lstat(name)
	if err != nil || !os.SameFile(st, current) || current.Size() != int64(len(prefix)) || !current.ModTime().Equal(st.ModTime()) {
		return errors.New("attachment changed before staging commit")
	}
	return root.Rename(temp, name)
}

func writeAndSync(f *os.File, data []byte) (retErr error) {
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	if _, err := io.Copy(f, bytes.NewReader(data)); err != nil {
		return err
	}
	return f.Sync()
}

// Open an owned thread directory through the configured root, never through a
// path that the local provider could replace with an external symlink.
func openOwnedWorkspace(rootPath, id string) (*os.Root, error) {
	if !protocol.ValidThreadID(id) {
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
	// Claimed controls prevent the retention loop from removing this workspace.
	fail := func(e error) {
		if ctx.Err() != nil {
			return
		}
		_ = w.emit(c, "thread.artifact_failed", "", map[string]string{"id": c.Control.RequestID, "command_id": c.ID, "reason": e.Error()})
	}
	var alreadyRecorded bool
	if err := w.db.Update(ctx, func(t *store.Tx) error {
		var err error
		alreadyRecorded, err = t.HasArtifactResponse(c.Thread.ID, c.ID)
		return err
	}); err != nil {
		fail(err)
		return
	}
	if alreadyRecorded {
		return
	}
	if !(safeName(c.Control.FilePath) || c.Control.ArtifactMode == "archive" && c.Control.FilePath == ".") {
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
	if c.Control.ArtifactMode != "" {
		var f *os.File
		artifactName := c.Control.FilePath
		switch c.Control.ArtifactMode {
		case "download":
			f, e = openArtifactFile(root, name)
		case "archive":
			f, e = w.archiveArtifact(ctx, root, name)
			if artifactName == "." {
				artifactName = "workspace.zip"
			} else {
				artifactName += ".zip"
			}
		default:
			e = errors.New("unsupported artifact transfer mode")
		}
		if e != nil {
			fail(e)
			return
		}
		defer func() {
			f.Close()
			if c.Control.ArtifactMode == "archive" {
				_ = os.Remove(f.Name())
			}
		}()
		meta, e := w.uploadArtifact(ctx, c, f)
		if e != nil {
			fail(e)
			return
		}
		_ = w.emit(c, "thread.artifact_ready", "", map[string]any{"id": meta.ID, "command_id": c.ID, "name": artifactName, "streamed": true, "size": meta.Size, "sha256": meta.SHA256})
		return
	}
	f, e := openArtifactFile(root, name)
	if e != nil {
		fail(e)
		return
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if e != nil || len(b) > 1<<20 {
		fail(errors.New("artifact exceeds inline size limit; use download mode"))
		return
	}
	_ = w.emit(c, "thread.artifact_ready", "", map[string]any{"id": c.Control.RequestID, "command_id": c.ID, "name": name, "data": b})
}
