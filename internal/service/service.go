// Package service installs OS-native user autostart without requiring a separate daemon.
package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const Name = "strandock-worker"

func unitPath() (string, error) {
	dir, e := os.UserConfigDir()
	if e != nil {
		return "", e
	}
	return filepath.Join(dir, "systemd", "user", Name+".service"), nil
}
func run(ctx context.Context, cmd string, args ...string) error {
	c := exec.CommandContext(ctx, cmd, args...)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	return c.Run()
}
func Install(ctx context.Context, exe, home string) error {
	if strings.ContainsAny(exe+home, "\n\r\x00") {
		return errors.New("invalid service path")
	}
	switch runtime.GOOS {
	case "linux":
		p, e := unitPath()
		if e != nil {
			return e
		}
		if e = os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			return e
		}
		// systemd ExecStart quoting uses double quoted arguments and escaped percent signs.
		quote := func(x string) string { return fmt.Sprintf("%q", strings.ReplaceAll(x, "%", "%%")) }
		text := "[Unit]\nDescription=Strandock Worker\nAfter=network-online.target\n[Service]\nType=simple\nExecStart=" + quote(exe) + " worker start --home " + quote(home) + "\nRestart=always\nRestartSec=3\n[Install]\nWantedBy=default.target\n"
		if e = os.WriteFile(p, []byte(text), 0600); e != nil {
			return e
		}
		if e = run(ctx, "systemctl", "--user", "daemon-reload"); e != nil {
			return e
		}
		return run(ctx, "systemctl", "--user", "enable", "--now", Name+".service")
	case "windows":
		// Scheduled login task runs using the invoking user, retaining their provider login.
		if strings.ContainsAny(exe+home, "\"") {
			return errors.New("invalid Windows service path")
		}
		cmd := "\"" + exe + "\" worker start --home \"" + home + "\""
		if e := run(ctx, "schtasks", "/Create", "/TN", Name, "/TR", cmd, "/SC", "ONLOGON", "/RL", "LIMITED", "/F"); e != nil {
			return e
		}
		// Disable the default task execution time limit and start it immediately.
		if e := run(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$s=New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries; Set-ScheduledTask -TaskName 'strandock-worker' -Settings $s | Out-Null"); e != nil {
			return e
		}
		return run(ctx, "schtasks", "/Run", "/TN", Name)
	default:
		return errors.New("automatic service installation unsupported on this OS")
	}
}
func Status(ctx context.Context) error {
	if runtime.GOOS == "windows" {
		return run(ctx, "schtasks", "/Query", "/TN", Name, "/V", "/FO", "LIST")
	}
	if runtime.GOOS == "linux" {
		return run(ctx, "systemctl", "--user", "status", Name+".service")
	}
	return errors.New("unsupported OS")
}
func Uninstall(ctx context.Context) error {
	if runtime.GOOS == "windows" {
		return run(ctx, "schtasks", "/Delete", "/TN", Name, "/F")
	}
	if runtime.GOOS != "linux" {
		return errors.New("unsupported OS")
	}
	if e := run(ctx, "systemctl", "--user", "disable", "--now", Name+".service"); e != nil {
		return e
	}
	p, e := unitPath()
	if e != nil {
		return e
	}
	if e = os.Remove(p); e != nil && !os.IsNotExist(e) {
		return e
	}
	return run(ctx, "systemctl", "--user", "daemon-reload")
}
