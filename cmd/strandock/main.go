package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/release"
	"github.com/neuwcodebox/strandock/internal/server"
	"github.com/neuwcodebox/strandock/internal/service"
	"github.com/neuwcodebox/strandock/internal/store"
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
func run(ctx context.Context, args []string) (err error) {
	defer func() {
		if errors.Is(err, flag.ErrHelp) {
			err = nil
		}
	}()
	if groupHelp(args, rootHelp) {
		return nil
	}
	if args[0] == "help" {
		return run(ctx, append(append([]string(nil), args[1:]...), "--help"))
	}
	switch args[0] {
	case "version", "--version":
		if err := parseFlags(newFlags("version"), args[1:], "Print the executable version.", "version"); err != nil {
			return err
		}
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
	return unknownCommand("", args[0])
}
func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func serve(ctx context.Context, args []string) error {
	f := newFlags("server")
	addr := f.String("listen", env("STRANDOCK_LISTEN", ":8080"), "listen address")
	data := f.String("data", env("STRANDOCK_DATA", "data"), "persistent data path")
	public := f.String("public-url", env("STRANDOCK_PUBLIC_URL", "http://127.0.0.1:8080"), "external URL")
	relDir := f.String("releases", os.Getenv("STRANDOCK_RELEASES"), "signed release manifest directory")
	codexPermissions := f.String("codex-permissions", env("STRANDOCK_CODEX_PERMISSIONS", protocol.CodexPermissionsNative), "Codex permissions preset: native or approve-for-me")
	if e := parseFlags(f, args, "Start the coordination server (admin, client and draft tokens must be configured).", "server --listen :8080 --data ./data"); e != nil {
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
	if e := core.SetCodexPermissions(*codexPermissions); e != nil {
		return e
	}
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
