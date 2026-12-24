// Package provider isolates the orchestration contract from native agent protocols.
package provider

import (
	"context"
	"encoding/json"
	"github.com/neuwcodebox/strandock/internal/protocol"
)

type Run struct {
	Recovery bool
	Thread   protocol.Thread
	Prompt   string
	Dir      string
}
type Emit func(kind, turn string, payload any) error
type Engine interface {
	Probe(context.Context) protocol.Provider
	Open(context.Context) (Session, error)
}
type Session interface {
	Run(context.Context, Run, Emit) error
	Control(context.Context, protocol.Command) error
	Close() error
}
type NativeRequest struct {
	Method   string
	ID       json.RawMessage
	Params   json.RawMessage
	Approval bool
}
