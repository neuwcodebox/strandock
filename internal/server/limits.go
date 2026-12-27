package server

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

type commandBudget struct{ worker, global int64 }
type resourceLimits struct {
	commandBytes      map[string]commandBudget
	controlCount      int
	interruptCount    int
	pendingInterrupts int
	pendingInputs     int
	inputCount        int
	pendingCommands   int
	artifactCount     int
	artifactRate      int
	controlRate       int
	eventBytes        int64
	eventCount        int
	draftBytes        int64
	draftCount        int
	draftRate         int
}

func defaultResourceLimits() resourceLimits {
	return resourceLimits{commandBytes: map[string]commandBudget{
		"regular":   {worker: 256 << 20, global: 1 << 30},
		"input":     {worker: 64 << 20, global: 128 << 20},
		"interrupt": {worker: 16 << 20, global: 64 << 20},
	}, eventBytes: 256 << 20, eventCount: 100000, draftBytes: 32 << 20, draftCount: 64, draftRate: 30, pendingCommands: 256, artifactCount: 1024, artifactRate: 30, controlRate: 120, controlCount: 4096, interruptCount: 4096, pendingInterrupts: 1024, pendingInputs: 256, inputCount: 4096}
}

// Registered workers can submit only bounded lifecycle events they actually own.
func (c *Core) acceptWorkerEvents(t *store.Tx, id string, events []protocol.Event, w *workerRecord, reply *protocol.Reply) (bool, error) {
	if len(events) == 0 {
		return false, nil
	}
	count, bytes, err := workerEventUsage(t, id)
	if err != nil {
		return false, err
	}
	for _, event := range events {
		if event.WorkerID != id || event.ID == "" || len(event.ID) > 128 || len(event.Data) > 3<<20 {
			return false, problem("invalid", "invalid worker event")
		}
		if event.ThreadID == "" {
			if event.Type != "worker.update_failed" || event.ExecutionID != "" || event.TurnID != "" || len(event.Data) > 4096 {
				return false, problem("invalid", "unsupported worker-level event")
			}
		} else {
			var th protocol.Thread
			if err := t.Get("threads", event.ThreadID, &th); err != nil || th.WorkerID != id {
				return false, problem("invalid", "event belongs to another worker")
			}
			var ex protocol.Execution
			if err := t.Get("executions", event.ExecutionID, &ex); err != nil || ex.ThreadID != event.ThreadID {
				return false, problem("invalid", "event execution mismatch")
			}
			if !allowedThreadEvent(event.Type) {
				return false, problem("invalid", "unsupported event type")
			}
		}
		if event.Type == "thread.input_required" || event.Type == "thread.approval_required" {
			if _, err := protocol.NormalizeQuestionEvent(&event); err != nil {
				return false, problem("invalid", err.Error())
			}
		}
		if event.Type == "thread.artifact_ready" || event.Type == "thread.artifact_failed" {
			// A previously dispatched artifact command can survive worker
			// rollback. Reject a legacy inline response as a clear terminal
			// request failure, without wedging that older worker's event queue.
			if event.Type == "thread.artifact_ready" && !w.Info.FileTransfer {
				var response artifactResponse
				if json.Unmarshal(event.Data, &response) == nil && !response.Streamed {
					var req artifactRequest
					if err := t.Get("artifact_requests", response.ID, &req); err == nil && req.Mode != "" &&
						req.WorkerID == event.WorkerID && req.ThreadID == event.ThreadID && req.ExecutionID == event.ExecutionID && req.CommandID == response.CommandID {
						event.Type = "thread.artifact_failed"
						event.Data, _ = json.Marshal(artifactResponse{ID: response.ID, CommandID: response.CommandID, Reason: "worker no longer supports binary transfer; retry after updating"})
					}
				}
			}
			_, response, err := artifactEventContext(t, event)
			if errors.Is(err, store.ErrNotFound) {
				reply.EventAcks = append(reply.EventAcks, event.ID)
				continue
			} else if err != nil {
				return false, err
			}
			var prior protocol.Event
			if err := t.Get("artifacts", response.ID, &prior); err == nil {
				// A replay with a new event ID cannot spend the reservation again.
				reply.EventAcks = append(reply.EventAcks, event.ID)
				continue
			} else if !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
		}
		duplicate, err := t.EventExists(event.ID)
		if err != nil {
			return false, err
		}
		if duplicate {
			reply.EventAcks = append(reply.EventAcks, event.ID)
			continue
		}
		payload, err := json.Marshal(event)
		if err != nil {
			return false, err
		}
		n := int64(len(payload))
		// Reserve enough for this event's journal entry and derived copies.
		// Use actual retained sizes at each batch boundary and after pruning.
		charge := n + 64
		if event.Type != "message.delta" && event.Type != "message.completed" {
			charge = n*4 + 2048
		}
		for count+1 > c.limits.eventCount || bytes+charge > c.limits.eventBytes {
			removed, err := t.TrimProgress(id, 1000)
			if err != nil {
				return false, err
			}
			if removed == 0 {
				break
			}
			w.Info.ProgressHistoryTruncated = true
			count, bytes, err = workerEventUsage(t, id)
			if err != nil {
				return false, err
			}
		}
		if count+1 > c.limits.eventCount || bytes+charge > c.limits.eventBytes {
			if event.Type == "message.delta" {
				// Progress is expendable; acknowledge it so it cannot block a later final result.
				w.Info.ProgressHistoryTruncated = true
				reply.EventAcks = append(reply.EventAcks, event.ID)
				continue
			}
			// Unaccepted durable events remain in the Worker journal. Stop
			// ingesting this batch, but still acknowledge earlier events and
			// deliver controls in the same authenticated poll.
			return true, nil
		}
		inserted, err := t.Append(event)
		if err != nil {
			return false, err
		}
		if inserted {
			count++
			bytes += charge
			if err = c.applyEvent(t, event); err != nil {
				return false, err
			}
		}
		reply.EventAcks = append(reply.EventAcks, event.ID)
	}
	return false, nil
}

func allowedThreadEvent(kind string) bool {
	switch kind {
	case "thread.execution.started", "thread.execution.recovering", "thread.execution.retry_wait", "thread.execution.warning",
		"thread.execution.completed", "thread.execution.failed", "thread.execution.blocked", "thread.execution.interrupted",
		"thread.input_required", "thread.approval_required", "thread.request_resolved", "thread.background_active", "thread.background_finished", "thread.background_unknown", "thread.background_failed",
		"thread.workspace_cleaned", "thread.artifact_ready", "thread.artifact_failed", "thread.control_accepted", "thread.control_failed",
		"turn.started", "message.completed", "message.delta", "message.progress_truncated":
		return true
	}
	return false
}

type rateLimitState struct {
	Window time.Time
	Count  int
}

// One draft credential exists per server, so these quotas apply to the entire
// draft namespace. A separate client cannot evade them by changing IDs.
func (c *Core) storeDraft(t *store.Tx, d Draft) error {
	drafts, err := reclaimDrafts(t, c.now())
	if err != nil {
		return err
	}
	if len(drafts) >= c.limits.draftCount {
		return problem("capacity", "draft count limit reached")
	}
	var bytes int64
	for _, existing := range drafts {
		b, err := json.Marshal(existing)
		if err != nil {
			return err
		}
		bytes += int64(len(b))
	}
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if bytes+int64(len(b)) > c.limits.draftBytes {
		return problem("capacity", "draft storage quota exceeded")
	}
	if err = c.checkRate(t, "draft_rate", c.limits.draftRate); err != nil {
		return err
	}
	return t.Put("drafts", d.ID, d)
}

func reclaimDrafts(t *store.Tx, now time.Time) ([]Draft, error) {
	drafts, err := store.List[Draft](t, "drafts")
	if err != nil {
		return nil, err
	}
	kept := drafts[:0]
	for _, d := range drafts {
		if !now.Before(d.Expires) {
			if err = t.Delete("drafts", d.ID); err != nil {
				return nil, err
			}
		} else {
			kept = append(kept, d)
		}
	}
	return kept, nil
}

func (c *Core) checkRate(t *store.Tx, key string, limit int) error {
	var rate rateLimitState
	if err := t.Get("limits", key, &rate); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if rate.Window.IsZero() || c.now().Sub(rate.Window) >= time.Minute {
		rate = rateLimitState{Window: c.now()}
	}
	if rate.Count >= limit {
		return problem("rate_limit", "request rate limit exceeded")
	}
	rate.Count++
	return t.Put("limits", key, rate)
}
func (c *Core) checkPending(t *store.Tx, worker string) error {
	n, err := t.PendingRegularCommandCount(worker)
	if err != nil {
		return err
	}
	if n >= c.limits.pendingCommands {
		return problem("capacity", "worker pending-command limit reached")
	}
	return nil
}

func workerEventUsage(t *store.Tx, worker string) (int, int64, error) {
	count, bytes, err := t.EventUsage(worker)
	if err != nil {
		return 0, 0, err
	}
	derived, err := t.WorkerMaterializedUsage(worker)
	return count, bytes + derived, err
}
