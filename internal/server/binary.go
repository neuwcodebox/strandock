package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

const (
	binaryQuota     = 10 << 30
	binaryCount     = 4096
	uploadRetention = 24 * time.Hour
)

type binaryRecord struct {
	protocol.BlobMetadata
	Kind, WorkerID, ExecutionID, DraftID, CommandID string
	CreatedAt                                       time.Time
}

func (r binaryRecord) key() string { return r.Kind + ":" + r.ID }

// Binary bodies live in the same persistent volume as SQLite, but are never
// embedded in commands, events or SQLite journal entries. Metadata becomes
// visible only after the entire body has been verified and durably written.
type binaryStore struct {
	root      string
	mu        sync.Mutex
	uploading map[string]int64
	lastSweep time.Time
}

func newBinaryStore(db *store.DB) *binaryStore {
	return &binaryStore{root: filepath.Join(db.Directory(), "binary"), uploading: map[string]int64{}}
}

func (s *binaryStore) filename(key string) string {
	return filepath.Join(s.root, digest(key)+".blob")
}

func (c *Core) putBinary(ctx context.Context, r binaryRecord, body io.Reader, validate func(*store.Tx) error) (protocol.BlobMetadata, error) {
	if !protocol.ValidBlob(r.Size, r.SHA256) || !protocol.ValidTransferID(r.ID) {
		return protocol.BlobMetadata{}, problem("invalid", "valid file ID, size and SHA-256 required")
	}
	s := c.binary
	key := r.key()
	s.mu.Lock()
	if _, active := s.uploading[key]; active {
		s.mu.Unlock()
		return protocol.BlobMetadata{}, problem("rate_limit", "file transfer already in progress")
	}
	var prior binaryRecord
	var usage binaryUsage
	found := false
	err := c.db.Update(ctx, func(t *store.Tx) error {
		if err := validate(t); err != nil {
			return err
		}
		if err := t.Get("binary", key, &prior); err == nil {
			found = true
			if !matchingBinary(prior, r) {
				return problem("conflict", "file ID already used with different content")
			}
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var partial binaryPartial
		if err := t.Get("binary_partials", key, &partial); err == nil {
			return problem("conflict", "file has a partial upload; use chunked upload")
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var err error
		usage, err = retainedBinaryUsage(t)
		return err
	})
	if err == nil && found {
		info, statErr := os.Stat(s.filename(key))
		if statErr != nil || !info.Mode().IsRegular() || info.Size() != r.Size {
			err = problem("files_missing", "retained file content unavailable")
		}
		s.mu.Unlock()
		return r.BlobMetadata, err
	}
	if err == nil {
		err = s.checkCapacity(r.Size, usage)
		if err == nil {
			s.uploading[key] = r.Size
		}
	}
	s.mu.Unlock()
	if err != nil {
		return protocol.BlobMetadata{}, err
	}
	defer func() { s.mu.Lock(); delete(s.uploading, key); s.mu.Unlock() }()
	f, err := os.CreateTemp(s.root, digest(key)+"-*.part")
	if err != nil {
		return protocol.BlobMetadata{}, err
	}
	temp := f.Name()
	defer os.Remove(temp)
	hash := sha256.New()
	fw := &binaryFileWriter{Writer: f}
	n, copyErr := io.Copy(io.MultiWriter(fw, hash), io.LimitReader(body, r.Size+1))
	if fw.err != nil {
		_ = f.Close()
		return protocol.BlobMetadata{}, problem("capacity", "unable to write binary content to disk")
	}
	if copyErr != nil {
		_ = f.Close()
		return protocol.BlobMetadata{}, problem("unavailable", "file transfer interrupted")
	}
	if n != r.Size || hex.EncodeToString(hash.Sum(nil)) != r.SHA256 {
		_ = f.Close()
		return protocol.BlobMetadata{}, problem("invalid", "incomplete file or SHA-256 mismatch")
	}
	err = errors.Join(f.Sync(), f.Close())
	if err != nil {
		return protocol.BlobMetadata{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = os.Rename(temp, s.filename(key)); err != nil {
		return protocol.BlobMetadata{}, err
	}
	if err = syncTransferDirectory(s.root); err != nil {
		_ = os.Remove(s.filename(key))
		return protocol.BlobMetadata{}, err
	}
	// Recheck the authorization after transferring the data (the request
	// could have expired or its worker been revoked during a long upload).
	r.CreatedAt = c.now()
	err = c.db.Update(ctx, func(t *store.Tx) error {
		if err := validate(t); err != nil {
			return err
		}
		if err := t.Put("binary", key, r); err != nil {
			return err
		}
		if r.Kind == "artifact" {
			return c.finishBinaryArtifact(t, r)
		}
		return nil
	})
	if err != nil {
		_ = os.Remove(s.filename(key))
		return protocol.BlobMetadata{}, err
	}
	return r.BlobMetadata, nil
}

type binaryFileWriter struct {
	io.Writer
	err error
}

func (w *binaryFileWriter) Write(p []byte) (int, error) {
	n, e := w.Writer.Write(p)
	if e != nil {
		w.err = e
	}
	return n, e
}

// Publishing the binary and its ready event uses one DB transaction. If the
// worker restarts after the HTTP upload but before its WebSocket notification,
// the verified result is already readable and the replay simply acknowledges it.
func (c *Core) finishBinaryArtifact(t *store.Tx, b binaryRecord) error {
	var req artifactRequest
	if err := t.Get("artifact_requests", b.ID, &req); err != nil {
		return err
	}
	var w workerRecord
	if err := t.Get("workers", req.WorkerID, &w); err != nil {
		return err
	}
	event := protocol.NewEvent(req.WorkerID, req.ThreadID, req.ExecutionID, "", "thread.artifact_ready", artifactResponse{
		ID: b.ID, CommandID: req.CommandID, Name: binaryFileName(req.Path, req.Mode), Streamed: true, Size: b.Size, SHA256: b.SHA256,
	})
	var response protocol.Reply
	blocked, err := c.acceptWorkerEvents(t, req.WorkerID, []protocol.Event{event}, &w, &response)
	if err != nil {
		return err
	}
	if blocked {
		return problem("capacity", "artifact response storage capacity exhausted")
	}
	return t.Put("workers", req.WorkerID, w)
}

func bindAttachments(t *store.Tx, files []protocol.FileInput, worker, execution, draft string) error {
	for _, f := range files {
		if f.BlobID == "" {
			continue
		}
		var b binaryRecord
		if err := t.Get("binary", "input:"+f.BlobID, &b); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return problem("not_found", "uploaded attachment not found")
			}
			return err
		}
		if b.Size != f.Size || b.SHA256 != f.SHA256 {
			return problem("invalid", "uploaded attachment metadata mismatch")
		}
		if b.DraftID != "" && b.DraftID != draft || b.ExecutionID != "" && b.ExecutionID != execution || b.WorkerID != "" && b.WorkerID != worker {
			return problem("conflict", "uploaded attachment is already assigned")
		}
		b.WorkerID, b.ExecutionID, b.DraftID = worker, execution, draft
		if err := t.Put("binary", b.key(), b); err != nil {
			return err
		}
	}
	return nil
}

// Binary files are opened under the same lock as reclamation. Once open,
// an immutable descriptor is safe to stream without holding a DB transaction.
func (c *Core) openBinary(ctx context.Context, key string, verify func(*store.Tx, binaryRecord) error) (*os.File, binaryRecord, error) {
	s := c.binary
	s.mu.Lock()
	defer s.mu.Unlock()
	var r binaryRecord
	if err := c.db.Update(ctx, func(t *store.Tx) error {
		if err := t.Get("binary", key, &r); err != nil {
			return err
		}
		return verify(t, r)
	}); err != nil {
		return nil, r, err
	}
	f, err := os.Open(s.filename(key))
	if err != nil {
		return nil, r, problem("files_missing", "retained file content unavailable")
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != r.Size {
		_ = f.Close()
		return nil, r, problem("files_missing", "retained file content unavailable")
	}
	return f, r, nil
}

func (c *Core) reclaimBinary(ctx context.Context) error {
	s := c.binary
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lastSweep.IsZero() && c.now().Before(s.lastSweep.Add(time.Minute)) {
		return nil
	}
	keep := map[string]bool{}
	var remove []string
	err := c.db.Update(ctx, func(t *store.Tx) error {
		files, err := store.List[binaryRecord](t, "binary")
		if err != nil {
			return err
		}
		for _, f := range files {
			live := c.now().Before(f.CreatedAt.Add(uploadRetention))
			if f.Kind == "artifact" {
				var req artifactRequest
				err = t.Get("artifact_requests", f.ID, &req)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				live = err == nil && c.now().Before(req.CreatedAt.Add(requestRetention))
			} else if f.ExecutionID != "" {
				var ex protocol.Execution
				err = t.Get("executions", f.ExecutionID, &ex)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				live = live || err == nil && protocol.Active(ex.State)
			} else if f.DraftID != "" {
				var d Draft
				err = t.Get("drafts", f.DraftID, &d)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				live = live || err == nil && c.now().Before(d.Expires)
			}
			filename := s.filename(f.key())
			if live {
				keep[filepath.Base(filename)] = true
			} else {
				if err := t.Delete("binary", f.key()); err != nil {
					return err
				}
				remove = append(remove, filename)
			}
		}
		partials, err := store.List[binaryPartial](t, "binary_partials")
		if err != nil {
			return err
		}
		for _, p := range partials {
			_, active := s.uploading[p.key()]
			live := c.now().Before(p.UpdatedAt.Add(uploadRetention))
			if p.Kind == "artifact" {
				var req artifactRequest
				e := t.Get("artifact_requests", p.ID, &req)
				if e != nil && !errors.Is(e, store.ErrNotFound) {
					return e
				}
				live = live && e == nil && c.now().Before(req.CreatedAt.Add(requestRetention))
			}
			names := []string{s.partialFilename(p.key()), s.filename(p.key())}
			if active || live {
				// The final name may already exist if the process crashed
				// between the rename and its metadata transaction.
				for _, name := range names {
					keep[filepath.Base(name)] = true
				}
			} else {
				if err := t.Delete("binary_partials", p.key()); err != nil {
					return err
				}
				remove = append(remove, names...)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, filename := range remove {
		_ = os.Remove(filename)
	}
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, os.ErrNotExist) {
		s.lastSweep = c.now()
		return nil
	}
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for key := range s.uploading {
		active[digest(key)] = true
	}
	for _, entry := range entries {
		name := entry.Name()
		if keep[name] || entry.IsDir() || len(name) < 64 || active[name[:64]] {
			continue
		}
		// Only remove files owned by this binary store, including orphaned
		// temporary uploads after a crash. Never follow symlinks.
		if _, err := hex.DecodeString(name[:64]); err == nil && (strings.HasSuffix(name, ".blob") || strings.HasSuffix(name, ".part") || strings.HasSuffix(name, ".partial")) {
			_ = os.Remove(filepath.Join(s.root, name))
		}
	}
	s.lastSweep = c.now()
	return nil
}

func binaryFileName(path, mode string) string {
	if mode == "archive" {
		if path == "." {
			return "workspace.zip"
		}
		return path + ".zip"
	}
	return path
}

func (c *Core) verifyArtifactUpload(t *store.Tx, id, workerID, commandID, token string) error {
	var w workerRecord
	if e := t.Get("workers", workerID, &w); e != nil || w.Revoked || !same(w.TokenHash, digest(token)) {
		return problem("unauthorized", "worker credential invalid")
	}
	var req artifactRequest
	if err := t.Get("artifact_requests", id, &req); err != nil {
		return err
	}
	if req.WorkerID != workerID || req.CommandID != commandID || req.Mode == "" {
		return problem("forbidden", "artifact transfer does not match an issued request")
	}
	if !c.now().Before(req.CreatedAt.Add(requestRetention)) {
		return problem("expired", "artifact request expired")
	}
	var result protocol.Event
	if err := t.Get("artifacts", id, &result); err == nil {
		if result.Type != "thread.artifact_ready" {
			return problem("conflict", "artifact request already failed")
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("read artifact outcome: %w", err)
	}
	return nil
}
