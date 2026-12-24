package claude

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
)

type capturedInput struct{ bytes.Buffer }

func (*capturedInput) Close() error { return nil }

func TestExecutionInterruptBeforeNativeStartDoesNotSendPrompt(t *testing.T) {
	in := &capturedInput{}
	s := &session{in: in}
	ctx := context.Background()
	if err := s.Control(ctx, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution"}}); err != nil {
		t.Fatal(err)
	}
	interrupted := false
	if err := s.Run(ctx, provider.Run{Thread: protocol.Thread{ExecutionID: "exec"}, Prompt: "must not execute"}, func(kind, turn string, _ any) error {
		interrupted = kind == "thread.execution.interrupted" && turn == "exec"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !interrupted || in.Len() != 0 {
		t.Fatalf("pre-start interrupt failed: %v %s", interrupted, in.String())
	}
}

func TestCancelOnlyRecoveryDoesNotStartClaudeQuery(t *testing.T) {
	s := &session{}
	err := s.Run(context.Background(), provider.Run{Recovery: true, CancelOnly: true, Thread: protocol.Thread{NativeID: "native"}, Prompt: "must not execute"}, func(string, string, any) error {
		t.Fatal("unconfirmed cancellation emitted successful outcome")
		return nil
	})
	if !errors.Is(err, provider.ErrCancellationUnconfirmed) {
		t.Fatalf("unexpected error: %v", err)
	}
}
