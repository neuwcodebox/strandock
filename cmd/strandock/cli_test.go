package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/service"
)

func captureRun(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	dir := t.TempDir()
	out, e := os.Create(filepath.Join(dir, "stdout"))
	if e != nil {
		t.Fatal(e)
	}
	defer out.Close()
	log, e := os.Create(filepath.Join(dir, "stderr"))
	if e != nil {
		t.Fatal(e)
	}
	defer log.Close()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = out, log
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	err = run(context.Background(), args)
	read := func(f *os.File) string {
		if _, e := f.Seek(0, io.SeekStart); e != nil {
			t.Fatal(e)
		}
		b, e := io.ReadAll(f)
		if e != nil {
			t.Fatal(e)
		}
		return string(b)
	}
	return read(out), read(log), err
}

func TestCLIHelpIncludesCommandsAndExamples(t *testing.T) {
	t.Setenv("STRANDOCK_TOKEN", "")
	t.Setenv("STRANDOCK_ADMIN_TOKEN", "")
	t.Setenv("STRANDOCK_SIGNING_KEY", "")
	t.Setenv("STRANDOCK_HOME", filepath.Join(t.TempDir(), "not-registered"))
	groups := []struct {
		cmd  string
		want []string
	}{
		{"", []string{"server", "worker", "admin", "thread", "release", "version"}},
		{"worker", []string{"register", "doctor", "login", "configure worker", "configure provider", "service install", "service restart", "service status", "service uninstall", "pin", "start", "run"}},
		{"admin", []string{"code", "mcp-code", "revoke", "hook", "deliveries", "approve"}},
		{"thread", []string{"workers", "list", "start", "read", "wait", "resume", "steer", "interrupt", "answer", "request-file", "read-file"}},
		{"release", []string{"keygen", "public-key", "manifest"}},
	}
	for _, g := range groups {
		t.Run("group/"+g.cmd, func(t *testing.T) {
			args := append(strings.Fields(g.cmd), "--help")
			out, _, err := captureRun(t, args...)
			if err != nil {
				t.Fatalf("help: %v", err)
			}
			for _, want := range g.want {
				if !strings.Contains(out, want) {
					t.Errorf("help missing %q: %s", want, out)
				}
			}
		})
	}
	for _, cmd := range []string{
		"server", "worker register", "worker doctor", "worker login", "worker configure worker",
		"worker configure provider", "worker service install", "worker service restart", "worker service status",
		"worker service uninstall", "worker pin", "worker start", "worker run",
		"admin code", "admin mcp-code", "admin revoke", "admin hook", "admin deliveries", "admin approve",
		"thread workers", "thread list", "thread start", "thread read", "thread wait", "thread resume",
		"thread steer", "thread interrupt", "thread answer", "thread request-file", "thread read-file",
		"release keygen", "release public-key", "release manifest", "version",
	} {
		t.Run("command/"+cmd, func(t *testing.T) {
			out, _, err := captureRun(t, append(strings.Fields(cmd), "--help")...)
			if err != nil || !strings.Contains(out, "Usage: strandock "+cmd) || !strings.Contains(out, "Example:") {
				t.Fatalf("invalid help %q, error %v", out, err)
			}
		})
	}
	if _, _, err := captureRun(t, "thread", "unknown"); err == nil || !strings.Contains(err.Error(), "thread --help") {
		t.Fatalf("unknown commands must fail with relevant help: %v", err)
	}
	if _, _, err := captureRun(t, "thread", "start", "--query", "bogus"); err == nil || !strings.Contains(err.Error(), "thread start --help") {
		t.Fatalf("unsupported flags must fail: %v", err)
	}
}

func withAPI(t *testing.T, fn http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer client-test-token" && r.Header.Get("Authorization") != "Bearer admin-test-token" {
			t.Errorf("missing authentication")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fn(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("STRANDOCK_SERVER", srv.URL)
	t.Setenv("STRANDOCK_TOKEN", "client-test-token")
	t.Setenv("STRANDOCK_ADMIN_TOKEN", "admin-test-token")
}

func TestCLIWorkerAndThreadListing(t *testing.T) {
	const workers = `[{"id":"work1","name":"Development PC","online":true,"running":2,"slots":32,"os":"linux","arch":"amd64","providers":[{"name":"codex","ready":true,"models":[{"id":"model-1","efforts":["high"]}]}]}]`
	withAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/workers":
			io.WriteString(w, workers)
		case "/v1/threads":
			q := r.URL.Query()
			if q.Get("worker_id") != "work1" || q.Get("status") != "running" || q.Get("query") != "UI + tests" || q.Get("after") != "next page" || q.Get("limit") != "10" {
				t.Errorf("incorrect query: %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{"threads":[{"id":"th1","title":"Run tests","state":"running","worker_id":"work1","provider":"codex"}],"next_cursor":"next2"}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	out, _, err := captureRun(t, "thread", "workers")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Development PC", "work1", "online", "2/32", "model-1", "high"} {
		if !strings.Contains(out, want) {
			t.Errorf("worker output missing %q: %s", want, out)
		}
	}
	raw, _, err := captureRun(t, "thread", "workers", "--json")
	if err != nil || raw != workers {
		t.Fatalf("raw response modified: %q, %v", raw, err)
	}
	out, _, err = captureRun(t, "thread", "list", "--worker", "work1", "--status", "running", "--query", "UI + tests", "--after", "next page", "--limit", "10")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"th1", "running", "Run tests", "next2"} {
		if !strings.Contains(out, want) {
			t.Errorf("thread output missing %q: %s", want, out)
		}
	}
}

func TestCLIThreadExecutionAndHistoricalRead(t *testing.T) {
	withAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/threads":
			var req protocol.Start
			if e := json.NewDecoder(r.Body).Decode(&req); e != nil || req.WorkerID != "work1" || req.Provider != "codex" || req.Prompt != "Run tests" || req.Effort != "high" || req.RequestID == "" || !req.Persistent {
				t.Errorf("incorrect start: %+v, %v", req, e)
			}
			io.WriteString(w, `{"thread_id":"th1","execution_id":"ex1","state":"queued"}`)
		case "/v1/threads/th1/resume":
			var req protocol.Control
			if e := json.NewDecoder(r.Body).Decode(&req); e != nil || req.RequestID != "retry-id" || req.Prompt != "Fix failures" || req.Persistent == nil || *req.Persistent {
				t.Errorf("incorrect resume: %+v, %v", req, e)
			}
			io.WriteString(w, `{"thread_id":"th1","execution_id":"ex2","state":"queued"}`)
		case "/v1/threads/th1":
			if r.URL.Query().Get("execution_id") != "ex1" || r.URL.Query().Get("after") != "9" || r.URL.Query().Get("limit") != "500" || r.URL.Query().Get("delivery_after") != "d1" {
				t.Errorf("incorrect historical read: %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{"thread":{"id":"th1","title":"Run tests","worker_id":"work1","provider":"codex","state":"running","execution_id":"ex2","turn_id":"turn2","files_available":true,"questions":[{"id":"q1","kind":"question","method":"requestUserInput","execution_id":"ex2","review_url":"https://example.test/review"}]},"execution":{"id":"ex1","state":"completed","result":"Result: tests passed"},"events":[{"cursor":10,"type":"message.completed","data":{"text":"All tests passed"}}],"next_cursor":10}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	out, _, err := captureRun(t, "thread", "start", "--worker", "work1", "--prompt", "Run tests", "--effort", "high", "--persistent")
	if err != nil || !strings.Contains(out, "Thread ID: th1") || !strings.Contains(out, "Execution ID: ex1") || !strings.Contains(out, "State: queued") {
		t.Fatalf("start: %s, %v", out, err)
	}
	out, _, err = captureRun(t, "thread", "resume", "--id", "th1", "--prompt", "Fix failures", "--request-id", "retry-id", "--persistent=false")
	if err != nil || !strings.Contains(out, "Execution ID: ex2") {
		t.Fatalf("resume: %s, %v", out, err)
	}
	out, _, err = captureRun(t, "thread", "read", "--id", "th1", "--execution", "ex1", "--after", "9", "--limit", "500", "--delivery-after", "d1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Current execution ID: ex2", "Selected execution ID: ex1", "Selected state: completed", "Result: tests passed", "q1", "https://example.test/review", "Event cursor (--after): 10"} {
		if !strings.Contains(out, want) {
			t.Errorf("read output missing %q: %s", want, out)
		}
	}
}

func TestCLIArtifactLookupAndBinarySave(t *testing.T) {
	var storedID atomic.Value
	storedID.Store("")
	binary := []byte{0, 1, 2, 0xff}
	data, _ := json.Marshal(map[string]any{"name": "result.bin", "data": binary})
	ready, _ := json.Marshal(protocol.Event{ID: "event1", Type: "thread.artifact_ready", Data: data})
	withAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/threads/th1/artifact":
			var req protocol.Control
			if e := json.NewDecoder(r.Body).Decode(&req); e != nil || req.FilePath != "result.bin" || req.RequestID == "" {
				t.Errorf("incorrect artifact request: %+v, %v", req, e)
			}
			storedID.Store(req.RequestID)
			io.WriteString(w, `{"accepted":true}`)
		case "/v1/artifacts/" + storedID.Load().(string):
			w.Write(ready)
		case "/v1/artifacts/failed":
			io.WriteString(w, `{"type":"thread.artifact_failed","data":{"reason":"file missing"}}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	out, _, err := captureRun(t, "thread", "request-file", "--id", "th1", "--file", "result.bin")
	artifactID := storedID.Load().(string)
	if err != nil || artifactID == "" || !strings.Contains(out, "Artifact ID: "+artifactID) {
		t.Fatalf("artifact request ID not available: %s, %v", out, err)
	}
	out, _, err = captureRun(t, "thread", "read-file", "--id", artifactID, "--json")
	if err != nil || out != string(ready) {
		t.Fatalf("raw artifact response: %s, %v", out, err)
	}
	out, _, err = captureRun(t, "thread", "read-file", "--id", artifactID)
	if err != nil || !strings.Contains(out, "Use --output") {
		t.Fatalf("binary render: %q, %v", out, err)
	}
	output := filepath.Join(t.TempDir(), "result.bin")
	out, _, err = captureRun(t, "thread", "read-file", "--id", artifactID, "--output", output)
	file, readErr := os.ReadFile(output)
	if err != nil || readErr != nil || !bytes.Equal(file, binary) || !strings.Contains(out, "Saved") {
		t.Fatalf("save result %q, bytes %x, %v, %v", out, file, err, readErr)
	}
	if _, _, err = captureRun(t, "thread", "read-file", "--id", artifactID, "--output", output); err == nil {
		t.Fatal("artifact output silently overwrote an existing file")
	}
	if _, _, err := captureRun(t, "thread", "read-file", "--id", "failed"); err == nil || !strings.Contains(err.Error(), "file missing") {
		t.Fatalf("failed artifact returned success: %v", err)
	}
}

func TestCLIErrorsAndAdminOutput(t *testing.T) {
	const problem = "{\"code\":\"not_found\", \"message\":\"thread not found\"}\n"
	withAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/admin/codes":
			if r.Header.Get("Authorization") != "Bearer admin-test-token" {
				t.Error("admin credential not used")
			}
			io.WriteString(w, `{"code":"one-time-code"}`)
		case "/v1/threads/missing":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, problem)
		case "/v1/threads/reflected":
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"code":"forbidden","message":"client-test-token"}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	out, _, err := captureRun(t, "admin", "code")
	if err != nil || !strings.Contains(out, "one-time-code") || !strings.Contains(out, "15 minutes") || strings.Contains(out, "admin-test-token") {
		t.Fatalf("registration code: %q, %v", out, err)
	}
	if out, _, err = captureRun(t, "thread", "read", "--id", "missing"); err == nil || !strings.Contains(err.Error(), "HTTP 404") || !strings.Contains(err.Error(), "thread not found") || out != "" {
		t.Fatalf("human error: %q, %v", out, err)
	}
	if out, _, err = captureRun(t, "thread", "read", "--id", "missing", "--json"); err == nil || out != problem {
		t.Fatalf("raw error: %q, %v", out, err)
	}
	if out, _, err = captureRun(t, "thread", "read", "--id", "reflected", "--json"); err == nil || strings.Contains(out, "client-test-token") || strings.Contains(err.Error(), "client-test-token") {
		t.Fatalf("reflected token exposed: %q, %v", out, err)
	}
	if _, _, err := captureRun(t, "thread", "start", "--prompt", "Needs worker"); err == nil || !strings.Contains(err.Error(), "--worker") {
		t.Fatalf("required flag not validated: %v", err)
	}
}

func TestCLIReleasePublicKey(t *testing.T) {
	priv := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	secret := base64.StdEncoding.EncodeToString(priv)
	t.Setenv("STRANDOCK_SIGNING_KEY", secret)
	out, _, err := captureRun(t, "release", "public-key")
	expected := base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)) + "\n"
	if err != nil || out != expected || strings.Contains(out, secret) {
		t.Fatalf("unexpected signing public key output: %q, %v", out, err)
	}
	priv[len(priv)-1] ^= 1
	t.Setenv("STRANDOCK_SIGNING_KEY", base64.StdEncoding.EncodeToString(priv))
	out, _, err = captureRun(t, "release", "public-key")
	if err == nil || out != "" {
		t.Fatal("inconsistent signing key accepted")
	}
}

func TestWorkerDoctorReturnsFailedReadiness(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	home := t.TempDir()
	cfg := config.Defaults(home)
	cfg.Server, cfg.ID, cfg.Token, cfg.Name, cfg.Description = srv.URL, "worker-id", "secret-token", "home-pc", "test"
	cfg.Providers["codex"] = config.Provider{Binary: filepath.Join(home, "no-such-codex")}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STRANDOCK_HOME", "")
	out, log, err := captureRun(t, "worker", "doctor", "--home", home)
	if err == nil || !strings.Contains(out, "not ready") || !strings.Contains(log, "503") || strings.Contains(out+log, cfg.Token) {
		t.Fatalf("doctor not reporting failure: %s, %s, %v", out, log, err)
	}
}

func TestCLIControlRequestsPreserveProviderBoundaries(t *testing.T) {
	answerPath := filepath.Join(t.TempDir(), "answer.json")
	answer := []byte(`{"decision":"accept"}`)
	if err := os.WriteFile(answerPath, answer, 0600); err != nil {
		t.Fatal(err)
	}
	withAPI(t, func(w http.ResponseWriter, r *http.Request) {
		var ctl protocol.Control
		if err := json.NewDecoder(r.Body).Decode(&ctl); err != nil {
			t.Errorf("decode control: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if ctl.ExecutionID != "ex" || ctl.TurnID != "turn" || ctl.RequestID == "" {
			t.Errorf("control identifiers lost: %+v", ctl)
		}
		switch r.URL.Path {
		case "/v1/threads/th/steer":
			if ctl.Prompt != "Add a test" {
				t.Errorf("missing steer prompt: %+v", ctl)
			}
		case "/v1/threads/th/interrupt":
			if ctl.Scope != "turn" {
				t.Errorf("interrupt scope lost: %+v", ctl)
			}
		case "/v1/threads/th/answer", "/v1/threads/th/approve":
			wantToken := "client-test-token"
			if r.URL.Path == "/v1/threads/th/approve" {
				wantToken = "admin-test-token"
			}
			if r.Header.Get("Authorization") != "Bearer "+wantToken || ctl.QuestionID != "question" || !bytes.Equal(ctl.Answer, answer) {
				t.Errorf("request response or credential scope changed")
			}
		default:
			t.Errorf("unexpected control path %s", r.URL.Path)
		}
		io.WriteString(w, `{"accepted":true}`)
	})
	common := []string{"--id", "th", "--execution", "ex", "--turn", "turn"}
	for _, c := range [][]string{
		{"thread", "steer", "--prompt", "Add a test"},
		{"thread", "interrupt", "--scope", "turn"},
		{"thread", "answer", "--question", "question", "--answer-file", answerPath},
		{"admin", "approve", "--question", "question", "--answer-file", answerPath},
	} {
		out, _, err := captureRun(t, append(c, common...)...)
		if err != nil || !strings.Contains(out, "Request accepted") {
			t.Errorf("%s %s: %q, %v", c[0], c[1], out, err)
		}
	}
}

func TestWorkerServiceRestartRequestsGracefulRestart(t *testing.T) {
	home := t.TempDir()
	cfg := config.Defaults(home)
	cfg.Server, cfg.ID, cfg.Token, cfg.Name, cfg.Description = "http://127.0.0.1:1", "worker", "test-token", "test", "test"
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	lock, err := service.InstanceLock(filepath.Join(home, "supervisor.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	out, _, err := captureRun(t, "worker", "service", "restart", "--home", home)
	if err != nil || !strings.Contains(out, "restart requested") {
		t.Fatalf("restart command failed: %s %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(home, config.RestartRequest)); err != nil {
		t.Fatal(err)
	}
}

func TestCLIWaitPinsExecutionAndReturnsOnlyFinalResult(t *testing.T) {
	calls := 0
	withAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/threads/thread1" || r.URL.Query().Get("wait_seconds") != "25" {
			t.Errorf("wrong path: %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		calls++
		if calls == 1 {
			if r.URL.Query().Get("execution_id") != "" {
				t.Error("unexpected initial execution ID")
			}
			io.WriteString(w, `{"thread":{"id":"thread1","execution_id":"exec1","state":"running"},"execution":{"id":"exec1","state":"running"},"waiting":true}`)
			return
		}
		if r.URL.Query().Get("execution_id") != "exec1" {
			t.Error("wait lost execution ID")
		}
		io.WriteString(w, `{"thread":{"id":"thread1","execution_id":"exec2","state":"running"},"execution":{"id":"exec1","state":"completed","result":"done"},"waiting":false}`)
	})
	out, _, err := captureRun(t, "thread", "wait", "--id", "thread1", "--json")
	if err != nil || calls != 2 || !json.Valid([]byte(out)) || !strings.Contains(out, `"result":"done"`) {
		t.Fatalf("wait: %s %v calls=%d", out, err, calls)
	}
}

func TestPrivateCodexHomeDoesNotReplaceWorkingConfigurationWhenNotReady(t *testing.T) {
	home := t.TempDir()
	cfg := config.Defaults(home)
	cfg.Server, cfg.ID, cfg.Token, cfg.Name, cfg.Description = "https://example.com", "worker-id", "secret-token", "home-pc", "test"
	cfg.Providers["codex"] = config.Provider{Binary: filepath.Join(home, "no-such-codex"), Model: "test-model", Effort: "medium"}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--provider", "codex", "--codex-home", "relative"},
		{"--provider", "claude", "--codex-home", filepath.Join(home, "private")},
		{"--provider", "codex", "--codex-home", filepath.Join(home, "private")},
	} {
		_, _, err := captureRun(t, append([]string{"worker", "configure", "provider", "--home", home}, args...)...)
		if err == nil {
			t.Fatalf("accepted invalid or unready provider home: %v", args)
		}
		got, err := config.Load(home)
		if err != nil || got.Providers["codex"] != cfg.Providers["codex"] {
			t.Fatalf("existing configuration changed: %v", err)
		}
	}
}

// Fake the native Codex login and App Server at the executable boundary. No
// real account, network request, or credential file is used by this test.
func init() {
	mode := os.Getenv("STRANDOCK_CLI_FAKE_LOGIN")
	if mode == "" || len(os.Args) < 2 {
		return
	}
	switch os.Args[1] {
	case "--version":
		_, _ = os.Stdout.WriteString("codex-cli fixture\n")
		os.Exit(0)
	case "login", "app-server":
	default:
		return
	}
	home := os.Getenv("STRANDOCK_CLI_EXPECT_HOME")
	if home == "" || os.Getenv("CODEX_HOME") != home || os.Getenv("CODEX_SQLITE_HOME") != home {
		os.Exit(9)
	}
	if os.Args[1] == "login" {
		isDevice := len(os.Args) == 3 && os.Args[2] == "--device-auth"
		if (os.Getenv("STRANDOCK_CLI_EXPECT_DEVICE") == "1") != isDevice || mode == "failed-login" {
			os.Exit(8)
		}
		os.Exit(0)
	}
	scan := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for scan.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(scan.Bytes(), &m) != nil || len(m.ID) == 0 {
			continue
		}
		var result any = map[string]any{}
		switch m.Method {
		case "initialize":
			result = map[string]any{"userAgent": "fixture"}
		case "model/list":
			result = map[string]any{"data": []map[string]any{{"id": "test-model", "model": "test-model"}}}
		case "account/read":
			var account any = map[string]string{"type": "chatgpt"}
			if mode == "unready" {
				account = nil
			}
			result = map[string]any{"requiresOpenaiAuth": true, "account": account}
		}
		_ = out.Encode(map[string]any{"id": m.ID, "result": result})
	}
	os.Exit(0)
}

func TestWorkerLoginPrivateHome(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mode, existingHome  string
		explicit, device, success bool
	}{
		{"default", "success", "", false, false, true},
		{"headless-custom", "success", "", true, true, true},
		{"existing-home", "success", "existing", false, false, true},
		{"failed-login", "failed-login", "", false, false, false},
		{"unready", "unready", "", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			cfg := config.Defaults(home)
			cfg.Server, cfg.ID, cfg.Token, cfg.Name, cfg.Description = "https://example.com", "worker-id", "secret-token", "home-pc", "test"
			p := config.Provider{Binary: binary, Model: "test-model", Effort: "medium"}
			if tc.existingHome != "" {
				p.CodexHome = filepath.Join(home, tc.existingHome)
			}
			cfg.Providers["codex"] = p
			if err := config.Save(home, cfg); err != nil {
				t.Fatal(err)
			}
			expected := filepath.Join(home, "codex")
			if p.CodexHome != "" {
				expected = p.CodexHome
			}
			args := []string{"worker", "login", "--home", home}
			if tc.explicit {
				expected = filepath.Join(home, "custom private")
				args = append(args, "--codex-home", expected)
			}
			if tc.device {
				args = append(args, "--device-auth")
				t.Setenv("STRANDOCK_CLI_EXPECT_DEVICE", "1")
			} else {
				t.Setenv("STRANDOCK_CLI_EXPECT_DEVICE", "")
			}
			t.Setenv("STRANDOCK_CLI_FAKE_LOGIN", tc.mode)
			t.Setenv("STRANDOCK_CLI_EXPECT_HOME", expected)
			ordinary := filepath.Join(home, "ordinary")
			t.Setenv("CODEX_HOME", ordinary)
			t.Setenv("CODEX_SQLITE_HOME", ordinary)
			out, logs, err := captureRun(t, args...)
			if tc.success != (err == nil) {
				t.Fatalf("login result: %v; output %s %s", err, out, logs)
			}
			got, err := config.Load(home)
			if err != nil {
				t.Fatal(err)
			}
			if tc.success {
				p.CodexHome = expected
			}
			if got.Providers["codex"] != p || got.ID != cfg.ID || got.Token != cfg.Token ||
				os.Getenv("CODEX_HOME") != ordinary || os.Getenv("CODEX_SQLITE_HOME") != ordinary {
				t.Fatal("settings or parent environment changed unexpectedly")
			}
		})
	}
}
