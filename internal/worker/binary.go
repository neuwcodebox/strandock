package worker

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/transfer"
)

func (w *Worker) binaryRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	r, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(w.cfg.Server, "/")+path, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+w.cfg.Token)
	r.Header.Set("X-Worker-ID", w.cfg.ID)
	return r, nil
}

// Stream an uploaded attachment into staging; only an exact, fully verified
// file becomes visible under its requested workspace name. Pre-start replay
// verifies existing files rather than replacing unrelated content.
func (w *Worker) downloadAttachment(ctx context.Context, root *os.Root, cmd protocol.Command, f protocol.FileInput, replay bool) error {
	name := filepath.FromSlash(f.Path)
	if st, err := root.Lstat(name); err == nil {
		if !replay || !st.Mode().IsRegular() || st.Size() != f.Size {
			return errors.New("existing streamed attachment conflicts")
		}
		existing, err := root.Open(name)
		if err != nil {
			return err
		}
		actual, err := existing.Stat()
		if err != nil || !os.SameFile(st, actual) {
			existing.Close()
			return errors.New("attachment changed during staging")
		}
		n, sum, err := transfer.Hash(ctx, existing)
		closeErr := existing.Close()
		if err != nil || closeErr != nil || n != f.Size || sum != f.SHA256 {
			return errors.New("existing streamed attachment does not match uploaded content")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := root.MkdirAll(attachmentStageDir, 0700); err != nil {
		return err
	}
	temp := filepath.Join(attachmentStageDir, protocol.ID())
	defer root.Remove(temp)
	dst, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dst.Close()
	endpoint := "/v1/worker/uploads/" + url.PathEscape(f.BlobID) + "?execution_id=" + url.QueryEscape(cmd.ExecutionID)
	client := transfer.Client()
	defer client.CloseIdleConnections()
	if err := transfer.Download(ctx, client, dst, protocol.BlobMetadata{ID: f.BlobID, Size: f.Size, SHA256: f.SHA256},
		func() (*http.Request, error) { return w.binaryRequest(ctx, http.MethodGet, endpoint, nil) },
		func() {
			_ = w.emit(cmd, "thread.execution.warning", "", map[string]string{"reason": "attachment transfer interrupted; retrying"})
		}); err != nil {
		return err
	}
	if err = errors.Join(dst.Sync(), dst.Close()); err != nil {
		return err
	}
	// Link performs an atomic create without overwriting any existing path.
	// Both names are on the owned workspace filesystem.
	return root.Link(temp, name)
}

func (w *Worker) spoolDirectory() string { return filepath.Join(w.db.Directory(), "artifact-spool") }

func safeArtifactEntry(root *os.Root, name string) (os.FileInfo, error) {
	parts := strings.Split(filepath.ToSlash(name), "/")
	for i := range parts {
		p := filepath.FromSlash(strings.Join(parts[:i+1], "/"))
		st, err := root.Lstat(p)
		if err != nil {
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 || i < len(parts)-1 && !st.IsDir() {
			return nil, errors.New("artifact path traverses a link or non-directory")
		}
		if i == len(parts)-1 {
			return st, nil
		}
	}
	return nil, errors.New("invalid artifact path")
}

func openArtifactFile(root *os.Root, name string) (*os.File, error) {
	st, err := safeArtifactEntry(root, name)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("artifact must be a regular file")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !actual.Mode().IsRegular() || !os.SameFile(st, actual) {
		f.Close()
		return nil, errors.New("artifact changed during opening")
	}
	return f, nil
}

type boundedBinaryWriter struct {
	w    io.Writer
	left int64
}

func (w *boundedBinaryWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.left {
		return 0, errors.New("ZIP archive exceeds binary transfer size limit")
	}
	n, err := w.w.Write(p)
	w.left -= int64(n)
	return n, err
}

// Export a requested directory without following links, junctions or special
// files. ZIP paths are relative to the selected directory, and the archive is
// complete and bounded before it can be published.
func (w *Worker) archiveArtifact(ctx context.Context, root *os.Root, name string) (*os.File, error) {
	st, err := safeArtifactEntry(root, name)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, errors.New("archive mode requires a directory")
	}
	if err = os.MkdirAll(w.spoolDirectory(), 0700); err != nil {
		return nil, err
	}
	out, err := os.CreateTemp(w.spoolDirectory(), "archive-*.zip")
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			out.Close()
			os.Remove(out.Name())
		}
	}()
	limited := &boundedBinaryWriter{w: out, left: protocol.MaxTransferBytes}
	zw := zip.NewWriter(limited)
	base := filepath.ToSlash(name)
	var rawBytes int64
	var entries int
	walkErr := fs.WalkDir(root.FS(), base, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == base {
			return nil
		}
		entries++
		if entries > 100000 {
			return errors.New("archive contains too many filesystem entries")
		}
		rel := strings.TrimPrefix(p, base+"/")
		if !safeName(rel) {
			return errors.New("unsafe archive entry")
		}
		info, err := safeArtifactEntry(root, filepath.FromSlash(p))
		if err != nil {
			return err
		}
		if info.IsDir() {
			_, err := zw.Create(rel + "/")
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("archive contains a link or special file")
		}
		if info.Size() > protocol.MaxTransferBytes-rawBytes {
			return errors.New("archive source exceeds binary transfer size limit")
		}
		rawBytes += info.Size()
		if free, err := availableDisk(w.spoolDirectory()); err == nil && free.Bytes < uint64(minFreeDisk+info.Size()) {
			return errors.New("insufficient disk space for archive export")
		}
		f, err := openArtifactFile(root, filepath.FromSlash(p))
		if err != nil {
			return err
		}
		defer f.Close()
		header := &zip.FileHeader{Name: rel, Method: zip.Deflate}
		header.SetMode(0600)
		compressed, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		n, err := io.Copy(compressed, io.LimitReader(transfer.Reader(ctx, f), info.Size()+1))
		actual, statErr := f.Stat()
		if err != nil {
			return err
		}
		if statErr != nil || n != info.Size() || !os.SameFile(info, actual) || actual.Size() != info.Size() || !actual.ModTime().Equal(info.ModTime()) {
			return errors.New("archive source changed during export")
		}
		return nil
	})
	err = errors.Join(walkErr, zw.Close(), out.Sync())
	if err != nil {
		return nil, err
	}
	keep = true
	return out, nil
}

func (w *Worker) uploadArtifact(ctx context.Context, cmd protocol.Command, f *os.File) (protocol.BlobMetadata, error) {
	n, sum, err := transfer.Hash(ctx, f)
	if err != nil {
		return protocol.BlobMetadata{}, err
	}
	meta := protocol.BlobMetadata{ID: cmd.Control.RequestID, Size: n, SHA256: sum}
	cl := transfer.Client()
	defer cl.CloseIdleConnections()
	err = transfer.Upload(ctx, cl, f, meta, func(body io.Reader) (*http.Request, error) {
		req, err := w.binaryRequest(ctx, http.MethodPut, "/v1/worker/artifacts/"+url.PathEscape(meta.ID), body)
		if err == nil {
			req.Header.Set("X-Command-ID", cmd.ID)
		}
		return req, err
	}, func() {
		_ = w.emit(cmd, "thread.execution.warning", "", map[string]string{"reason": "artifact transfer interrupted; retrying"})
	})
	return meta, err
}
