package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/neuwcodebox/strandock/internal/protocol"
)

func TestWorkerWebSocketAdmissionAndReplacement(t *testing.T) {
	c, ctx := newLimitedCore(t)
	first, second, third := registeredWorker(t, c, ctx, "first"), registeredWorker(t, c, ctx, "second"), registeredWorker(t, c, ctx, "third")
	h := &HTTP{core: c, workerSessions: newWorkerSessionLimiter(3, 2)}
	srv := httptest.NewServer(http.HandlerFunc(h.connect))
	defer srv.Close()
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	dial := func(cred protocol.Credentials) (*websocket.Conn, *http.Response, error) {
		return websocket.Dial(call, strings.Replace(srv.URL, "http://", "ws://", 1), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + cred.Token}, "X-Worker-ID": {cred.ID}}})
	}
	reject := func(cred protocol.Credentials) {
		t.Helper()
		conn, resp, err := dial(cred)
		if conn != nil {
			conn.CloseNow()
		}
		if err == nil || resp == nil || resp.StatusCode != 429 {
			t.Fatalf("expected bounded admission, got %v %v", resp, err)
		}
		if resp.Body != nil {
			resp.Body.Close()
		}
	}
	// Reserve both in-flight upgrade slots for one authenticated Worker:
	// it may not hold arbitrary idle connections or starve other credentials.
	_, release1, ok := h.workerSessions.acquire(first.ID)
	if !ok {
		t.Fatal("first slot unavailable")
	}
	_, release2, ok := h.workerSessions.acquire(first.ID)
	if !ok {
		release1()
		t.Fatal("second slot unavailable")
	}
	reject(first)
	other, _, err := dial(second)
	if err != nil {
		release1()
		release2()
		t.Fatal(err)
	}
	defer other.CloseNow()
	reject(third) // independent global admission cap
	release1()
	release2()
	old, _, err := dial(first)
	if err != nil {
		t.Fatal(err)
	}
	defer old.CloseNow()
	replacement, _, err := dial(first)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.CloseNow()
	// The old socket is closed as soon as the new upgrade is active.
	short, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if _, _, err := old.Read(short); err == nil || short.Err() != nil {
		t.Fatalf("stale connection was not replaced promptly: %v", err)
	}
	poll := func(conn *websocket.Conn, cred protocol.Credentials) {
		t.Helper()
		if err := wsjson.Write(call, conn, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID}}); err != nil {
			t.Fatal(err)
		}
		var reply protocol.Reply
		if err := wsjson.Read(call, conn, &reply); err != nil || reply.Protocol != protocol.Version {
			t.Fatalf("valid worker poll failed: %+v %v", reply, err)
		}
	}
	poll(replacement, first)
	poll(other, second)
	// A closed replaced connection releases its slot for another Worker.
	deadline := time.Now().Add(time.Second)
	for {
		next, resp, err := dial(third)
		if err == nil {
			defer next.CloseNow()
			poll(next, third)
			break
		}
		if resp == nil || resp.StatusCode != 429 || time.Now().After(deadline) {
			t.Fatalf("released slot not recovered: %v", err)
		}
		if resp.Body != nil {
			resp.Body.Close()
		}
		time.Sleep(10 * time.Millisecond)
	}
}
