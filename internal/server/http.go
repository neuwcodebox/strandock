package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

type HTTPConfig struct {
	Context                                        context.Context
	ReleaseDir                                     string
	AdminToken, ClientToken, DraftToken, PublicURL string
	Release                                        func(protocol.Worker) *protocol.Release
}
type HTTP struct {
	core              *Core
	cfg               HTTPConfig
	log               *slog.Logger
	operator          *operatorAuth
	publicBodySlots   chan struct{}
	authBodySlots     chan struct{}
	draftBodySlots    chan struct{}
	authBodyTimeout   time.Duration
	publicBodyTimeout time.Duration
	responseSlots     map[string]chan struct{}
	releaseSlots      chan struct{}
	waitSlots         chan struct{}
	transferSlots     chan struct{}
	responseTimeout   time.Duration
	releaseTimeout    time.Duration
	downloadMu        sync.Mutex
	downloadActive    map[string]int
	workerSessions    *workerSessionLimiter
}

func validAccessToken(token string) bool {
	// Previous example values were public and long enough to pass the old
	// length check. Never accept these shipped placeholder credentials.
	return len(token) >= 32 && len(token) <= 512 && strings.TrimSpace(token) == token && !strings.HasPrefix(token, "replace-me-")
}
func NewHTTP(c *Core, cfg HTTPConfig, log *slog.Logger) (http.Handler, error) {
	if !validAccessToken(cfg.AdminToken) || !validAccessToken(cfg.ClientToken) || !validAccessToken(cfg.DraftToken) || same(cfg.AdminToken, cfg.ClientToken) || same(cfg.AdminToken, cfg.DraftToken) || same(cfg.DraftToken, cfg.ClientToken) {
		return nil, errors.New("three distinct non-placeholder credentials of at least 32 bytes required")
	}
	u, e := url.Parse(cfg.PublicURL)
	if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"))) {
		return nil, errors.New("public URL must be HTTPS or loopback HTTP")
	}
	prefix := strings.TrimSuffix(u.Path, "/")
	if prefix != "" && (path.Clean(prefix) != prefix || strings.Contains(prefix, "\\") || strings.HasPrefix(u.EscapedPath(), "//")) {
		return nil, errors.New("public URL must have a canonical path prefix")
	}
	operator, err := newOperatorAuth(u)
	if err != nil {
		return nil, fmt.Errorf("configure operator passkeys: %w", err)
	}
	h := &HTTP{
		core: c, cfg: cfg, log: log, operator: operator,
		publicBodySlots: make(chan struct{}, 16), authBodySlots: make(chan struct{}, 32), draftBodySlots: make(chan struct{}, 16),
		authBodyTimeout: 15 * time.Second, publicBodyTimeout: 5 * time.Second,
		responseSlots: map[string]chan struct{}{
			"": make(chan struct{}, 16), "admin": make(chan struct{}, 8),
			"client": make(chan struct{}, 16), "draft": make(chan struct{}, 8),
		},
		releaseSlots: make(chan struct{}, 16), waitSlots: make(chan struct{}, 4), transferSlots: make(chan struct{}, 8), responseTimeout: 45 * time.Second, releaseTimeout: 2 * time.Minute,
		downloadActive: map[string]int{}, workerSessions: newWorkerSessionLimiter(128, 2),
	}
	direct, draft := h.mcp(false), h.mcp(true)
	mux := http.NewServeMux()
	h.registerOAuth(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { jsonOut(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /readyz", h.ready)
	mux.HandleFunc("POST /v1/register", h.publicBody(8<<10, h.register))
	mux.HandleFunc("GET /v1/worker/connect", h.connect)
	mux.HandleFunc("GET /v1/releases/{file}", h.releaseFile)
	mux.HandleFunc("POST /v1/admin/codes", h.only("admin", h.code))
	mux.HandleFunc("POST /v1/admin/revoke", h.only("admin", h.revoke))
	mux.HandleFunc("POST /v1/admin/hooks", h.only("admin", h.hook))
	mux.HandleFunc("GET /v1/admin/deliveries", h.only("admin", h.deliveries))
	mux.HandleFunc("GET /v1/workers", h.only("read", h.workers))
	mux.HandleFunc("GET /v1/threads", h.only("read", h.threads))
	mux.HandleFunc("POST /v1/threads", h.only("execute", h.start))
	mux.HandleFunc("GET /v1/threads/{id}", h.only("read", h.read))
	mux.HandleFunc("POST /v1/threads/{id}/resume", h.only("execute", h.resume))
	mux.HandleFunc("POST /v1/threads/{id}/steer", h.only("execute", h.control("steer")))
	mux.HandleFunc("POST /v1/threads/{id}/interrupt", h.only("execute", h.control("interrupt")))
	mux.HandleFunc("POST /v1/threads/{id}/answer", h.only("execute", h.control("answer")))
	mux.HandleFunc("POST /v1/threads/{id}/artifact", h.only("execute", h.control("artifact")))
	mux.HandleFunc("GET /v1/artifacts/{id}", h.only("execute", h.artifact))
	mux.HandleFunc("GET /v1/artifacts/{id}/content", h.only("execute", h.artifactContent))
	mux.HandleFunc("PUT /v1/uploads/{id}", h.putUpload)
	mux.HandleFunc("GET /v1/worker/uploads/{id}", h.workerUpload)
	mux.HandleFunc("PUT /v1/worker/artifacts/{id}", h.putArtifact)
	mux.HandleFunc("GET /download/{id}", h.artifactPage)
	mux.HandleFunc("POST /download/{id}", h.publicBody(4096, h.artifactLogin))
	mux.HandleFunc("POST /v1/threads/{id}/approve", h.only("admin", h.control("approve")))
	mux.HandleFunc("POST /v1/drafts", h.only("read", h.createDraft))
	mux.HandleFunc("GET /v1/drafts/{id}", h.only("read", h.getDraft))
	mux.HandleFunc("POST /v1/drafts/{id}/execute", h.only("admin", h.executeDraft))
	mux.HandleFunc("GET /approve/{id}", h.approvalPage)
	mux.HandleFunc("POST /approve/{id}", h.publicBody(4096, h.approvalSubmit))
	mux.HandleFunc("GET /requests/{thread}/{question}", h.requestPage)
	mux.HandleFunc("POST /requests/{thread}/{question}", h.publicBody(65536, h.requestSubmit))
	h.registerOperator(mux)
	mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch h.role(r) {
		case "admin", "client":
			h.authBody(direct.ServeHTTP)(w, r)
		case "draft":
			h.authBody(draft.ServeHTTP)(w, r)
		default:
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="%s"`, h.issuer(), mcpScope))
			jsonOut(w, 401, Problem{"unauthorized", "authentication required"})
		}
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if e := recover(); e != nil {
				h.log.Error("request panic", "path", r.URL.Path)
				jsonOut(w, 500, Problem{"internal", "request failed"})
			}
		}()
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodPost {
			r.Close = true
			w.Header().Set("Connection", "close")
		}
		h.serveResponse(w, r, mux)
	}), nil
}

// The ordinary API and stateless MCP calls return finite responses. Limit
// concurrent responses per credential before materializing data, and enforce
// write deadlines without shortening long-lived Worker WebSocket sessions.
func (h *HTTP) serveResponse(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if r.Method == http.MethodGet && r.URL.Path == "/v1/worker/connect" {
		// The WebSocket loop has its own per-poll read/write deadline.
		next.ServeHTTP(w, r)
		return
	}
	if binaryRoute(r) {
		h.transferResponse(w, r, next)
		return
	}
	slots, timeout := h.responseSlots[h.role(r)], h.responseTimeout
	if strings.HasPrefix(r.URL.Path, "/v1/releases/") {
		slots, timeout = h.releaseSlots, h.releaseTimeout
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		jsonOut(w, http.StatusServiceUnavailable, Problem{"unavailable", "response write deadline unavailable"})
		return
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		jsonOut(w, http.StatusTooManyRequests, Problem{"rate_limit", "response capacity exhausted"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	next.ServeHTTP(w, r.WithContext(ctx))
}

func (h *HTTP) reserveDownload(principal string) (func(), bool) {
	h.downloadMu.Lock()
	defer h.downloadMu.Unlock()
	if h.downloadActive[principal] >= 2 {
		return nil, false
	}
	h.downloadActive[principal]++
	return func() {
		h.downloadMu.Lock()
		defer h.downloadMu.Unlock()
		h.downloadActive[principal]--
		if h.downloadActive[principal] == 0 {
			delete(h.downloadActive, principal)
		}
	}, true
}

// These endpoints receive credentials in the body, so authentication cannot
// precede reading it. Bound both the body-read lifetime and concurrency. The
// response closes the connection rather than draining a rejected slow body.
func (h *HTTP) publicBody(limit int64, next http.HandlerFunc) http.HandlerFunc {
	return boundedBody(limit, h.publicBodySlots, h.publicBodyTimeout, next)
}

func (h *HTTP) authBody(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next(w, r)
			return
		}
		slots := h.authBodySlots
		if h.role(r) == "draft" {
			slots = h.draftBodySlots
		}
		boundedBody(protocol.MaxMessage, slots, h.authBodyTimeout, next)(w, r)
	}
}

func boundedBody(limit int64, slots chan struct{}, timeout time.Duration, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Close = true
		w.Header().Set("Connection", "close")
		if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout)); err != nil {
			jsonOut(w, http.StatusServiceUnavailable, Problem{"unavailable", "body read deadline unavailable"})
			return
		}
		if r.ContentLength > limit {
			jsonOut(w, http.StatusRequestEntityTooLarge, Problem{"invalid", "request body exceeds size limit"})
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			jsonOut(w, http.StatusTooManyRequests, Problem{"rate_limit", "request body capacity exhausted"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next(w, r)
	}
}

func (h *HTTP) role(r *http.Request) string {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case same(tok, h.cfg.AdminToken):
		return "admin"
	case same(tok, h.cfg.ClientToken):
		return "client"
	case same(tok, h.cfg.DraftToken):
		return "draft"
	case r.URL.Path == "/mcp" && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") && h.oauthAuthorized(r.Context(), tok):
		return "client"
	}
	return ""
}
func (h *HTTP) only(mode string, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		role := h.role(r)
		if role == "" {
			jsonOut(w, 401, Problem{"unauthorized", "authentication required"})
			return
		}
		if mode == "admin" && role != "admin" || mode == "execute" && role == "draft" {
			jsonOut(w, 403, Problem{"forbidden", "operation not authorized for this credential"})
			return
		}
		h.authBody(handler)(w, r)
	}
}
func jsonOut(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func reply(w http.ResponseWriter, v any, e error) {
	if e == nil {
		jsonOut(w, 200, v)
		return
	}
	status, detail := httpProblem(e)
	jsonOut(w, status, detail)
}

func httpProblem(e error) (int, Problem) {
	var p *Problem
	if errors.As(e, &p) {
		status := 400
		switch p.Code {
		case "unauthorized":
			status = 401
		case "forbidden":
			status = 403
		case "not_found":
			status = 404
		case "rate_limit":
			status = 429
		case "capacity":
			status = 507
		case "conflict", "offline", "unavailable", "expired", "files_missing":
			status = 409
		}
		return status, *p
	}
	if errors.Is(e, store.ErrNotFound) {
		return 404, Problem{"not_found", "not found"}
	}
	return 500, Problem{"internal", "internal service error"}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, protocol.MaxMessage)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if e := dec.Decode(v); e != nil {
		reply(w, nil, problem("invalid", "invalid JSON request"))
		return false
	}
	var extra any
	if e := dec.Decode(&extra); !errors.Is(e, io.EOF) {
		reply(w, nil, problem("invalid", "trailing request data"))
		return false
	}
	return true
}
func (h *HTTP) ready(w http.ResponseWriter, r *http.Request) {
	if e := h.core.db.Update(r.Context(), func(*store.Tx) error { return nil }); e != nil {
		jsonOut(w, 503, Problem{"unavailable", "storage unavailable"})
		return
	}
	jsonOut(w, 200, map[string]string{"status": "ready"})
}
func (h *HTTP) register(w http.ResponseWriter, r *http.Request) {
	var x protocol.Registration
	if !decode(w, r, &x) {
		return
	}
	v, e := h.core.Register(r.Context(), x)
	reply(w, v, e)
}
func (h *HTTP) code(w http.ResponseWriter, r *http.Request) {
	v, e := h.core.issueCode(r.Context())
	reply(w, map[string]string{"code": v}, e)
}
func (h *HTTP) revoke(w http.ResponseWriter, r *http.Request) {
	var x struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &x) {
		return
	}
	reply(w, map[string]bool{"revoked": true}, h.core.revoke(r.Context(), x.ID))
}
func (h *HTTP) hook(w http.ResponseWriter, r *http.Request) {
	var x Hook
	if !decode(w, r, &x) {
		return
	}
	reply(w, map[string]string{"id": x.ID}, h.core.saveHook(r.Context(), x))
}
func (h *HTTP) deliveries(w http.ResponseWriter, r *http.Request) {
	v, e := h.core.deliveryStatus(r.Context(), r.URL.Query().Get("thread_id"))
	reply(w, v, e)
}
func (h *HTTP) workers(w http.ResponseWriter, r *http.Request) {
	v, e := h.core.workers(r.Context())
	reply(w, v, e)
}
func (h *HTTP) threads(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	x := ListFilter{WorkerID: q.Get("worker_id"), Status: q.Get("status"), Query: q.Get("query"), After: q.Get("after")}
	fmt.Sscan(q.Get("limit"), &x.Limit)
	v, e := h.core.threads(r.Context(), x)
	reply(w, v, e)
}
func (h *HTTP) start(w http.ResponseWriter, r *http.Request) {
	var x protocol.Start
	if !decode(w, r, &x) {
		return
	}
	v, e := h.core.Start(r.Context(), x)
	reply(w, v, e)
}
func (h *HTTP) read(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Has("wait_seconds") {
		seconds, err := strconv.Atoi(q.Get("wait_seconds"))
		if err != nil {
			reply(w, nil, problem("invalid", "invalid wait_seconds"))
			return
		}
		in := readArgs{ThreadID: r.PathValue("id"), ExecutionID: q.Get("execution_id"), WaitSeconds: &seconds, DeliveryAfter: q.Get("delivery_after")}
		if q.Has("after") {
			value, err := strconv.ParseInt(q.Get("after"), 10, 64)
			if err != nil {
				reply(w, nil, problem("invalid", "invalid after cursor"))
				return
			}
			in.After = &value
		}
		if q.Has("limit") {
			value, err := strconv.Atoi(q.Get("limit"))
			if err != nil {
				reply(w, nil, problem("invalid", "invalid limit"))
				return
			}
			in.Limit = &value
		}
		result, err := h.readThread(r.Context(), in, h.role(r) == "draft")
		reply(w, result, err)
		return
	}
	var after int64
	var limit int
	fmt.Sscan(q.Get("after"), &after)
	fmt.Sscan(q.Get("limit"), &limit)
	v, e := h.core.readWithDeliveries(r.Context(), r.PathValue("id"), q.Get("execution_id"), after, limit, q.Get("delivery_after"))
	h.prepareThreadView(&v, h.role(r) == "draft")
	reply(w, v, e)
}
func (h *HTTP) resume(w http.ResponseWriter, r *http.Request) {
	var x protocol.Control
	if !decode(w, r, &x) {
		return
	}
	x.ThreadID = r.PathValue("id")
	v, e := h.core.Resume(r.Context(), x)
	reply(w, v, e)
}
func (h *HTTP) control(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var x protocol.Control
		if !decode(w, r, &x) {
			return
		}
		x.ThreadID = r.PathValue("id")
		reply(w, map[string]bool{"accepted": true}, h.core.Control(r.Context(), kind, x, h.role(r) == "admin"))
	}
}
func (h *HTTP) createDraft(w http.ResponseWriter, r *http.Request) {
	var x Draft
	if !decode(w, r, &x) {
		return
	}
	v, e := h.core.createDraft(r.Context(), x)
	reply(w, map[string]any{"draft": v, "review_url": h.operator.publicURL() + "/approve/" + v.ID}, e)
}
func (h *HTTP) getDraft(w http.ResponseWriter, r *http.Request) {
	v, e := h.core.draft(r.Context(), r.PathValue("id"), false)
	reply(w, v, e)
}
func (h *HTTP) executeDraft(w http.ResponseWriter, r *http.Request) {
	v, e := h.core.draft(r.Context(), r.PathValue("id"), true)
	reply(w, v, e)
}

func (h *HTTP) connect(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get("X-Worker-ID")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if e := h.core.AuthenticateWorker(r.Context(), id, token); e != nil {
		reply(w, nil, e)
		return
	}
	lease, release, ok := h.workerSessions.acquire(id)
	if !ok {
		jsonOut(w, http.StatusTooManyRequests, Problem{"rate_limit", "worker connection capacity exhausted"})
		return
	}
	defer release()
	// net/http may leave a response deadline on a hijacked connection.
	// The authenticated WebSocket instead uses a fresh bounded poll context.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		reply(w, nil, problem("unavailable", "worker transport deadline could not be reset"))
		return
	}
	conn, e := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if e != nil {
		return
	}
	defer conn.CloseNow()
	lease.replace(conn)
	defer lease.remove(conn)
	if h.cfg.Context != nil {
		stop := context.AfterFunc(h.cfg.Context, func() { _ = conn.CloseNow() })
		defer stop()
	}
	conn.SetReadLimit(protocol.MaxMessage)
	for {
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		var p protocol.Poll
		e = wsjson.Read(ctx, conn, &p)
		if e != nil {
			cancel()
			return
		}
		v, e := lease.poll(conn, func() (protocol.Reply, error) { return h.core.Poll(ctx, id, token, p) })
		if e != nil {
			cancel()
			_ = conn.Close(websocket.StatusPolicyViolation, "poll rejected")
			return
		}
		if h.cfg.Release != nil {
			v.Release = h.cfg.Release(p.Worker)
		}
		e = wsjson.Write(ctx, conn, v)
		cancel()
		if e != nil {
			return
		}
	}
}

func (h *HTTP) releaseFile(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get("X-Worker-ID")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	principal := "admin"
	if h.role(r) != "admin" {
		if e := h.core.AuthenticateWorker(r.Context(), id, token); e != nil {
			reply(w, nil, e)
			return
		}
		principal = "worker:" + id
	}
	release, ok := h.reserveDownload(principal)
	if !ok {
		jsonOut(w, http.StatusTooManyRequests, Problem{"rate_limit", "release download capacity exhausted for credential"})
		return
	}
	defer release()
	name := r.PathValue("file")
	if h.cfg.ReleaseDir == "" || name == "" || filepath.Base(name) != name || strings.ContainsAny(name, "/\\") {
		reply(w, nil, problem("not_found", "release not found"))
		return
	}
	path := filepath.Join(h.cfg.ReleaseDir, name)
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() {
		reply(w, nil, problem("not_found", "release not found"))
		return
	}
	http.ServeFile(w, r, path)
}

func (h *HTTP) artifact(w http.ResponseWriter, r *http.Request) {
	v, data, e := h.artifactMetadata(r, r.PathValue("id"))
	if e == nil && v.Type == "thread.artifact_ready" && (data.Streamed || r.URL.Query().Get("metadata") == "1") {
		data.Data = nil
		v.Data, _ = json.Marshal(data)
	}
	reply(w, v, e)
}

func (h *HTTP) prepareThreadView(view *ThreadView, draftOnly bool) {
	// Draft clients can monitor outcomes but cannot retrieve arbitrary workspace
	// files, including copies embedded in the thread event history.
	if draftOnly {
		for i := range view.Events {
			switch view.Events[i].Type {
			case "thread.artifact_ready", "thread.artifact_failed":
				view.Events[i].Data = nil
			}
		}
	}
	for i := range view.Thread.Questions {
		q := &view.Thread.Questions[i]
		q.ReviewURL = h.operator.publicURL() + "/requests/" + url.PathEscape(view.Thread.ID) + "/" + url.PathEscape(q.ID)
	}
}
