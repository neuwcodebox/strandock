// Package service installs OS-native user autostart without requiring a separate daemon.
package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/process"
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
	c := process.CommandContext(ctx, cmd, args...)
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
		if e := registerWindowsTask(ctx, Name, exe, home); e != nil {
			return e
		}
		return run(ctx, "schtasks", "/Run", "/TN", Name)
	default:
		return errors.New("automatic service installation unsupported on this OS")
	}
}

// A user-specific interactive logon trigger does not require administrator
// privileges and retains the invoking user's provider login.
func registerWindowsTask(ctx context.Context, name, exe, home string) error {
	if strings.ContainsAny(exe+home, "\"") {
		return errors.New("invalid Windows service path")
	}
	launcher := filepath.Join(home, "worker-launch.js")
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	// Windows Script Host is a GUI executable; it starts the supervisor without
	// allocating a console and propagates the exit status to Task Scheduler.
	const launcherSource = `var args = WScript.Arguments;
var shell = new ActiveXObject("WScript.Shell");
WScript.Quit(shell.Run('"' + args(0) + '" worker start --home "' + args(1) + '"', 0, true));
`
	if err := os.WriteFile(launcher, []byte(launcherSource), 0600); err != nil {
		return err
	}
	const script = `$ErrorActionPreference = 'Stop'
$user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$action = New-ScheduledTaskAction -Execute (Join-Path $env:SystemRoot 'System32\wscript.exe') -Argument ('//B //Nologo //E:JScript "' + $env:STRANDOCK_SERVICE_LAUNCHER + '" "' + $env:STRANDOCK_SERVICE_EXE + '" "' + $env:STRANDOCK_SERVICE_HOME + '"')
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
$settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
Register-ScheduledTask -TaskName $env:STRANDOCK_SERVICE_NAME -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Description 'Strandock Worker' -Force | Out-Null`
	c := process.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	c.Env = append(os.Environ(), "STRANDOCK_SERVICE_NAME="+name, "STRANDOCK_SERVICE_EXE="+exe, "STRANDOCK_SERVICE_HOME="+home, "STRANDOCK_SERVICE_LAUNCHER="+launcher)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	return c.Run()
}

// Restart signals a running Worker to drain and restart without killing
// active native sessions. If it is stopped, start its registered service.
func Restart(ctx context.Context, home string) error {
	lock, err := InstanceLock(filepath.Join(home, "supervisor.lock"))
	if err != nil {
		return os.WriteFile(filepath.Join(home, config.RestartRequest), nil, 0600)
	}
	if err := lock.Close(); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return run(ctx, "schtasks", "/Run", "/TN", Name)
	}
	if runtime.GOOS == "linux" {
		return run(ctx, "systemctl", "--user", "start", Name+".service")
	}
	return errors.New("unsupported OS")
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
