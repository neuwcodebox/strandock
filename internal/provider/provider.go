// Package provider isolates the orchestration contract from native agent protocols.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/neuwcodebox/strandock/internal/protocol"
)

// ErrSessionLost marks a transport/process exit whose outcome is uncertain.
// Workers may reconcile an existing native session, never blindly replay it.
var ErrSessionLost = errors.New("provider session lost")

// ErrCancellationUnconfirmed means the adapter cannot prove the saved
// native execution and its owned work stopped. Never treat this as success.
var ErrCancellationUnconfirmed = errors.New("provider cancellation unconfirmed")
var ErrTurnChanged = errors.New("turn changed")

type Run struct {
	Recovery     bool
	CancelOnly   bool
	CancelTurnID string
	// Worker journal proof that the original Turn was not dispatched. A
	// false value is uncertain, not confirmation that it was dispatched.
	LaunchNotAttempted bool
	PreviousTurnID     string
	BeforeLaunch       func() error
	// AcceptCancellation commits a conditional recovered stop after the
	// native adapter verifies its original Turn precondition.
	AcceptCancellation func() error
	// RejectCancellation removes a stale conditional stop and returns the
	// original authorized request, so an already attached Turn can be
	// observed without killing/reopening its native provider process.
	RejectCancellation func() (string, error)
	Thread             protocol.Thread
	Prompt             string
	Dir                string
}
type Emit func(kind, turn string, payload any) error
type Engine interface {
	Probe(context.Context) protocol.Provider
	Open(context.Context) (Session, error)
}
type Session interface {
	Run(context.Context, Run, Emit) error
	Control(context.Context, protocol.Command) error
	// InterruptExecution validates the native Turn under its own execution
	// gate, durably accepts the stop, then performs interruption.
	InterruptExecution(context.Context, protocol.Command, func() error) error
	Close() error
}
type NativeRequest struct {
	Method   string
	ID       json.RawMessage
	Params   json.RawMessage
	Approval bool
}
