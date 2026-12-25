package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestOperatorPasskeyChromium(t *testing.T) {
	if os.Getenv("STRANDOCK_TEST_CHROMIUM") != "1" {
		t.Skip("requires Playwright Chromium; see Development in README")
	}
	c, ctx := newLimitedCore(t)
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	c.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	worker := registeredWorker(t, c, ctx, "Operator browser test worker")
	poll := func(events ...protocol.Event) (protocol.Reply, error) {
		clock.Add(int64(time.Second))
		return c.Poll(ctx, worker.ID, worker.Token, protocol.Poll{Protocol: protocol.Version,
			Worker: protocol.Worker{ID: worker.ID, Name: "Operator browser test worker",
				Providers: []protocol.Provider{{Name: "codex", Ready: true}}},
			Events: events})
	}
	if _, err := poll(); err != nil {
		t.Fatal(err)
	}

	var proxy http.Handler
	edge := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.ServeHTTP(w, r)
	}))
	port := edge.Listener.Addr().(*net.TCPAddr).Port
	public := fmt.Sprintf("https://review.strandock.test:%d/strandock", port)
	h, err := NewHTTP(c, HTTPConfig{
		AdminToken: reviewAdmin, ClientToken: strings.Repeat("b", 32), DraftToken: strings.Repeat("c", 32),
		PublicURL: public,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(h)
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	reverse := httputil.NewSingleHostReverseProxy(target)
	reverse.Director = func(r *http.Request) {
		r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		r.Host = "internal.invalid"
		r.Header.Set("Forwarded", "host=wrong.invalid;proto=http")
		r.Header.Set("X-Forwarded-Host", "wrong.invalid")
		r.Header.Set("X-Forwarded-Proto", "http")
	}
	proxy = http.StripPrefix("/strandock", reverse)
	edge.StartTLS()
	defer edge.Close()

	create := func(key string, expires time.Time) Draft {
		t.Helper()
		body, err := json.Marshal(Draft{Start: &protocol.Start{
			WorkerID: worker.ID, Provider: "codex", RequestID: key, Prompt: "Private draft " + key,
		}})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, edge.URL+"/strandock/v1/drafts", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("c", 32))
		req.Header.Set("Content-Type", "application/json")
		resp, err := edge.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("draft-only creation status: %d", resp.StatusCode)
		}
		var created struct {
			Draft     Draft  `json:"draft"`
			ReviewURL string `json:"review_url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
			t.Fatal(err)
		}
		d := created.Draft
		if d.ID == "" || d.ExecutionID != "" || created.ReviewURL != public+"/approve/"+d.ID {
			t.Fatal("draft-only creation must return a configured review link and no execution")
		}
		if !expires.IsZero() {
			d.Expires = expires
			if err := c.db.Update(ctx, func(tx *store.Tx) error { return tx.Put("drafts", d.ID, d) }); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	first, other := create("original", time.Time{}), create("other", time.Time{})
	expiring := create("expiring", c.now().Add(30*time.Second))

	// These fixture controls listen on a separate loopback server and are
	// never reachable through the TLS proxy used to exercise the app.
	control := http.NewServeMux()
	control.HandleFunc("POST /advance/{seconds}", func(w http.ResponseWriter, r *http.Request) {
		seconds, err := strconv.Atoi(r.PathValue("seconds"))
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		clock.Add(int64(time.Duration(seconds) * time.Second))
		if _, err := poll(); err != nil {
			reply(w, nil, err)
			return
		}
		w.WriteHeader(204)
	})
	control.HandleFunc("POST /mutate", func(w http.ResponseWriter, r *http.Request) {
		d := other
		x := *other.Start
		x.Prompt = "Changed after preview"
		d.Start = &x
		reply(w, nil, c.db.Update(r.Context(), func(tx *store.Tx) error { return tx.Put("drafts", d.ID, d) }))
	})
	control.HandleFunc("GET /state/{id}", func(w http.ResponseWriter, r *http.Request) {
		d, err := c.draft(r.Context(), r.PathValue("id"), false)
		reply(w, map[string]string{"execution": d.ExecutionID, "thread": d.ThreadID}, err)
	})
	control.HandleFunc("POST /provider/{stage}", func(w http.ResponseWriter, r *http.Request) {
		d, err := c.draft(r.Context(), first.ID, false)
		if err != nil {
			reply(w, nil, err)
			return
		}
		execution, turn := d.ExecutionID, "turn"
		if r.PathValue("stage") == "resumed" {
			if _, err := poll(protocol.NewEvent(worker.ID, d.ThreadID, execution, turn, "thread.execution.completed", nil)); err != nil {
				reply(w, nil, err)
				return
			}
			resumed, err := c.Resume(r.Context(), protocol.Control{ThreadID: d.ThreadID, RequestID: "resume-review", Prompt: "Ask again"})
			if err != nil {
				reply(w, nil, err)
				return
			}
			execution, turn = resumed.ExecutionID, "resumed-turn"
		}
		question := protocol.Question{ID: "provider-input", Kind: "input", Method: "item/tool/requestUserInput",
			Params: json.RawMessage(`{"questions":[{"id":"question","question":"Which environment?"}]}`)}
		approval := protocol.Question{ID: "provider-approval", Kind: "approval", Method: "item/commandExecution/requestApproval",
			Params: json.RawMessage(`{"command":"echo safe","availableDecisions":["accept","decline"]}`)}
		if _, err := poll(
			protocol.NewEvent(worker.ID, d.ThreadID, execution, turn, "turn.started", nil),
			protocol.NewEvent(worker.ID, d.ThreadID, execution, turn, "thread.input_required", map[string]any{"question": question}),
			protocol.NewEvent(worker.ID, d.ThreadID, execution, turn, "thread.approval_required", map[string]any{"question": approval})); err != nil {
			reply(w, nil, err)
			return
		}
		reply(w, map[string]string{"input": "/requests/" + d.ThreadID + "/" + question.ID,
			"approval": "/requests/" + d.ThreadID + "/" + approval.ID}, nil)
	})
	control.HandleFunc("GET /dispatch/{execution}", func(w http.ResponseWriter, r *http.Request) {
		rep, err := poll()
		count := map[string]int{}
		for _, cmd := range rep.Commands {
			if cmd.ExecutionID == r.PathValue("execution") {
				count[cmd.Kind]++
			}
		}
		reply(w, count, err)
	})
	fixture := httptest.NewServer(control)
	defer fixture.Close()

	browser := exec.Command("python", "../../scripts/test_operator_browser.py", public, fixture.URL, first.ID, other.ID, expiring.ID)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("Chromium journey: %v\n%s", err, output)
	} else {
		t.Logf("%s", output)
	}
}
