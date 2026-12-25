package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

const reviewAdmin = "review-admin-token-0123456789012345"
const reviewOrigin = "https://strandock.example.com"

type reviewFixture struct {
	t      *testing.T
	c      *Core
	ctx    context.Context
	srv    *httptest.Server
	client *http.Client
	now    atomic.Int64
}

func newReviewFixture(t *testing.T) *reviewFixture {
	t.Helper()
	c, ctx := newLimitedCore(t)
	f := &reviewFixture{t: t, c: c, ctx: ctx}
	f.now.Store(time.Now().UnixNano())
	c.now = func() time.Time { return time.Unix(0, f.now.Load()).UTC() }
	h, err := NewHTTP(c, HTTPConfig{AdminToken: reviewAdmin, ClientToken: strings.Repeat("b", 32), DraftToken: strings.Repeat("c", 32), PublicURL: "https://strandock.example.com"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f.srv = httptest.NewServer(h)
	t.Cleanup(f.srv.Close)
	f.client = &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return f
}

func (f *reviewFixture) request(method, path string, form url.Values, cookie *http.Cookie, origin string) (*http.Response, string) {
	f.t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		f.t.Fatal(err)
	}
	if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp, string(body)
}

func (f *reviewFixture) login(path string) (*http.Cookie, string) {
	f.t.Helper()
	r, _ := f.request("POST", path, url.Values{"action": {"review"}, "token": {reviewAdmin}}, nil, reviewOrigin)
	if r.StatusCode != 303 || r.Header.Get("Location") != path {
		f.t.Fatalf("review login status %d location %s", r.StatusCode, r.Header.Get("Location"))
	}
	cs := r.Cookies()
	if len(cs) != 1 || !cs[0].HttpOnly || !cs[0].Secure || cs[0].SameSite != http.SameSiteStrictMode || cs[0].Path != "/" || cs[0].MaxAge <= 0 || strings.Contains(cs[0].Value, reviewAdmin) {
		f.t.Fatalf("review cookie did not enforce scope/security: %+v", cs)
	}
	r, body := f.request("GET", path, nil, cs[0], "")
	if r.StatusCode != 200 || strings.Contains(body, reviewAdmin) || strings.Contains(body, `name="token"`) {
		f.t.Fatalf("authenticated review did not render without the operator token: %d %s", r.StatusCode, body)
	}
	if !strings.Contains(r.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") || r.Header.Get("Cache-Control") != "no-store" || r.Header.Get("Referrer-Policy") != "strict-origin" {
		f.t.Fatal("review security headers missing")
	}
	return cs[0], body
}

func hidden(t *testing.T, page, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `" value="([^"]*)"`).FindStringSubmatch(page)
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("missing hidden review field %q", name)
	}
	return m[1]
}

func (f *reviewFixture) poll(w protocol.Credentials, provider string, events ...protocol.Event) protocol.Reply {
	f.t.Helper()
	f.now.Add(int64(time.Second))
	rep, err := f.c.Poll(f.ctx, w.ID, w.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: w.ID, Name: "Development PC", Providers: []protocol.Provider{{Name: provider, Ready: true}}}, Events: events})
	if err != nil {
		f.t.Fatal(err)
	}
	return rep
}

func TestBrowserDraftReviewSessionAndExplicitExecution(t *testing.T) {
	f := newReviewFixture(t)
	w := registeredWorker(t, f.c, f.ctx, "Development PC")
	f.poll(w, "codex")
	newDraft := func(prompt, key string) Draft {
		d, err := f.c.createDraft(f.ctx, Draft{Start: &protocol.Start{WorkerID: w.ID, Provider: "codex", Prompt: prompt, RequestID: key, Files: []protocol.FileInput{{Path: "input.txt", Data: []byte("input <script>alert(1)</script>")}, {Path: "binary.dat", Data: []byte{0, 0xff}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := newDraft("Fix the test <script>alert(1)</script>", "review-test")
	other := newDraft("another private prompt", "review-other")
	path := "/approve/" + d.ID
	r, body := f.request("GET", path, nil, nil, "")
	if r.StatusCode != 200 || strings.Contains(body, "Fix the test") || !strings.Contains(body, `name="token"`) {
		t.Fatal("unauthenticated preview disclosed the draft or omitted login")
	}
	if r.Header.Get("Referrer-Policy") != "strict-origin" {
		t.Fatal("review login must preserve the Origin header on browser form submissions without disclosing the review URL")
	}
	for _, origin := range []string{"", "null", "https://other.example"} {
		r, _ = f.request("POST", path, url.Values{"action": {"review"}, "token": {reviewAdmin}}, nil, origin)
		if r.StatusCode != http.StatusForbidden || len(r.Cookies()) != 0 {
			t.Fatalf("review login accepted invalid origin %q: %d", origin, r.StatusCode)
		}
	}
	r, _ = f.request("POST", path, url.Values{"action": {"execute"}, "token": {reviewAdmin}}, nil, reviewOrigin)
	if r.StatusCode != 401 {
		t.Fatal("token alone bypassed review")
	}
	cookie, body := f.login(path)
	csrf := hidden(t, body, "csrf")
	revision := hidden(t, body, "revision")
	if !strings.Contains(body, "Development PC") || !strings.Contains(body, "Fix the test &lt;script&gt;") || strings.Contains(body, "<script>alert") || !strings.Contains(body, "input.txt") || !strings.Contains(body, "input &lt;script&gt;") || !strings.Contains(body, "Text preview") || !strings.Contains(body, fmt.Sprintf("%x", sha256.Sum256([]byte{0, 0xff}))) || !strings.Contains(body, "Content is not displayed.") {
		t.Fatal("draft preview was incomplete or leaked unescaped/embedded content")
	}
	r, body = f.request("GET", "/approve/"+other.ID, nil, cookie, "")
	if r.StatusCode != 200 || strings.Contains(body, "another private prompt") || !strings.Contains(body, `name="token"`) {
		t.Fatal("review cookie escaped its scope")
	}
	tampered := *cookie
	tampered.Value += "x"
	r, body = f.request("GET", path, nil, &tampered, "")
	if r.StatusCode != 200 || strings.Contains(body, "Fix the test") {
		t.Fatal("tampered session accepted")
	}
	for _, attempt := range []struct{ token, origin string }{{"", reviewOrigin}, {"wrong-csrf", reviewOrigin}, {csrf, ""}, {csrf, "null"}, {csrf, "https://other.example"}} {
		r, _ = f.request("POST", path, url.Values{"action": {"execute"}, "csrf": {attempt.token}, "revision": {revision}}, cookie, attempt.origin)
		if r.StatusCode != 403 {
			t.Fatalf("unverified submit returned %d", r.StatusCode)
		}
	}
	r, body = f.request("POST", path, url.Values{"action": {"cancel"}, "csrf": {csrf}, "revision": {revision}}, cookie, reviewOrigin)
	if r.StatusCode != 200 || !strings.Contains(body, "No execution was started.") {
		t.Fatalf("cancel did not return clear outcome: %d %s", r.StatusCode, body)
	}
	v, err := f.c.draft(f.ctx, d.ID, false)
	if err != nil || v.ExecutionID != "" {
		t.Fatalf("review/cancel started execution: %+v, %v", v, err)
	}
	r, _ = f.request("GET", "/v1/admin/deliveries", nil, cookie, "")
	if r.StatusCode != 401 {
		t.Fatal("UI cookie authenticated the REST API")
	}

	cookie, body = f.login(path)
	csrf = hidden(t, body, "csrf")
	f.now.Add(int64(reviewTTL + time.Second))
	r, _ = f.request("POST", path, url.Values{"action": {"execute"}, "csrf": {csrf}, "revision": {revision}}, cookie, reviewOrigin)
	if r.StatusCode != 401 {
		t.Fatal("expired review accepted")
	}
	f.poll(w, "codex")
	cookie, body = f.login(path)
	r, body = f.request("POST", path, url.Values{"action": {"execute"}, "csrf": {hidden(t, body, "csrf")}, "revision": {revision}}, cookie, reviewOrigin)
	if r.StatusCode != 200 || !strings.Contains(body, "Execution submitted") || !strings.Contains(body, "execution was queued") {
		t.Fatalf("draft execution: %d %s", r.StatusCode, body)
	}
	v, err = f.c.draft(f.ctx, d.ID, false)
	if err != nil || v.ExecutionID == "" || !strings.Contains(body, v.ExecutionID) || !strings.Contains(body, v.ThreadID) {
		t.Fatalf("submitted draft did not expose its real execution: %+v, %v", v, err)
	}
	commands := f.poll(w, "codex").Commands
	if len(commands) != 1 || commands[0].Kind != "start" || commands[0].ExecutionID != v.ExecutionID {
		t.Fatalf("not exactly one queued start: %+v", commands)
	}
}

func TestBrowserProviderReviewQueuesActualProviderResponses(t *testing.T) {
	for _, tc := range []struct {
		name, provider, method, params, action, expected string
		form                                             url.Values
		fragment                                         string
	}{
		{"command", "codex", "item/commandExecution/requestApproval", `{"command":"echo safe","reason":"Check output","cwd":"/workspace","availableDecisions":["accept","decline"]}`, "accept", `{"decision":"accept"}`, nil, "Approve once"},
		{"command-session", "codex", "item/commandExecution/requestApproval", `{"availableDecisions":["acceptForSession","decline"]}`, "acceptForSession", `{"decision":"acceptForSession"}`, nil, "Approve for this session"},
		{"command-unknown-details", "codex", "item/commandExecution/requestApproval", `{"command":"echo safe","unknown":{"value":123}}`, "decline", `{"decision":"decline"}`, nil, "Decline (continue)"},
		{"file", "codex", "item/fileChange/requestApproval", `{"changes":[{"path":"file.go","diff":"-old\n+new"}]}`, "cancel", `{"decision":"cancel"}`, nil, "Decline and stop turn"},
		{"permissions", "codex", "item/permissions/requestApproval", `{"permissions":{"network":{"enabled":true}}}`, "accept", `{"permissions":{"network":{"enabled":true}},"scope":"turn"}`, nil, "Grant for this turn"},
		{"permissions-session", "codex", "item/permissions/requestApproval", `{"permissions":{"network":{"enabled":true}}}`, "session", `{"permissions":{"network":{"enabled":true}},"scope":"session"}`, nil, "Grant for this session"},
		{"permission-advanced", "codex", "item/permissions/requestApproval", `{"permissions":{"network":{"enabled":true},"fileSystem":{"read":["/tmp/file"]}}}`, "json", `{"permissions":{"fileSystem":{"read":["/tmp/file"]}},"scope":"turn","strictAutoReview":true}`, url.Values{"answer": {`{"permissions":{"fileSystem":{"read":["/tmp/file"]}},"scope":"turn","strictAutoReview":true}`}}, "Grant for this turn"},
		{"codex-answer-advanced", "codex", "item/tool/requestUserInput", `{"questions":[{"id":"q1","question":"Choose"}]}`, "json", `{"answers":{"q1":{"answers":["A","B"]}}}`, url.Values{"answer": {`{"answers":{"q1":{"answers":["A","B"]}}}`}}, "Submit answers"},
		{"codex-answer", "codex", "item/tool/requestUserInput", `{"questions":[{"id":"q1","question":"Choose one","options":[{"label":"First"},{"label":"Second"}]},{"id":"q2","question":"Why?"}]}`, "questions", `{"answers":{"q1":{"answers":["Second"]},"q2":{"answers":["Good fit"]}}}`, url.Values{"choice_0": {"1"}, "text_1": {"Good fit"}}, "Choose an option"},
		{"codex-secret", "codex", "item/tool/requestUserInput", `{"questions":[{"id":"secret","question":"Enter private text","isSecret":true}]}`, "questions", `{"answers":{"secret":{"answers":["private answer"]}}}`, url.Values{"text_0": {"private answer"}}, "Enter private text"},
		{"codex-no-other", "codex", "item/tool/requestUserInput", `{"questions":[{"id":"q1","question":"Pick one","isOther":false,"options":[{"label":"A"},{"label":"B"}]}]}`, "questions", `{"answers":{"q1":{"answers":["B"]}}}`, url.Values{"choice_0": {"1"}}, "Choose an option"},
		{"claude-answer", "claude", "AskUserQuestion", `{"questions":[{"question":"Pick one","header":"Choice","options":[{"label":"A"},{"label":"B"}],"multiSelect":false}]}`, "questions", `{"answers":{"Pick one":"B"}}`, url.Values{"choice_0": {"1"}}, "Choice: Pick one"},
		{"claude-tool", "claude", "Bash", `{"command":"pwd"}`, "decline", `{"decision":"decline"}`, nil, "Decline"},
		{"elicitation", "codex", "mcpServer/elicitation/request", `{"message":"Enter data"}`, "json", `{"action":"accept","content":{"name":"Name"}}`, url.Values{"answer": {`{"action":"accept","content":{"name":"Name"}}`}}, "structured provider response"},
		{"complex-claude", "claude", "AskUserQuestion", `{"questions":[{"question":"Pick several","multiSelect":true,"options":[{"label":"A"},{"label":"B"}]}]}`, "json", `{"answers":{"Pick several":"A, B"}}`, url.Values{"answer": {`{"answers":{"Pick several":"A, B"}}`}}, "structured provider response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReviewFixture(t)
			w := registeredWorker(t, f.c, f.ctx, "worker")
			f.poll(w, tc.provider)
			result, err := f.c.Start(f.ctx, protocol.Start{WorkerID: w.ID, Provider: tc.provider, Prompt: "test", RequestID: "start"})
			if err != nil {
				t.Fatal(err)
			}
			turn := "turn-one"
			question := protocol.Question{ID: "question-one", Kind: "approval", Method: tc.method, Params: json.RawMessage(tc.params)}
			f.poll(w, tc.provider, protocol.NewEvent(w.ID, result.ThreadID, result.ExecutionID, turn, "turn.started", nil),
				protocol.NewEvent(w.ID, result.ThreadID, result.ExecutionID, turn, "thread.approval_required", map[string]any{"question": question}))
			path := "/requests/" + result.ThreadID + "/" + question.ID
			cookie, body := f.login(path)
			if !strings.Contains(body, tc.fragment) {
				t.Fatalf("expected provider-specific form %q", tc.fragment)
			}
			switch tc.name {
			case "command":
				for _, detail := range []string{"<h2>Command</h2>", "echo safe", "Check output", "Working directory", "/workspace"} {
					if !strings.Contains(body, detail) {
						t.Fatalf("command review omitted %s", detail)
					}
				}
				if strings.Contains(body, "<details open><summary>Provider request details") || strings.Contains(body, `value="cancel"`) {
					t.Fatal("known command request was not collapsed or contained an unadvertised decision")
				}
			case "command-unknown-details":
				if !strings.Contains(body, "<details open><summary>Provider request details") {
					t.Fatal("unsupported request details were hidden")
				}
			case "file":
				if !strings.Contains(body, "<h2>File changes</h2>") || !strings.Contains(body, "file.go") {
					t.Fatal("file approval lacked readable changes")
				}
			case "codex-secret":
				if !strings.Contains(body, `type="password" id="text_0"`) || !strings.Contains(body, `name="answer" type="password"`) || strings.Contains(body, "private answer") {
					t.Fatal("secret response fields were not masked")
				}
			case "codex-no-other":
				if strings.Contains(body, `name="text_0"`) {
					t.Fatal("custom choice was displayed despite isOther:false")
				}
			case "permissions":
				if !strings.Contains(body, "<h2>Requested permissions</h2>") || !strings.Contains(body, "enabled: true") {
					t.Fatal("permission approval lacked readable permission profile")
				}
			}
			form := url.Values{"action": {tc.action}, "csrf": {hidden(t, body, "csrf")}, "execution": {result.ExecutionID}, "turn": {turn}}
			for key, value := range tc.form {
				form[key] = value
			}
			// A stale turn identity must not be silently replaced with the new turn.
			form.Set("turn", "stale")
			r, _ := f.request("POST", path, form, cookie, reviewOrigin)
			if r.StatusCode != 409 {
				t.Fatalf("stale provider turn response was not refused: %d", r.StatusCode)
			}
			form.Set("turn", turn)
			// Complex fallback responses still pass the native schema validation.
			if tc.name == "elicitation" || tc.name == "complex-claude" {
				valid := form.Get("answer")
				form.Set("answer", "{}")
				r, _ = f.request("POST", path, form, cookie, reviewOrigin)
				if r.StatusCode != 400 {
					t.Fatalf("invalid fallback was not rejected: %d", r.StatusCode)
				}
				form.Set("answer", valid)
			}
			r, body = f.request("POST", path, form, cookie, reviewOrigin)
			if r.StatusCode != 200 || !strings.Contains(body, "Response submitted") {
				t.Fatalf("submit provider response: %d %s", r.StatusCode, body)
			}
			if tc.name == "codex-secret" && strings.Contains(body, "private answer") {
				t.Fatal("secret response was echoed on submission")
			}
			// Even if the original form is retried, a review session has a
			// stable request ID and therefore cannot enqueue duplicate controls.
			r, _ = f.request("POST", path, form, cookie, reviewOrigin)
			if r.StatusCode != 200 {
				t.Fatalf("idempotent retry status %d", r.StatusCode)
			}
			var responses []protocol.Command
			for _, cmd := range f.poll(w, tc.provider).Commands {
				if cmd.Kind == "approve" {
					responses = append(responses, cmd)
				}
			}
			if len(responses) != 1 || responses[0].Control.QuestionID != question.ID {
				t.Fatalf("expected exactly one pending approval, got %+v", responses)
			}
			var got, expected any
			_ = json.Unmarshal(responses[0].Control.Answer, &got)
			_ = json.Unmarshal([]byte(tc.expected), &expected)
			g, _ := json.Marshal(got)
			e, _ := json.Marshal(expected)
			if string(g) != string(e) {
				t.Fatalf("unexpected answer %s, expected %s", g, e)
			}
		})
	}
}

func TestBrowserReviewBehindHTTPPathPrefix(t *testing.T) {
	c, ctx := newLimitedCore(t)
	h, err := NewHTTP(c, HTTPConfig{AdminToken: reviewAdmin, ClientToken: strings.Repeat("b", 32), DraftToken: strings.Repeat("c", 32), PublicURL: "https://strandock.example.com/remote"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.StripPrefix("/remote", h))
	defer srv.Close()
	draft, err := c.createDraft(ctx, Draft{Start: &protocol.Start{WorkerID: "w", Provider: "codex", Prompt: "Review path prefix", RequestID: "r"}})
	if err != nil {
		t.Fatal(err)
	}
	f := &reviewFixture{t: t, c: c, ctx: ctx, srv: srv, client: &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	path := "/remote/approve/" + draft.ID
	cookie, body := f.login(path)
	if cookie.Path != "/" || !strings.Contains(body, "Review path prefix") {
		t.Fatal("reverse proxy review route not preserved")
	}
}

func TestDeepProviderJSONStaysSizeBoundedInReview(t *testing.T) {
	raw := json.RawMessage(strings.Repeat("[", 1200) + "null" + strings.Repeat("]", 1200))
	if got := boundedReviewJSON(raw); got != string(raw) {
		t.Fatalf("unexpected expansion from %d to %d bytes", len(raw), len(got))
	}
}
