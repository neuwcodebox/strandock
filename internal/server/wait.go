package server

import (
	"context"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

const maxWaitSeconds = 25

type readArgs struct {
	ThreadID          string `json:"thread_id"`
	ExecutionID       string `json:"execution_id,omitempty"`
	After             *int64 `json:"after,omitempty"`
	Limit             *int   `json:"limit,omitempty"`
	DeliveryAfter     string `json:"delivery_after,omitempty"`
	IncludeEvents     bool   `json:"include_events,omitempty"`
	IncludeDeliveries bool   `json:"include_deliveries,omitempty"`
	WaitSeconds       *int   `json:"wait_seconds,omitempty"`
}

type readResult struct {
	ThreadView
	Waiting *bool `json:"waiting,omitempty"`
}

func (h *HTTP) readThread(ctx context.Context, in readArgs, draftOnly bool) (readResult, error) {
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
	var observed *bool
	if in.WaitSeconds != nil {
		result, err := h.waitThread(ctx, in, draftOnly)
		if err != nil {
			return readResult{}, err
		}
		if !events && !deliveries {
			if err := h.core.addLatestMessage(ctx, &result.ThreadView); err != nil {
				return readResult{}, err
			}
			return readResult{ThreadView: result.ThreadView, Waiting: &result.Waiting}, nil
		}
		// Detailed output must describe the same execution selected before
		// waiting, even if another client resumes the thread meanwhile.
		in.ExecutionID = result.Execution.ID
		observed = &result.Waiting
	}
	v, err := h.core.readView(ctx, in.ThreadID, in.ExecutionID, after, limit, in.DeliveryAfter, events, deliveries)
	if err != nil {
		return readResult{}, err
	}
	if observed != nil {
		*observed = waiting(v)
	}
	if !events {
		if err := h.core.addLatestMessage(ctx, &v); err != nil {
			return readResult{}, err
		}
	}
	h.prepareThreadView(&v, draftOnly)
	return readResult{ThreadView: v, Waiting: observed}, nil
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

func (h *HTTP) waitThread(ctx context.Context, in readArgs, draftOnly bool) (WaitResult, error) {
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
