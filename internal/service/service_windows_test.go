package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRegisterWindowsTaskForCurrentUser(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	name := fmt.Sprintf("strandock-test-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_ = exec.Command("schtasks", "/Delete", "/TN", name, "/F").Run()
	})
	// Register a unique task without starting it. Inspect the actual OS
	// registration rather than checking implementation strings.
	if err := registerWindowsTask(ctx, name, exe, home); err != nil {
		t.Fatal(err)
	}
	const script = `$ErrorActionPreference = 'Stop'
$t = Get-ScheduledTask -TaskName $env:STRANDOCK_TEST_TASK_NAME
[pscustomobject]@{
  userLogon = ($t.Triggers.Count -eq 1 -and $t.Triggers[0].UserId -eq [Security.Principal.WindowsIdentity]::GetCurrent().Name)
  limited = ([int]$t.Principal.RunLevel -eq 0)
  interactive = ([int]$t.Principal.LogonType -eq 3)
  executable = $t.Actions[0].Execute
  arguments = $t.Actions[0].Arguments
  executionTimeLimit = $t.Settings.ExecutionTimeLimit
  restartCount = $t.Settings.RestartCount
} | ConvertTo-Json -Compress`
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), "STRANDOCK_TEST_TASK_NAME="+name)
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("query scheduled task: %v", err)
	}
	var got struct {
		UserLogon, Limited, Interactive           bool
		Executable, Arguments, ExecutionTimeLimit string
		RestartCount                              int
	}
	if err := json.Unmarshal(output, &got); err != nil {
		t.Fatal(err)
	}
	if !got.UserLogon || !got.Limited || !got.Interactive || !strings.EqualFold(filepath.Base(got.Executable), "wscript.exe") ||
		got.Arguments != "//B //Nologo //E:JScript \""+filepath.Join(home, "worker-launch.js")+"\" \""+exe+"\" \""+home+"\"" || got.ExecutionTimeLimit != "PT0S" || got.RestartCount != 3 {
		t.Fatalf("unexpected task registration: %+v", got)
	}
}
