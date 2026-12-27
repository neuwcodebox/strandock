package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestWaitReturnsSnapshotWithoutCancellingExecution(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now().UTC()
	c.now = func() time.Time { return now }
	w := registeredWorker(t, c, ctx, "test")
	if _, err := c.Poll(ctx, w.ID, w.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: w.ID, Slots: 32, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}}); err != nil {
		t.Fatal(err)
	}
	ret, err := c.Start(ctx, protocol.Start{WorkerID: w.ID, Provider: "codex", Prompt: "test", RequestID: "request"})
	if err != nil {
		t.Fatal(err)
	}
	h := &HTTP{core: c, waitSlots: make(chan struct{}, 1)}
	// A busy observer may return a snapshot immediately, but may not
	// interrupt or drop the queued operation.
	h.waitSlots <- struct{}{}
	r, err := h.waitThread(ctx, waitArgs{ThreadID: ret.ThreadID}, false)
	<-h.waitSlots
	if err != nil || !r.Waiting || r.Execution.ID != ret.ExecutionID || r.Execution.State != "queued" {
		t.Fatalf("busy wait: %+v %v", r, err)
	}
	zero := 0
	r, err = h.waitThread(ctx, waitArgs{ThreadID: ret.ThreadID, WaitSeconds: &zero}, false)
	if err != nil || !r.Waiting {
		t.Fatalf("immediate status: %+v %v", r, err)
	}
	// A disconnected client does not cancel the underlying execution.
	waitCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = h.waitThread(waitCtx, waitArgs{ThreadID: ret.ThreadID}, false); err == nil {
		t.Fatal("cancelled wait succeeded")
	}
	r, err = h.waitThread(ctx, waitArgs{ThreadID: ret.ThreadID, WaitSeconds: &zero}, false)
	if err != nil || !r.Waiting || r.Execution.State != "queued" {
		t.Fatal("wait cancelled execution")
	}
	// Background failures are reported even if the execution's immutable
	// outcome is stored separately.
	err = c.db.Update(ctx, func(tx *store.Tx) error {
		var th protocol.Thread
		if err := tx.Get("threads", ret.ThreadID, &th); err != nil {
			return err
		}
		th.Reason = "background status unknown"
		th.Background = true
		return tx.Put("threads", ret.ThreadID, th)
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err = h.waitThread(ctx, waitArgs{ThreadID: ret.ThreadID, WaitSeconds: &zero}, false)
	if err != nil || r.Waiting || r.Thread.Reason != "background status unknown" {
		t.Fatalf("missing background failure: %+v %v", r, err)
	}
}

func TestHTTPWaitRequiresAuthentication(t *testing.T) {
	c, _ := newLimitedCore(t)
	h, err := NewHTTP(c, HTTPConfig{
		AdminToken:  "adminxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
		ClientToken: "clientxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
		DraftToken:  "draftxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
		PublicURL:   "http://localhost:8080",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/v1/threads/unknown/wait?wait_seconds=0")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated wait: %d", res.StatusCode)
	}
}

func TestCompactReadRetainsNotificationRetrySummary(t *testing.T) {
	c, ctx := newLimitedCore(t)
	w := registeredWorker(t, c, ctx, "test")
	if _, err := c.Poll(ctx, w.ID, w.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: w.ID, Slots: 32, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.saveHook(ctx, Hook{ID: "default", URL: "https://example.invalid/hook", Secret: "test-secretxxxxxxxxxxxxxxxxxxxxxxxxxxx"}); err != nil {
		t.Fatal(err)
	}
	ret, err := c.Start(ctx, protocol.Start{WorkerID: w.ID, Provider: "codex", Prompt: "test", RequestID: "request"})
	if err != nil {
		t.Fatal(err)
	}
	err = c.db.Update(ctx, func(tx *store.Tx) error {
		for i, d := range []Delivery{{ID: "delivered", Delivered: true, Attempts: 1}, {ID: "pending"}, {ID: "retry", Attempts: 2, Error: "webhook delivery failed"}} {
			d.Event = protocol.NewEvent(w.ID, ret.ThreadID, ret.ExecutionID, "", "thread.execution.completed", nil)
			d.Next = c.now()
			if err := tx.Put("outbox", d.ID, d); err != nil {
				t.Fatalf("fixture %d: %v", i, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.readView(ctx, ret.ThreadID, ret.ExecutionID, 0, 0, "", false, false)
	if err != nil || v.Notifications == nil || v.Notifications.Delivered != 1 || v.Notifications.Pending != 2 || v.Notifications.Retrying != 1 || len(v.Deliveries) != 0 {
		t.Fatalf("compact notifications: %+v %v", v, err)
	}
	v, err = c.readWithDeliveries(ctx, ret.ThreadID, ret.ExecutionID, 0, 0, "")
	if err != nil || len(v.Deliveries) != 3 {
		t.Fatalf("full notifications: %+v %v", v, err)
	}
}
