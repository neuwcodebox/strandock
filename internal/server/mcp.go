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

type workerArgs struct {
	WorkerID      string `json:"worker_id,omitempty"`
	IncludeModels bool   `json:"include_models,omitempty"`
}
type threadListArgs struct {
	ListFilter
	IncludeDetails bool `json:"include_details,omitempty"`
}
type readArgs struct {
	ThreadID          string `json:"thread_id"`
	ExecutionID       string `json:"execution_id,omitempty"`
	After             *int64 `json:"after,omitempty"`
	Limit             *int   `json:"limit,omitempty"`
	DeliveryAfter     string `json:"delivery_after,omitempty"`
	IncludeEvents     bool   `json:"include_events,omitempty"`
	IncludeDeliveries bool   `json:"include_deliveries,omitempty"`
}
type draftArgs struct {
	Start  *protocol.Start   `json:"start,omitempty"`
	Resume *protocol.Control `json:"resume,omitempty"`
}
type draftRead struct {
	ID string `json:"id"`
}
type draftStatusArgs struct {
	ID             string `json:"id"`
	IncludeDetails bool   `json:"include_details,omitempty"`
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
	case "list_workers", "list_threads", "read_thread", "wait_thread", "read_thread_draft", "read_artifact":
		annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc, InputSchema: input, OutputSchema: output, Annotations: annotations}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		out, e := fn(ctx, in)
		return nil, out, e
	})
}
func (h *HTTP) mcp(draftOnly bool) http.Handler {
	s := mcp.NewServer(&mcp.Implementation{Name: "strandock", Version: "0.1.0"}, nil)
	tool(s, "list_workers", "List workers, availability and provider defaults; set include_models for the model catalog, optionally select worker_id.", func(ctx context.Context, in workerArgs) ([]protocol.Worker, error) {
		workers, err := h.core.workers(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]protocol.Worker, 0, len(workers))
		for _, worker := range workers {
			if in.WorkerID != "" && worker.ID != in.WorkerID {
				continue
			}
			if !in.IncludeModels {
				for i := range worker.Providers {
					worker.Providers[i].Models = nil
				}
			}
			out = append(out, worker)
		}
		return out, nil
	})
	tool(s, "list_threads", "List or search thread summaries; set include_details to include results and questions.", func(ctx context.Context, in threadListArgs) (ListResult, error) {
		result, err := h.core.threads(ctx, in.ListFilter)
		if !in.IncludeDetails {
			for i := range result.Threads {
				result.Threads[i].Result = ""
				result.Threads[i].Questions = nil
				result.Threads[i].NativeID = ""
			}
		}
		return result, err
	})
	tool(s, "read_thread", "Get thread status, selected execution outcome and pending requests. Set include_events or a cursor/limit for history; include_deliveries for notification attempts.", func(ctx context.Context, in readArgs) (ThreadView, error) {
		events := in.IncludeEvents || in.After != nil || in.Limit != nil
		deliveries := in.IncludeDeliveries || in.DeliveryAfter != ""
		var after int64
		var limit int
		if in.After != nil {
			after = *in.After
		}
		if in.Limit != nil {
			limit = *in.Limit
		}
		v, e := h.core.readView(ctx, in.ThreadID, in.ExecutionID, after, limit, in.DeliveryAfter, events, deliveries)
		h.prepareThreadView(&v, draftOnly)
		return v, e
	})
	tool(s, "wait_thread", "Wait for the selected execution to finish or require attention, up to 25 seconds. Returns a compact snapshot; ending the wait never interrupts work.", func(ctx context.Context, in waitArgs) (WaitResult, error) {
		return h.waitThread(ctx, in, draftOnly)
	})
	tool(s, "create_thread_draft", "Prepare inert start or resume draft for operator review; never executes", func(ctx context.Context, in draftArgs) (map[string]any, error) {
		v, e := h.core.createDraft(ctx, Draft{Start: in.Start, Resume: in.Resume})
		// The caller just supplied this request. Return its review
		// reference rather than echoing the prompt and attachment bytes.
		v.Start, v.Resume = nil, nil
		return map[string]any{"draft": v, "review_url": h.operator.publicURL() + "/approve/" + v.ID}, e
	})
	tool(s, "read_thread_draft", "Read draft state and execution linkage; set include_details to inspect the original request.", func(ctx context.Context, in draftStatusArgs) (Draft, error) {
		d, err := h.core.draft(ctx, in.ID, false)
		if !in.IncludeDetails {
			d.Start, d.Resume = nil, nil
		}
		return d, err
	})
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
