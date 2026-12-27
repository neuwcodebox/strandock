package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/neuwcodebox/strandock/internal/protocol"
)

type workerArgs struct {
	WorkerID string `json:"worker_id,omitempty"`
	Models   string `json:"models,omitempty"`
}
type threadListArgs struct {
	ListFilter
	IncludeDetails bool `json:"include_details,omitempty"`
}
type draftArgs struct {
	Start  *protocol.Start   `json:"start,omitempty"`
	Resume *protocol.Control `json:"resume,omitempty"`
}
type artifactRead struct {
	ID     string `json:"id"`
	Inline bool   `json:"inline,omitempty"`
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
	tool(s, "list_workers", "List registered workers and available providers, latest models by series, and reasoning options. Set models=all for older versions or models=none for status only; optionally select worker_id.", func(ctx context.Context, in workerArgs) ([]protocol.Worker, error) {
		switch in.Models {
		case "", "latest", "all", "none":
		default:
			return nil, problem("invalid", "models must be latest, all or none")
		}
		workers, err := h.core.workers(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]protocol.Worker, 0, len(workers))
		for _, worker := range workers {
			if in.WorkerID != "" && worker.ID != in.WorkerID {
				continue
			}
			for i := range worker.Providers {
				switch in.Models {
				case "none":
					worker.Providers[i].Models = nil
				case "", "latest":
					worker.Providers[i].Models = latestModels(worker.Providers[i])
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
	tool(s, "read_thread", "Get thread status, selected execution outcome and pending requests. Set wait_seconds (0–25) to wait for an outcome or attention; include_events or cursor/limit for history, include_deliveries for notification attempts.", func(ctx context.Context, in readArgs) (readResult, error) {
		return h.readThread(ctx, in, draftOnly)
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
		tool(s, "request_artifact", "Request a file (artifact_mode=download) or ZIP folder (artifact_mode=archive) from an inactive thread. Inline files remain limited to 1 MiB; streamed transfers support 2 GiB.", func(ctx context.Context, in protocol.Control) (map[string]string, error) {
			e := h.core.Control(ctx, "artifact", in, false)
			return map[string]string{"artifact_id": in.RequestID}, e
		})
		tool(s, "read_artifact", "Read artifact metadata and operator-authenticated download link; set inline=true for legacy small inline file content", func(ctx context.Context, in artifactRead) (protocol.Event, error) {
			v, e := h.core.artifact(ctx, in.ID)
			if e != nil || v.Type != "thread.artifact_ready" {
				return v, e
			}
			var data artifactResponse
			if err := json.Unmarshal(v.Data, &data); err != nil {
				return v, err
			}
			data.DownloadURL = h.operator.publicURL() + "/download/" + url.PathEscape(in.ID)
			if !data.Streamed {
				data.Size = int64(len(data.Data))
				data.SHA256 = digest(string(data.Data))
			}
			if !in.Inline {
				data.Data = nil
			}
			v.Data, e = json.Marshal(data)
			return v, e
		})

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
