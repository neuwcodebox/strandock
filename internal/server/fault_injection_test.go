package server_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"github.com/neuwcodebox/strandock/internal/server"
	"github.com/neuwcodebox/strandock/internal/store"
	"github.com/neuwcodebox/strandock/internal/worker"
)

// The fixture performs one visible committed effect, independently of its
// transport. Real server/worker WebSockets and SQLite journals are exercised.
type gatedEngine struct {
	started, release, finished chan struct{}
	calls                      atomic.Int32
}

func (g *gatedEngine) Probe(ctx context.Context) protocol.Provider    { return (fake{}).Probe(ctx) }
func (g *gatedEngine) Open(context.Context) (provider.Session, error) { return &gatedSession{g}, nil }

type gatedSession struct{ g *gatedEngine }

func (s *gatedSession) Close() error { return nil }
func (s *gatedSession) Control(context.Context, protocol.Command) error {
	return fmt.Errorf("unexpected control")
}
func (s *gatedSession) InterruptExecution(context.Context, protocol.Command, func() error) error {
	return fmt.Errorf("unexpected interrupt")
}
func (s *gatedSession) Run(ctx context.Context, r provider.Run, emit provider.Emit) error {
	if s.g.calls.Add(1) != 1 {
		return fmt.Errorf("execution started more than once")
	}
	if err := emit("thread.execution.started", "", map[string]string{"native_id": "fake-native"}); err != nil {
		return err
	}
	if err := emit("turn.started", "fake-turn", nil); err != nil {
		return err
	}
	close(s.g.started)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.g.release:
	}
	f, err := os.OpenFile(filepath.Join(r.Dir, "effect"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString("exactly once")
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = emit("thread.execution.completed", "fake-turn", map[string]string{"result": "committed once"}); err != nil {
		return err
	}
	close(s.g.finished)
	return nil
}

// Drop a command response before Worker receipt and a final acknowledgement
// after Server persistence. Both are actual connection failures, not mocks of
// the database acknowledgement logic.
type faultProxy struct {
	upstream       atomic.Value // string URL
	commandDropped atomic.Bool
	eventDropped   atomic.Bool
	eventRetried   chan struct{}
}

func (p *faultProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	base := p.upstream.Load().(string)
	if base == "" {
		http.Error(w, "server restarting", http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	upstream, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+r.URL.Path, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {r.Header.Get("Authorization")}, "X-Worker-ID": {r.Header.Get("X-Worker-ID")}}})
	if err != nil {
		http.Error(w, "server unavailable", http.StatusBadGateway)
		return
	}
	defer upstream.CloseNow()
	upstream.SetReadLimit(protocol.MaxMessage)
	downstream, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer downstream.CloseNow()
	downstream.SetReadLimit(protocol.MaxMessage)
	for {
		var poll protocol.Poll
		if wsjson.Read(ctx, downstream, &poll) != nil || wsjson.Write(ctx, upstream, poll) != nil {
			return
		}
		var reply protocol.Reply
		if wsjson.Read(ctx, upstream, &reply) != nil {
			return
		}
		if len(reply.Commands) > 0 && p.commandDropped.CompareAndSwap(false, true) {
			return
		}
		for _, ev := range poll.Events {
			if ev.Type != "thread.execution.completed" || !slices.Contains(reply.EventAcks, ev.ID) {
				continue
			}
			if p.eventDropped.CompareAndSwap(false, true) {
				return
			}
			// The exact committed event was sent again and acknowledged.
			select {
			case p.eventRetried <- struct{}{}:
			default:
			}
		}
		if wsjson.Write(ctx, downstream, reply) != nil {
			return
		}
	}
}

func awaitFixture(t *testing.T, ctx context.Context, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestExecutionSurvivesServerRestartAndLostAcknowledgements(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "server.sqlite")
	startServer := func() (*store.DB, *httptest.Server, context.CancelFunc) {
		db, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		sctx, stop := context.WithCancel(ctx)
		h, err := server.NewHTTP(server.NewCore(db), server.HTTPConfig{Context: sctx, AdminToken: admin, ClientToken: clientToken, DraftToken: draftToken, PublicURL: "http://localhost:8080"}, logger)
		if err != nil {
			t.Fatal(err)
		}
		return db, httptest.NewServer(h), stop
	}
	db, first, stopFirst := startServer()
	defer db.Close()
	defer first.Close()
	defer stopFirst()
	var reg map[string]string
	if status := call(t, ctx, first.URL, admin, "POST", "/v1/admin/codes", nil, &reg); status != 200 {
		t.Fatal(status)
	}
	dir := t.TempDir()
	cfg := config.Defaults(dir)
	cfg.Server = first.URL
	cfg.Name = "fault-worker"
	cfg.Description = "isolated fault injection"
	cfg, err := worker.Register(ctx, cfg, reg["code"])
	if err != nil {
		t.Fatal(err)
	}
	proxy := &faultProxy{eventRetried: make(chan struct{}, 1)}
	proxy.upstream.Store(first.URL)
	bridge := httptest.NewServer(proxy)
	defer bridge.Close()
	cfg.Server = bridge.URL
	wdb, err := store.Open(filepath.Join(dir, "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	wctx, stopWorker := context.WithCancel(ctx)
	g := &gatedEngine{started: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- worker.New(cfg, wdb, map[string]provider.Engine{"codex": g}, "test", logger).Run(wctx) }()
	defer func() { stopWorker(); <-done; wdb.Close() }()
	until(t, ctx, func() bool {
		var w []protocol.Worker
		return call(t, ctx, first.URL, clientToken, "GET", "/v1/workers", nil, &w) == 200 && len(w) == 1 && w[0].Online && len(w[0].Providers) > 0
	})
	x := protocol.Start{WorkerID: cfg.ID, Provider: "codex", Prompt: "commit once", RequestID: "fault-injection"}
	var accepted server.StartResult
	if status := call(t, ctx, first.URL, clientToken, "POST", "/v1/threads", x, &accepted); status != 200 {
		t.Fatal(status)
	}
	awaitFixture(t, ctx, g.started)
	if !proxy.commandDropped.Load() {
		t.Fatal("command acknowledgement fault not exercised")
	}
	// Wait for the server to have observed the running execution before
	// stopping it, and keep the actual worker process alive during restart.
	until(t, ctx, func() bool {
		var v server.ThreadView
		return call(t, ctx, first.URL, clientToken, "GET", "/v1/threads/"+accepted.ThreadID, nil, &v) == 200 && v.Thread.State == "running"
	})
	proxy.upstream.Store("")
	stopFirst()
	first.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	close(g.release)
	awaitFixture(t, ctx, g.finished)
	db2, second, stopSecond := startServer()
	defer db2.Close()
	defer second.Close()
	defer stopSecond()
	proxy.upstream.Store(second.URL)
	awaitFixture(t, ctx, proxy.eventRetried)
	if !proxy.eventDropped.Load() {
		t.Fatal("final event acknowledgement fault not exercised")
	}
	var v server.ThreadView
	if status := call(t, ctx, second.URL, clientToken, "GET", "/v1/threads/"+accepted.ThreadID, nil, &v); status != 200 {
		t.Fatal(status)
	}
	if v.Thread.State != "completed" || v.Thread.Result != "committed once" {
		t.Fatalf("lost execution result: %+v", v.Thread)
	}
	count := 0
	for _, ev := range v.Events {
		if ev.Type == "thread.execution.completed" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("server recorded %d terminal events", count)
	}
	var retry server.StartResult
	if status := call(t, ctx, second.URL, clientToken, "POST", "/v1/threads", x, &retry); status != 200 || retry.ThreadID != accepted.ThreadID || retry.ExecutionID != accepted.ExecutionID {
		t.Fatalf("request dedupe after restart: %d %+v", status, retry)
	}
	if b, err := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, accepted.ThreadID, "effect")); err != nil || string(b) != "exactly once" || g.calls.Load() != 1 {
		t.Fatalf("duplicate or missing worker effect: %q %v calls=%d", b, err, g.calls.Load())
	}
}
