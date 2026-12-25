package process

import (
	"context"
	"os"
	"syscall"
	"testing"
)

func TestBackgroundCommandHasNoConsole(t *testing.T) {
	if os.Getenv("STRANDOCK_TEST_NO_CONSOLE") == "1" {
		console, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleWindow").Call()
		if console != 0 {
			os.Exit(1)
		}
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := CommandContext(context.Background(), exe, "-test.run=^TestBackgroundCommandHasNoConsole$")
	cmd.Env = append(os.Environ(), "STRANDOCK_TEST_NO_CONSOLE=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("background subprocess has a console or failed: %v: %s", err, out)
	}
}
