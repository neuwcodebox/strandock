package codex

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// setPrivateHome applies the same isolated native state and database location
// to interactive login and all App Server subprocesses, not the worker itself.
func setPrivateHome(cmd *exec.Cmd, home string) error {
	if home == "" {
		return nil
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return fmt.Errorf("create Codex home: %w", err)
	}
	// os/exec uses the last value for duplicate keys, including on Windows.
	cmd.Env = append(cmd.Environ(), "CODEX_HOME="+home, "CODEX_SQLITE_HOME="+home)
	return nil
}

// Login delegates the interactive authentication entirely to the native CLI.
// It never reads or copies the existing account's stored credentials.
func (e Engine) Login(ctx context.Context, deviceAuth bool, stdin io.Reader, stdout, stderr io.Writer) error {
	if e.Home == "" {
		return fmt.Errorf("private Codex home is required")
	}
	binary, err := exec.LookPath(e.Binary)
	if err != nil {
		return err
	}
	args := []string{"login"}
	if deviceAuth {
		args = append(args, "--device-auth")
	}
	// Unlike background App Server processes, interactive login must retain
	// the caller's console and streams (especially on Windows).
	cmd := exec.CommandContext(ctx, binary, args...)
	if err = setPrivateHome(cmd, e.Home); err != nil {
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	return cmd.Run()
}
