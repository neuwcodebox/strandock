package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestStreamedAttachmentResumesInterruptedDownload(t *testing.T) {
	data := bytes.Repeat([]byte{1, 2, 3, 4}, 10000)
	hash := sha256.Sum256(data)
	sum := hex.EncodeToString(hash[:])
	n := len(data) / 2
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-SHA256", sum)
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.WriteHeader(200)
			w.Write(data[:n])
			// The body is deliberately shorter than Content-Length:
			// net/http closes this response, and the next request must resume.
			return
		}
		if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", n) {
			t.Errorf("unexpected resumed range %s", r.Header.Get("Range"))
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)-n))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n, len(data)-1, len(data)))
		w.WriteHeader(206)
		w.Write(data[n:])
	}))
	defer srv.Close()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Defaults(dir)
	cfg.Server = srv.URL
	cfg.ID = "worker"
	cfg.Token = "token"
	w := New(cfg, db, nil, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f := protocol.FileInput{Path: "input.bin", BlobID: "input", Size: int64(len(data)), SHA256: sum}
	cmd := protocol.Command{Thread: protocol.Thread{ID: "thread"}, ExecutionID: "execution"}
	if err = w.downloadAttachment(ctx, root, cmd, f, false); err != nil {
		t.Fatal(err)
	}
	got, err := root.ReadFile("input.bin")
	if err != nil || !bytes.Equal(got, data) || attempts.Load() != 2 {
		t.Fatalf("resumed transfer mismatch: %v attempts=%d", err, attempts.Load())
	}
	if err = w.downloadAttachment(ctx, root, cmd, f, true); err != nil || attempts.Load() != 2 {
		t.Fatal("matching replay did not reuse verified file", err)
	}
	f.SHA256 = hex.EncodeToString(make([]byte, 32))
	if err = w.downloadAttachment(ctx, root, cmd, f, true); err == nil {
		t.Fatal("conflicting staged file accepted")
	}
}

func TestArchiveRejectsSymbolicLinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("not in workspace"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "folder", "link")); err != nil {
		t.Skip("symlink unavailable")
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := New(config.Defaults(dir), db, nil, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if f, err := w.archiveArtifact(context.Background(), root, "folder"); err == nil {
		f.Close()
		t.Fatal("archive followed a link")
	}
}

func TestArtifactUploadRetriesLostResponse(t *testing.T) {
	data := []byte("immutable file")
	hash := sha256.Sum256(data)
	sum := hex.EncodeToString(hash[:])
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, data) || r.Header.Get("X-Content-SHA256") != sum || r.Header.Get("X-Command-ID") != "command" {
			t.Errorf("upload changed on retry: %v", err)
		}
		if requests.Add(1) == 1 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		fmt.Fprintf(w, `{"blob_id":"artifact","size":%d,"sha256":"%s"}`, len(data), sum)
	}))
	defer srv.Close()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Defaults(dir)
	cfg.Server = srv.URL
	cfg.ID = "worker"
	cfg.Token = "token"
	w := New(cfg, db, nil, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	meta, err := w.uploadArtifact(ctx, protocol.Command{ID: "command", Thread: protocol.Thread{ID: "thread"}, Control: protocol.Control{RequestID: "artifact"}}, f)
	if err != nil || meta.SHA256 != sum || requests.Load() != 2 {
		t.Fatalf("lost response retry failed: %+v %v attempts=%d", meta, err, requests.Load())
	}
}

func TestStalledBinaryTransferDoesNotBlockOtherWorkspaces(t *testing.T) {
	for _, kind := range []string{"attachment", "artifact"} {
		t.Run(kind, func(t *testing.T) {
			data := []byte("binary fixture")
			digest := sha256.Sum256(data)
			sum := hex.EncodeToString(digest[:])
			entered, release := make(chan struct{}), make(chan struct{})
			var released atomic.Bool
			unblock := func() {
				if released.CompareAndSwap(false, true) {
					close(release)
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				<-release
				if kind == "attachment" {
					w.Header().Set("X-Content-SHA256", sum)
					w.Header().Set("Content-Length", fmt.Sprint(len(data)))
					w.Write(data)
				} else {
					bytesReceived, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(bytesReceived, data) {
						t.Errorf("artifact body mismatch: %v", err)
					}
					fmt.Fprintf(w, `{"blob_id":"artifact","size":%d,"sha256":"%s"}`, len(data), sum)
				}
			}))
			defer srv.Close()
			defer unblock()
			dir := t.TempDir()
			db, err := store.Open(filepath.Join(dir, "worker.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			cfg := config.Defaults(dir)
			cfg.Server = srv.URL
			cfg.ID = "worker"
			cfg.Token = "token"
			if err = os.MkdirAll(cfg.WorkspaceRoot, 0700); err != nil {
				t.Fatal(err)
			}
			w := New(cfg, db, nil, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			th := protocol.Thread{ID: protocol.ShortID(), ExecutionID: "execution", State: "queued", FilesAvailable: true}
			cmd := protocol.Command{ID: "command", Thread: th, ExecutionID: th.ExecutionID, Kind: "start"}
			loc, err := w.space(ctx, cmd)
			if err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			if kind == "attachment" {
				cmd.Files = []protocol.FileInput{{Path: "input", BlobID: "input", Size: int64(len(data)), SHA256: sum}}
				go func() { result <- w.stageAttachments(ctx, cmd, false) }()
			} else {
				if err := os.WriteFile(filepath.Join(loc.Path, "output"), data, 0600); err != nil {
					t.Fatal(err)
				}
				cmd.Kind = "artifact"
				cmd.Control = protocol.Control{RequestID: "artifact", FilePath: "output", ArtifactMode: "download"}
				loc.Thread.State = "completed"
				if err := db.Update(ctx, func(tx *store.Tx) error { return tx.Put("local_threads", th.ID, loc) }); err != nil {
					t.Fatal(err)
				}
				w.mu.Lock()
				w.controls[th.ID] = true
				w.mu.Unlock()
				go func() { w.artifact(ctx, cmd); result <- nil }()
			}
			select {
			case <-entered:
			case e := <-result:
				t.Fatalf("transfer exited before stall: %v", e)
			case <-ctx.Done():
				t.Fatal("transfer not started")
			}
			other := protocol.Thread{ID: protocol.ShortID(), State: "queued", ExecutionID: "other"}
			unrelated := make(chan error, 1)
			go func() {
				_, e := w.space(ctx, protocol.Command{Thread: other, ExecutionID: other.ExecutionID, Kind: "start"})
				unrelated <- e
			}()
			select {
			case e := <-unrelated:
				if e != nil {
					t.Fatalf("unrelated workspace blocked: %v", e)
				}
			case <-ctx.Done():
				t.Fatal("unrelated workspace waited for stalled binary transfer")
			}
			unblock()
			select {
			case e := <-result:
				if e != nil {
					t.Fatal(e)
				}
			case <-ctx.Done():
				t.Fatal("transfer did not complete after release")
			}
		})
	}
}
