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
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

type binaryPartial struct {
	binaryRecord
	Offset    int64
	UpdatedAt time.Time
}

type binaryUsage struct {
	used, remaining int64
	count           int
}

func retainedBinaryUsage(t *store.Tx) (binaryUsage, error) {
	var usage binaryUsage
	files, err := store.List[binaryRecord](t, "binary")
	if err != nil {
		return usage, err
	}
	for _, b := range files {
		usage.used += b.Size
		usage.count++
	}
	partials, err := store.List[binaryPartial](t, "binary_partials")
	if err != nil {
		return usage, err
	}
	for _, p := range partials {
		usage.used += p.Size
		usage.remaining += p.Size - p.Offset
		usage.count++
	}
	return usage, nil
}

func (s *binaryStore) checkCapacity(size int64, usage binaryUsage) error {
	var pending int64
	var count int
	for _, n := range s.uploading {
		// A chunked upload has a negative sentinel because its full
		// reservation is already represented by durable partial metadata.
		if n >= 0 {
			pending += n
			count++
		}
	}
	if size > binaryQuota-usage.used-pending || usage.count+count >= binaryCount {
		return problem("capacity", "binary transfer storage capacity exhausted")
	}
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return err
	}
	if free, err := transferFreeBytes(s.root); err == nil && uint64(size+usage.remaining+pending+(128<<20)) > free {
		return problem("capacity", "insufficient free storage for binary transfer")
	}
	return nil
}

func (s *binaryStore) partialFilename(key string) string {
	return filepath.Join(s.root, digest(key)+".partial")
}

func matchingBinary(prior, r binaryRecord) bool {
	// Once bound, an input upload has an assigned worker and execution;
	// the original uploader may still retry that same immutable file.
	return prior.BlobMetadata == r.BlobMetadata && (r.Kind == "input" || prior.WorkerID == r.WorkerID && prior.CommandID == r.CommandID)
}

type chunkRange struct{ start, end, total int64 }

func (r chunkRange) length() int64 { return r.end - r.start + 1 }

func parseChunkRange(value string, length int64) (chunkRange, error) {
	var r chunkRange
	n, e := fmt.Sscanf(value, "bytes %d-%d/%d", &r.start, &r.end, &r.total)
	if e != nil || n != 3 || value != fmt.Sprintf("bytes %d-%d/%d", r.start, r.end, r.total) ||
		r.start < 0 || r.end < r.start || r.total <= r.end || r.total > protocol.MaxTransferBytes ||
		r.length() != length || length <= 0 || length > protocol.MaxTransferChunkBytes {
		return r, problem("invalid", "invalid Content-Range or chunk length")
	}
	return r, nil
}

// A mismatched offset is distinct from a permanent metadata conflict. The
// requester may resume from the returned durable offset without guessing.
type uploadOffsetError struct{ progress protocol.UploadProgress }

func (e *uploadOffsetError) Error() string { return "chunk does not match durable upload offset" }

func (c *Core) putBinaryChunk(ctx context.Context, r binaryRecord, chunk chunkRange, body io.Reader, validate func(*store.Tx) error) (protocol.UploadProgress, error) {
	result := protocol.UploadProgress{BlobMetadata: r.BlobMetadata}
	if !protocol.ValidBlob(r.Size, r.SHA256) || !protocol.ValidTransferID(r.ID) || r.Size != chunk.total {
		return result, problem("invalid", "valid file ID, total size and SHA-256 required")
	}
	s := c.binary
	key := r.key()
	s.mu.Lock()
	if _, active := s.uploading[key]; active {
		s.mu.Unlock()
		return result, problem("rate_limit", "file transfer already in progress")
	}
	var partial binaryPartial
	var complete bool
	err := c.db.Update(ctx, func(t *store.Tx) error {
		if err := validate(t); err != nil {
			return err
		}
		var prior binaryRecord
		if err := t.Get("binary", key, &prior); err == nil {
			if !matchingBinary(prior, r) {
				return problem("conflict", "file ID already used with different content")
			}
			complete = true
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := t.Get("binary_partials", key, &partial); err == nil {
			if !matchingBinary(partial.binaryRecord, r) {
				return problem("conflict", "partial upload metadata mismatch")
			}
		} else if errors.Is(err, store.ErrNotFound) {
			if chunk.start != 0 {
				return &uploadOffsetError{progress: protocol.UploadProgress{BlobMetadata: r.BlobMetadata, OffsetMismatch: true}}
			}
			usage, err := retainedBinaryUsage(t)
			if err != nil {
				return err
			}
			if err = s.checkCapacity(r.Size, usage); err != nil {
				return err
			}
			partial = binaryPartial{binaryRecord: r, UpdatedAt: c.now()}
			if err = t.Put("binary_partials", key, partial); err != nil {
				return err
			}
		} else {
			return err
		}
		// Accept a full retransmission of an already committed chunk, or
		// exactly the next byte. Never write into the committed prefix.
		if chunk.start > partial.Offset || chunk.start < partial.Offset && chunk.end >= partial.Offset {
			return &uploadOffsetError{progress: protocol.UploadProgress{BlobMetadata: r.BlobMetadata, Offset: partial.Offset, OffsetMismatch: true}}
		}
		return nil
	})
	if err == nil && complete {
		info, e := os.Stat(s.filename(key))
		if e != nil || !info.Mode().IsRegular() || info.Size() != r.Size {
			err = problem("files_missing", "retained file content unavailable")
		}
		s.mu.Unlock()
		result.Offset, result.Complete = r.Size, true
		return result, err
	}
	if err == nil {
		s.uploading[key] = -1
	}
	s.mu.Unlock()
	if err != nil {
		return result, err
	}
	defer func() { s.mu.Lock(); delete(s.uploading, key); s.mu.Unlock() }()

	// A complete partial can survive a crash after final rename, or a lost
	// final HTTP response. Finish from the durable bytes instead of repeating
	// the entire upload.
	if partial.Offset == r.Size {
		return c.finalizeBinaryPartial(context.WithoutCancel(ctx), partial, validate)
	}
	filename := s.partialFilename(key)
	flags := os.O_RDWR
	if partial.Offset == 0 {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(filename, flags, 0600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, problem("files_missing", "partial file content unavailable")
		}
		return result, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < partial.Offset {
		return result, problem("files_missing", "partial file is shorter than its durable offset")
	}
	// A process may have died after a write but before its SQLite commit.
	// Only the committed prefix is authoritative.
	if info.Size() > partial.Offset {
		if err = f.Truncate(partial.Offset); err != nil {
			return result, err
		}
	}
	if chunk.start < partial.Offset {
		// A lost ACK can be replayed, but only with its exact bytes.
		oldHash, newHash := sha256.New(), sha256.New()
		if n, err := io.Copy(oldHash, io.NewSectionReader(f, chunk.start, chunk.length())); err != nil || n != chunk.length() {
			return result, problem("files_missing", "committed upload prefix unavailable")
		}
		n, err := io.Copy(newHash, io.LimitReader(body, chunk.length()+1))
		if err != nil {
			return result, problem("unavailable", "chunk transfer interrupted")
		}
		if n != chunk.length() || !same(hex.EncodeToString(oldHash.Sum(nil)), hex.EncodeToString(newHash.Sum(nil))) {
			return result, problem("conflict", "retransmitted chunk does not match committed bytes")
		}
	} else {
		if free, e := transferFreeBytes(s.root); e == nil && uint64(chunk.length()+(128<<20)) > free {
			return result, problem("capacity", "insufficient free storage for upload chunk")
		}
		if _, err = f.Seek(partial.Offset, io.SeekStart); err != nil {
			return result, err
		}
		fw := &binaryFileWriter{Writer: f}
		n, writeErr := io.Copy(fw, io.LimitReader(body, chunk.length()+1))
		if fw.err != nil || writeErr != nil || n != chunk.length() {
			// Keep the metadata offset unchanged. The next retry also
			// truncates uncommitted bytes if this repair is interrupted.
			_ = f.Truncate(partial.Offset)
			if fw.err != nil {
				return result, problem("capacity", "unable to write upload chunk")
			}
			return result, problem("unavailable", "chunk transfer interrupted")
		}
		if err = f.Sync(); err != nil {
			return result, err
		}
		// Sync the directory as well when publishing the first partial.
		if partial.Offset == 0 {
			if err = syncTransferDirectory(s.root); err != nil {
				return result, err
			}
		}
		partial.Offset += n
	}
	partial.UpdatedAt = c.now()
	if err = c.db.Update(ctx, func(t *store.Tx) error {
		if err := validate(t); err != nil {
			return err
		}
		return t.Put("binary_partials", key, partial)
	}); err != nil {
		return result, err
	}
	if err = f.Close(); err != nil {
		return result, err
	}
	if partial.Offset == r.Size {
		// Once all bytes are durable, complete even if the HTTP client
		// disconnects while the server checks the final checksum.
		return c.finalizeBinaryPartial(context.WithoutCancel(ctx), partial, validate)
	}
	result.Offset = partial.Offset
	return result, nil
}

func (c *Core) finalizeBinaryPartial(ctx context.Context, p binaryPartial, validate func(*store.Tx) error) (protocol.UploadProgress, error) {
	s := c.binary
	key := p.key()
	result := protocol.UploadProgress{BlobMetadata: p.BlobMetadata, Offset: p.Offset}
	filename := s.partialFilename(key)
	f, err := os.Open(filename)
	if errors.Is(err, os.ErrNotExist) {
		// Recover the final rename if the metadata transaction was interrupted.
		filename = s.filename(key)
		f, err = os.Open(filename)
	}
	if err != nil {
		return result, problem("files_missing", "completed partial upload unavailable")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, p.Size+1))
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return result, errors.Join(err, closeErr)
	}
	if n != p.Size || hex.EncodeToString(h.Sum(nil)) != p.SHA256 {
		// A bad final digest cannot be fixed by overwriting committed
		// chunks. Discard the upload so correct content can start again.
		if err = c.db.Update(ctx, func(t *store.Tx) error { return t.Delete("binary_partials", key) }); err != nil {
			return result, err
		}
		_ = os.Remove(s.partialFilename(key))
		_ = os.Remove(s.filename(key))
		return result, problem("invalid", "completed upload SHA-256 mismatch")
	}
	if filename != s.filename(key) {
		if err = os.Rename(filename, s.filename(key)); err != nil {
			return result, err
		}
	}
	if err = syncTransferDirectory(s.root); err != nil {
		return result, err
	}
	p.CreatedAt = c.now()
	err = c.db.Update(ctx, func(t *store.Tx) error {
		if err := validate(t); err != nil {
			return err
		}
		if err := t.Put("binary", key, p.binaryRecord); err != nil {
			return err
		}
		if p.Kind == "artifact" {
			if err := c.finishBinaryArtifact(t, p.binaryRecord); err != nil {
				return err
			}
		}
		return t.Delete("binary_partials", key)
	})
	if err != nil {
		return result, err
	}
	result.Complete = true
	return result, nil
}
