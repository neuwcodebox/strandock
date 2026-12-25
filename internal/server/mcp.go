package server

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/neuwcodebox/strandock/internal/protocol"
)

type empty struct{}
type readArgs struct {
	ThreadID      string `json:"thread_id"`
	ExecutionID   string `json:"execution_id,omitempty"`
	After         int64  `json:"after,omitempty"`
	Limit         int    `json:"limit,omitempty"`
	DeliveryAfter string `json:"delivery_after,omitempty"`
}
type draftArgs struct {
	Start  *protocol.Start   `json:"start,omitempty"`
	Resume *protocol.Control `json:"resume,omitempty"`
}
type draftRead struct {
	ID string `json:"id"`
}

func tool[In, Out any](s *mcp.Server, name, desc string, fn func(context.Context, In) (Out, error)) {
	// Provider payloads are already serialized JSON; ordinary byte slices
	// use Go's base64 string wire encoding. Preserve both at the MCP boundary.
	options := &jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[json.RawMessage](): {},
		reflect.TypeFor[[]byte]():          {Types: []string{"string", "null"}},
	}}
	input, err := jsonschema.For[In](options)
	if err != nil {
		panic(err)
	}
	output, err := jsonschema.For[Out](options)
	if err != nil {
		panic(err)
	}
	var annotations *mcp.ToolAnnotations
	switch name {
	case "list_workers", "list_threads", "read_thread", "read_thread_draft", "read_artifact":
		annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc, InputSchema: input, OutputSchema: output, Annotations: annotations}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		out, e := fn(ctx, in)
		return nil, out, e
	})
}
func (h *HTTP) mcp(draftOnly bool) http.Handler {
	s := mcp.NewServer(&mcp.Implementation{Name: "strandock", Version: "0.1.0"}, nil)
	tool(s, "list_workers", "List registered workers and available providers, models and effort", func(ctx context.Context, _ empty) ([]protocol.Worker, error) { return h.core.workers(ctx) })
	tool(s, "list_threads", "List threads and execution status", h.core.threads)
	tool(s, "read_thread", "Get thread, execution outcome, pending requests and paginated events", func(ctx context.Context, in readArgs) (ThreadView, error) {
		v, e := h.core.readWithDeliveries(ctx, in.ThreadID, in.ExecutionID, in.After, in.Limit, in.DeliveryAfter)
		h.prepareThreadView(&v, draftOnly)
		return v, e
	})
	tool(s, "create_thread_draft", "Prepare inert start or resume draft for operator review; never executes", func(ctx context.Context, in draftArgs) (map[string]any, error) {
		v, e := h.core.createDraft(ctx, Draft{Start: in.Start, Resume: in.Resume})
		return map[string]any{"draft": v, "review_url": h.operator.publicURL() + "/approve/" + v.ID}, e
	})
	tool(s, "read_thread_draft", "Read draft and execution linkage", func(ctx context.Context, in draftRead) (Draft, error) { return h.core.draft(ctx, in.ID, false) })
	if !draftOnly {
		tool(s, "request_artifact", "Request retrieval of a relative regular file from an inactive thread (1 MiB max)", func(ctx context.Context, in protocol.Control) (map[string]string, error) {
			e := h.core.Control(ctx, "artifact", in, false)
			return map[string]string{"artifact_id": in.RequestID}, e
		})
		tool(s, "read_artifact", "Read a completed artifact response", func(ctx context.Context, in draftRead) (protocol.Event, error) { return h.core.artifact(ctx, in.ID) })

		tool(s, "answer_question", "Answer a non-approval pending question", func(ctx context.Context, in protocol.Control) (map[string]bool, error) {
			e := h.core.Control(ctx, "answer", in, false)
			return map[string]bool{"accepted": e == nil}, e
		})
		tool(s, "start_thread", "Start an authorized thread asynchronously", h.core.Start)
		tool(s, "resume_thread", "Resume a stored thread with a new prompt", h.core.Resume)
		for _, x := range []struct{ name, kind, desc string }{{"steer_thread", "steer", "Send additional instructions to active turn"}, {"interrupt_thread", "interrupt", "Interrupt selected execution or turn"}} {
			x := x
			tool(s, x.name, x.desc, func(ctx context.Context, in protocol.Control) (map[string]bool, error) {
				e := h.core.Control(ctx, x.kind, in, false)
				return map[string]bool{"accepted": e == nil}, e
			})
		}
	}
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true})
}
