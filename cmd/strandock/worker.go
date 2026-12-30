package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"github.com/neuwcodebox/strandock/internal/provider/claude"
	"github.com/neuwcodebox/strandock/internal/provider/codex"
	"github.com/neuwcodebox/strandock/internal/service"
	"github.com/neuwcodebox/strandock/internal/store"
	"github.com/neuwcodebox/strandock/internal/worker"
)

func prompt(r *bufio.Reader, label string) string {
	fmt.Fprint(os.Stderr, label+": ")
	v, _ := r.ReadString('\n')
	return strings.TrimSpace(v)
}

type workerOptions struct {
	home, serverURL, name, description, workspaceRoot, key   string
	providerName, model, effort, binary, threadID, codexHome string
	slots, retention                                         int
	capacity                                                 int64
	pin, installService, raw, deviceAuth                     bool
}

func workerCmd(ctx context.Context, args []string) error {
	if groupHelp(args, workerHelp) {
		return nil
	}
	op, args := args[0], args[1:]
	sub := ""
	if op == "configure" {
		if groupHelp(args, "Usage: strandock worker configure <worker|provider> [options]\nRun strandock worker configure <command> --help for options.\n") {
			return nil
		}
		sub, args = args[0], args[1:]
	} else if op == "service" {
		if groupHelp(args, "Usage: strandock worker service <install|restart|status|uninstall> [options]\nRun strandock worker service <command> --help for options.\n") {
			return nil
		}
		sub, args = args[0], args[1:]
	}

	o := workerOptions{pin: true, providerName: "codex"}
	command := "worker " + op
	if sub != "" {
		command += " " + sub
	}
	f := newFlags(command)
	if command != "worker service status" && command != "worker service uninstall" {
		f.StringVar(&o.home, "home", "", "worker data directory (default: OS user config directory or STRANDOCK_HOME)")
	}
	workerSettings := func() {
		f.StringVar(&o.name, "name", "", "worker name")
		f.StringVar(&o.description, "description", "", "worker description")
		f.IntVar(&o.slots, "slots", 0, "concurrent execution slots (new worker: 32)")
		f.Int64Var(&o.capacity, "capacity-bytes", 0, "workspace capacity in bytes (new worker: 20 GiB)")
		f.IntVar(&o.retention, "retention-days", 0, "inactive thread retention in days (new worker: 30)")
		f.StringVar(&o.key, "release-key", "", "base64 trusted release signing public key")
	}
	var summary, example string
	switch command {
	case "worker register":
		workerSettings()
		f.StringVar(&o.serverURL, "server", "", "server HTTPS URL")
		f.StringVar(&o.workspaceRoot, "workspace-root", "", "dedicated workspace root")
		f.BoolVar(&o.installService, "service", false, "install and start autostart service after registration")
		summary, example = "Register a worker using a one-time code (prompted or STRANDOCK_REGISTRATION_CODE).", "worker register --server https://strandock.example.com --name home-pc --description 'Development PC' --service"
	case "worker configure worker":
		workerSettings()
		summary, example = "Change local worker settings; apply automatically when current work finishes.", "worker configure worker --slots 16 --retention-days 60"
	case "worker configure provider":
		f.StringVar(&o.providerName, "provider", "codex", "provider (codex or claude)")
		f.StringVar(&o.model, "model", "", "default model (empty resets the default)")
		f.StringVar(&o.effort, "effort", "", "default reasoning effort (empty resets the default)")
		f.StringVar(&o.binary, "binary", "", "Codex executable or Claude bridge script")
		f.StringVar(&o.codexHome, "codex-home", "", "separate Codex state directory (absolute path; empty restores inherited home)")
		summary, example = "Configure or enable a local AI provider; apply automatically when current work finishes.", "worker configure provider --provider codex --model MODEL_ID --effort high"
	case "worker login":
		f.StringVar(&o.codexHome, "codex-home", "", "private Codex state directory (default: configured home or worker data directory/codex)")
		f.BoolVar(&o.deviceAuth, "device-auth", false, "use Codex device-code login for a headless worker")
		summary, example = "Sign in to the worker's private Codex home and apply it after readiness is verified.", "worker login --device-auth"
	case "worker pin":
		f.StringVar(&o.threadID, "thread-id", "", "thread ID (required)")
		f.BoolVar(&o.pin, "pin", true, "preserve thread files; use --pin=false to unpin")
		summary, example = "Preserve a thread's local workspace from automatic cleanup.", "worker pin --thread-id THREAD_ID"
	case "worker doctor":
		f.BoolVar(&o.raw, "json", false, "print raw provider JSON (one object per line)")
		summary, example = "Check server reachability and provider readiness.", "worker doctor"
	case "worker start":
		summary, example = "Run the supervised worker in the foreground.", "worker start"
	case "worker run":
		summary, example = "Run the internal worker process directly (normally use worker start).", "worker run"
	case "worker service install":
		summary, example = "Install and start the OS user autostart service.", "worker service install"
	case "worker service restart":
		summary, example = "Restart the Worker after active work finishes, or start a stopped service.", "worker service restart"
	case "worker service status":
		summary, example = "Show the OS user autostart service status.", "worker service status"
	case "worker service uninstall":
		summary, example = "Remove the OS user autostart service.", "worker service uninstall"
	default:
		return unknownCommand(" worker", strings.TrimSpace(op+" "+sub))
	}
	if e := parseFlags(f, args, summary, example); e != nil {
		return e
	}
	if command == "worker service status" {
		return service.Status(ctx)
	}
	if command == "worker service uninstall" {
		return service.Uninstall(ctx)
	}
	var e error
	if o.home == "" {
		o.home, e = config.Dir()
		if e != nil {
			return e
		}
	}
	o.home, e = filepath.Abs(o.home)
	if e != nil {
		return e
	}

	changed := map[string]bool{}
	f.Visit(func(f *flag.Flag) { changed[f.Name] = true })
	if changed["slots"] && o.slots < 1 || changed["capacity-bytes"] && o.capacity < 1 || changed["retention-days"] && o.retention < 1 {
		return errors.New("slots, capacity and retention must be positive")
	}
	if o.slots > protocol.MaxWorkerSlots {
		return fmt.Errorf("slots must not exceed %d", protocol.MaxWorkerSlots)
	}
	if o.key != "" {
		key, err := base64.StdEncoding.DecodeString(o.key)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return errors.New("--release-key must be a base64 Ed25519 public key")
		}
	}

	switch op {
	case "register":
		if _, e = os.Stat(filepath.Join(o.home, "worker.json")); e == nil {
			return errors.New("worker already registered; use worker configure to change settings")
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
		cfg := config.Defaults(o.home)
		r := bufio.NewReader(os.Stdin)
		if o.serverURL == "" {
			o.serverURL = prompt(r, "Server URL")
		}
		if o.name == "" {
			o.name = prompt(r, "Worker name")
		}
		if o.description == "" {
			o.description = prompt(r, "Description")
		}
		cfg.Server = strings.TrimRight(o.serverURL, "/")
		cfg.Name = o.name
		cfg.Description = o.description
		if o.slots > 0 {
			cfg.Slots = o.slots
		}
		if o.capacity > 0 {
			cfg.CapacityBytes = o.capacity
		}
		if o.retention > 0 {
			cfg.RetentionDays = o.retention
		}
		cfg.ReleasePublicKey = o.key
		if !changed["workspace-root"] && os.Getenv("STRANDOCK_REGISTRATION_CODE") == "" {
			o.workspaceRoot = prompt(r, fmt.Sprintf("Workspace root (Enter for %s)", cfg.WorkspaceRoot))
		}
		if o.workspaceRoot != "" {
			cfg.WorkspaceRoot, e = filepath.Abs(o.workspaceRoot)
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
		if e = config.Save(o.home, cfg); e != nil {
			return e
		}
		fmt.Println("Registered", cfg.ID)
		fmt.Println("Workspace root:", cfg.WorkspaceRoot)
		if o.installService {
			exe, e := os.Executable()
			if e != nil {
				return e
			}
			if e = service.Install(ctx, exe, o.home); e != nil {
				return fmt.Errorf("worker registered, but login autostart setup failed: %w", e)
			}
		}
		return nil
	case "configure":
		cfg, e := config.Load(o.home)
		if e != nil {
			return e
		}
		if o.slots > 0 {
			cfg.Slots = o.slots
		}
		if o.capacity > 0 {
			cfg.CapacityBytes = o.capacity
		}
		if o.retention > 0 {
			cfg.RetentionDays = o.retention
		}
		if o.name != "" {
			cfg.Name = o.name
		}
		if o.description != "" {
			cfg.Description = o.description
		}
		if o.key != "" {
			cfg.ReleasePublicKey = o.key
		}
		if sub == "provider" {
			if o.providerName != "codex" && o.providerName != "claude" {
				return errors.New("provider must be codex or claude")
			}
			p := cfg.Providers[o.providerName]
			if changed["codex-home"] {
				if o.providerName != "codex" {
					return errors.New("--codex-home applies only to Codex")
				}
				if o.codexHome != "" && !filepath.IsAbs(o.codexHome) {
					return errors.New("--codex-home must be an absolute path")
				}
				p.CodexHome = o.codexHome
			}
			if o.binary != "" {
				p.Binary = o.binary
			}
			if changed["model"] {
				p.Model = o.model
			}
			if changed["effort"] {
				p.Effort = o.effort
			}
			if p.Binary == "" {
				if o.providerName == "claude" {
					return errors.New("--binary must point to the Claude bridge.mjs script")
				}
				p.Binary = o.providerName
			}
			if cfg.Providers == nil {
				cfg.Providers = make(map[string]config.Provider)
			}
			if changed["codex-home"] && p.CodexHome != "" {
				// A separate home has separate credentials and settings. Do not
				// replace a healthy worker configuration with an unready account.
				if err := checkPrivateCodexHome(ctx, p); err != nil {
					return err
				}
			}
			cfg.Providers[o.providerName] = p
		} else if sub != "worker" {
			return unknownCommand(" worker", strings.TrimSpace(op+" "+sub))
		}
		if e := config.Save(o.home, cfg); e != nil {
			return e
		}
		fmt.Println("Worker settings saved. Running Worker will apply changes automatically after active work finishes.")
		return nil
	case "login":
		return loginPrivateCodex(ctx, o)
	case "service":
		if sub == "restart" {
			if _, e := config.Load(o.home); e != nil {
				return e
			}
			if e := service.Restart(ctx, o.home); e != nil {
				return e
			}
			fmt.Println("Worker restart requested; active work will finish first.")
			return nil
		}
		if sub == "install" {
			if _, e := config.Load(o.home); e != nil {
				return fmt.Errorf("register the worker before installing the service: %w", e)
			}
			exe, e := os.Executable()
			if e != nil {
				return e
			}
			return service.Install(ctx, exe, o.home)
		}
		return unknownCommand(" worker", strings.TrimSpace(op+" "+sub))
	case "pin":
		if strings.TrimSpace(o.threadID) == "" {
			return errors.New("--thread-id is required")
		}
		cfg, e := config.Load(o.home)
		if e != nil {
			return e
		}
		db, e := store.Open(filepath.Join(o.home, "worker.sqlite"))
		if e != nil {
			return e
		}
		defer db.Close()
		if e := worker.New(cfg, db, nil, version, slog.New(slog.NewJSONHandler(os.Stderr, nil))).Pin(ctx, o.threadID, o.pin); e != nil {
			return e
		}
		state := "pinned"
		if !o.pin {
			state = "unpinned"
		}
		fmt.Printf("Thread %s %s.\n", terminalText(o.threadID), state)
		return nil
	case "start", "run", "doctor":
		if op == "start" {
			return supervise(ctx, o.home)
		}
		_ = os.Setenv("STRANDOCK_HOME", o.home)
		cfg, e := config.Load(o.home)
		if e != nil {
			return e
		}
		engines := map[string]provider.Engine{}
		for n, p := range cfg.Providers {
			if n == "codex" {
				engines[n] = codex.Engine{Binary: p.Binary, Model: p.Model, Effort: p.Effort, Home: p.CodexHome}
			} else if n == "claude" {
				engines[n] = claude.Engine{Bridge: p.Binary, Model: p.Model, Effort: p.Effort}
			}
		}
		if op == "doctor" {
			return diagnose(ctx, cfg, engines, o.raw)
		}
		lock, e := service.InstanceLock(filepath.Join(o.home, "worker.lock"))
		if e != nil {
			return e
		}
		defer lock.Close()
		db, e := store.Open(filepath.Join(o.home, "worker.sqlite"))
		if e != nil {
			return e
		}
		defer db.Close()
		e = worker.New(cfg, db, engines, version, slog.New(slog.NewJSONHandler(os.Stderr, nil))).Run(ctx)
		if errors.Is(e, worker.ErrUpdateReady) {
			os.Exit(75)
		}
		if errors.Is(e, worker.ErrRestartReady) {
			os.Exit(76)
		}
		return e
	}
	return unknownCommand(" worker", strings.TrimSpace(op+" "+sub))
}

// Login uses the worker's existing configured provider and only switches
// its state directory after the native login and readiness check succeed.
func loginPrivateCodex(ctx context.Context, o workerOptions) error {
	cfg, err := config.Load(o.home)
	if err != nil {
		return err
	}
	p := cfg.Providers["codex"]
	if p.Binary == "" {
		return errors.New("Codex provider is not configured")
	}
	old := p
	if o.codexHome != "" {
		p.CodexHome = o.codexHome
	} else if p.CodexHome == "" {
		p.CodexHome = filepath.Join(o.home, "codex")
	}
	if !filepath.IsAbs(p.CodexHome) {
		return errors.New("--codex-home must be an absolute path")
	}
	fmt.Printf("Signing in to private Codex home: %s\n", terminalText(p.CodexHome))
	engine := codex.Engine{Binary: p.Binary, Model: p.Model, Effort: p.Effort, Home: p.CodexHome}
	if err := engine.Login(ctx, o.deviceAuth, os.Stdin, os.Stdout, os.Stderr); err != nil {
		return fmt.Errorf("Codex login did not complete; worker configuration unchanged: %w", err)
	}
	if err := checkPrivateCodexHome(ctx, p); err != nil {
		return err
	}
	// Interactive sign-in may take a while. Re-read settings to preserve
	// unrelated configuration changes made during login.
	cfg, err = config.Load(o.home)
	if err != nil {
		return err
	}
	current := cfg.Providers["codex"]
	if current.Binary != old.Binary || (current.CodexHome != old.CodexHome && current.CodexHome != p.CodexHome) {
		return errors.New("Codex provider changed during login; worker configuration unchanged")
	}
	current.CodexHome = p.CodexHome
	cfg.Providers["codex"] = current
	if err := config.Save(o.home, cfg); err != nil {
		return err
	}
	fmt.Println("Private Codex home configured. Running Worker will apply it after active work finishes.")
	return nil
}

func checkPrivateCodexHome(ctx context.Context, p config.Provider) error {
	probeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	probe := (codex.Engine{Binary: p.Binary, Model: p.Model, Effort: p.Effort, Home: p.CodexHome}).Probe(probeCtx)
	if !probe.Ready {
		return fmt.Errorf("private Codex home not ready: %s; use strandock worker login to sign in before switching", probe.Reason)
	}
	return nil
}

// diagnose retains provider probe JSON as an opt-in output format and treats
// failed readiness checks as a failed command, not a false success.
func diagnose(ctx context.Context, cfg config.Worker, engines map[string]provider.Engine, raw bool) error {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	req, err := http.NewRequestWithContext(probeCtx, "GET", strings.TrimRight(cfg.Server, "/")+"/readyz", nil)
	ready := false
	if err == nil {
		cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, requestErr := cl.Do(req)
		if requestErr != nil {
			err = requestErr
		} else {
			ready = resp.StatusCode == http.StatusOK
			fmt.Fprintln(os.Stderr, "Server readiness:", resp.Status)
			resp.Body.Close()
		}
	}
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Server unavailable:", terminalText(err.Error()))
	}
	names := make([]string, 0, len(engines))
	for name := range engines {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		fmt.Fprintln(os.Stderr, "No supported providers configured.")
		ready = false
	}
	for _, name := range names {
		c, cancel := context.WithTimeout(ctx, 35*time.Second)
		v := engines[name].Probe(c)
		cancel()
		if !v.Ready {
			ready = false
		}
		if raw {
			if e := json.NewEncoder(os.Stdout).Encode(v); e != nil {
				return e
			}
		} else {
			printProvider(os.Stdout, "", v)
		}
	}
	if !ready {
		return errors.New("one or more readiness checks failed")
	}
	return nil
}
