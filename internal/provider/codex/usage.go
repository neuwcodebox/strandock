package codex

import (
	"context"
	"errors"
	"time"

	"github.com/neuwcodebox/strandock/internal/provider"
)

type rateLimitWindow struct {
	UsedPercent int    `json:"usedPercent"`
	ResetsAt    *int64 `json:"resetsAt"`
}

type rateLimitSnapshot struct {
	Primary              *rateLimitWindow `json:"primary"`
	Secondary            *rateLimitWindow `json:"secondary"`
	RateLimitReachedType string           `json:"rateLimitReachedType"`
	SpendControlReached  bool             `json:"spendControlReached"`
}

type usageStatus struct {
	OrdinaryUsageAllowed *bool                        `json:"ordinaryUsageAllowed"`
	RateLimits           rateLimitSnapshot            `json:"rateLimits"`
	RateLimitsByLimitID  map[string]rateLimitSnapshot `json:"rateLimitsByLimitId"`
}

// Reset times are useful for deciding when to query again, not a grant to run.
// The App Server exposes ordinaryUsageAllowed as the authoritative permission.
func (u usageStatus) nextReset(now time.Time) time.Time {
	var next time.Time
	consider := func(snapshot rateLimitSnapshot) {
		for _, window := range []*rateLimitWindow{snapshot.Primary, snapshot.Secondary} {
			if window == nil || window.UsedPercent < 100 || window.ResetsAt == nil {
				continue
			}
			reset := time.Unix(*window.ResetsAt, 0)
			if reset.After(now) && (next.IsZero() || reset.Before(next)) {
				next = reset
			}
		}
	}
	consider(u.RateLimits)
	for _, snapshot := range u.RateLimitsByLimitID {
		consider(snapshot)
	}
	return next
}

// The backward-compatible account overview supplies the relevant account-wide
// hard blocker. An unrelated model-specific bucket may legitimately be exhausted.
func (u usageStatus) hardBlock() bool {
	return u.RateLimits.SpendControlReached ||
		u.RateLimits.RateLimitReachedType != "" && u.RateLimits.RateLimitReachedType != "rate_limit_reached"
}

type usageRecovery struct {
	nextCheck time.Time
	backoff   time.Duration
	reported  string
	resetAt   time.Time
	block     string
}

func (u *usageRecovery) wait(now time.Time, reason string, reset time.Time, emit provider.Emit, turn string) error {
	if u.backoff == 0 {
		u.backoff = 2 * time.Second
	} else {
		u.backoff = min(u.backoff*2, time.Minute)
	}
	u.nextCheck = now.Add(u.backoff)
	if !reset.IsZero() {
		// Periodically refresh a future reset as it can change, or the user
		// may restore included usage early using the native account UI.
		u.nextCheck = minTime(now.Add(time.Minute), reset)
	}
	if u.reported == reason && u.resetAt.Equal(reset) {
		return nil
	}
	payload := map[string]string{"reason": reason, "retry_at": u.nextCheck.UTC().Format(time.RFC3339)}
	if !reset.IsZero() {
		payload["reset_at"] = reset.UTC().Format(time.RFC3339)
	}
	if err := emit("thread.execution.retry_wait", turn, payload); err != nil {
		return err
	}
	u.reported, u.resetAt = reason, reset
	return nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// recoverUsage reports whether supervision should continue rather than publish
// a terminal blocked result. No new model call is made until the provider
// confirms ordinary usage is available; reset-credit consumption is a user action.
func (s *session) recoverUsage(ctx context.Context, thread, turn string, u *usageRecovery, emit provider.Emit) (bool, error) {
	now := time.Now()
	if now.Before(u.nextCheck) {
		return true, nil
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	var status usageStatus
	err := s.rpc.call(qctx, "account/rateLimits/read", nil, &status)
	cancel()
	if errors.Is(err, provider.ErrSessionLost) || ctx.Err() != nil {
		return false, errors.Join(ctx.Err(), err)
	}
	if err != nil {
		var rpcErr *rpcError
		if errors.As(err, &rpcErr) && rpcErr.Code == -32601 {
			u.block = "provider does not support checking usage recovery"
			return false, nil
		}
		return true, u.wait(now, "provider usage status temporarily unavailable; checking again", time.Time{}, emit, turn)
	}
	if status.OrdinaryUsageAllowed != nil && *status.OrdinaryUsageAllowed {
		s.launchMu.Lock()
		// An execution interruption and a goal reactivation are mutually exclusive.
		if s.wasCancelled() {
			s.launchMu.Unlock()
			return false, nil
		}
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = s.rpc.call(qctx, "thread/goal/set", map[string]any{"threadId": thread, "status": "active", "origin": "automatic"}, nil)
		cancel()
		s.launchMu.Unlock()
		if errors.Is(err, provider.ErrSessionLost) || ctx.Err() != nil {
			return false, errors.Join(ctx.Err(), err)
		}
		if err != nil {
			var rpcErr *rpcError
			if errors.As(err, &rpcErr) && rpcErr.Code == -32601 {
				u.block = "provider does not support reactivating the goal"
				return false, nil
			}
			return true, u.wait(now, "provider goal reactivation temporarily unavailable; checking again", time.Time{}, emit, turn)
		}
		// A delayed goal status response must not cause repeated reactivation.
		u.nextCheck = now.Add(time.Minute)
		return true, nil
	}
	if status.hardBlock() {
		u.block = "provider usage or spending policy requires operator action"
		return false, nil
	}
	reset := status.nextReset(now)
	if status.OrdinaryUsageAllowed == nil && reset.IsZero() {
		// Unknown permission is not confirmation, even after a predicted reset.
		// Keep observing: a backend usage-read or native goal update may confirm
		// recovery without restarting the original execution.
		return true, u.wait(now, "provider has not confirmed usage recovery; checking again", time.Time{}, emit, turn)
	}
	return true, u.wait(now, "provider usage limit; waiting for confirmed recovery", reset, emit, turn)
}
