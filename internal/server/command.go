package server

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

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

// A full execution queue must not starve the controls that can release
// occupied slots. Preserve FIFO ordering within each priority lane.
func commandPriority(kind string) int {
	switch kind {
	case "interrupt":
		return 0
	case "answer", "approve":
		return 1
	case "start", "resume":
		return 3
	default:
		return 2
	}
}

func (c *Core) checkCommandBudget(t *store.Tx, cmd protocol.Command) error {
	payload, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	if len(payload) > protocol.MaxCommandBytes {
		return problem("invalid", "serialized command exceeds transport limit")
	}
	lane := "regular"
	switch cmd.Kind {
	case "interrupt":
		lane = "interrupt"
	case "answer", "approve":
		lane = "input"
	}
	budget := c.limits.commandBytes[lane]
	worker, err := t.PendingCommandBytes(cmd.Thread.WorkerID, lane)
	if err != nil {
		return err
	}
	global, err := t.PendingCommandBytes("", lane)
	if err != nil {
		return err
	}
	size := int64(len(payload))
	if size > budget.worker-worker || size > budget.global-global {
		return problem("capacity", "server pending command byte quota reached")
	}
	return nil
}

func relevantControl(kind string, x protocol.Control) protocol.Control {
	ctl := protocol.Control{ThreadID: x.ThreadID, RequestID: x.RequestID, ExecutionID: x.ExecutionID, TurnID: x.TurnID}
	switch kind {
	case "artifact":
		ctl.FilePath = x.FilePath
		ctl.ArtifactMode = x.ArtifactMode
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

// The capability is checked again at dispatch, not just at admission:
// a worker may have restarted with an older binary while a command waited.
func requiresFileTransfer(cmd protocol.Command) bool {
	if cmd.Kind == "artifact" && cmd.Control.ArtifactMode != "" {
		return true
	}
	for _, f := range cmd.Files {
		if f.BlobID != "" {
			return true
		}
	}
	return false
}

// A legacy oversized command may not be deliverable. Isolate its failure rather
// than continuously blocking subsequent work for the same worker.
func (c *Core) rejectOversizedCommand(t *store.Tx, cmd protocol.Command) error {
	if err := t.Delete("commands", cmd.ID); err != nil {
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
		data["command_id"] = cmd.ID
		// Backfill an issued legacy command instead of trusting an unsolicited worker event.
		var existing artifactRequest
		if err := t.Get("artifact_requests", cmd.Control.RequestID, &existing); errors.Is(err, store.ErrNotFound) {
			if err = t.Put("artifact_requests", cmd.Control.RequestID, artifactRequest{ID: cmd.Control.RequestID, CommandID: cmd.ID, WorkerID: cmd.Thread.WorkerID, ThreadID: cmd.Thread.ID, ExecutionID: cmd.ExecutionID, Path: cmd.Control.FilePath, Mode: cmd.Control.ArtifactMode, CreatedAt: c.now()}); err != nil {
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
	ID          string
	CommandID   string
	WorkerID    string
	ThreadID    string
	ExecutionID string
	Path        string
	Mode        string
	CreatedAt   time.Time
}
type controlRecord struct {
	WorkerID    string
	Kind        string
	ID          string
	CommandID   string
	Fingerprint string
	CreatedAt   time.Time
}
type artifactResponse struct {
	ID          string `json:"id"`
	CommandID   string `json:"command_id"`
	Name        string `json:"name"`
	Data        []byte `json:"data"`
	Reason      string `json:"reason"`
	Streamed    bool   `json:"streamed,omitempty"`
	Size        int64  `json:"size,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	DownloadURL string `json:"download_url,omitempty"`
}

const requestRetention = 30 * 24 * time.Hour

// A maximum-size 1 MiB artifact is base64-encoded and may appear in
// both the event journal and materialized result. Reserve the conservative
// ingestion charge plus bounded encoded path/metadata before dispatch.
const artifactResponseReserve = 6 << 20

func (c *Core) checkArtifactCapacity(t *store.Tx, worker string, additional int) error {
	pending, used, err := t.ArtifactStorageUsage(worker)
	if err != nil {
		return err
	}
	n, bytes, err := workerEventUsage(t, worker)
	if err != nil {
		return err
	}
	reserved := int64(pending+additional) * artifactResponseReserve
	// File reads must not consume the storage reserved for other Threads'
	// lifecycle events and control outcomes.
	if reserved > c.limits.eventBytes/4-used || reserved > c.limits.eventBytes-c.limits.eventBytes/8-bytes || n+pending+additional >= c.limits.eventCount {
		return problem("capacity", "worker artifact response storage capacity exhausted")
	}
	return nil
}

func (c *Core) createArtifactRequest(t *store.Tx, cmd protocol.Command) error {
	if e := c.checkRate(t, "artifact:"+cmd.Thread.WorkerID, c.limits.artifactRate); e != nil {
		return e
	}
	count, err := t.OwnedObjectCount("artifact_requests", cmd.Thread.WorkerID)
	if err != nil {
		return err
	}
	if count >= c.limits.artifactCount {
		return problem("capacity", "worker artifact-request retention limit reached")
	}
	if err := c.checkArtifactCapacity(t, cmd.Thread.WorkerID, 1); err != nil {
		return err
	}
	req := artifactRequest{ID: cmd.Control.RequestID, CommandID: cmd.ID, WorkerID: cmd.Thread.WorkerID, ThreadID: cmd.Thread.ID, ExecutionID: cmd.ExecutionID, Path: cmd.Control.FilePath, Mode: cmd.Control.ArtifactMode, CreatedAt: c.now()}
	return t.Put("artifact_requests", req.ID, req)
}

func (c *Core) reclaimRequests(t *store.Tx) error {
	cutoff := c.now().Add(-requestRetention)
	reqs, err := store.ExpiredObjects[artifactRequest](t, "artifact_requests", cutoff)
	if err != nil {
		return err
	}
	for _, r := range reqs {
		if r.CreatedAt.After(cutoff) {
			continue
		}
		if err := t.DeleteArtifactEvents(r.WorkerID, r.ID); err != nil {
			return err
		}
		for _, x := range []struct{ kind, id string }{{"commands", r.CommandID}, {"artifacts", r.ID}, {"artifact_requests", r.ID}, {"control_requests", r.ID}} {
			if err = t.Delete(x.kind, x.id); err != nil {
				return err
			}
		}
	}
	controls, err := store.ExpiredObjects[controlRecord](t, "control_requests", cutoff)
	if err != nil {
		return err
	}
	for _, r := range controls {
		if r.CreatedAt.After(cutoff) {
			continue
		}
		var cmd protocol.Command
		if err = t.Get("commands", r.CommandID, &cmd); errors.Is(err, store.ErrNotFound) {
			if err = t.Delete("control_requests", r.ID); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}

func artifactEventContext(t *store.Tx, e protocol.Event) (artifactRequest, artifactResponse, error) {
	var response artifactResponse
	var req artifactRequest
	if err := json.Unmarshal(e.Data, &response); err != nil || response.ID == "" || response.CommandID == "" {
		return req, response, problem("invalid", "invalid artifact response")
	}
	if err := t.Get("artifact_requests", response.ID, &req); err != nil {
		return req, response, err
	}
	if req.CommandID != response.CommandID || req.WorkerID != e.WorkerID || req.ThreadID != e.ThreadID || req.ExecutionID != e.ExecutionID {
		return req, response, problem("invalid", "artifact response does not match issued command")
	}
	if e.Type == "thread.artifact_ready" {
		if strings.ReplaceAll(response.Name, "\\", "/") != binaryFileName(req.Path, req.Mode) || response.Streamed != (req.Mode != "") {
			return req, response, problem("invalid", "artifact name or mode does not match issued command")
		}
		if response.Streamed {
			var blob binaryRecord
			if err := t.Get("binary", "artifact:"+req.ID, &blob); err != nil {
				return req, response, err
			}
			if blob.WorkerID != req.WorkerID || blob.CommandID != req.CommandID || blob.Size != response.Size || blob.SHA256 != response.SHA256 || response.Data != nil {
				return req, response, problem("invalid", "artifact binary metadata does not match verified upload")
			}
		} else if len(response.Data) > 1<<20 {
			return req, response, problem("invalid", "inline artifact exceeds size limit")
		}
	}
	if e.Type == "thread.artifact_failed" && (response.Reason == "" || len(response.Reason) > 4096) {
		return req, response, problem("invalid", "invalid artifact failure")
	}
	return req, response, nil
}
func (c *Core) storeArtifactEvent(t *store.Tx, e protocol.Event) error {
	_, response, err := artifactEventContext(t, e)
	if err != nil {
		return err
	}
	var prior protocol.Event
	if err = t.Get("artifacts", response.ID, &prior); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return t.Put("artifacts", response.ID, e)
}
