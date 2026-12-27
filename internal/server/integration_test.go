package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"github.com/neuwcodebox/strandock/internal/server"
	"github.com/neuwcodebox/strandock/internal/store"
	"github.com/neuwcodebox/strandock/internal/worker"
)

const admin = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const clientToken = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const draftToken = "cccccccccccccccccccccccccccccccccccccccc"

type fake struct{}

func (fake) Probe(context.Context) protocol.Provider {
	return protocol.Provider{Name: "codex", Ready: true, DefaultModel: "example", Models: []protocol.Model{{ID: "example", Efforts: []string{"medium", "high"}}}, Capabilities: []string{"resume", "questions"}}
}
func (fake) Open(context.Context) (provider.Session, error) {
	return &fakeSession{answers: make(chan struct{}, 1)}, nil
}

type fakeSession struct {
	answers chan struct{}
	once    sync.Once
}

func (f *fakeSession) Close() error { return nil }
func (f *fakeSession) Control(_ context.Context, c protocol.Command) error {
	if c.Kind == "answer" {
		f.once.Do(func() { f.answers <- struct{}{} })
	}
	return nil
}
func (f *fakeSession) Run(ctx context.Context, r provider.Run, emit provider.Emit) error {
	native := r.Thread.NativeID
	if native == "" {
		native = "fake-" + r.Thread.ID
	}
	if e := emit("thread.execution.started", "", map[string]string{"native_id": native, "model": "example", "effort": "medium"}); e != nil {
		return e
	}
	if e := emit("turn.started", "turn-"+r.Thread.ExecutionID, nil); e != nil {
		return e
	}
	path := filepath.Join(r.Dir, "result.txt")
	if strings.Contains(r.Prompt, "question") {
		if err := emit("message.completed", "turn-"+r.Thread.ExecutionID, map[string]string{"text": "Ready to continue the test"}); err != nil {
			return err
		}
		q := protocol.Question{ID: "question1", Kind: "question", TurnID: "turn-" + r.Thread.ExecutionID, Method: "test", Params: json.RawMessage(`{"question":"Continue?"}`)}
		if e := emit("thread.input_required", q.TurnID, map[string]any{"question": q}); e != nil {
			return e
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.answers:
		}
		if e := emit("thread.request_resolved", q.TurnID, map[string]string{"question_id": q.ID}); e != nil {
			return e
		}
	}
	b, _ := os.ReadFile(path)
	if e := os.WriteFile(path, append(b, []byte(r.Prompt+"\n")...), 0600); e != nil {
		return e
	}
	return emit("thread.execution.completed", "turn-"+r.Thread.ExecutionID, map[string]string{"result": "verified file written"})
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}
func call(t *testing.T, ctx context.Context, u, token, method, path string, v, out any) int {
	t.Helper()
	b, _ := json.Marshal(v)
	req, e := http.NewRequestWithContext(ctx, method, u+path, strings.NewReader(string(b)))
	if e != nil {
		t.Fatal(e)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	body, e := io.ReadAll(resp.Body)
	if e != nil {
		t.Fatal(e)
	}
	if out != nil {
		if e = json.Unmarshal(body, out); e != nil {
			t.Fatalf("bad JSON %s", body)
		}
	}
	return resp.StatusCode
}
func until(t *testing.T, ctx context.Context, f func() bool) {
	t.Helper()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if f() {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("condition not met:", ctx.Err())
		case <-tick.C:
		}
	}
}
func TestRemoteThreadLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	db, e := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	h, e := server.NewHTTP(server.NewCore(db), server.HTTPConfig{AdminToken: admin, ClientToken: clientToken, DraftToken: draftToken, PublicURL: "http://localhost:8080"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	var code map[string]string
	if status := call(t, ctx, srv.URL, admin, "POST", "/v1/admin/codes", nil, &code); status != 200 {
		t.Fatal(status)
	}
	dir := t.TempDir()
	cfg := config.Defaults(dir)
	cfg.Server = srv.URL
	cfg.Name = "test-linux"
	cfg.Description = "integration worker"
	cfg, e = worker.Register(ctx, cfg, code["code"])
	if e != nil {
		t.Fatal(e)
	}
	if _, e = worker.Register(ctx, cfg, code["code"]); e == nil {
		t.Fatal("registration code reused")
	}
	wdb, e := store.Open(filepath.Join(dir, "worker.db"))
	if e != nil {
		t.Fatal(e)
	}
	wctx, wcancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- worker.New(cfg, wdb, map[string]provider.Engine{"codex": fake{}}, "test", slog.New(slog.NewTextHandler(io.Discard, nil))).Run(wctx)
	}()
	defer func() { wcancel(); <-done; wdb.Close() }()
	until(t, ctx, func() bool {
		var ws []protocol.Worker
		return call(t, ctx, srv.URL, clientToken, "GET", "/v1/workers", nil, &ws) == 200 && len(ws) == 1 && ws[0].Online && len(ws[0].Providers) > 0 && ws[0].Providers[0].Ready
	})
	// Exercise the official MCP client rather than merely direct function calls.
	mc := mcp.NewClient(&mcp.Implementation{Name: "integration", Version: "1"}, nil)
	sess, e := mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{clientToken}}}, nil)
	if e != nil {
		t.Fatal(e)
	}
	ls, e := sess.ListTools(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	found := false
	for _, x := range ls.Tools {
		if x.Name == "start_thread" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing start tool")
	}
	if status := call(t, ctx, srv.URL, draftToken, "GET", "/v1/threads?query="+strings.Repeat("x", 513), nil, nil); status != 400 {
		t.Fatalf("oversized HTTP thread search accepted: %d", status)
	}
	largeSearch, e := sess.CallTool(ctx, &mcp.CallToolParams{Name: "list_threads", Arguments: map[string]any{"query": strings.Repeat("x", 513)}})
	if e == nil && !largeSearch.IsError {
		t.Fatal("oversized MCP thread search accepted")
	}

	decodeTool := func(name string, args map[string]any, out any) []byte {
		t.Helper()
		result, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || result.IsError {
			t.Fatalf("%s: %+v %v", name, result, err)
		}
		raw, err := json.Marshal(result.StructuredContent)
		if err != nil || json.Unmarshal(raw, out) != nil {
			t.Fatalf("%s invalid output: %s", name, raw)
		}
		return raw
	}
	var workerSummary, workerDetails, workerStatus []protocol.Worker
	decodeTool("list_workers", map[string]any{}, &workerSummary)
	compactWorkers := decodeTool("list_workers", map[string]any{"models": "none"}, &workerStatus)
	detailedWorkers := decodeTool("list_workers", map[string]any{"worker_id": cfg.ID, "models": "all"}, &workerDetails)
	if len(workerSummary) != 1 || len(workerSummary[0].Providers[0].Models) != 1 || len(workerStatus) != 1 || len(workerStatus[0].Providers[0].Models) != 0 ||
		workerSummary[0].Providers[0].DefaultModel != "example" || len(workerDetails) != 1 ||
		len(workerDetails[0].Providers[0].Models) != 1 || len(compactWorkers) >= len(detailedWorkers) {
		t.Fatal("worker catalog projection incorrect")
	}

	arg := map[string]any{"worker_id": cfg.ID, "provider": "codex", "prompt": "question please", "request_id": "first", "files": []protocol.FileInput{{Path: "input.txt", Data: []byte("fixture input")}}}
	result, e := sess.CallTool(ctx, &mcp.CallToolParams{Name: "start_thread", Arguments: arg})
	if e != nil || result.IsError {
		t.Fatalf("MCP result %+v %v", result, e)
	}
	defer sess.Close()
	// The same request returns the identical durable ID, even if the original client has disconnected.
	x := protocol.Start{WorkerID: cfg.ID, Provider: "codex", Prompt: "question please", RequestID: "first", Files: []protocol.FileInput{{Path: "input.txt", Data: []byte("fixture input")}}}
	var ret server.StartResult
	if status := call(t, ctx, srv.URL, clientToken, "POST", "/v1/threads", x, &ret); status != 200 {
		t.Fatal(status)
	}
	if len(ret.ThreadID) != 13 || len(ret.ExecutionID) != 13 {
		t.Fatalf("expected compact thread and execution IDs: %+v", ret)
	}
	var view server.ThreadView
	get := func() bool {
		return call(t, ctx, srv.URL, clientToken, "GET", "/v1/threads/"+ret.ThreadID, nil, &view) == 200
	}
	var waited server.WaitResult
	decodeTool("read_thread", map[string]any{"wait_seconds": 25, "thread_id": ret.ThreadID, "execution_id": ret.ExecutionID}, &waited)
	if waited.Waiting || waited.Execution.State != "waiting_input" || len(waited.Thread.Questions) != 1 ||
		len(waited.Events) != 0 || waited.Thread.Questions[0].ReviewURL == "" || waited.LatestMessage == nil || waited.LatestMessage.Text != "Ready to continue the test" {
		t.Fatalf("pending question not surfaced by wait: %+v", waited)
	}
	if !get() || view.Thread.State != "waiting_input" {
		t.Fatal("wait changed execution")
	}
	pending, e := sess.CallTool(ctx, &mcp.CallToolParams{Name: "read_thread", Arguments: map[string]any{"thread_id": ret.ThreadID}})
	if e != nil || pending.IsError {
		t.Fatalf("MCP read pending question: %v", e)
	}
	input, e := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, ret.ThreadID, "input.txt"))
	if e != nil || string(input) != "fixture input" {
		t.Fatalf("MCP file input: %q %v", input, e)
	}
	// A draft-only credential cannot directly launch work.
	if status := call(t, ctx, srv.URL, draftToken, "POST", "/v1/threads", x, nil); status != 403 {
		t.Fatal(status)
	}
	var d struct{ Draft server.Draft }
	draft := server.Draft{Start: &protocol.Start{WorkerID: cfg.ID, Provider: "codex", Prompt: "parallel", RequestID: "draft-job"}}
	if status := call(t, ctx, srv.URL, draftToken, "POST", "/v1/drafts", draft, &d); status != 200 {
		t.Fatal(status)
	}
	if d.Draft.ExecutionID != "" {
		t.Fatal("draft executed")
	}
	var draftSummary, draftFull server.Draft
	decodeTool("read_thread_draft", map[string]any{"id": d.Draft.ID}, &draftSummary)
	decodeTool("read_thread_draft", map[string]any{"id": d.Draft.ID, "include_details": true}, &draftFull)
	if draftSummary.ID != d.Draft.ID || draftSummary.Start != nil || draftFull.Start == nil || draftFull.Start.Prompt != "parallel" {
		t.Fatal("draft projection incorrect")
	}
	if status := call(t, ctx, srv.URL, draftToken, "POST", "/v1/drafts/"+d.Draft.ID+"/execute", nil, nil); status != 403 {
		t.Fatal(status)
	}
	var approved server.Draft
	if status := call(t, ctx, srv.URL, admin, "POST", "/v1/drafts/"+d.Draft.ID+"/execute", nil, &approved); status != 200 {
		t.Fatal(status)
	}
	until(t, ctx, func() bool {
		var v server.ThreadView
		return call(t, ctx, srv.URL, clientToken, "GET", "/v1/threads/"+approved.ThreadID, nil, &v) == 200 && v.Thread.State == "completed"
	})
	if !get() || view.Thread.State != "waiting_input" {
		t.Fatal("parallel execution affected pending question")
	}
	answer := protocol.Control{RequestID: "answer1", ExecutionID: ret.ExecutionID, TurnID: view.Thread.TurnID, QuestionID: "question1", Answer: json.RawMessage(`{"answers":{"q":{"answers":["yes"]}}}`)}
	if status := call(t, ctx, srv.URL, draftToken, "POST", "/v1/threads/"+ret.ThreadID+"/answer", answer, nil); status != 403 {
		t.Fatalf("draft credential answered question: %d", status)
	}
	answer.ThreadID = ret.ThreadID
	control, e := sess.CallTool(ctx, &mcp.CallToolParams{Name: "answer_question", Arguments: answer})
	if e != nil || control.IsError {
		t.Fatalf("MCP answer failed: %v", e)
	}
	// Acceptance of the answer is not provider acknowledgement. The pending
	// question remains real until its resolution event is committed.
	until(t, ctx, func() bool { return get() && view.Thread.State != "waiting_input" })
	waited = server.WaitResult{}
	decodeTool("read_thread", map[string]any{"wait_seconds": 25, "thread_id": ret.ThreadID, "execution_id": ret.ExecutionID}, &waited)
	if waited.Waiting || waited.Execution.Result != "verified file written" || waited.Thread.Result != "" || len(waited.Events) != 0 || waited.LatestMessage != nil {
		t.Fatalf("unexpected result: %+v", waited)
	}
	var compact, detailed server.ThreadView
	compactBytes := decodeTool("read_thread", map[string]any{"thread_id": ret.ThreadID}, &compact)
	detailedBytes := decodeTool("read_thread", map[string]any{"thread_id": ret.ThreadID, "after": 0}, &detailed)
	if compact.Execution.Result != "verified file written" || compact.Thread.Result != "" || len(compact.Events) != 0 ||
		len(detailed.Events) == 0 || detailed.Thread.NativeID == "" || len(compactBytes) >= len(detailedBytes) {
		t.Fatal("thread result projection incorrect")
	}
	var list, fullList server.ListResult
	decodeTool("list_threads", map[string]any{"query": "question"}, &list)
	decodeTool("list_threads", map[string]any{"query": "question", "include_details": true}, &fullList)
	if len(list.Threads) != 1 || list.Threads[0].Result != "" || len(fullList.Threads) != 1 || fullList.Threads[0].Result == "" {
		t.Fatal("thread list projection incorrect")
	}
	oldExecution := ret.ExecutionID
	if status := call(t, ctx, srv.URL, clientToken, "POST", "/v1/threads/"+ret.ThreadID+"/resume", protocol.Control{Prompt: "resume", RequestID: "resume1"}, &ret); status != 200 {
		t.Fatal(status)
	}
	waited = server.WaitResult{}
	decodeTool("read_thread", map[string]any{"wait_seconds": 25, "thread_id": ret.ThreadID, "execution_id": oldExecution}, &waited)
	if waited.Waiting || waited.Execution.ID != oldExecution || waited.Execution.State != "completed" {
		t.Fatal("wait switched execution")
	}
	waited = server.WaitResult{}
	decodeTool("read_thread", map[string]any{"wait_seconds": 25, "thread_id": ret.ThreadID, "execution_id": ret.ExecutionID}, &waited)
	if waited.Waiting || waited.Execution.ID != ret.ExecutionID || waited.Execution.State != "completed" {
		t.Fatal("resume wait failed")
	}
	b, e := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, ret.ThreadID, "result.txt"))
	if e != nil || string(b) != "question please\nresume\n" {
		t.Fatalf("thread state not preserved: %q %v", b, e)
	}
	b, e = os.ReadFile(filepath.Join(cfg.WorkspaceRoot, approved.ThreadID, "result.txt"))
	if e != nil || string(b) != "parallel\n" {
		t.Fatalf("independent workspace: %q %v", b, e)
	}
	if status := call(t, ctx, srv.URL, draftToken, "POST", "/v1/threads/"+ret.ThreadID+"/artifact", protocol.Control{FilePath: "result.txt", RequestID: "unauthorized"}, nil); status != 403 {
		t.Fatalf("draft requested file retrieval: %d", status)
	}
	if status := call(t, ctx, srv.URL, clientToken, "POST", "/v1/threads/"+ret.ThreadID+"/artifact", protocol.Control{FilePath: "result.txt", RequestID: "artifact1"}, nil); status != 200 {
		t.Fatal(status)
	}
	var artifact protocol.Event
	until(t, ctx, func() bool {
		return call(t, ctx, srv.URL, clientToken, "GET", "/v1/artifacts/artifact1", nil, &artifact) == 200 && artifact.Type == "thread.artifact_ready"
	})
	var content struct {
		Data []byte `json:"data"`
	}
	if e := json.Unmarshal(artifact.Data, &content); e != nil || string(content.Data) != "question please\nresume\n" {
		t.Fatalf("artifact mismatch %s %v", string(content.Data), e)
	}
	delivered, e := sess.CallTool(ctx, &mcp.CallToolParams{Name: "read_artifact", Arguments: map[string]any{"id": "artifact1"}})
	if e != nil || delivered.IsError {
		t.Fatalf("MCP artifact: %v", e)
	}
	if status := call(t, ctx, srv.URL, draftToken, "GET", "/v1/artifacts/artifact1", nil, nil); status != 403 {
		t.Fatalf("draft read artifact: %d", status)
	}
	var restricted server.ThreadView
	if status := call(t, ctx, srv.URL, draftToken, "GET", "/v1/threads/"+ret.ThreadID, nil, &restricted); status != 200 {
		t.Fatalf("draft thread read: %d", status)
	}
	assertRedacted := func(v server.ThreadView) {
		t.Helper()
		found := false
		for _, event := range v.Events {
			if event.Type == "thread.artifact_ready" {
				found = true
				if len(event.Data) != 0 && string(event.Data) != "null" {
					t.Fatal("draft exposed artifact payload")
				}
			}
		}
		if !found {
			t.Fatal("artifact event not present")
		}
	}
	assertRedacted(restricted)
	ds, e := mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{draftToken}}}, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ds.Close()
	dtools, e := ds.ListTools(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	for _, x := range dtools.Tools {
		if x.Name == "request_artifact" || x.Name == "read_artifact" {
			t.Fatalf("draft exposed %s", x.Name)
		}
	}
	denied, e := ds.CallTool(ctx, &mcp.CallToolParams{Name: "request_artifact", Arguments: map[string]any{"thread_id": ret.ThreadID, "file_path": "result.txt", "request_id": "unauthorized-mcp"}})
	if e == nil && !denied.IsError {
		t.Fatal("draft retrieved artifact via MCP")
	}
	dr, e := ds.CallTool(ctx, &mcp.CallToolParams{Name: "read_thread", Arguments: map[string]any{"thread_id": ret.ThreadID, "include_events": true}})
	if e != nil || dr.IsError {
		t.Fatalf("draft read_thread failed: %v", e)
	}
	raw, e := json.Marshal(dr.StructuredContent)
	if e != nil || json.Unmarshal(raw, &restricted) != nil {
		t.Fatalf("draft MCP result decode: %v", e)
	}
	assertRedacted(restricted)
	fmt.Fprintln(io.Discard, result)
}

func TestWorkerReconnectAfterServerStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, e := store.Open(filepath.Join(t.TempDir(), "server.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	core := server.NewCore(db)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	firstCtx, stopFirst := context.WithCancel(ctx)
	handler, e := server.NewHTTP(core, server.HTTPConfig{Context: firstCtx, AdminToken: admin, ClientToken: clientToken, DraftToken: draftToken, PublicURL: "http://localhost:8080"}, logger)
	if e != nil {
		t.Fatal(e)
	}
	first := httptest.NewServer(handler)
	base := first.URL
	addr := first.Listener.Addr().String()
	var reg map[string]string
	if status := call(t, ctx, base, admin, "POST", "/v1/admin/codes", nil, &reg); status != 200 {
		t.Fatal(status)
	}
	dir := t.TempDir()
	cfg := config.Defaults(dir)
	cfg.Server = base
	cfg.Name = "reconnect"
	cfg.Description = "reconnect test"
	cfg, e = worker.Register(ctx, cfg, reg["code"])
	if e != nil {
		t.Fatal(e)
	}
	stopFirst()
	first.Close()
	wdb, e := store.Open(filepath.Join(dir, "worker.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	wctx, wcancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- worker.New(cfg, wdb, map[string]provider.Engine{"codex": fake{}}, "test", logger).Run(wctx)
	}()
	defer func() { wcancel(); <-done; wdb.Close() }()
	// Give the worker an actual failed connection attempt before listening again.
	select {
	case e := <-done:
		t.Fatalf("offline worker exited: %v", e)
	case <-time.After(350 * time.Millisecond):
	}
	listener, e := net.Listen("tcp", addr)
	if e != nil {
		t.Fatal(e)
	}
	secondCtx, stopSecond := context.WithCancel(ctx)
	defer stopSecond()
	handler, e = server.NewHTTP(core, server.HTTPConfig{Context: secondCtx, AdminToken: admin, ClientToken: clientToken, DraftToken: draftToken, PublicURL: base}, logger)
	if e != nil {
		listener.Close()
		t.Fatal(e)
	}
	second := &http.Server{Handler: handler}
	go second.Serve(listener)
	defer second.Close()
	until(t, ctx, func() bool {
		var ws []protocol.Worker
		return call(t, ctx, base, clientToken, "GET", "/v1/workers", nil, &ws) == 200 && len(ws) == 1 && ws[0].Online && len(ws[0].Providers) > 0
	})
	var ret server.StartResult
	if status := call(t, ctx, base, clientToken, "POST", "/v1/threads", protocol.Start{WorkerID: cfg.ID, Provider: "codex", Prompt: "after reconnect", RequestID: "reconnect-task"}, &ret); status != 200 {
		t.Fatal(status)
	}
	until(t, ctx, func() bool {
		var v server.ThreadView
		return call(t, ctx, base, clientToken, "GET", "/v1/threads/"+ret.ThreadID, nil, &v) == 200 && v.Thread.State == "completed"
	})
}

func (f *fakeSession) InterruptExecution(ctx context.Context, c protocol.Command, accept func() error) error {
	if accept != nil {
		if err := accept(); err != nil {
			return err
		}
	}
	return f.Control(ctx, c)
}
