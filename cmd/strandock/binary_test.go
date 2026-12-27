package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

func TestCLIStreamedFileTransfer(t *testing.T) {
	data := bytes.Repeat([]byte{0, 1, 2, 3}, 600000)
	hash := sha256.Sum256(data)
	sum := hex.EncodeToString(hash[:])
	dir := t.TempDir()
	local := filepath.Join(dir, "large.bin")
	if err := os.WriteFile(local, data, 0600); err != nil {
		t.Fatal(err)
	}
	var uploaded atomic.Value
	uploaded.Store("")
	var badDownload, uploadLost, downloadTruncated atomic.Bool
	uploadLost.Store(true)
	downloadTruncated.Store(true)
	withAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/uploads/"):
			actual, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(actual, data) || r.ContentLength != int64(len(data)) || r.Header.Get("X-Content-SHA256") != sum {
				t.Errorf("invalid upload %v", err)
			}
			id := strings.TrimPrefix(r.URL.Path, "/v1/uploads/")
			if old := uploaded.Load().(string); old != "" && old != id {
				t.Error("repeated request changed upload ID")
			}
			uploaded.Store(id)
			if uploadLost.Swap(false) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				conn.Close()
				return
			}
			json.NewEncoder(w).Encode(protocol.BlobMetadata{ID: id, Size: int64(len(data)), SHA256: sum})
		case r.URL.Path == "/v1/threads":
			var start protocol.Start
			if err := json.NewDecoder(r.Body).Decode(&start); err != nil || len(start.Files) != 1 || start.Files[0].Path != "nested/data.bin" || start.Files[0].BlobID != uploaded.Load().(string) || start.Files[0].Size != int64(len(data)) || start.Files[0].Data != nil || start.Files[0].SHA256 != sum {
				t.Errorf("invalid attachment reference %+v", start.Files)
			}
			io.WriteString(w, `{"thread_id":"thread","execution_id":"run","state":"queued"}`)
		case r.URL.Path == "/v1/threads/thread/artifact":
			var ctl protocol.Control
			if err := json.NewDecoder(r.Body).Decode(&ctl); err != nil || ctl.ArtifactMode != "archive" || ctl.FilePath != "nested" {
				t.Errorf("invalid archive request %+v", ctl)
			}
			io.WriteString(w, `{"accepted":true}`)
		case r.URL.Path == "/v1/artifacts/artifact":
			fmt.Fprintf(w, `{"type":"thread.artifact_ready","data":{"name":"large.bin","streamed":true,"size":%d,"sha256":"%s","download_url":"https://example.com/download/artifact"}}`, len(data), sum)
		case r.URL.Path == "/v1/artifacts/artifact/content":
			w.Header().Set("X-Content-SHA256", sum)
			if !badDownload.Load() && downloadTruncated.Swap(false) {
				w.Header().Set("Content-Length", fmt.Sprint(len(data)))
				w.Write(data[:len(data)/2])
				return
			}
			if r.Header.Get("Range") != "" {
				n := len(data) / 2
				if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", n) {
					t.Errorf("unexpected range: %s", r.Header.Get("Range"))
				}
				w.Header().Set("Content-Length", fmt.Sprint(len(data)-n))
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n, len(data)-1, len(data)))
				w.WriteHeader(206)
				w.Write(data[n:])
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			if badDownload.Load() {
				w.Write(bytes.Repeat([]byte{1}, len(data)))
			} else {
				w.Write(data)
			}
		default:
			t.Errorf("unexpected API route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	for i := 0; i < 2; i++ {
		if out, _, err := captureRun(t, "thread", "start", "--worker", "worker", "--prompt", "work", "--request-id", "same-start", "--attach", "nested/data.bin="+local); err != nil || !strings.Contains(out, "thread") {
			t.Fatalf("upload start: %s %v", out, err)
		}
	}
	if _, _, err := captureRun(t, "thread", "request-file", "--id", "thread", "--file", "nested", "--archive"); err != nil {
		t.Fatal(err)
	}
	if out, _, err := captureRun(t, "thread", "read-file", "--id", "artifact"); err != nil || !strings.Contains(out, "Download:") {
		t.Fatalf("metadata: %s %v", out, err)
	}
	dest := filepath.Join(dir, "download.bin")
	badDownload.Store(true)
	if _, _, err := captureRun(t, "thread", "read-file", "--id", "artifact", "--output", dest); err == nil {
		t.Fatal("bad checksum accepted")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("unverified download published")
	}
	badDownload.Store(false)
	if _, _, err := captureRun(t, "thread", "read-file", "--id", "artifact", "--output", dest); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(content, data) {
		t.Fatal("download byte mismatch")
	}
	if _, _, err := captureRun(t, "thread", "read-file", "--id", "artifact", "--output", dest); err == nil {
		t.Fatal("existing file overwritten")
	}
}
