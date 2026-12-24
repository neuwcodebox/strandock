package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestSlowAuthenticatedResponseReleasesCredentialCapacity(t *testing.T) {
	const admin, draft = "admin-token", "draft-token"
	h := &HTTP{
		cfg:             HTTPConfig{AdminToken: admin, DraftToken: draft, ClientToken: "client-token"},
		responseSlots:   map[string]chan struct{}{"admin": make(chan struct{}, 1), "draft": make(chan struct{}, 1)},
		responseTimeout: time.Second,
	}
	started := make(chan struct{})
	writeResult := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/slow" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		close(started)
		chunk := make([]byte, 64<<10)
		for i := 0; i < 1024; i++ {
			if _, err := w.Write(chunk); err != nil {
				writeResult <- err
				return
			}
		}
		writeResult <- nil
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.serveResponse(w, r, handler) }))
	defer srv.Close()
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetReadBuffer(1024)
	}
	if _, err := fmt.Fprintf(conn, "GET /slow HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer %s\r\n\r\n", draft); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow response did not start")
	}
	client := &http.Client{Timeout: 3 * time.Second}
	get := func(token string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/normal", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}
	if got := get(draft); got != 429 {
		t.Fatalf("same principal not bounded: %d", got)
	}
	if got := get(admin); got != 204 {
		t.Fatalf("draft saturation blocked admin: %d", got)
	}
	select {
	case err := <-writeResult:
		if err == nil {
			t.Fatal("slow socket did not enforce a write deadline")
		}
		if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
			t.Fatalf("unexpected write error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow response held credential capacity indefinitely")
	}
	// The handler releases its slot as it unwinds after the write error.
	deadline := time.Now().Add(time.Second)
	for get(draft) != 204 {
		if time.Now().After(deadline) {
			t.Fatal("credential capacity was not released")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReleaseDownloadLimitIsPerAuthenticatedWorker(t *testing.T) {
	c, ctx := newLimitedCore(t)
	first, second := registeredWorker(t, c, ctx, "first"), registeredWorker(t, c, ctx, "second")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "release.bin"), []byte("release"), 0600); err != nil {
		t.Fatal(err)
	}
	h := &HTTP{core: c, cfg: HTTPConfig{ReleaseDir: dir, AdminToken: "admin-token", ClientToken: "client-token", DraftToken: "draft-token"}, releaseSlots: make(chan struct{}, 4), releaseTimeout: time.Second, downloadActive: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/releases/{file}", h.releaseFile)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.serveResponse(w, r, mux) }))
	defer srv.Close()
	release1, ok := h.reserveDownload("worker:" + first.ID)
	if !ok {
		t.Fatal("first reservation failed")
	}
	defer release1()
	release2, ok := h.reserveDownload("worker:" + first.ID)
	if !ok {
		t.Fatal("second reservation failed")
	}
	defer release2()
	get := func(cred protocol.Credentials) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/releases/release.bin", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+cred.Token)
		req.Header.Set("X-Worker-ID", cred.ID)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(data)
	}
	if got, _ := get(first); got != 429 {
		t.Fatalf("first worker not limited: %d", got)
	}
	if got, body := get(second); got != 200 || body != "release" {
		t.Fatalf("unrelated worker blocked: %d %q", got, body)
	}
}

func TestLargeThreadEventPagesContinueFromLastReturnedCursor(t *testing.T) {
	c, ctx := newLimitedCore(t)
	th := protocol.Thread{ID: "thread", WorkerID: "worker", ExecutionID: "exec", State: "completed"}
	if err := c.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.Put("threads", th.ID, th); err != nil {
			return err
		}
		if err := tx.Put("executions", th.ExecutionID, protocol.Execution{ID: th.ExecutionID, ThreadID: th.ID, WorkerID: th.WorkerID, State: "completed"}); err != nil {
			return err
		}
		for i := 0; i < 4; i++ {
			// Three 2.8 MiB payloads do not fit in one 8 MiB page.
			payload := make([]byte, 2<<20)
			ev := protocol.NewEvent(th.WorkerID, th.ID, th.ExecutionID, "turn", "message.completed", map[string]any{"data": payload})
			if _, err := tx.Append(ev); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	first, err := c.read(ctx, th.ID, th.ExecutionID, 0, 100)
	if err != nil || len(first.Events) != 2 {
		t.Fatalf("first bounded page: %d %v", len(first.Events), err)
	}
	second, err := c.read(ctx, th.ID, th.ExecutionID, first.NextCursor, 100)
	if err != nil || len(second.Events) != 2 || second.Events[0].Cursor <= first.NextCursor {
		t.Fatalf("continuation: %d %v", len(second.Events), err)
	}
}

func TestWorkerWebSocketOutlivesOrdinaryHTTPWriteTimeout(t *testing.T) {
	c, ctx := newLimitedCore(t)
	cred := registeredWorker(t, c, ctx, "worker")
	h, err := NewHTTP(c, HTTPConfig{AdminToken: strings.Repeat("a", 32), ClientToken: strings.Repeat("b", 32), DraftToken: strings.Repeat("c", 32), PublicURL: "http://localhost:8080"}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.WriteTimeout = 100 * time.Millisecond
	srv.Start()
	defer srv.Close()
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(call, strings.Replace(srv.URL, "http://", "ws://", 1)+"/v1/worker/connect", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + cred.Token}, "X-Worker-ID": {cred.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	time.Sleep(200 * time.Millisecond)
	if err := wsjson.Write(call, conn, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID}}); err != nil {
		t.Fatal(err)
	}
	var reply protocol.Reply
	if err := wsjson.Read(call, conn, &reply); err != nil || reply.Protocol != protocol.Version {
		t.Fatalf("websocket inherited ordinary write timeout: %+v %v", reply, err)
	}
}
