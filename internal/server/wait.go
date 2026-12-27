package server

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

const maxWaitSeconds = 25

type waitArgs struct {
	ThreadID    string `json:"thread_id"`
	ExecutionID string `json:"execution_id,omitempty"`
	WaitSeconds *int   `json:"wait_seconds,omitempty"`
}

type WaitResult struct {
	ThreadView
	// Waiting means the selected execution remains active and needs no
	// operator decision yet. It is not a failure or execution deadline.
	Waiting bool `json:"waiting"`
}

func waiting(v ThreadView) bool {
	if v.Execution == nil {
		return false
	}
	state := v.Execution.State
	return protocol.Active(state) && state != "waiting_input" && state != "waiting_approval" &&
		!(v.Thread.ExecutionID == v.Execution.ID && (len(v.Thread.Questions) > 0 || v.Thread.Reason != "" && v.Thread.Reason != v.Execution.Reason))
}

func (h *HTTP) waitThread(ctx context.Context, in waitArgs, draftOnly bool) (WaitResult, error) {
	seconds := maxWaitSeconds
	if in.WaitSeconds != nil {
		seconds = *in.WaitSeconds
	}
	if seconds < 0 || seconds > maxWaitSeconds {
		return WaitResult{}, problem("invalid", "wait_seconds must be between 0 and 25")
	}
	// Reserve some ordinary request capacity for status, questions and
	// interrupts even when many clients are waiting. Saturation returns the
	// current state rather than failing or delaying execution.
	v, err := h.core.readView(ctx, in.ThreadID, in.ExecutionID, 0, 0, "", false, false)
	if err != nil {
		return WaitResult{}, err
	}
	result := WaitResult{ThreadView: v, Waiting: waiting(v)}
	if seconds > 0 && result.Waiting {
		select {
		case h.waitSlots <- struct{}{}:
			defer func() { <-h.waitSlots }()
			// Pin the execution at the start so a concurrent resume cannot
			// silently redirect an older wait to a new execution.
			execution := v.Execution.ID
			deadline := time.NewTimer(time.Duration(seconds) * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(500 * time.Millisecond)
			defer tick.Stop()
		loop:
			for {
				select {
				case <-ctx.Done():
					return WaitResult{}, ctx.Err()
				case <-tick.C:
					v, err = h.core.readView(ctx, in.ThreadID, execution, 0, 0, "", false, false)
					if err != nil {
						return WaitResult{}, err
					}
					result = WaitResult{ThreadView: v, Waiting: waiting(v)}
					if !result.Waiting {
						break loop
					}
				case <-deadline.C:
					// Refresh exactly once at the boundary.
					v, err = h.core.readView(ctx, in.ThreadID, execution, 0, 0, "", false, false)
					if err != nil {
						return WaitResult{}, err
					}
					result = WaitResult{ThreadView: v, Waiting: waiting(v)}
					break loop
				}
			}
		default:
		}
	}
	h.prepareThreadView(&result.ThreadView, draftOnly)
	return result, nil
}

func (h *HTTP) wait(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	in := waitArgs{ThreadID: r.PathValue("id"), ExecutionID: q.Get("execution_id")}
	if q.Has("wait_seconds") {
		seconds, err := strconv.Atoi(q.Get("wait_seconds"))
		if err != nil {
			reply(w, nil, problem("invalid", "invalid wait_seconds"))
			return
		}
		in.WaitSeconds = &seconds
	}
	result, err := h.waitThread(r.Context(), in, h.role(r) == "draft")
	reply(w, result, err)
}
