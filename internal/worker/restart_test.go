package worker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/store"
)

func restartConfig(t *testing.T, home string) config.Worker {
	t.Helper()
	cfg := config.Defaults(home)
	cfg.Server, cfg.ID, cfg.Token, cfg.Name, cfg.Description = "http://127.0.0.1:1", "worker", "test-token", "test", "test"
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestConfigurationChangeDrainsActiveWork(t *testing.T) {
	home := t.TempDir()
	cfg := restartConfig(t, home)
	w := New(cfg, nil, nil, "test", slog.Default())
	changed := cfg
	changed.Slots++
	if err := config.Save(home, changed); err != nil {
		t.Fatal(err)
	}
	w.live["active"] = &running{}
	if w.checkRestart(home) || !w.restarting {
		t.Fatal("settings change must drain rather than interrupt an active session")
	}
	delete(w.live, "active")
	w.controls["control"] = true
	if w.checkRestart(home) {
		t.Fatal("restart must wait for controls")
	}
	delete(w.controls, "control")
	if !w.checkRestart(home) {
		t.Fatal("idle worker did not accept changed settings")
	}
}

func TestRestartRequestWhileOfflineReleasesWorker(t *testing.T) {
	home := t.TempDir()
	cfg := restartConfig(t, home)
	t.Setenv("STRANDOCK_HOME", home)
	db, err := store.Open(filepath.Join(home, "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := New(cfg, db, nil, "test", slog.Default())
	if err := os.WriteFile(filepath.Join(home, config.RestartRequest), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.Run(ctx); !errors.Is(err, ErrRestartReady) {
		t.Fatalf("expected local restart despite offline server, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, config.RestartRequest)); !os.IsNotExist(err) {
		t.Fatalf("restart request not consumed: %v", err)
	}
}
