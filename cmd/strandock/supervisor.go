package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/process"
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
		expected, err := installedPath(home, x.Release.Version)
		if err != nil || p != expected {
			return errors.New("update path escapes update directory")
		}
		dir, err := os.Lstat(filepath.Dir(p))
		if err != nil || !dir.IsDir() || dir.Mode()&os.ModeSymlink != 0 {
			return errors.New("invalid version directory")
		}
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

var releaseVersion = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+$`)

func installedPath(home, version string) (string, error) {
	if !releaseVersion.MatchString(version) {
		return "", errors.New("invalid release version")
	}
	name := "strandock"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Abs(filepath.Join(home, "updates", version, name))
}

// Preserve the signed source until the runtime pointer has been committed.
// The stable executable name is independent of its version directory.
func promoteInstalled(home string, x installed, key string) (installed, error) {
	if err := validateInstalled(home, x, key); err != nil {
		return x, err
	}
	dest, err := installedPath(home, x.Release.Version)
	if err != nil {
		return x, err
	}
	if x.Path == dest {
		return x, nil
	}
	if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return x, err
	}
	dir, err := os.Lstat(filepath.Dir(dest))
	if err != nil || !dir.IsDir() || dir.Mode()&os.ModeSymlink != 0 {
		return x, errors.New("invalid version directory")
	}
	promoted := x
	promoted.Path = dest
	if _, err = os.Lstat(dest); err == nil {
		return promoted, validateInstalled(home, promoted, key)
	} else if !os.IsNotExist(err) {
		return x, err
	}
	src, err := os.Open(x.Path)
	if err != nil {
		return x, err
	}
	defer src.Close()
	f, err := os.CreateTemp(filepath.Dir(dest), "stage-")
	if err != nil {
		return x, err
	}
	defer os.Remove(f.Name())
	if _, err = io.Copy(f, src); err == nil {
		err = f.Chmod(0700)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return x, err
	}
	if err = os.Rename(f.Name(), dest); err != nil {
		return x, err
	}
	if err = validateInstalled(home, promoted, key); err != nil {
		return x, err
	}
	return promoted, nil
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
		if promoted, err := promoteInstalled(home, x, configWorker.ReleasePublicKey); err == nil && promoted.Path != x.Path {
			if err = writeInstall(activeFile, promoted); err == nil {
				installedVersion, current = promoted, promoted.Path
				_ = os.Remove(x.Path)
			}
		}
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
		if errors.As(e, &exit) && exit.ExitCode() == 76 {
			delay = time.Second
			continue
		}
		if errors.As(e, &exit) && exit.ExitCode() == 75 {
			x, err := readInstall(candidateFile)
			if err == nil {
				err = validateInstalled(home, x, configWorker.ReleasePublicKey)
			}
			stagePath := x.Path
			if err == nil {
				x, err = promoteInstalled(home, x, configWorker.ReleasePublicKey)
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
					if stagePath != x.Path {
						_ = os.Remove(stagePath)
					}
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
