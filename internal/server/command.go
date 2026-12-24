package server

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

// Commands carry only the worker's execution context, not large prior messages
// or copies of every pending request.
func commandThread(th protocol.Thread) protocol.Thread {
	th.Questions = nil
	th.Result = ""
	th.Reason = ""
	return th
}

func validateCommandSize(cmd protocol.Command) error {
	payload, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	if len(payload) > protocol.MaxCommandBytes {
		return problem("invalid", "serialized command exceeds transport limit")
	}
	return nil
}

func relevantControl(kind string, x protocol.Control) protocol.Control {
	ctl := protocol.Control{ThreadID: x.ThreadID, RequestID: x.RequestID, ExecutionID: x.ExecutionID, TurnID: x.TurnID}
	switch kind {
	case "artifact":
		ctl.FilePath = x.FilePath
	case "answer", "approve":
		ctl.QuestionID = x.QuestionID
		ctl.Answer = x.Answer
	case "steer":
		ctl.Prompt = x.Prompt
	case "interrupt":
		ctl.Scope = x.Scope
	}
	return ctl
}

// A legacy oversized command may not be deliverable. Isolate its failure rather
// than continuously blocking subsequent work for the same worker.
func (c *Core) rejectOversizedCommand(t *store.Tx, cmd protocol.Command) error {
	cmd.Delivered = true
	if err := t.Put("commands", cmd.ID, cmd); err != nil {
		return err
	}
	kind := "thread.control_failed"
	if cmd.Kind == "start" || cmd.Kind == "resume" {
		kind = "thread.execution.blocked"
	}
	data := map[string]string{"reason": "serialized command exceeds transport limit"}
	if cmd.Kind == "artifact" {
		kind = "thread.artifact_failed"
		data["id"] = cmd.Control.RequestID
		// Backfill an issued legacy command instead of trusting an unsolicited worker event.
		var existing artifactRequest
		if err := t.Get("artifact_requests", cmd.Control.RequestID, &existing); errors.Is(err, store.ErrNotFound) {
			if err = t.Put("artifact_requests", cmd.Control.RequestID, artifactRequest{WorkerID: cmd.Thread.WorkerID, ThreadID: cmd.Thread.ID, ExecutionID: cmd.ExecutionID, Path: cmd.Control.FilePath}); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	ev := protocol.NewEvent(cmd.Thread.WorkerID, cmd.Thread.ID, cmd.ExecutionID, "", kind, data)
	if _, err := t.Append(ev); err != nil {
		return err
	}
	return c.applyEvent(t, ev)
}

type artifactRequest struct {
	WorkerID    string
	ThreadID    string
	ExecutionID string
	Path        string
}

func (c *Core) storeArtifactEvent(t *store.Tx, e protocol.Event) error {
	var response struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Data   []byte `json:"data"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(e.Data, &response); err != nil || response.ID == "" {
		return problem("invalid", "invalid artifact response")
	}
	var req artifactRequest
	if err := t.Get("artifact_requests", response.ID, &req); err != nil || req.WorkerID != e.WorkerID || req.ThreadID != e.ThreadID || req.ExecutionID != e.ExecutionID {
		return problem("invalid", "artifact response does not match issued command")
	}
	if e.Type == "thread.artifact_ready" && (strings.ReplaceAll(response.Name, "\\", "/") != req.Path || len(response.Data) > 1<<20) {
		return problem("invalid", "artifact name or size does not match issued command")
	}
	if e.Type == "thread.artifact_failed" && (response.Reason == "" || len(response.Reason) > 4096) {
		return problem("invalid", "invalid artifact failure")
	}
	var prior protocol.Event
	if err := t.Get("artifacts", response.ID, &prior); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return t.Put("artifacts", response.ID, e)
}
