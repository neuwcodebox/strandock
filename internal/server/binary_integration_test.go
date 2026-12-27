package server_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"github.com/neuwcodebox/strandock/internal/server"
	"github.com/neuwcodebox/strandock/internal/store"
	"github.com/neuwcodebox/strandock/internal/transfer"
	"github.com/neuwcodebox/strandock/internal/worker"
)

func TestStreamedAttachmentAndArtifacts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	db, err := store.Open(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	core := server.NewCore(db)
	// Bind the public origin to the actual listener for review login.
	ts := httptest.NewUnstartedServer(nil)
	public := "http://" + ts.Listener.Addr().String()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, err := server.NewHTTP(core, server.HTTPConfig{AdminToken: admin, ClientToken: clientToken, DraftToken: draftToken, PublicURL: public}, logger)
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.ContentLength > protocol.MaxTransferChunkBytes {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		h.ServeHTTP(w, r)
	})
	ts.Start()
	defer ts.Close()
	raw := func(token, method, p string, b []byte, sum string, headers map[string]string) (int, []byte, http.Header) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+p, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if sum != "" {
			req.Header.Set("X-Content-SHA256", sum)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		result, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, result, resp.Header
	}
	input := bytes.Repeat([]byte{0, 1, 255, 2, 3, 4, 5}, 400000)
	digest := sha256.Sum256(input)
	sum := hex.EncodeToString(digest[:])
	if status, _, _ := raw(draftToken, "PUT", "/v1/uploads/input", input, sum, nil); status != 403 {
		t.Fatalf("draft upload accepted: %d", status)
	}
	if status, _, _ := raw(clientToken, "PUT", "/v1/uploads/input", input, strings.Repeat("0", 64), nil); status != 400 {
		t.Fatalf("bad checksum accepted: %d", status)
	}
	status, b, _ := raw(clientToken, "PUT", "/v1/uploads/input", input, sum, nil)
	if status != 200 {
		t.Fatalf("upload %d %s", status, b)
	}
	var meta protocol.BlobMetadata
	if err = json.Unmarshal(b, &meta); err != nil || meta.Size != int64(len(input)) || meta.SHA256 != sum {
		t.Fatalf("bad metadata %s", b)
	}
	if status, _, _ := raw(clientToken, "PUT", "/v1/uploads/input", input, sum, nil); status != 200 {
		t.Fatalf("idempotent upload: %d", status)
	}
	if status, _, _ := raw(clientToken, "PUT", "/v1/uploads/input", []byte("other"), strings.Repeat("0", 64), nil); status != 409 {
		t.Fatalf("upload overwrite: %d", status)
	}
	// The deployed reverse proxy may reject a large single request, but
	// the same bytes must pass through the bounded chunk protocol.
	large := bytes.Repeat([]byte{17, 31, 7, 19}, protocol.MaxTransferChunkBytes/4+8192)
	largeHash := sha256.Sum256(large)
	largeMeta := protocol.BlobMetadata{ID: "large", Size: int64(len(large)), SHA256: hex.EncodeToString(largeHash[:])}
	if status, _, _ := raw(clientToken, "PUT", "/v1/uploads/large", large, largeMeta.SHA256, nil); status != 413 {
		t.Fatalf("proxy did not reject oversized request: %d", status)
	}
	cl := transfer.Client()
	defer cl.CloseIdleConnections()
	if err := transfer.Upload(ctx, cl, bytes.NewReader(large), largeMeta, func(body io.Reader) (*http.Request, error) {
		req, e := http.NewRequestWithContext(ctx, http.MethodPut, ts.URL+"/v1/uploads/large", body)
		if e == nil {
			req.Header.Set("Authorization", "Bearer "+clientToken)
		}
		return req, e
	}, nil); err != nil {
		t.Fatal(err)
	}
	var code map[string]string
	if status := call(t, ctx, ts.URL, admin, "POST", "/v1/admin/codes", nil, &code); status != 200 {
		t.Fatal(status)
	}
	dir := t.TempDir()
	cfg := config.Defaults(dir)
	cfg.Server = ts.URL
	cfg.Name = "test-worker"
	cfg.Description = "binary fixture"
	cfg, err = worker.Register(ctx, cfg, code["code"])
	if err != nil {
		t.Fatal(err)
	}
	// Registered workers cannot download a file before it is assigned.
	if status, _, _ := raw(cfg.Token, "GET", "/v1/worker/uploads/input?execution_id=unknown", nil, "", map[string]string{"X-Worker-ID": cfg.ID}); status != 403 {
		t.Fatalf("unassigned download: %d", status)
	}
	wdb, err := store.Open(filepath.Join(dir, "worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- worker.New(cfg, wdb, map[string]provider.Engine{"codex": fake{}}, "test", logger).Run(wctx)
	}()
	defer func() { wcancel(); <-done; wdb.Close() }()
	until(t, ctx, func() bool {
		var ws []protocol.Worker
		return call(t, ctx, ts.URL, clientToken, "GET", "/v1/workers", nil, &ws) == 200 && len(ws) == 1 && ws[0].Online && ws[0].FileTransfer && len(ws[0].Providers) > 0 && ws[0].Providers[0].Ready
	})
	mc := mcp.NewClient(&mcp.Implementation{Name: "integration", Version: "1"}, nil)
	sess, err := mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{clientToken}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	start := protocol.Start{WorkerID: cfg.ID, Provider: "codex", Prompt: "binary attachment", RequestID: "binary-start", Files: []protocol.FileInput{{Path: "nested/input.bin", BlobID: meta.ID, Size: meta.Size, SHA256: meta.SHA256}, {Path: "nested/large.bin", BlobID: largeMeta.ID, Size: largeMeta.Size, SHA256: largeMeta.SHA256}, {Path: "small.txt", Data: []byte("inline")}}}
	wrong := start
	wrong.Files = append([]protocol.FileInput{}, start.Files...)
	wrong.Files[0].SHA256 = strings.Repeat("0", 64)
	if status := call(t, ctx, ts.URL, clientToken, "POST", "/v1/threads", wrong, nil); status != 400 {
		t.Fatalf("wrong upload reference: %d", status)
	}
	result, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "start_thread", Arguments: start})
	if err != nil || result.IsError {
		t.Fatalf("MCP start failed: %v %+v", err, result)
	}
	var ret server.StartResult
	if status := call(t, ctx, ts.URL, clientToken, "POST", "/v1/threads", start, &ret); status != 200 {
		t.Fatal(status)
	}
	until(t, ctx, func() bool {
		var v server.ThreadView
		return call(t, ctx, ts.URL, clientToken, "GET", "/v1/threads/"+ret.ThreadID, nil, &v) == 200 && v.Thread.State == "completed"
	})
	file, err := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, ret.ThreadID, "nested", "input.bin"))
	if err != nil || !bytes.Equal(file, input) {
		t.Fatalf("large attachment mismatch: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, ret.ThreadID, "nested", "large.bin")); err != nil || !bytes.Equal(got, large) {
		t.Fatalf("chunked input mismatch: %v", err)
	}
	if bytes, err := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, ret.ThreadID, "small.txt")); err != nil || string(bytes) != "inline" {
		t.Fatalf("legacy attachment mismatch: %v", err)
	}
	if status, _, _ := raw(cfg.Token, "GET", "/v1/worker/uploads/input?execution_id="+ret.ExecutionID, nil, "", map[string]string{"X-Worker-ID": cfg.ID}); status != 409 {
		t.Fatalf("terminal execution downloaded input: %d", status)
	}
	// A second unrelated Thread may not claim the same immutable upload.
	other := start
	other.RequestID = "other-start"
	if status := call(t, ctx, ts.URL, clientToken, "POST", "/v1/threads", other, nil); status != 409 {
		t.Fatalf("upload bound twice: %d", status)
	}
	// Request binary results through the official MCP tool, without embedding bytes.
	for _, ctl := range []protocol.Control{{ThreadID: ret.ThreadID, RequestID: "file-result", FilePath: "nested/large.bin", ArtifactMode: "download"}, {ThreadID: ret.ThreadID, RequestID: "folder-result", FilePath: "nested", ArtifactMode: "archive"}, {ThreadID: ret.ThreadID, RequestID: "workspace-result", FilePath: ".", ArtifactMode: "archive"}} {
		result, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "request_artifact", Arguments: ctl})
		if err != nil || result.IsError {
			t.Fatalf("artifact request failed: %+v %v", result, err)
		}
		var artevent protocol.Event
		until(t, ctx, func() bool {
			status := call(t, ctx, ts.URL, clientToken, "GET", "/v1/artifacts/"+ctl.RequestID, nil, &artevent)
			if artevent.Type == "thread.artifact_failed" {
				t.Fatalf("artifact failed: %s", artevent.Data)
			}
			return status == 200 && artevent.Type == "thread.artifact_ready"
		})
		var response struct {
			Streamed    bool
			Name        string
			Data        []byte
			Size        int64
			SHA256      string
			DownloadURL string `json:"download_url"`
		}
		if err := json.Unmarshal(artevent.Data, &response); err != nil || !response.Streamed || response.Data != nil || response.Size <= 0 || response.DownloadURL == "" {
			t.Fatalf("invalid artifact metadata: %s", artevent.Data)
		}
		result, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "read_artifact", Arguments: map[string]any{"id": ctl.RequestID}})
		if err != nil || result.IsError {
			t.Fatalf("artifact metadata MCP failed: %v", err)
		}
		mcpJSON, _ := json.Marshal(result.StructuredContent)
		if len(mcpJSON) > 8192 || !bytes.Contains(mcpJSON, []byte("/download/")) {
			t.Fatalf("MCP response contains bytes or lacks download link: %d bytes", len(mcpJSON))
		}
		if status, _, _ := raw(draftToken, "GET", "/v1/artifacts/"+ctl.RequestID+"/content", nil, "", nil); status != 403 {
			t.Fatalf("draft download allowed: %d", status)
		}
		status, b, headers := raw(clientToken, "GET", "/v1/artifacts/"+ctl.RequestID+"/content", nil, "", nil)
		if status != 200 || headers.Get("X-Content-SHA256") != response.SHA256 || int64(len(b)) != response.Size {
			t.Fatalf("binary result %d %d", status, len(b))
		}
		if ctl.ArtifactMode == "download" {
			if !bytes.Equal(b, large) {
				t.Fatal("artifact bytes mismatch")
			}
			status, part, _ := raw(clientToken, "GET", "/v1/artifacts/"+ctl.RequestID+"/content", nil, "", map[string]string{"Range": "bytes=1-5"})
			if status != 206 || !bytes.Equal(part, large[1:6]) {
				t.Fatalf("range download %d", status)
			}
		} else {
			zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
			if err != nil {
				t.Fatal(err)
			}
			var file *zip.File
			want := "input.bin"
			if ctl.FilePath == "." {
				want = "nested/input.bin"
			}
			for _, entry := range zr.File {
				if entry.Name == want {
					file = entry
				}
				if strings.HasPrefix(entry.Name, protocol.AttachmentStageDir) {
					t.Fatal("archive includes staging debris")
				}
			}
			if file == nil || ctl.FilePath != "." && len(zr.File) != 2 {
				t.Fatalf("unexpected archive files: %+v", zr.File)
			}
			f, err := file.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(f)
			f.Close()
			if err != nil || !bytes.Equal(data, input) {
				t.Fatal("archive content mismatch")
			}
		}
	}
	// Browser users get an authenticated download page rather than a leaked
	// bearer token or public file URL.
	status, page, _ := raw("", "GET", "/download/file-result?file=1", nil, "", nil)
	if status != 200 || !bytes.Contains(page, []byte("Sign in")) || bytes.Equal(page, large) {
		t.Fatalf("unauthenticated file download %d", status)
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	form := url.Values{"action": {"review"}, "token": {admin}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/download/file-result", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", public)
	resp, err := browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	page, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || !bytes.Contains(page, []byte("Download file")) {
		t.Fatalf("operator file page %d %s", resp.StatusCode, page)
	}
	resp, err = browser.Get(ts.URL + "/download/file-result?file=1")
	if err != nil {
		t.Fatal(err)
	}
	downloaded, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || !bytes.Equal(downloaded, large) {
		t.Fatalf("operator binary download: %d %v", resp.StatusCode, err)
	}
}
