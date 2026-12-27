package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

type hookTransportFunc func(*http.Request) (*http.Response, error)

func (f hookTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWebhookRetrySurvivesRestartWithoutDuplicateExecution(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "server.sqlite")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := NewCore(db)
	now := time.Now().UTC()
	c.now = func() time.Time { return now }
	worker := registeredWorker(t, c, ctx, "worker")
	const secret = "signed-fixture-secret-012345678901234567890"
	if err := c.saveHook(ctx, Hook{ID: "default", URL: "https://example.com/hook", Secret: secret}); err != nil {
		t.Fatal(err)
	}
	poll := func(acks []string, events ...protocol.Event) protocol.Reply {
		t.Helper()
		now = now.Add(time.Second)
		reply, err := c.Poll(ctx, worker.ID, worker.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: worker.ID, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, CommandAcks: acks, Events: events})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	poll(nil)
	start := protocol.Start{WorkerID: worker.ID, Provider: "codex", Prompt: "once", RequestID: "webhook-recovery"}
	result, err := c.Start(ctx, start)
	if err != nil {
		t.Fatal(err)
	}
	reply := poll(nil)
	if len(reply.Commands) != 1 {
		t.Fatalf("expected one execution command: %+v", reply)
	}
	command := reply.Commands[0].ID
	started := protocol.NewEvent(worker.ID, result.ThreadID, result.ExecutionID, "turn", "thread.execution.started", nil)
	finished := protocol.NewEvent(worker.ID, result.ThreadID, result.ExecutionID, "turn", "thread.execution.completed", map[string]string{"result": "verified"})
	reply = poll([]string{command}, started, finished)
	if !slices.Contains(reply.EventAcks, finished.ID) || len(reply.Commands) != 0 {
		t.Fatalf("execution commit failed: %+v", reply)
	}
	var posts int
	var firstBody string
	seen := map[string]bool{}
	client := &http.Client{Transport: hookTransportFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		_ = r.Body.Close()
		posts++
		id := r.Header.Get("X-Strandock-Event-ID")
		var e protocol.Event
		if err := json.Unmarshal(body, &e); err != nil || e.ID != finished.ID || id != finished.ID || e.ExecutionID != result.ExecutionID || e.Type != "thread.execution.completed" {
			t.Fatalf("unexpected webhook: %s %v", body, err)
		}
		timestamp := r.Header.Get("X-Strandock-Timestamp")
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(timestamp + "."))
		mac.Write(body)
		if timestamp == "" || r.Header.Get("X-Strandock-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Fatal("invalid webhook signature")
		}
		if posts == 1 {
			firstBody = string(body)
		} else if string(body) != firstBody {
			t.Fatal("retry body changed")
		}
		// The receiver processed it, but its first HTTP response was lost.
		// A stable event ID must allow the receiver to deduplicate the retry.
		seen[id] = true
		if posts == 1 {
			return nil, errors.New("receiver response lost")
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header), Request: r}, nil
	})}
	c.deliverBatch(ctx, client)
	view, err := c.read(ctx, result.ThreadID, result.ExecutionID, 0, 100)
	if err != nil || len(view.Deliveries) != 1 || view.Deliveries[0].Attempts != 1 || view.Deliveries[0].Delivered || view.Deliveries[0].Error == "" || view.Execution.State != "completed" {
		t.Fatalf("failed delivery altered result: %+v %v", view, err)
	}
	next := view.Deliveries[0].Next
	if posts != 1 || !next.After(now) {
		t.Fatalf("missing persisted retry schedule: %d %s", posts, next)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	c = NewCore(db2)
	c.now = func() time.Time { return now }
	c.deliverBatch(ctx, client)
	if posts != 1 {
		t.Fatal("restart bypassed backoff")
	}
	// Replaying a worker event whose acknowledgement was lost must not
	// enqueue another webhook or another execution.
	reply = poll([]string{command}, finished)
	if !slices.Contains(reply.EventAcks, finished.ID) || len(reply.Commands) != 0 {
		t.Fatalf("replay was not idempotent: %+v", reply)
	}
	duplicate, err := c.Start(ctx, start)
	if err != nil || duplicate.ThreadID != result.ThreadID || duplicate.ExecutionID != result.ExecutionID {
		t.Fatalf("execution changed after replay: %+v %v", duplicate, err)
	}
	now = next.Add(time.Second)
	c.deliverBatch(ctx, client)
	c.deliverBatch(ctx, client)
	view, err = c.read(ctx, result.ThreadID, result.ExecutionID, 0, 100)
	if err != nil || len(view.Deliveries) != 1 || view.Deliveries[0].Attempts != 2 || !view.Deliveries[0].Delivered || view.Deliveries[0].Error != "" || view.Execution.State != "completed" || view.Execution.Result != "verified" || posts != 2 || len(seen) != 1 {
		t.Fatalf("retry changed execution or duplicated notification: %+v posts=%d %v", view, posts, err)
	}
}
