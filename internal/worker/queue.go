package worker

import (
	"encoding/json"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

// Execution payloads may contain attachments. Control lanes reserve independent
// space for cancellation and user responses even if all execution slots are busy.
type queueBudget struct {
	count int
	bytes int64
}

func defaultQueueBudgets() map[string]queueBudget {
	return map[string]queueBudget{
		"execution": {count: 256, bytes: 256 << 20},
		"interrupt": {count: 1024, bytes: 16 << 20},
		"input":     {count: 256, bytes: 64 << 20},
		"control":   {count: 256, bytes: 64 << 20},
	}
}

func queueClass(kind string) string {
	switch kind {
	case "start", "resume":
		return "execution"
	case "interrupt":
		return "interrupt"
	case "answer", "approve":
		return "input"
	default:
		return "control"
	}
}

func queueUsage(t *store.Tx) (map[string]queueBudget, error) {
	entries, err := t.LocalCommandUsage()
	if err != nil {
		return nil, err
	}
	usage := map[string]queueBudget{}
	for _, entry := range entries {
		class := queueClass(entry.Kind)
		current := usage[class]
		usage[class] = queueBudget{current.count + entry.Count, current.bytes + entry.Bytes}
	}
	return usage, nil
}

func reserveQueue(limits, usage map[string]queueBudget, r record) bool {
	b, err := json.Marshal(r)
	if err != nil {
		return false
	}
	class := queueClass(r.Command.Kind)
	if r.CancelOnly {
		class = "interrupt"
	}
	used, limit := usage[class], limits[class]
	if used.count >= limit.count || int64(len(b)) > limit.bytes-used.bytes {
		return false
	}
	usage[class] = queueBudget{used.count + 1, used.bytes + int64(len(b))}
	return true
}

func (r *record) compact() {
	r.State = "done"
	r.CancelOnly = false
	r.LaunchPending = false
	r.PreviousTurnID = ""
	r.Command.Prompt = ""
	r.Command.Files = nil
	r.Command.Control = protocol.Control{}
}
