package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"github.com/neuwcodebox/strandock/internal/provider/claude"
	"github.com/neuwcodebox/strandock/internal/provider/codex"
	"github.com/neuwcodebox/strandock/internal/release"
	"github.com/neuwcodebox/strandock/internal/server"
	"github.com/neuwcodebox/strandock/internal/service"
	"github.com/neuwcodebox/strandock/internal/store"
	"github.com/neuwcodebox/strandock/internal/worker"
)

var version = "dev"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if e := run(ctx, os.Args[1:]); e != nil && !errors.Is(e, context.Canceled) {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func usage() error {
	return errors.New("usage: strandock server | worker register/start/doctor/configure/service | admin code/revoke/hook | thread list/read/start/resume/interrupt | release keygen/manifest | version")
}
func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usage()
	}
	switch args[0] {
	case "version", "--version":
		fmt.Println(version)
		return nil
	case "server":
		return serve(ctx, args[1:])
	case "worker":
		return workerCmd(ctx, args[1:])
	case "admin":
		return clientCmd(ctx, "admin", args[1:])
	case "thread":
		return clientCmd(ctx, "thread", args[1:])
	case "release":
		return releaseCmd(args[1:])
	}
	return usage()
}
func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func serve(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("server", flag.ContinueOnError)
	addr := f.String("listen", env("STRANDOCK_LISTEN", ":8080"), "listen address")
	data := f.String("data", env("STRANDOCK_DATA", "data"), "persistent data path")
	public := f.String("public-url", env("STRANDOCK_PUBLIC_URL", "http://127.0.0.1:8080"), "external URL")
	relDir := f.String("releases", os.Getenv("STRANDOCK_RELEASES"), "signed release manifest directory")
	if e := f.Parse(args); e != nil {
		return e
	}
	if e := os.MkdirAll(*data, 0700); e != nil {
		return e
	}
	lock, e := service.InstanceLock(filepath.Join(*data, "server.lock"))
	if e != nil {
		return e
	}
	defer lock.Close()
	db, e := store.Open(filepath.Join(*data, "server.sqlite"))
	if e != nil {
		return e
	}
	defer db.Close()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	core := server.NewCore(db)
	releases, e := release.LoadDirectory(*relDir)
	if e != nil {
		return e
	}
	h, e := server.NewHTTP(core, server.HTTPConfig{Context: ctx, ReleaseDir: *relDir, AdminToken: os.Getenv("STRANDOCK_ADMIN_TOKEN"), ClientToken: os.Getenv("STRANDOCK_CLIENT_TOKEN"), DraftToken: os.Getenv("STRANDOCK_DRAFT_TOKEN"), PublicURL: *public, Release: func(w protocol.Worker) *protocol.Release {
		for _, r := range releases {
			if r.OS == w.OS && r.Arch == w.Arch && r.Version != w.Version {
				x := r
				return &x
			}
		}
		return nil
	}}, log)
	if e != nil {
		return e
	}
	go core.Deliver(ctx)
	srv := &http.Server{Addr: *addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10}
	errs := make(chan error, 1)
	go func() { log.Info("server listening", "address", *addr); errs <- srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		sh, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sh)
	case e := <-errs:
		if errors.Is(e, http.ErrServerClosed) {
			return nil
		}
		return e
	}
}
func prompt(r *bufio.Reader, label string) string {
	fmt.Fprint(os.Stderr, label+": ")
	v, _ := r.ReadString('\n')
	return strings.TrimSpace(v)
}
func workerCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usage()
	}
	op := args[0]
	args = args[1:]
	sub := ""
	if op == "service" || op == "configure" {
		if len(args) == 0 {
			return usage()
		}
		sub = args[0]
		args = args[1:]
	}
	dir, e := config.Dir()
	if e != nil {
		return e
	}
	f := flag.NewFlagSet(op, flag.ContinueOnError)
	home := f.String("home", dir, "worker data directory")
	serverURL := f.String("server", "", "server URL")
	name := f.String("name", "", "worker name")
	description := f.String("description", "", "worker description")
	slots := f.Int("slots", 0, "worker slots")
	capacity := f.Int64("capacity-bytes", 0, "workspace capacity bytes")
	workspaceRoot := f.String("workspace-root", "", "dedicated workspace root (initial registration only)")
	retention := f.Int("retention-days", 0, "inactive thread retention")
	threadID := f.String("thread-id", "", "thread ID")
	pin := f.Bool("pin", true, "preserve thread files")
	providerName := f.String("provider", "codex", "provider")
	model := f.String("model", "", "default model")
	effort := f.String("effort", "", "default effort")
	binary := f.String("binary", "", "provider executable")
	installService := f.Bool("service", false, "install autostart after registration")
	key := f.String("release-key", "", "pinned release public key")
	if e = f.Parse(args); e != nil {
		return e
	}
	absolute, e := filepath.Abs(*home)
	if e != nil {
		return e
	}
	*home = absolute
	switch op {
	case "register":
		if _, e = os.Stat(filepath.Join(*home, "worker.json")); e == nil {
			return errors.New("worker already registered; use worker configure to change settings")
		}
		cfg := config.Defaults(*home)
		r := bufio.NewReader(os.Stdin)
		if *serverURL == "" {
			*serverURL = prompt(r, "Server URL")
		}
		if *name == "" {
			*name = prompt(r, "Worker name")
		}
		if *description == "" {
			*description = prompt(r, "Description")
		}
		cfg.Server = strings.TrimRight(*serverURL, "/")
		cfg.Name = *name
		cfg.Description = *description
		if *slots > 0 {
			cfg.Slots = *slots
		}
		if *capacity > 0 {
			cfg.CapacityBytes = *capacity
		}
		if *retention > 0 {
			cfg.RetentionDays = *retention
		}
		cfg.ReleasePublicKey = *key
		if *workspaceRoot != "" {
			cfg.WorkspaceRoot, e = filepath.Abs(*workspaceRoot)
			if e != nil {
				return e
			}
		}
		code := os.Getenv("STRANDOCK_REGISTRATION_CODE")
		if code == "" {
			code = prompt(r, "One-time registration code")
		}
		cfg, e = worker.Register(ctx, cfg, code)
		if e != nil {
			return e
		}
		if e = config.Save(*home, cfg); e != nil {
			return e
		}
		fmt.Println("Registered", cfg.ID)
		if *installService {
			exe, e := os.Executable()
			if e != nil {
				return e
			}
			return service.Install(ctx, exe, *home)
		}
		return nil
	case "configure":
		cfg, e := config.Load(*home)
		if e != nil {
			return e
		}
		if *slots > 0 {
			cfg.Slots = *slots
		}
		if *capacity > 0 {
			cfg.CapacityBytes = *capacity
		}
		if *retention > 0 {
			cfg.RetentionDays = *retention
		}
		if *name != "" {
			cfg.Name = *name
		}
		if *description != "" {
			cfg.Description = *description
		}
		if *key != "" {
			cfg.ReleasePublicKey = *key
		}
		if sub == "provider" {
			p := cfg.Providers[*providerName]
			if *binary != "" {
				p.Binary = *binary
			}
			if *model != "" {
				p.Model = *model
			}
			if *effort != "" {
				p.Effort = *effort
			}
			if p.Binary == "" {
				p.Binary = *providerName
			}
			cfg.Providers[*providerName] = p
		} else if sub != "worker" {
			return usage()
		}
		return config.Save(*home, cfg)
	case "service":
		if sub == "status" {
			return service.Status(ctx)
		}
		if sub == "uninstall" {
			return service.Uninstall(ctx)
		}
		if sub == "install" {
			exe, e := os.Executable()
			if e != nil {
				return e
			}
			return service.Install(ctx, exe, *home)
		}
		return usage()
	case "pin":
		cfg, e := config.Load(*home)
		if e != nil {
			return e
		}
		db, e := store.Open(filepath.Join(*home, "worker.sqlite"))
		if e != nil {
			return e
		}
		defer db.Close()
		return worker.New(cfg, db, nil, version, slog.New(slog.NewJSONHandler(os.Stderr, nil))).Pin(ctx, *threadID, *pin)
	case "start", "run", "doctor":
		if op == "start" {
			return supervise(ctx, *home)
		}
		_ = os.Setenv("STRANDOCK_HOME", *home)
		cfg, e := config.Load(*home)
		if e != nil {
			return e
		}
		engines := map[string]provider.Engine{}
		for n, p := range cfg.Providers {
			if n == "codex" {
				engines[n] = codex.Engine{Binary: p.Binary, Model: p.Model, Effort: p.Effort}
			} else if n == "claude" {
				engines[n] = claude.Engine{Bridge: p.Binary, Model: p.Model, Effort: p.Effort}
			}
		}
		if op == "doctor" {
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			req, err := http.NewRequestWithContext(probeCtx, "GET", strings.TrimRight(cfg.Server, "/")+"/readyz", nil)
			if err == nil {
				cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
				resp, err := cl.Do(req)
				if err != nil {
					fmt.Fprintln(os.Stderr, "Server unavailable:", err)
				} else {
					fmt.Fprintln(os.Stderr, "Server readiness:", resp.Status)
					resp.Body.Close()
				}
			}
			cancel()
			for _, engine := range engines {
				c, cancel := context.WithTimeout(ctx, 35*time.Second)
				v := engine.Probe(c)
				cancel()
				_ = json.NewEncoder(os.Stdout).Encode(v)
			}
			return nil
		}
		lock, e := service.InstanceLock(filepath.Join(*home, "worker.lock"))
		if e != nil {
			return e
		}
		defer lock.Close()
		db, e := store.Open(filepath.Join(*home, "worker.sqlite"))
		if e != nil {
			return e
		}
		defer db.Close()
		e = worker.New(cfg, db, engines, version, slog.New(slog.NewJSONHandler(os.Stderr, nil))).Run(ctx)
		if errors.Is(e, worker.ErrUpdateReady) {
			os.Exit(75)
		}
		return e
	}
	return usage()
}
func clientCmd(ctx context.Context, group string, args []string) error {
	if len(args) == 0 {
		return usage()
	}
	op := args[0]
	f := flag.NewFlagSet(group+" "+op, flag.ContinueOnError)
	base := f.String("server", env("STRANDOCK_SERVER", "http://127.0.0.1:8080"), "server URL")
	id := f.String("id", "", "resource ID")
	workerID := f.String("worker", "", "worker ID")
	prov := f.String("provider", "codex", "provider")
	promptText := f.String("prompt", "", "prompt")
	model := f.String("model", "", "model")
	effort := f.String("effort", "", "reasoning effort")
	execution := f.String("execution", "", "execution ID")
	turn := f.String("turn", "", "turn ID")
	hookURL := f.String("url", "", "webhook URL")
	notify := f.String("notify", "", "notification target ID")
	persistent := f.Bool("persistent", false, "use provider durable goal if supported")
	question := f.String("question", "", "pending request ID")
	answerFile := f.String("answer-file", "", "JSON answer or decision file")
	filePath := f.String("file", "", "thread relative artifact path")
	requestID := f.String("request-id", "", "idempotency key for a retry")
	offlineUntil := f.String("offline-until", "", "RFC3339 deadline for explicit offline queue")
	allowMissing := f.Bool("allow-missing-files", false, "acknowledge files were cleaned before resume")
	scope := f.String("scope", "execution", "interrupt scope: execution or turn")
	if e := f.Parse(args[1:]); e != nil {
		return e
	}
	if !config.SecureURL(*base) {
		return errors.New("HTTPS server required")
	}
	token := os.Getenv("STRANDOCK_TOKEN")
	if group == "admin" {
		token = env("STRANDOCK_ADMIN_TOKEN", token)
	}
	if token == "" {
		return errors.New("STRANDOCK_TOKEN or STRANDOCK_ADMIN_TOKEN required")
	}
	if *requestID == "" {
		*requestID = protocol.ID()
	}
	var deadline *time.Time
	if *offlineUntil != "" {
		parsed, err := time.Parse(time.RFC3339, *offlineUntil)
		if err != nil {
			return err
		}
		deadline = &parsed
	}
	method, path := "POST", ""
	var data any = struct{}{}
	switch group + "/" + op {
	case "admin/code":
		path = "/v1/admin/codes"
	case "admin/revoke":
		path = "/v1/admin/revoke"
		data = map[string]string{"id": *id}
	case "admin/hook":
		path = "/v1/admin/hooks"
		data = map[string]string{"id": *id, "url": *hookURL, "secret": os.Getenv("STRANDOCK_WEBHOOK_SECRET")}
	case "admin/deliveries":
		method = "GET"
		path = "/v1/admin/deliveries"
	case "thread/list":
		method = "GET"
		path = "/v1/threads"
	case "thread/workers":
		method = "GET"
		path = "/v1/workers"
	case "thread/read":
		method = "GET"
		path = "/v1/threads/" + *id
	case "thread/start":
		path = "/v1/threads"
		data = protocol.Start{WorkerID: *workerID, Provider: *prov, Prompt: *promptText, Model: *model, Effort: *effort, RequestID: *requestID, Notify: *notify, Persistent: *persistent, OfflineUntil: deadline}
	case "thread/resume":
		path = "/v1/threads/" + *id + "/resume"
		data = protocol.Control{Prompt: *promptText, Model: *model, Effort: *effort, RequestID: *requestID, Notify: *notify, AllowMissingFiles: *allowMissing}
	case "thread/answer", "admin/approve":
		b, e := os.ReadFile(*answerFile)
		if e != nil {
			return e
		}
		if !json.Valid(b) {
			return errors.New("invalid JSON answer")
		}
		verb := "answer"
		if group == "admin" {
			verb = "approve"
		}
		path = "/v1/threads/" + *id + "/" + verb
		data = protocol.Control{ExecutionID: *execution, TurnID: *turn, QuestionID: *question, RequestID: *requestID, Answer: b}
	case "thread/request-file":
		path = "/v1/threads/" + *id + "/artifact"
		data = protocol.Control{FilePath: *filePath, RequestID: *requestID}
	case "thread/read-file":
		method = "GET"
		path = "/v1/artifacts/" + *id
	case "thread/steer":
		path = "/v1/threads/" + *id + "/steer"
		data = protocol.Control{ExecutionID: *execution, TurnID: *turn, RequestID: *requestID, Prompt: *promptText}
	case "thread/interrupt":
		path = "/v1/threads/" + *id + "/interrupt"
		data = protocol.Control{ExecutionID: *execution, TurnID: *turn, Scope: *scope, RequestID: *requestID}
	default:
		return usage()
	}
	return call(ctx, *base, token, method, path, data)
}
func call(ctx context.Context, base, token, method, path string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	req, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, strings.NewReader(string(b)))
	if e != nil {
		return e
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	cl := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, e := cl.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	_, e = io.Copy(os.Stdout, resp.Body)
	fmt.Println()
	if e != nil {
		return e
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
func releaseCmd(args []string) error {
	if len(args) == 0 {
		return usage()
	}
	if args[0] == "keygen" {
		pub, priv, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return e
		}
		fmt.Println("public:", base64.StdEncoding.EncodeToString(pub))
		fmt.Println("private:", base64.StdEncoding.EncodeToString(priv))
		return nil
	}
	if args[0] == "manifest" {
		f := flag.NewFlagSet("manifest", flag.ContinueOnError)
		path := f.String("file", "", "binary path")
		v := f.String("version", "", "release version")
		osName := f.String("os", "", "target OS")
		arch := f.String("arch", "", "target arch")
		u := f.String("url", "", "binary URL")
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		r, e := release.FileManifest(*path, *v, *osName, *arch, *u, os.Getenv("STRANDOCK_SIGNING_KEY"))
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(r)
	}
	return usage()
}
