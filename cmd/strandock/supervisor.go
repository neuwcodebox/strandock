package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/neuwcodebox/strandock/internal/process"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/release"
	"github.com/neuwcodebox/strandock/internal/service"
)

type installed struct {
	Path            string            `json:"path"`
	Release         protocol.Release  `json:"release"`
	Previous        string            `json:"previous,omitempty"`
	PreviousRelease *protocol.Release `json:"previous_release,omitempty"`
}

func readInstall(path string) (installed, error) {
	var x installed
	b, e := os.ReadFile(path)
	if e != nil {
		return x, e
	}
	e = json.Unmarshal(b, &x)
	return x, e
}
func writeInstall(path string, x installed) error {
	b, e := json.Marshal(x)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), "install-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e != nil {
		f.Close()
		return e
	}
	if e = f.Sync(); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}
func validateInstalled(home string, x installed, key string) error {
	root, e := filepath.Abs(filepath.Join(home, "updates"))
	if e != nil {
		return e
	}
	p, e := filepath.Abs(x.Path)
	if e != nil {
		return e
	}
	if filepath.Dir(p) != root {
		return errors.New("update path escapes update directory")
	}
	if e = release.Verify(x.Release, key); e != nil {
		return e
	}
	info, e := os.Lstat(p)
	if e != nil || !info.Mode().IsRegular() {
		return errors.New("invalid staged update")
	}
	f, e := os.Open(p)
	if e != nil {
		return e
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return e
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), x.Release.SHA256) {
		return errors.New("staged binary integrity failure")
	}
	return nil
}
func supervise(ctx context.Context, home string) error {
	configWorker, e := config.Load(home)
	if e != nil {
		return e
	}
	lock, e := service.InstanceLock(filepath.Join(home, "supervisor.lock"))
	if e != nil {
		return e
	}
	defer lock.Close()
	current, e := os.Executable()
	if e != nil {
		return e
	}
	activeFile := filepath.Join(home, "active-runtime.json")
	candidateFile := filepath.Join(home, "update-candidate.json")
	readyFile := filepath.Join(home, "worker-ready")
	var installedVersion installed
	if x, e := readInstall(activeFile); e == nil && validateInstalled(home, x, configWorker.ReleasePublicKey) == nil {
		installedVersion = x
		current = x.Path
	}
	delay := time.Second
	for ctx.Err() == nil {
		_ = os.Remove(readyFile)
		child := process.CommandContext(ctx, current, "worker", "run", "--home", home)
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		child.Stdin = os.Stdin
		child.Env = append(os.Environ(), "STRANDOCK_HOME="+home)
		start := time.Now()
		e = child.Run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(e, &exit) && exit.ExitCode() == 75 {
			x, err := readInstall(candidateFile)
			if err == nil {
				err = validateInstalled(home, x, configWorker.ReleasePublicKey)
			}
			if err == nil {
				// On Windows the running executable cannot be overwritten; keep versioned, verified files.
				// On all platforms, atomic pointer switch leaves the previous binary unchanged.
				if filepath.Ext(current) == ".exe" && filepath.Ext(x.Path) != ".exe" {
					dest := x.Path + ".exe"
					if err = os.Rename(x.Path, dest); err == nil {
						x.Path = dest
					}
				}
			}
			if err == nil {
				x.Previous = current
				if installedVersion.Path == current {
					previous := installedVersion.Release
					x.PreviousRelease = &previous
				}
				if err = writeInstall(activeFile, x); err == nil {
					installedVersion = x
					current = x.Path
					_ = os.Remove(candidateFile)
					delay = time.Second
					continue
				}
			}
			fmt.Fprintln(os.Stderr, "worker update rejected by supervisor:", err)
			_ = os.Remove(candidateFile)
		} else if installedVersion.Path == current && installedVersion.Previous != "" {
			ready, _ := os.ReadFile(readyFile)
			if strings.TrimSpace(string(ready)) != installedVersion.Release.Version {
				fmt.Fprintln(os.Stderr, "worker update did not pass readiness; reverting to previous executable")
				previous := installed{Path: installedVersion.Previous}
				if installedVersion.PreviousRelease != nil {
					previous.Release = *installedVersion.PreviousRelease
				}
				fallback, fallbackErr := os.Executable()
				if fallbackErr != nil {
					return fallbackErr
				}
				if previous.Path != fallback && validateInstalled(home, previous, configWorker.ReleasePublicKey) == nil {
					if e := writeInstall(activeFile, previous); e != nil {
						return e
					}
					installedVersion = previous
					current = previous.Path
				} else {
					current = fallback
					installedVersion = installed{}
					_ = os.Remove(activeFile)
				}
				// Avoid accepting this same failed release immediately on each restart.
				_ = os.WriteFile(filepath.Join(home, "update-retry-after"), []byte(time.Now().Add(10*time.Minute).Format(time.RFC3339)), 0600)
			}
		}
		fmt.Fprintln(os.Stderr, "worker process ended; restarting after", delay)
		if time.Since(start) > time.Minute {
			delay = time.Second
		} else if delay < 30*time.Second {
			delay *= 2
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return ctx.Err()
}
