package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/server"
)

type clientOptions struct {
	base, id, workerID, provider, prompt, model, effort    string
	execution, turn, hookURL, notify, question, answerFile string
	filePath, output, requestID, offlineUntil, scope       string
	status, query, after, deliveryAfter, deliveryThread    string
	limit                                                  int
	attachments                                            []string
	archive, inline                                        bool
	persistent, allowMissing, raw                          bool
}

type clientRequest struct {
	method string
	path   string
	body   any
}

func clientCmd(ctx context.Context, group string, args []string) error {
	help := threadHelp
	if group == "admin" {
		help = adminHelp
	}
	if groupHelp(args, help) {
		return nil
	}
	op := group + " " + args[0]
	f, o, summary, example := clientFlags(op)
	if f == nil {
		return unknownCommand(" "+group, args[0])
	}
	if e := parseFlags(f, args[1:], summary, example); e != nil {
		return e
	}
	if o.base == "" {
		o.base = env("STRANDOCK_SERVER", "http://127.0.0.1:8080")
	}
	if o.requestID == "" {
		o.requestID = protocol.ShortID()
	}
	var persistent *bool
	f.Visit(func(f *flag.Flag) {
		if f.Name == "persistent" {
			persistent = &o.persistent
		}
	})
	req, err := o.request(op, persistent)
	if err != nil {
		return err
	}
	if !config.SecureURL(o.base) {
		return errors.New("HTTPS server URL required (HTTP is allowed only on loopback)")
	}
	token := os.Getenv("STRANDOCK_TOKEN")
	if group == "admin" {
		token = env("STRANDOCK_ADMIN_TOKEN", token)
	}
	if token == "" {
		return errors.New("set STRANDOCK_TOKEN; administrative commands accept STRANDOCK_ADMIN_TOKEN")
	}
	if op == "thread wait" {
		return waitClient(ctx, o.base, token, req, o)
	}
	if op == "thread start" && len(o.attachments) > 0 {
		uploads, err := prepareUploads(ctx, o.attachments, o.requestID)
		if err != nil {
			return err
		}
		files, err := uploadFiles(ctx, o.base, token, uploads)
		if err != nil {
			return err
		}
		start := req.body.(protocol.Start)
		start.Files = files
		req.body = start
	}
	var rawOut io.Writer
	if o.raw && op != "thread read-file" {
		rawOut = os.Stdout
	}
	body, err := call(ctx, o.base, token, req, rawOut)
	if err != nil {
		// Keep the server's structured problem available to scripts without
		// printing an HTML error page or any echoed credentials.
		if o.raw && json.Valid(body) {
			if _, writeErr := os.Stdout.Write(body); writeErr != nil {
				return writeErr
			}
		}
		return err
	}
	if op == "thread read-file" {
		if handled, err := readStreamedArtifact(ctx, o.base, token, o.id, body, o.raw, o.output); handled {
			return err
		}
		return renderArtifact(os.Stdout, body, o.raw, o.output)
	}
	if o.raw {
		// The raw success response has already been streamed to stdout.
		// The HTTP artifact endpoint acknowledges the request, rather than
		// returning the client-generated lookup ID. Preserve raw stdout.
		if op == "thread request-file" {
			fmt.Fprintln(os.Stderr, "Artifact ID:", terminalText(o.requestID))
		}
		return nil
	}
	return renderClientResult(os.Stdout, op, body, o)
}

func clientFlags(op string) (*flag.FlagSet, *clientOptions, string, string) {
	f := newFlags(op)
	o := &clientOptions{provider: "codex", scope: "execution"}
	f.StringVar(&o.base, "server", "", "server URL (default: STRANDOCK_SERVER or loopback port 8080)")
	f.BoolVar(&o.raw, "json", false, "print the raw JSON API response")
	id := func(resource string) { f.StringVar(&o.id, "id", "", resource+" ID (required)") }
	execution := func() { f.StringVar(&o.execution, "execution", "", "execution ID") }
	turn := func() { f.StringVar(&o.turn, "turn", "", "active turn ID") }
	request := func() { f.StringVar(&o.requestID, "request-id", "", "idempotency key (generated if omitted)") }
	prompt := func() { f.StringVar(&o.prompt, "prompt", "", "instructions for the provider (required)") }
	runOptions := func() {
		prompt()
		request()
		f.StringVar(&o.model, "model", "", "model ID from thread workers")
		f.StringVar(&o.effort, "effort", "", "reasoning effort")
		f.StringVar(&o.notify, "notify", "", "notification target ID")
		f.BoolVar(&o.persistent, "persistent", false, "use a provider durable goal if supported")
	}
	page := func() {
		f.StringVar(&o.after, "after", "", "cursor from a previous response")
		f.IntVar(&o.limit, "limit", 0, "maximum items (server default if omitted)")
	}
	var summary, example string
	switch op {
	case "admin code":
		summary, example = "Issue a one-time worker registration code (valid for 15 minutes).", "admin code"
	case "admin mcp-code":
		summary, example = "Issue a one-time OAuth MCP connection code (valid for 15 minutes).", "admin mcp-code"
	case "admin revoke":
		id("worker")
		summary, example = "Revoke a worker's credentials.", "admin revoke --id WORKER_ID"
	case "admin hook":
		id("notification target")
		f.StringVar(&o.hookURL, "url", "", "HTTPS webhook URL (required)")
		summary, example = "Register or update a notification target. Set STRANDOCK_WEBHOOK_SECRET in your environment.", "admin hook --id default --url https://receiver.example.com/hook"
	case "admin deliveries":
		f.StringVar(&o.deliveryThread, "thread-id", "", "show deliveries for one thread")
		summary, example = "Inspect webhook attempts and delivery status.", "admin deliveries --thread-id THREAD_ID"
	case "thread workers":
		summary, example = "List registered workers and ready providers, including available models.", "thread workers"
	case "thread list":
		f.StringVar(&o.workerID, "worker", "", "filter by worker ID")
		f.StringVar(&o.status, "status", "", "filter by thread state")
		f.StringVar(&o.query, "query", "", "search thread title")
		page()
		summary, example = "List or search threads.", "thread list --status running --limit 20"
	case "thread read":
		id("thread")
		execution()
		page()
		f.StringVar(&o.deliveryAfter, "delivery-after", "", "notification delivery cursor")
		summary, example = "Read a thread, its outcome, pending questions and event history.", "thread read --id THREAD_ID --after 0 --limit 30"
	case "thread wait":
		id("thread")
		execution()
		summary, example = "Wait until the selected execution finishes or needs input; Ctrl+C only stops waiting.", "thread wait --id THREAD_ID --execution EXEC_ID"
	case "thread start":
		f.StringVar(&o.workerID, "worker", "", "target worker ID (required)")
		f.StringVar(&o.provider, "provider", "codex", "provider name")
		runOptions()
		f.StringVar(&o.offlineUntil, "offline-until", "", "RFC3339 deadline for an explicitly queued offline start")
		f.Func("attach", "attach a local file (repeatable; PATH or WORKSPACE_PATH=LOCAL_PATH)", func(v string) error { o.attachments = append(o.attachments, v); return nil })
		summary, example = "Queue a new thread on a worker and return thread and execution IDs.", "thread start --worker WORKER_ID --provider codex --prompt 'Run tests' --effort high"
	case "thread resume":
		id("thread")
		runOptions()
		f.BoolVar(&o.allowMissing, "allow-missing-files", false, "acknowledge files were cleaned before resume")
		summary, example = "Queue a new execution in an existing thread; omit --persistent to retain its setting.", "thread resume --id THREAD_ID --prompt 'Fix any failures'"
	case "thread steer":
		id("thread")
		execution()
		turn()
		prompt()
		request()
		summary, example = "Send additional instructions to the active turn.", "thread steer --id THREAD_ID --execution EXEC_ID --turn TURN_ID --prompt 'Add a test'"
	case "thread interrupt":
		id("thread")
		execution()
		turn()
		request()
		f.StringVar(&o.scope, "scope", "execution", "interrupt execution or turn (turn requires --turn)")
		summary, example = "Request an interrupt for the selected execution or turn.", "thread interrupt --id THREAD_ID --execution EXEC_ID"
	case "thread answer", "admin approve":
		id("thread")
		execution()
		turn()
		request()
		f.StringVar(&o.question, "question", "", "pending request ID (required)")
		f.StringVar(&o.answerFile, "answer-file", "", "provider response JSON file (required)")
		summary = "Answer a pending provider question."
		if op == "admin approve" {
			summary = "Respond to a pending provider approval as the operator."
		}
		example = op + " --id THREAD_ID --execution EXEC_ID --turn TURN_ID --question QUESTION_ID --answer-file answer.json"
	case "thread request-file":
		id("thread")
		request()
		f.StringVar(&o.filePath, "file", "", "safe relative workspace path (required)")
		f.BoolVar(&o.archive, "archive", false, "archive the selected workspace directory as ZIP")
		f.BoolVar(&o.inline, "inline", false, "request a legacy inline file (1 MiB max)")
		summary, example = "Request a binary file or ZIP folder from an inactive thread and get its artifact ID.", "thread request-file --id THREAD_ID --file result.txt"
	case "thread read-file":
		id("artifact")
		f.StringVar(&o.output, "output", "", "save exact file contents to a new local file (never overwrite)")
		summary, example = "Read an artifact response. Use --output for binary files.", "thread read-file --id ARTIFACT_ID --output result.txt"
	default:
		return nil, nil, "", ""
	}
	return f, o, summary, example
}

func (o *clientOptions) request(op string, persistent *bool) (clientRequest, error) {
	query := url.Values{}
	add := func(name, value string) {
		if value != "" {
			query.Set(name, value)
		}
	}
	addLimit := func(max int) error {
		if o.limit < 0 || o.limit > max {
			return fmt.Errorf("--limit must be between 1 and %d, or omitted", max)
		}
		if o.limit != 0 {
			query.Set("limit", strconv.Itoa(o.limit))
		}
		return nil
	}
	required := func(value, arg string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("--%s is required", arg)
		}
		return nil
	}
	requireID := func() error { return required(o.id, "id") }
	get := func(path string) clientRequest {
		if encoded := query.Encode(); encoded != "" {
			path += "?" + encoded
		}
		return clientRequest{method: http.MethodGet, path: path}
	}
	post := func(path string, body any) clientRequest {
		return clientRequest{method: http.MethodPost, path: path, body: body}
	}
	threadPath := "/v1/threads/" + url.PathEscape(o.id)
	control := protocol.Control{RequestID: o.requestID}
	switch op {
	case "admin code":
		return post("/v1/admin/codes", struct{}{}), nil
	case "admin mcp-code":
		return post("/v1/admin/mcp-codes", struct{}{}), nil
	case "admin revoke":
		if err := requireID(); err != nil {
			return clientRequest{}, err
		}
		return post("/v1/admin/revoke", map[string]string{"id": o.id}), nil
	case "admin hook":
		if err := requireID(); err != nil {
			return clientRequest{}, err
		}
		if err := required(o.hookURL, "url"); err != nil {
			return clientRequest{}, err
		}
		if os.Getenv("STRANDOCK_WEBHOOK_SECRET") == "" {
			return clientRequest{}, errors.New("set STRANDOCK_WEBHOOK_SECRET (at least 32 bytes)")
		}
		return post("/v1/admin/hooks", map[string]string{"id": o.id, "url": o.hookURL, "secret": os.Getenv("STRANDOCK_WEBHOOK_SECRET")}), nil
	case "admin deliveries":
		add("thread_id", o.deliveryThread)
		return get("/v1/admin/deliveries"), nil
	case "thread workers":
		return get("/v1/workers"), nil
	case "thread list":
		add("worker_id", o.workerID)
		add("status", o.status)
		add("query", o.query)
		add("after", o.after)
		if err := addLimit(200); err != nil {
			return clientRequest{}, err
		}
		return get("/v1/threads"), nil
	case "thread start":
		if err := required(o.workerID, "worker"); err != nil {
			return clientRequest{}, err
		}
		if err := required(o.prompt, "prompt"); err != nil {
			return clientRequest{}, err
		}
		var deadline *time.Time
		if o.offlineUntil != "" {
			parsed, err := time.Parse(time.RFC3339, o.offlineUntil)
			if err != nil {
				return clientRequest{}, errors.New("--offline-until must be an RFC3339 timestamp")
			}
			deadline = &parsed
		}
		return post("/v1/threads", protocol.Start{
			WorkerID: o.workerID, Provider: o.provider, Prompt: o.prompt, Model: o.model,
			Effort: o.effort, RequestID: o.requestID, Notify: o.notify, Persistent: o.persistent, OfflineUntil: deadline,
		}), nil
	}
	if err := requireID(); err != nil {
		return clientRequest{}, err
	}
	switch op {
	case "thread wait":
		add("execution_id", o.execution)
		add("wait_seconds", "25")
		return get(threadPath), nil
	case "thread read":
		add("execution_id", o.execution)
		if o.after != "" {
			n, err := strconv.ParseInt(o.after, 10, 64)
			if err != nil || n < 0 {
				return clientRequest{}, errors.New("--after must be a nonnegative event cursor")
			}
			add("after", o.after)
		}
		add("delivery_after", o.deliveryAfter)
		if err := addLimit(500); err != nil {
			return clientRequest{}, err
		}
		return get(threadPath), nil
	case "thread resume":
		if err := required(o.prompt, "prompt"); err != nil {
			return clientRequest{}, err
		}
		control.Prompt, control.Model, control.Effort, control.Notify = o.prompt, o.model, o.effort, o.notify
		control.Persistent, control.AllowMissingFiles = persistent, o.allowMissing
		return post(threadPath+"/resume", control), nil
	case "thread steer":
		if err := required(o.turn, "turn"); err != nil {
			return clientRequest{}, err
		}
		if err := required(o.prompt, "prompt"); err != nil {
			return clientRequest{}, err
		}
		control.ExecutionID, control.TurnID, control.Prompt = o.execution, o.turn, o.prompt
		return post(threadPath+"/steer", control), nil
	case "thread interrupt":
		if o.scope != "execution" && o.scope != "turn" {
			return clientRequest{}, errors.New("--scope must be execution or turn")
		}
		if o.scope == "turn" && o.turn == "" || o.execution == "" && o.turn == "" {
			return clientRequest{}, errors.New("specify --execution or --turn (turn scope requires --turn)")
		}
		control.ExecutionID, control.TurnID, control.Scope = o.execution, o.turn, o.scope
		return post(threadPath+"/interrupt", control), nil
	case "thread answer", "admin approve":
		if err := required(o.execution, "execution"); err != nil {
			return clientRequest{}, err
		}
		if err := required(o.question, "question"); err != nil {
			return clientRequest{}, err
		}
		if err := required(o.answerFile, "answer-file"); err != nil {
			return clientRequest{}, err
		}
		b, err := os.ReadFile(o.answerFile)
		if err != nil {
			return clientRequest{}, err
		}
		if !json.Valid(b) {
			return clientRequest{}, errors.New("answer file must contain valid JSON")
		}
		control.ExecutionID, control.TurnID, control.QuestionID, control.Answer = o.execution, o.turn, o.question, b
		verb := "answer"
		if op == "admin approve" {
			verb = "approve"
		}
		return post(threadPath+"/"+verb, control), nil
	case "thread request-file":
		if err := required(o.filePath, "file"); err != nil {
			return clientRequest{}, err
		}
		control.FilePath = o.filePath
		if o.archive && o.inline {
			return clientRequest{}, errors.New("--archive and --inline are mutually exclusive")
		}
		if !o.inline {
			control.ArtifactMode = "download"
		}
		if o.archive {
			control.ArtifactMode = "archive"
		}
		return post(threadPath+"/artifact", control), nil
	case "thread read-file":
		if o.raw && o.output != "" {
			return clientRequest{}, errors.New("--json and --output are mutually exclusive")
		}
		return get("/v1/artifacts/" + url.PathEscape(o.id)), nil
	default:
		return clientRequest{}, errors.New("unsupported command")
	}
}

func call(ctx context.Context, base, token string, r clientRequest, rawOut io.Writer) ([]byte, error) {
	var input io.Reader
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return nil, err
		}
		input = bytes.NewReader(b)
	}
	req, e := http.NewRequestWithContext(ctx, r.method, strings.TrimRight(base, "/")+r.path, input)
	if e != nil {
		return nil, e
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	cl := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, e := cl.Do(req)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	if resp.StatusCode < 300 && rawOut != nil {
		_, err := io.Copy(rawOut, resp.Body)
		return nil, err
	}
	// Human-readable responses are decoded in memory. The raw mode streams
	// success responses without a new size limit.
	const maxBody = 64 << 20
	b, e := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if e != nil {
		return nil, e
	}
	if len(b) > maxBody {
		return nil, errors.New("server response exceeds 64 MiB; narrow the query, request a smaller page or use --json")
	}
	if resp.StatusCode >= 300 {
		// A configured endpoint may be unavailable or return non-Strandock
		// errors. Never expose reflected auth or webhook credentials.
		var p server.Problem
		secrets := []string{token, os.Getenv("STRANDOCK_WEBHOOK_SECRET")}
		for _, secret := range secrets {
			if secret != "" && bytes.Contains(b, []byte(secret)) {
				b = nil
				break
			}
		}
		if e := json.Unmarshal(b, &p); e == nil && p.Message != "" {
			return b, fmt.Errorf("HTTP %d (%s): %s", resp.StatusCode, oneLine(p.Code), terminalText(p.Message))
		}
		return nil, fmt.Errorf("HTTP %d (%s)", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return b, nil
}

// Each HTTP observation is bounded; the CLI continues waiting across
// observations until the execution reaches an outcome or needs attention.
func waitClient(ctx context.Context, base, token string, req clientRequest, o *clientOptions) error {
	for {
		body, err := call(ctx, base, token, req, nil)
		if err != nil {
			return err
		}
		var v server.WaitResult
		if err = json.Unmarshal(body, &v); err != nil {
			return err
		}
		if v.Thread.ID == "" || v.Execution == nil || v.Execution.ID == "" {
			return errors.New("server did not return a thread execution")
		}
		if !v.Waiting {
			if o.raw {
				_, err = os.Stdout.Write(body)
				return err
			}
			printThread(os.Stdout, v.ThreadView)
			return nil
		}
		// The first response resolves the execution if --execution was omitted.
		o.execution = v.Execution.ID
		req, err = o.request("thread wait", nil)
		if err != nil {
			return err
		}
		// A saturated wait pool may return immediately. Do not busy-loop.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
