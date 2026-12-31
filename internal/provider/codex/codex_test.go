package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
)

// The executable fixture speaks the documented app-server boundary, without invoking a model.
func init() {
	if os.Getenv("STRANDOCK_FAKE_CODEX") != "1" || len(os.Args) < 2 || os.Args[1] != "app-server" {
		return
	}
	if len(os.Args) > 2 && os.Args[2] == "generate-json-schema" {
		// Older stable App Servers need no experimental schema discovery.
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	scan := bufio.NewScanner(os.Stdin)
	bg := 0
	terminated := false
	cancelling := os.Getenv("STRANDOCK_FAKE_CANCEL") == "1"
	cancelOnlyRecovery := os.Getenv("STRANDOCK_FAKE_CANCEL_ONLY_RECOVERY") == "1"
	recovering := os.Getenv("STRANDOCK_FAKE_RECOVERY") == "1" || cancelOnlyRecovery
	interruptError := os.Getenv("STRANDOCK_FAKE_INTERRUPT_ERROR")
	followup := os.Getenv("STRANDOCK_FAKE_FOLLOWUP") == "1"
	blockedGoal := os.Getenv("STRANDOCK_FAKE_GOAL_BLOCKED") == "1"
	childBackground := os.Getenv("STRANDOCK_FAKE_CHILD_BACKGROUND") == "1"
	childPolls := 0
	childCancel := os.Getenv("STRANDOCK_FAKE_CHILD_CANCEL") == "1"
	childTerminated := false
	lateFailure := os.Getenv("STRANDOCK_FAKE_LATE_FAILURE") == "1"
	retainedFailure := os.Getenv("STRANDOCK_FAKE_RETAINED_FAILURE") == "1"
	recoveredCancel := os.Getenv("STRANDOCK_FAKE_RECOVERED_CANCEL") == "1"
	recoveredNewTurn := os.Getenv("STRANDOCK_FAKE_RECOVERED_NEW_TURN") == "1"
	childFailure := os.Getenv("STRANDOCK_FAKE_CHILD_FAILURE") == "1"
	nestedRecovery := os.Getenv("STRANDOCK_FAKE_NESTED_RECOVERY") == "1"
	lostStartAck := os.Getenv("STRANDOCK_FAKE_LOST_START_ACK")
	prelaunch := os.Getenv("STRANDOCK_FAKE_PRELAUNCH")
	usageLimit := os.Getenv("STRANDOCK_FAKE_USAGE_LIMIT")
	usageReads := 0
	usageResumed := false
	grandchildPolls := 0
	turnNo := 0
	var cwd string
	reply := func(id json.RawMessage, v any) { _ = enc.Encode(map[string]any{"id": id, "result": v}) }
	event := func(k string, v any) { _ = enc.Encode(map[string]any{"method": k, "params": v}) }
	for scan.Scan() {
		var m message
		_ = json.Unmarshal(scan.Bytes(), &m)
		switch m.Method {
		case "initialize":
			if home := os.Getenv("STRANDOCK_FAKE_EXPECT_CODEX_HOME"); home != "" &&
				(os.Getenv("CODEX_HOME") != home || os.Getenv("CODEX_SQLITE_HOME") != home) {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "incorrect Codex state directory"}})
				continue
			}
			reply(m.ID, map[string]string{"userAgent": "fake"})
		case "initialized":
		case "model/list":
			reply(m.ID, map[string]any{"data": []map[string]any{{"id": "example", "model": "example", "displayName": "Example", "isDefault": true, "defaultReasoningEffort": "medium", "supportedReasoningEfforts": []map[string]string{{"reasoningEffort": "medium"}}}}})
		case "account/read":
			reply(m.ID, map[string]any{"account": map[string]string{"type": "chatgpt"}})
		case "config/read":
			// Expose only relevant fixture settings and refuse broad layer requests.
			var q struct {
				CWD            string `json:"cwd"`
				IncludeLayers  bool   `json:"includeLayers"`
				ExcludeOrigins bool   `json:"excludeOrigins"`
			}
			_ = json.Unmarshal(m.Params, &q)
			if q.CWD == "" || q.IncludeLayers || !q.ExcludeOrigins {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "unexpected config read scope"}})
				continue
			}
			cfg := map[string]any{}
			switch os.Getenv("STRANDOCK_FAKE_WINDOWS_BACKEND") {
			case "elevated", "unelevated", "mxc":
				cfg["windows"] = map[string]string{"sandbox": os.Getenv("STRANDOCK_FAKE_WINDOWS_BACKEND")}
			case "legacy":
				cfg["features"] = map[string]bool{"elevated_windows_sandbox": true}
			case "legacy-unelevated":
				cfg["features"] = map[string]bool{"enable_experimental_windows_sandbox": true}
			}
			reply(m.ID, map[string]any{"config": cfg})

		case "thread/start", "thread/resume":
			var params struct {
				Model             string         `json:"model"`
				CWD               string         `json:"cwd"`
				Config            map[string]any `json:"config"`
				ApprovalPolicy    string         `json:"approvalPolicy"`
				ApprovalsReviewer string         `json:"approvalsReviewer"`
				Sandbox           string         `json:"sandbox"`
			}
			_ = json.Unmarshal(m.Params, &params)
			if _, overridden := params.Config["projects"]; overridden || params.CWD == "" {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "workspace or native trust settings changed"}})
				continue
			}
			if params.Model != "example" || params.Config["model_reasoning_effort"] != "medium" {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "configured model/effort missing"}})
				continue
			}
			if nestedRecovery || lostStartAck != "" || prelaunch != "" {
				cwd = params.CWD
			}
			thread := map[string]any{"id": "native"}
			if prelaunch == "foreign-active" {
				thread["status"] = map[string]string{"type": "active"}
			}
			response := map[string]any{"thread": thread, "model": "example", "reasoningEffort": "medium"}
			if mode := os.Getenv("STRANDOCK_FAKE_PERMISSION_PRESET"); mode != "" {
				if params.ApprovalPolicy != "on-request" || params.ApprovalsReviewer != "auto_review" || params.Sandbox != "workspace-write" {
					_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "incorrect explicit permission preset"}})
					continue
				}
				if runtime.GOOS == "windows" {
					v, exists := params.Config["windows.sandbox"]
					backend := os.Getenv("STRANDOCK_FAKE_WINDOWS_BACKEND")
					valid := backend == "" && v == "unelevated" || backend != "" && !exists
					if !valid {
						_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "incorrect Windows sandbox default"}})
						continue
					}
				}
				response["approvalPolicy"] = "on-request"
				response["approvalsReviewer"] = "auto_review"
				response["sandbox"] = map[string]string{"type": "workspaceWrite"}
				if mode == "ignored" {
					response["approvalsReviewer"] = "user"
				}
			} else if params.ApprovalPolicy != "" || params.ApprovalsReviewer != "" || params.Sandbox != "" {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "native permissions were overridden"}})
				continue
			}
			reply(m.ID, response)
		case "thread/read":
			if prelaunch != "" {
				th := map[string]any{"status": map[string]string{"type": "idle"}}
				if prelaunch != "omitted" {
					th["turns"] = []any{}
				}
				if prelaunch == "previous" || prelaunch == "foreign-active" {
					turns := []map[string]any{{"id": "previous-turn", "status": "completed", "itemsView": "full", "items": []map[string]string{{"type": "userMessage", "id": "previous-input", "clientId": "previous-execution"}}}}
					if prelaunch == "foreign-active" {
						th["status"] = map[string]string{"type": "active"}
						turns = append(turns, map[string]any{"id": "foreign-turn", "status": "inProgress", "itemsView": "full", "items": []map[string]string{{"type": "userMessage", "id": "foreign-input", "clientId": "foreign-execution"}}})
					}
					th["turns"] = turns
				}
				reply(m.ID, map[string]any{"thread": th})
			} else if lostStartAck != "" {
				id, _ := os.ReadFile(filepath.Join(cwd, "accepted-input"))
				clientID := string(id)
				if lostStartAck == "unattributed" || lostStartAck == "native-chain" {
					clientID = "previous-execution"
				} else if lostStartAck == "continuation" {
					clientID += ":continuation-id"
				}
				status := "completed"
				if lostStartAck == "interrupted" {
					status = "interrupted"
				}
				items := []map[string]any{
					{"id": "input", "type": "userMessage", "clientId": clientID},
					{"id": "report", "type": "agentMessage", "phase": "final_answer", "text": `{"status":"completed","summary":"committed once","evidence":"fixture file","retained_background":false}`},
				}
				latest := map[string]any{"id": "unknown-to-worker", "status": status, "items": items}
				turns := []map[string]any{latest}
				if lostStartAck == "native-chain" {
					latest["rootTurnId"] = "root-turn"
					turns = append([]map[string]any{{"id": "root-turn", "status": "completed", "items": []map[string]string{{"type": "userMessage", "id": "input", "clientId": string(id)}}}}, latest)
				}
				reply(m.ID, map[string]any{"thread": map[string]any{"status": map[string]string{"type": "idle"}, "turns": turns}})
			} else if recoveredNewTurn {
				reply(m.ID, map[string]any{"thread": map[string]any{"status": map[string]string{"type": "active"}, "turns": []map[string]string{{"id": "old-turn", "status": "completed"}, {"id": "new-turn", "status": "inProgress"}}}})
				event("turn/started", map[string]any{"threadId": "native", "turn": map[string]string{"id": "new-turn"}})
				_ = enc.Encode(map[string]any{"id": 78, "method": "item/tool/requestUserInput", "params": map[string]any{"threadId": "native", "turnId": "new-turn", "questions": []map[string]string{{"id": "q", "question": "Continue?"}}}})
			} else if recoveredCancel {
				reply(m.ID, map[string]any{"thread": map[string]any{"status": map[string]string{"type": "active"}, "turns": []map[string]string{{"id": "turn-1", "status": "inProgress"}}}})
			} else if nestedRecovery {
				var params struct {
					ThreadID string `json:"threadId"`
				}
				_ = json.Unmarshal(m.Params, &params)
				var items []map[string]any
				id := "turn-1"
				switch params.ThreadID {
				case "native":
					items = []map[string]any{{"id": "spawn-child", "type": "collabAgentToolCall", "agentsStates": map[string]any{"child": map[string]string{"status": "completed"}}}, {"id": "final", "type": "agentMessage", "phase": "final_answer", "text": `{"status":"completed","summary":"recovered result","evidence":"fixture","retained_background":false}`}}
				case "child":
					id = "child-turn"
					items = []map[string]any{{"id": "spawn-grandchild", "type": "collabAgentToolCall", "agentsStates": map[string]any{"grandchild": map[string]string{"status": "running"}}}}
				case "grandchild":
					id = "grandchild-turn"
				}
				reply(m.ID, map[string]any{"thread": map[string]any{"status": map[string]string{"type": "idle"}, "turns": []map[string]any{{"id": id, "status": "completed", "items": items}}}})
			} else if childFailure {
				var params struct {
					ThreadID     string `json:"threadId"`
					IncludeTurns bool   `json:"includeTurns"`
				}
				_ = json.Unmarshal(m.Params, &params)
				if strings.HasPrefix(params.ThreadID, "child-") && params.IncludeTurns {
					reply(m.ID, map[string]any{"thread": map[string]any{"status": map[string]string{"type": "idle"}, "turns": []map[string]string{{"id": params.ThreadID + "-turn", "status": "failed"}}}})
				} else {
					reply(m.ID, map[string]any{"thread": map[string]any{"status": map[string]string{"type": "idle"}}})
				}
			} else if interruptError != "" {
				status := "inProgress"
				if interruptError == "completed" {
					status = "completed"
				}
				reply(m.ID, map[string]any{"thread": map[string]any{"turns": []map[string]string{{"id": "turn-1", "status": status}}}})
			} else if cancelOnlyRecovery && terminated {
				reply(m.ID, map[string]any{"thread": map[string]any{"status": map[string]string{"type": "idle"}, "turns": []map[string]string{{"id": "turn-1", "status": "interrupted"}}}})
			} else if recovering {
				final := `{"status":"completed","summary":"recovered result","evidence":"fixture","retained_background":false}`
				reply(m.ID, map[string]any{"thread": map[string]any{"status": map[string]string{"type": "active"}, "turns": []map[string]any{{"id": "turn-1", "status": "completed", "items": []map[string]string{{"id": "background", "type": "commandExecution"}, {"id": "final", "type": "agentMessage", "phase": "final_answer", "text": final}}}}}})
			} else {
				reply(m.ID, map[string]any{"thread": map[string]any{"status": map[string]string{"type": "idle"}}})
			}
		case "turn/start":
			if prelaunch != "" {
				var params struct {
					ClientID string              `json:"clientUserMessageId"`
					Input    []map[string]string `json:"input"`
				}
				_ = json.Unmarshal(m.Params, &params)
				if prelaunch == "foreign-active" || prelaunch == "omitted" || params.ClientID != "new-execution" || !strings.Contains(params.Input[0]["text"], "original input") {
					os.Exit(1)
				}
				if _, err := os.Stat(filepath.Join(cwd, "launch-intent")); err != nil {
					os.Exit(1)
				}
				file, err := os.OpenFile(filepath.Join(cwd, "dispatched"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					os.Exit(1)
				}
				_, _ = file.WriteString(params.ClientID)
				_ = file.Close()
				reply(m.ID, map[string]any{"turn": map[string]string{"id": "new-turn", "status": "inProgress"}})
				event("item/completed", map[string]any{"threadId": "native", "turnId": "new-turn", "item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": `{"status":"completed","summary":"launched after recovery","evidence":"fixture","retained_background":false}`}})
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": "new-turn", "status": "completed"}})
				continue
			}
			if usageLimit != "" {
				if turnNo != 0 {
					os.Exit(1)
				}
				turnNo++
				reply(m.ID, map[string]any{"turn": map[string]string{"id": "limited-turn", "status": "inProgress"}})
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": "limited-turn", "status": "failed"}})
				event("thread/goal/updated", map[string]any{"threadId": "native", "goal": map[string]string{"status": "usageLimited"}})
				continue
			}
			if lostStartAck != "" {
				var params struct {
					ClientID string `json:"clientUserMessageId"`
				}
				_ = json.Unmarshal(m.Params, &params)
				file := filepath.Join(cwd, "accepted-input")
				f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "original request was replayed"}})
					continue
				}
				_, _ = f.WriteString(params.ClientID)
				_ = f.Close()
				// The native Turn and its effect were committed before the pipe died.
				os.Exit(0)
			}
			turnNo++
			if nestedRecovery || recoveredNewTurn || cancelOnlyRecovery {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "recovery must not start an original turn"}})
				continue
			}
			if childFailure {
				id := fmt.Sprintf("turn-%d", turnNo)
				child := fmt.Sprintf("child-%d", turnNo)
				if turnNo > 1 && !strings.Contains(string(m.Params), "child-1") {
					_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "missing child reconciliation context"}})
					continue
				}
				reply(m.ID, map[string]any{"turn": map[string]string{"id": id, "status": "inProgress"}})
				event("turn/started", map[string]any{"threadId": "native", "turn": map[string]string{"id": id}})
				event("item/started", map[string]any{"threadId": "native", "turnId": id, "item": map[string]any{"id": "spawn-" + id, "type": "collabAgentToolCall", "agentsStates": map[string]any{child: map[string]string{"status": "running"}}}})
				event("item/completed", map[string]any{"threadId": "native", "turnId": id, "item": map[string]string{"id": "spawn-" + id, "type": "collabAgentToolCall", "status": "completed"}})
				event("item/completed", map[string]any{"threadId": "native", "turnId": id, "item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": `{"status":"completed","summary":"premature parent success","evidence":"fixture","retained_background":false}`}})
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": id, "status": "completed"}})
				// The first failure comes from the live notification. The
				// second is recoverable only by querying the child transcript.
				if turnNo == 1 {
					event("turn/completed", map[string]any{"threadId": child, "turn": map[string]string{"id": child + "-turn", "status": "failed"}})
				}
				continue
			}
			if lateFailure || retainedFailure {
				bg = 0
				id := fmt.Sprintf("turn-%d", turnNo)
				if turnNo > 1 && !strings.Contains(string(m.Params), "background command failed") {
					_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "missing reconciliation context"}})
					continue
				}
				reply(m.ID, map[string]any{"turn": map[string]string{"id": id, "status": "inProgress"}})
				event("turn/started", map[string]any{"threadId": "native", "turn": map[string]string{"id": id}})
				event("item/started", map[string]any{"threadId": "native", "turnId": id, "item": map[string]string{"id": fmt.Sprintf("build-%d", turnNo), "type": "commandExecution", "status": "inProgress"}})
				event("item/completed", map[string]any{"threadId": "native", "turnId": id, "item": map[string]string{"id": fmt.Sprintf("build-%d", turnNo), "type": "commandExecution", "status": "completed"}})
				final := fmt.Sprintf(`{"status":"completed","summary":"premature success","evidence":"fixture","retained_background":%t}`, retainedFailure)
				event("item/completed", map[string]any{"threadId": "native", "turnId": id, "item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": final}})
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": id, "status": "completed"}})
				continue
			}
			if childBackground {
				var params struct {
					CWD string `json:"cwd"`
				}
				_ = json.Unmarshal(m.Params, &params)
				cwd = params.CWD
				reply(m.ID, map[string]any{"turn": map[string]string{"id": "turn-1", "status": "inProgress"}})
				event("turn/started", map[string]any{"threadId": "native", "turn": map[string]string{"id": "turn-1"}})
				event("item/started", map[string]any{"threadId": "native", "turnId": "turn-1", "item": map[string]any{"id": "spawn", "type": "collabAgentToolCall", "agentsStates": map[string]any{"child": map[string]string{"status": "running"}}}})
				event("turn/completed", map[string]any{"threadId": "child", "turn": map[string]string{"id": "child-turn", "status": "completed"}})
				event("item/completed", map[string]any{"threadId": "native", "turnId": "turn-1", "item": map[string]any{"id": "spawn", "type": "collabAgentToolCall", "agentsStates": map[string]any{"child": map[string]string{"status": "completed"}}}})
				event("item/completed", map[string]any{"threadId": "native", "turnId": "turn-1", "item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": `{"status":"completed","summary":"result","evidence":"fixture","retained_background":false}`}})
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": "turn-1", "status": "completed"}})
				continue
			}
			if followup {
				if turnNo > 1 {
					var params struct {
						ClientID string `json:"clientUserMessageId"`
					}
					_ = json.Unmarshal(m.Params, &params)
					if !strings.HasPrefix(params.ClientID, "exec:") || len(params.ClientID) == len("exec:") {
						os.Exit(1)
					}
				}
				id := fmt.Sprintf("turn-%d", turnNo)
				bg = 0
				status := "incomplete"
				if turnNo > 1 {
					status = "completed"
				}
				final := fmt.Sprintf(`{"status":%q,"summary":"result %d","evidence":"fixture","retained_background":false}`, status, turnNo)
				reply(m.ID, map[string]any{"turn": map[string]string{"id": id, "status": "inProgress"}})
				event("turn/started", map[string]any{"threadId": "native", "turn": map[string]string{"id": id}})
				event("item/completed", map[string]any{"threadId": "native", "turnId": id, "item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": final}})
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": id, "status": "completed"}})
				continue
			}
			var params struct {
				CWD string `json:"cwd"`
			}
			_ = json.Unmarshal(m.Params, &params)
			cwd = params.CWD
			reply(m.ID, map[string]any{"turn": map[string]string{"id": "turn-1", "status": "inProgress"}})
			event("turn/started", map[string]any{"threadId": "native", "turn": map[string]string{"id": "turn-1"}})
			event("item/started", map[string]any{"threadId": "native", "turnId": "turn-1", "item": map[string]string{"id": "background", "type": "commandExecution", "status": "inProgress"}})
			_ = enc.Encode(map[string]any{"id": 77, "method": "item/tool/requestUserInput", "params": map[string]any{"threadId": "native", "turnId": "turn-1", "questions": []map[string]string{{"id": "q", "question": "Which path?"}}}})
		case "":
			if recoveredNewTurn && string(m.ID) == "78" && len(m.Result) > 0 {
				event("serverRequest/resolved", map[string]any{"threadId": "native", "requestId": 78})
				event("item/completed", map[string]any{"threadId": "native", "turnId": "new-turn", "item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": `{"status":"completed","summary":"recovered","evidence":"fixture","retained_background":false}`}})
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": "new-turn", "status": "completed"}})
			}
			if string(m.ID) == "77" && len(m.Result) > 0 {
				event("serverRequest/resolved", map[string]any{"threadId": "native", "requestId": 77})
				event("item/completed", map[string]any{"threadId": "native", "turnId": "turn-1", "item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": `{"status":"completed","summary":"result","evidence":"fixture check","retained_background":false}`}})
				if !cancelling {
					event("item/completed", map[string]any{"threadId": "native", "turnId": "turn-1", "item": map[string]string{"id": "background", "type": "commandExecution", "status": "completed"}})
				}
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": "turn-1", "status": "completed"}})
			}
		case "account/rateLimits/read":
			usageReads++
			if usageLimit == "recover" && usageReads == 1 {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32000, "message": "temporary usage read failure"}})
				continue
			}
			allowed := usageLimit == "recover" && usageReads >= 3
			reset := time.Now().Add(-time.Minute).Unix()
			if usageLimit == "future" {
				reset = time.Now().Add(time.Hour).Unix()
			}
			reply(m.ID, map[string]any{"ordinaryUsageAllowed": allowed, "rateLimits": map[string]any{
				"primary":   map[string]any{"usedPercent": 20, "resetsAt": time.Now().Add(time.Minute).Unix()},
				"secondary": map[string]any{"usedPercent": 100, "resetsAt": reset},
			}})
		case "thread/goal/set":
			if usageLimit != "recover" || usageReads < 3 {
				os.Exit(1)
			}
			usageResumed = true
			reply(m.ID, map[string]any{})
			event("turn/started", map[string]any{"threadId": "native", "turn": map[string]string{"id": "resumed-turn"}})
			event("item/completed", map[string]any{"threadId": "native", "turnId": "resumed-turn", "item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": `{"status":"completed","summary":"continued after confirmed reset","evidence":"fixture","retained_background":false}`}})
			event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": "resumed-turn", "status": "completed"}})
		case "thread/goal/get":
			if usageLimit != "" {
				status := "usageLimited"
				if usageResumed {
					status = "completed"
				}
				reply(m.ID, map[string]any{"goal": map[string]string{"status": status}})
			} else if blockedGoal {
				reply(m.ID, map[string]any{"goal": map[string]string{"status": "blocked"}})
			} else {
				reply(m.ID, map[string]any{"goal": nil})
			}
		case "turn/interrupt":
			if prelaunch != "" {
				_ = os.WriteFile(filepath.Join(cwd, "unowned-control"), nil, 0600)
				os.Exit(1)
			}
			if recoveredCancel {
				if !strings.Contains(string(m.Params), "\"turn-1\"") {
					os.Exit(1)
				}
				reply(m.ID, map[string]any{})
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": "turn-1", "status": "interrupted"}})
			} else if interruptError != "" {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32000, "message": "interrupt refused"}})
			} else {
				reply(m.ID, map[string]any{})
			}
		case "thread/goal/clear":
			if prelaunch != "" {
				_ = os.WriteFile(filepath.Join(cwd, "unowned-control"), nil, 0600)
				os.Exit(1)
			}
			reply(m.ID, map[string]any{})
		case "thread/backgroundTerminals/terminate":
			if cancelOnlyRecovery && os.Getenv("STRANDOCK_FAKE_STOP_UNCONFIRMED") == "1" {
				reply(m.ID, map[string]bool{"terminated": false})
				continue
			}
			if childCancel {
				var params struct {
					ThreadID  string `json:"threadId"`
					ProcessID string `json:"processId"`
				}
				_ = json.Unmarshal(m.Params, &params)
				if params.ThreadID != "child" || params.ProcessID != "child-process" {
					reply(m.ID, map[string]bool{"terminated": false})
					continue
				}
				childTerminated = true
				reply(m.ID, map[string]bool{"terminated": true})
				continue
			}
			terminated = true
			event("item/completed", map[string]any{"threadId": "native", "turnId": "turn-1", "item": map[string]string{"id": "background", "type": "commandExecution", "status": "completed"}})
			reply(m.ID, map[string]bool{"terminated": true})
		case "thread/backgroundTerminals/list":
			bg++
			if lostStartAck != "" || usageLimit != "" || prelaunch != "" {
				reply(m.ID, map[string]any{"data": []any{}})
			} else if nestedRecovery {
				var params struct {
					ThreadID string `json:"threadId"`
				}
				_ = json.Unmarshal(m.Params, &params)
				if params.ThreadID == "grandchild" {
					grandchildPolls++
					if grandchildPolls == 1 {
						reply(m.ID, map[string]any{"data": []map[string]string{{"itemId": "nested-bg", "processId": "nested-process"}}})
						continue
					}
					_ = os.WriteFile(filepath.Join(cwd, "nested-confirmed"), []byte("done"), 0600)
				}
				reply(m.ID, map[string]any{"data": []any{}})
			} else if childFailure {
				reply(m.ID, map[string]any{"data": []any{}})
			} else if lateFailure || retainedFailure {
				if bg == 1 {
					event("item/completed", map[string]any{"threadId": "native", "turnId": fmt.Sprintf("turn-%d", turnNo), "item": map[string]any{"id": fmt.Sprintf("build-%d", turnNo), "type": "commandExecution", "status": "failed", "exitCode": 1}})
				}
				if retainedFailure && (turnNo == 1 || bg <= 3) {
					reply(m.ID, map[string]any{"data": []map[string]string{{"itemId": "retained", "processId": "service"}}})
				} else {
					reply(m.ID, map[string]any{"data": []any{}})
				}
			} else if recoveredCancel || recoveredNewTurn {
				reply(m.ID, map[string]any{"data": []any{}})
			} else if childBackground {
				var params struct {
					ThreadID string `json:"threadId"`
				}
				_ = json.Unmarshal(m.Params, &params)
				if params.ThreadID == "child" {
					childPolls++
					if childPolls == 1 || childCancel && !childTerminated {
						reply(m.ID, map[string]any{"data": []map[string]string{{"itemId": "child-bg", "processId": "child-process"}}})
						continue
					}
					_ = os.WriteFile(filepath.Join(cwd, "child-background-confirmed"), []byte("done"), 0600)
				}
				reply(m.ID, map[string]any{"data": []any{}})
			} else if interruptError != "" {
				reply(m.ID, map[string]any{"data": []any{}})
			} else if blockedGoal {
				if bg == 1 {
					reply(m.ID, map[string]any{"data": []map[string]string{{"itemId": "background", "processId": "p"}}})
				} else {
					reply(m.ID, map[string]any{"data": []any{}})
				}
			} else if followup {
				if bg == 1 {
					reply(m.ID, map[string]any{"data": []map[string]string{{"itemId": "background", "processId": "p"}}})
				} else {
					reply(m.ID, map[string]any{"data": []any{}})
				}
			} else if cancelling || recovering {
				if terminated {
					reply(m.ID, map[string]any{"data": []any{}})
				} else {
					reply(m.ID, map[string]any{"data": []map[string]string{{"itemId": "background", "processId": "p"}}})
				}
			} else if bg == 1 {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32000, "message": "temporary initial status failure"}})
			} else if bg == 2 {
				reply(m.ID, map[string]any{"data": []map[string]string{{"itemId": "background", "processId": "p"}}})
			} else if bg == 3 {
				event("item/completed", map[string]any{"threadId": "native", "turnId": "turn-1", "item": map[string]string{"id": "background", "type": "commandExecution", "status": "completed"}})
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32000, "message": "temporary status failure"}})
			} else {
				_ = os.WriteFile(filepath.Join(cwd, "background-confirmed"), []byte("done"), 0600)
				reply(m.ID, map[string]any{"data": []any{}})
			}
		default:
			_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "unknown method"}})
		}
	}
	os.Exit(0)
}
func TestAppServerQuestionAndLateBackgroundCompletion(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	eng := Engine{Binary: exe, Model: "example", Effort: "medium"}
	session, e := eng.Open(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer session.Close()
	events := make(chan string, 100)
	done := make(chan error, 1)
	var mu sync.Mutex
	question := ""
	dir := t.TempDir()
	go func() {
		done <- session.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "execution"}, Prompt: "test", Dir: dir}, func(k, _ string, p any) error {
			if k == "thread.input_required" {
				v := p.(map[string]any)["question"].(protocol.Question)
				mu.Lock()
				question = v.ID
				mu.Unlock()
			}
			events <- k
			return nil
		})
	}()
	background := false
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case e := <-done:
			if e != nil {
				t.Fatal(e)
			}
			if !background {
				t.Fatal("completed before background task was observed")
			}
			if _, err := os.Stat(filepath.Join(dir, "background-confirmed")); err != nil {
				t.Fatal("background termination not verified:", err)
			}
			return
		case kind := <-events:
			switch kind {
			case "thread.input_required":
				mu.Lock()
				id := question
				mu.Unlock()
				if e := session.Control(ctx, protocol.Command{Kind: "answer", Control: protocol.Control{QuestionID: id, Answer: json.RawMessage(`{"answers":{"q":{"answers":["path"]}}}`)}}); e != nil {
					t.Fatal(e)
				}
			case "thread.background_active":
				background = true
			case "thread.execution.completed":
				if !background {
					t.Fatal("turn completion incorrectly completed execution")
				}
			default:
				fmt.Fprintln(os.Stderr, "fixture event", kind)
			}
		}
	}
}

func TestInterruptAfterTurnCompletion(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_CANCEL", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	eng := Engine{Binary: exe, Model: "example", Effort: "medium"}
	s, err := eng.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := make(chan string, 100)
	done := make(chan error, 1)
	dir := t.TempDir()
	go func() {
		done <- s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "exec"}, Prompt: "test", Dir: dir}, func(kind, turn string, data any) error {
			if kind == "thread.input_required" {
				q := data.(map[string]any)["question"].(protocol.Question)
				events <- "question:" + q.ID
			} else {
				events <- kind
			}
			return nil
		})
	}()
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			select {
			case kind := <-events:
				if kind == "thread.execution.interrupted" {
					return
				}
			default:
			}
			t.Fatal("execution ended without interruption event")
		case kind := <-events:
			switch {
			case strings.HasPrefix(kind, "question:"):
				err = s.Control(ctx, protocol.Command{Kind: "answer", Control: protocol.Control{QuestionID: strings.TrimPrefix(kind, "question:"), Answer: json.RawMessage(`{"answers":{"q":{"answers":["path"]}}}`)}})
			case kind == "thread.background_active":
				err = s.Control(ctx, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution"}})
			case kind == "thread.execution.completed":
				t.Fatal("interrupted execution reported completed")
			case kind == "thread.execution.interrupted":
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestBackgroundIntervalsAcrossFollowup(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_FOLLOWUP", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	active, finished, completed := 0, 0, 0
	err = s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "exec"}, Prompt: "test", Dir: t.TempDir()}, func(k, _ string, _ any) error {
		switch k {
		case "thread.background_active":
			active++
		case "thread.background_finished":
			finished++
		case "thread.execution.completed":
			completed++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if active != 2 || finished != 2 || completed != 1 {
		t.Fatalf("intervals: active=%d finished=%d completed=%d", active, finished, completed)
	}
}

func TestRecoveredBackgroundOwnershipCanBeInterrupted(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_RECOVERY", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := make(chan string, 100)
	done := make(chan error, 1)
	dir := t.TempDir()
	go func() {
		done <- s.Run(ctx, provider.Run{Recovery: true, Thread: protocol.Thread{ID: "thread", ExecutionID: "exec", NativeID: "native", TurnID: "turn-1", Model: "example", Effort: "medium"}, Prompt: "test", Dir: dir}, func(k, _ string, _ any) error { events <- k; return nil })
	}()
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			select {
			case k := <-events:
				if k == "thread.execution.interrupted" {
					return
				}
			default:
			}
			t.Fatal("recovered execution did not report interruption")
		case k := <-events:
			if k == "thread.background_active" {
				if err = s.Control(ctx, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution"}}); err != nil {
					t.Fatal(err)
				}
			}
			if k == "thread.execution.completed" {
				t.Fatal("recovered interrupted task reported completion")
			}
			if k == "thread.execution.interrupted" {
				return
			}
		}
	}
}

func TestInterruptFailureRequiresTerminalConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr bool
	}{{"active", true}, {"completed", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STRANDOCK_FAKE_CODEX", "1")
			t.Setenv("STRANDOCK_FAKE_INTERRUPT_ERROR", tc.name)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			raw, err := (Engine{Binary: exe}).Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			s := raw.(*session)
			s.mu.Lock()
			s.nativeID = "native"
			s.turnID = "turn-1"
			s.mu.Unlock()
			err = s.Control(ctx, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution"}})
			if (err != nil) != tc.wantErr {
				t.Fatalf("interrupt error=%v wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestBlockedGoalKeepsBackgroundSupervised(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_GOAL_BLOCKED", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := make(chan string, 100)
	done := make(chan error, 1)
	dir := t.TempDir()
	go func() {
		done <- s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "exec"}, Prompt: "fixture", Dir: dir}, func(k, _ string, v any) error {
			if k == "thread.input_required" {
				q := v.(map[string]any)["question"].(protocol.Question)
				events <- "question:" + q.ID
			} else {
				events <- k
			}
			return nil
		})
	}()
	var active, blocked, finished bool
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			for len(events) > 0 {
				if <-events == "thread.background_finished" {
					finished = true
				}
			}
			if !active || !blocked || !finished {
				t.Fatalf("supervision state active=%v blocked=%v finished=%v", active, blocked, finished)
			}
			return
		case k := <-events:
			if strings.HasPrefix(k, "question:") {
				if err = s.Control(ctx, protocol.Command{Kind: "answer", Control: protocol.Control{QuestionID: strings.TrimPrefix(k, "question:"), Answer: json.RawMessage(`{"answers":{"q":{"answers":["path"]}}}`)}}); err != nil {
					t.Fatal(err)
				}
			}
			if k == "thread.background_active" {
				active = true
			}
			if k == "thread.execution.blocked" {
				if !active {
					t.Fatal("blocked result before background state")
				}
				blocked = true
			}
			if k == "thread.background_finished" {
				finished = true
			}
			if k == "thread.execution.completed" {
				t.Fatal("blocked goal completed")
			}
		}
	}
}

func TestCompletedChildTurnKeepsBackgroundSupervised(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_CHILD_BACKGROUND", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := t.TempDir()
	var active, finished, completed bool
	err = s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "exec"}, Prompt: "fixture", Dir: dir}, func(k, _ string, _ any) error {
		switch k {
		case "thread.background_active":
			active = true
		case "thread.background_finished":
			finished = true
		case "thread.execution.completed":
			completed = true
			if _, err := os.Stat(filepath.Join(dir, "child-background-confirmed")); err != nil {
				return fmt.Errorf("completed before child terminal exited: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !active || !finished || !completed {
		t.Fatalf("child supervision active=%v finished=%v completed=%v", active, finished, completed)
	}
}

func TestExecutionInterruptStopsDescendantBackground(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_CHILD_BACKGROUND", "1")
	t.Setenv("STRANDOCK_FAKE_CHILD_CANCEL", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := t.TempDir()
	events := make(chan string, 50)
	done := make(chan error, 1)
	go func() {
		done <- s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "exec"}, Prompt: "test", Dir: dir}, func(k, _ string, _ any) error { events <- k; return nil })
	}()
	var sent bool
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case k := <-events:
			if k == "thread.background_active" && !sent {
				sent = true
				if err := s.Control(ctx, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution"}}); err != nil {
					t.Fatal(err)
				}
			}
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			if !sent {
				t.Fatal("no child background observed")
			}
			if _, err := os.Stat(filepath.Join(dir, "child-background-confirmed")); err != nil {
				t.Fatal("child terminal exit not confirmed", err)
			}
			return
		}
	}
}

func TestProbeWithoutExperimentalTrustSchema(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := (Engine{Binary: exe}).Probe(ctx)
	if !p.Ready || len(p.Models) == 0 {
		t.Fatalf("stable App Server not ready: %+v", p)
	}
}

func TestLateCommandFailureRequiresReconciliation(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_LATE_FAILURE", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	turns := 0
	failed := false
	err = s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "exec"}, Prompt: "fixture", Dir: t.TempDir()}, func(k, _ string, v any) error {
		if k == "turn.started" {
			turns++
		}
		if k == "thread.execution.completed" {
			return fmt.Errorf("failed command reported as success")
		}
		if k == "thread.execution.failed" {
			failed = true
			if !strings.Contains(v.(map[string]string)["reason"], "exit 1") {
				return fmt.Errorf("failure details absent: %v", v)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !failed || turns != 2 {
		t.Fatalf("reconciliation failed: turns=%d failed=%v", turns, failed)
	}
}

func TestLateChildTurnFailuresRequireReconciliation(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_CHILD_FAILURE", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	turns := 0
	failed := false
	err = s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "exec"}, Prompt: "fixture", Dir: t.TempDir()}, func(k, _ string, v any) error {
		if k == "turn.started" {
			turns++
		}
		if k == "thread.execution.completed" {
			return fmt.Errorf("failed child reported as parent success")
		}
		if k == "thread.execution.failed" {
			failed = true
			if !strings.Contains(v.(map[string]string)["reason"], "child-2") {
				return fmt.Errorf("missing child failure details: %v", v)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !failed || turns != 2 {
		t.Fatalf("child reconciliation: turns=%d failed=%v", turns, failed)
	}
}

func TestRecoveredChildHistoryRestoresGrandchildSupervision(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_NESTED_RECOVERY", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := t.TempDir()
	completed := false
	err = s.Run(ctx, provider.Run{Recovery: true, Thread: protocol.Thread{ID: "thread", ExecutionID: "exec", NativeID: "native", TurnID: "turn-1", Model: "example", Effort: "medium"}, Prompt: "original", Dir: dir}, func(k, _ string, _ any) error {
		if k == "thread.execution.completed" {
			completed = true
			if _, err := os.Stat(filepath.Join(dir, "nested-confirmed")); err != nil {
				return fmt.Errorf("grandchild termination unverified: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !completed {
		t.Fatal("recovered parent never completed")
	}
}

func TestRetainedServiceDoesNotMaskRequiredFailure(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_RETAINED_FAILURE", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	turns := 0
	failed, backgroundFinished := false, false
	err = s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "exec"}, Prompt: "fixture", Dir: t.TempDir()}, func(k, _ string, v any) error {
		switch k {
		case "turn.started":
			turns++
		case "thread.execution.completed":
			return errors.New("failed required work reported as success")
		case "thread.execution.failed":
			failed = true
			if backgroundFinished || !strings.Contains(v.(map[string]string)["reason"], "exit 1") {
				return fmt.Errorf("failure not reported while retained service running: %v", v)
			}
		case "thread.background_finished":
			if !failed {
				return errors.New("retained service stopped before failure reported")
			}
			backgroundFinished = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !failed || !backgroundFinished || turns != 2 {
		t.Fatalf("turns=%d failed=%v backgroundFinished=%v", turns, failed, backgroundFinished)
	}
}

func TestAcceptedInterruptBeforeRecoveredTurnIsApplied(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_RECOVERED_CANCEL", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	interrupted := false
	err = s.Run(ctx, provider.Run{Recovery: true, Thread: protocol.Thread{ID: "thread", ExecutionID: "exec", NativeID: "native", TurnID: "turn-1", Model: "example", Effort: "medium"}, Prompt: "fixture", Dir: t.TempDir()}, func(k, _ string, _ any) error {
		switch k {
		case "thread.execution.started":
			// The native ID is set, but thread/read has not returned the active turn yet.
			return s.Control(ctx, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution"}})
		case "thread.execution.interrupted":
			interrupted = true
		case "thread.execution.completed":
			return errors.New("cancelled execution completed")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !interrupted {
		t.Fatal("accepted cancellation was not applied to recovered turn")
	}
}

func TestRecoveredNewNativeTurnIsAnnouncedBeforeQuestion(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_RECOVERED_NEW_TURN", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	turns := 0
	answered, completed := false, false
	err = s.Run(ctx, provider.Run{Recovery: true, Thread: protocol.Thread{ID: "thread", ExecutionID: "exec", NativeID: "native", TurnID: "old-turn", Model: "example", Effort: "medium"}, Prompt: "fixture", Dir: t.TempDir()}, func(k, turn string, v any) error {
		switch k {
		case "turn.started":
			if turn != "new-turn" {
				return fmt.Errorf("wrong recovered turn %s", turn)
			}
			turns++
		case "thread.input_required":
			if turns != 1 || turn != "new-turn" {
				return fmt.Errorf("question preceded durable recovered turn: %d %s", turns, turn)
			}
			q := v.(map[string]any)["question"].(protocol.Question)
			if err := s.Control(ctx, protocol.Command{Kind: "answer", Control: protocol.Control{TurnID: turn, QuestionID: q.ID, Answer: json.RawMessage(`{"answers":{"q":{"answers":["yes"]}}}`)}}); err != nil {
				return err
			}
			answered = true
		case "thread.execution.completed":
			if !answered || turn != "new-turn" {
				return errors.New("recovered result used wrong identity")
			}
			completed = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !answered || !completed || turns != 1 {
		t.Fatalf("recovery did not expose exact turn: starts=%d answered=%v completed=%v", turns, answered, completed)
	}
}

func TestRecoveredCancellationStopsNativeBackgroundWithoutStartingTurn(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			t.Setenv("STRANDOCK_FAKE_CODEX", "1")
			t.Setenv("STRANDOCK_FAKE_CANCEL_ONLY_RECOVERY", "1")
			if fail {
				t.Setenv("STRANDOCK_FAKE_STOP_UNCONFIRMED", "1")
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			finished, interrupted := false, false
			err = s.Run(ctx, provider.Run{Recovery: true, CancelOnly: true, Thread: protocol.Thread{ID: "thread", ExecutionID: "exec", NativeID: "native", TurnID: "turn-1", Model: "example", Effort: "medium"}, Prompt: "must not run", Dir: t.TempDir()}, func(k, _ string, _ any) error {
				switch k {
				case "thread.execution.completed":
					return errors.New("cancel-only recovery continued original work")
				case "thread.background_finished":
					finished = true
				case "thread.execution.interrupted":
					if !finished {
						return errors.New("interrupted before confirming native background")
					}
					interrupted = true
				}
				return nil
			})
			if fail {
				if !errors.Is(err, provider.ErrCancellationUnconfirmed) || finished || interrupted {
					t.Fatalf("unconfirmed termination treated as success: %v", err)
				}
			} else if err != nil || !finished || !interrupted {
				t.Fatalf("native cancellation was not verified: %v", err)
			}
		})
	}
}

func TestExecutionStopChecksNativeTurnBeforeDurableAcceptance(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_RECOVERED_NEW_TURN", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opened, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	s := opened.(*session)
	s.mu.Lock()
	s.nativeID, s.turnID = "native", "old-turn"
	s.mu.Unlock()
	accepted := false
	err = s.InterruptExecution(ctx, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution", TurnID: "old-turn"}}, func() error { accepted = true; return nil })
	if !errors.Is(err, provider.ErrTurnChanged) || accepted || s.wasCancelled() {
		t.Fatalf("native precondition rejected but stop accepted: %v %v", err, accepted)
	}
}

func TestRecoveredConditionalStopDoesNotStopDifferentNativeTurn(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_RECOVERED_NEW_TURN", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	accepted := false
	err = s.Run(ctx, provider.Run{Recovery: true, CancelOnly: true, CancelTurnID: "old-turn", AcceptCancellation: func() error { accepted = true; return nil }, Thread: protocol.Thread{ID: "thread", ExecutionID: "exec", NativeID: "native", TurnID: "old-turn", Model: "example", Effort: "medium"}, Dir: t.TempDir()}, func(k, _ string, _ any) error {
		if k == "thread.execution.interrupted" || k == "thread.background_finished" {
			t.Fatal("recovered stop interrupted different turn")
		}
		return nil
	})
	if !errors.Is(err, provider.ErrTurnChanged) || accepted {
		t.Fatalf("unexpected recovered stop: %v accepted=%v", err, accepted)
	}
}

func TestRejectedConditionalStopObservesExistingNewTurnWithoutReopen(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_RECOVERED_NEW_TURN", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rejected, completed := false, false
	err = s.Run(ctx, provider.Run{Recovery: true, CancelOnly: true, CancelTurnID: "old-turn", AcceptCancellation: func() error { t.Fatal("stale stop accepted"); return nil }, RejectCancellation: func() (string, error) { rejected = true; return "original prompt", nil }, Thread: protocol.Thread{ID: "thread", ExecutionID: "exec", NativeID: "native", TurnID: "old-turn", Model: "example", Effort: "medium"}, Dir: t.TempDir()}, func(k, turn string, v any) error {
		switch k {
		case "thread.input_required":
			if !rejected || turn != "new-turn" {
				return errors.New("stale stop did not yield to recovered turn")
			}
			q := v.(map[string]any)["question"].(protocol.Question)
			return s.Control(ctx, protocol.Command{Kind: "answer", Control: protocol.Control{TurnID: turn, QuestionID: q.ID, Answer: json.RawMessage(`{"answers":{"q":{"answers":["yes"]}}}`)}})
		case "thread.execution.completed":
			completed = true
		case "thread.execution.interrupted":
			return errors.New("new turn interrupted")
		}
		return nil
	})
	if err != nil || !rejected || !completed {
		t.Fatalf("could not observe recovered turn after rejected stop: %v %v %v", err, rejected, completed)
	}
}

func TestRecoverCompletedTurnAfterLostStartResponse(t *testing.T) {
	for _, mode := range []string{"completed", "interrupted", "continuation", "native-chain", "unattributed"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("STRANDOCK_FAKE_CODEX", "1")
			t.Setenv("STRANDOCK_FAKE_LOST_START_ACK", mode)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			eng := Engine{Binary: exe, Model: "example", Effort: "medium"}
			run := provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "this-execution", Model: "example", Effort: "medium"}, Prompt: "commit once", Dir: t.TempDir()}
			first, err := eng.Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			err = first.Run(ctx, run, func(kind, turn string, payload any) error {
				if kind == "thread.execution.started" {
					run.Thread.NativeID = payload.(map[string]string)["native_id"]
				}
				if kind == "turn.started" {
					t.Error("start response unexpectedly delivered")
				}
				return nil
			})
			_ = first.Close()
			if !errors.Is(err, provider.ErrSessionLost) || run.Thread.NativeID == "" {
				t.Fatalf("missing lost-reply failure: %v", err)
			}
			run.Recovery = true
			second, err := eng.Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer second.Close()
			var terminal string
			var startSeen bool
			err = second.Run(ctx, run, func(kind, turn string, payload any) error {
				switch kind {
				case "turn.started":
					if turn != "unknown-to-worker" {
						return fmt.Errorf("incorrect recovered turn %q", turn)
					}
					startSeen = true
				case "thread.execution.completed", "thread.execution.interrupted":
					if !startSeen || turn != "unknown-to-worker" {
						return errors.New("result preceded durable recovered turn")
					}
					terminal = kind
					if kind == "thread.execution.completed" && !strings.Contains(payload.(map[string]string)["result"], "committed once") {
						return errors.New("lost actual result")
					}
				}
				return nil
			})
			if mode == "unattributed" {
				if err == nil || !strings.Contains(err.Error(), "could not be attributed safely") || terminal != "" {
					t.Fatalf("ambiguous previous execution was reused: %v, %s", err, terminal)
				}
			} else {
				expected := "thread.execution.completed"
				if mode == "interrupted" {
					expected = "thread.execution.interrupted"
				}
				if err != nil || terminal != expected {
					t.Fatalf("recovery failed: %v, %s", err, terminal)
				}
			}
			if b, err := os.ReadFile(filepath.Join(run.Dir, "accepted-input")); err != nil || string(b) != run.Thread.ExecutionID {
				t.Fatalf("committed input changed: %q, %v", b, err)
			}
		})
	}
}

func TestUsageLimitedGoalResumesOnlyAfterProviderConfirms(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_USAGE_LIMIT", "recover")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waits := 0
	completed := false
	err = s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "execution"}, Dir: t.TempDir(), Prompt: "finish"}, func(kind, turn string, p any) error {
		switch kind {
		case "thread.execution.retry_wait":
			waits++
		case "thread.execution.blocked", "thread.execution.failed":
			return errors.New("transient quota check ended the request")
		case "thread.execution.completed":
			completed = turn == "resumed-turn" && strings.Contains(p.(map[string]string)["result"], "confirmed reset")
		}
		return nil
	})
	if err != nil || !completed || waits != 2 {
		t.Fatalf("usage recovery: %v, completed=%v waits=%d", err, completed, waits)
	}
}

func TestUsageLimitedGoalUsesExhaustedSecondaryWindow(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_USAGE_LIMIT", "future")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	observed := false
	err = s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "execution"}, Dir: t.TempDir(), Prompt: "finish"}, func(kind, turn string, p any) error {
		if kind != "thread.execution.retry_wait" {
			return nil
		}
		reset, err := time.Parse(time.RFC3339, p.(map[string]string)["reset_at"])
		if err != nil || time.Until(reset) < 50*time.Minute {
			return fmt.Errorf("wrong exhausted window: %s %v", reset, err)
		}
		observed = true
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || !observed {
		t.Fatalf("secondary quota wait: %v observed=%v", err, observed)
	}
}

func TestRecoverProvenPrelaunchWithoutReplayingPreviousWork(t *testing.T) {
	cases := []struct {
		name, mode, previous                 string
		marker, stop, cancelOnly, wantLaunch bool
	}{
		{name: "explicit-empty-legacy", mode: "empty", wantLaunch: true},
		{name: "previous-before-dispatch", mode: "previous", previous: "previous-turn", marker: true, wantLaunch: true},
		{name: "previous-dispatch-uncertain", mode: "previous", previous: "previous-turn"},
		{name: "omitted-history", mode: "omitted"},
		{name: "unowned-active", mode: "foreign-active", previous: "previous-turn"},
		{name: "unowned-active-stop", mode: "foreign-active", previous: "previous-turn", cancelOnly: true},
		{name: "cancel-before-dispatch", mode: "previous", previous: "previous-turn", marker: true, stop: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STRANDOCK_FAKE_CODEX", "1")
			t.Setenv("STRANDOCK_FAKE_PRELAUNCH", tc.mode)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			dir := t.TempDir()
			launched := 0
			completed, interrupted := false, false
			run := provider.Run{Recovery: true, CancelOnly: tc.cancelOnly, LaunchNotAttempted: tc.marker, PreviousTurnID: tc.previous, Thread: protocol.Thread{ID: "thread", ExecutionID: "new-execution", NativeID: "native", Model: "example", Effort: "medium"}, Prompt: "original input", Dir: dir, BeforeLaunch: func() error {
				launched++
				return os.WriteFile(filepath.Join(dir, "launch-intent"), []byte("persisted"), 0600)
			}}
			err = s.Run(ctx, run, func(kind, turn string, p any) error {
				if kind == "thread.execution.started" && tc.stop {
					return s.InterruptExecution(ctx, protocol.Command{Kind: "interrupt", Control: protocol.Control{Scope: "execution"}}, func() error { return nil })
				}
				if kind == "thread.execution.completed" {
					completed = turn == "new-turn"
				}
				if kind == "thread.execution.interrupted" {
					interrupted = true
				}
				return nil
			})
			if tc.wantLaunch {
				if err != nil || !completed || launched != 1 {
					t.Fatalf("safe prelaunch recovery failed: %v completed=%v launches=%d", err, completed, launched)
				}
			} else if tc.stop {
				if err != nil || !interrupted || launched != 0 {
					t.Fatalf("prelaunch cancellation failed: %v interrupted=%v launches=%d", err, interrupted, launched)
				}
			} else if err == nil || completed || interrupted || launched != 0 {
				t.Fatalf("ambiguous work accepted: %v completed=%v interrupted=%v launches=%d", err, completed, interrupted, launched)
			}
			if tc.wantLaunch {
				if b, e := os.ReadFile(filepath.Join(dir, "dispatched")); e != nil || string(b) != "new-execution" {
					t.Fatalf("wrong native dispatch: %q %v", b, e)
				}
			} else if _, e := os.Stat(filepath.Join(dir, "dispatched")); !errors.Is(e, os.ErrNotExist) {
				t.Fatalf("unexpected native dispatch: %v", e)
			}
			if _, e := os.Stat(filepath.Join(dir, "unowned-control")); !errors.Is(e, os.ErrNotExist) {
				t.Fatalf("unowned native control: %v", e)
			}
		})
	}
}

func TestResumeCannotInjectNewExecutionIntoForeignActiveTurn(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_PRELAUNCH", "foreign-active")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	attempted := false
	err = s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "new-execution", NativeID: "native", Model: "example", Effort: "medium"}, Prompt: "original input", Dir: t.TempDir(), BeforeLaunch: func() error { attempted = true; return nil }}, func(string, string, any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "already has an active Turn") || attempted {
		t.Fatalf("foreign native Turn accepted new execution: %v attempted=%v", err, attempted)
	}
}

// Both readiness and the runtime session must launch with the same private
// state location, without changing the environment of the worker itself.
func TestPrivateCodexHome(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	parent := filepath.Join(t.TempDir(), "ordinary")
	private := filepath.Join(t.TempDir(), "private")
	t.Setenv("CODEX_HOME", parent)
	t.Setenv("CODEX_SQLITE_HOME", parent)
	t.Setenv("STRANDOCK_FAKE_EXPECT_CODEX_HOME", private)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	e := Engine{Binary: binary, Home: private, Model: "example", Effort: "medium"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if p := e.Probe(ctx); !p.Ready {
		t.Fatalf("private probe failed: %s", p.Reason)
	}
	session, err := e.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = session.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(private); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("CODEX_HOME") != parent || os.Getenv("CODEX_SQLITE_HOME") != parent {
		t.Fatal("worker environment changed")
	}
	t.Setenv("STRANDOCK_FAKE_EXPECT_CODEX_HOME", parent)
	e.Home = ""
	if p := e.Probe(ctx); !p.Ready {
		t.Fatalf("inherited probe failed: %s", p.Reason)
	}
}

func TestPermissionPresetAtStartAndResume(t *testing.T) {
	for _, tc := range []struct {
		name, native, preset, fixture string
		expectLaunch                  bool
	}{
		{"native-default", "", "", "", true},
		{"managed-start", "", protocol.CodexPermissionsApproveForMe, "applied", true},
		{"managed-resume", "native", protocol.CodexPermissionsApproveForMe, "applied", true},
		{"ignored-start", "", protocol.CodexPermissionsApproveForMe, "ignored", false},
		{"ignored-resume", "native", protocol.CodexPermissionsApproveForMe, "ignored", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STRANDOCK_FAKE_CODEX", "1")
			t.Setenv("STRANDOCK_FAKE_PERMISSION_PRESET", tc.fixture)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			s, err := (Engine{Binary: exe, Model: "example", Effort: "medium"}).Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			launch := errors.New("fixture stops before native turn")
			attempted := false
			err = s.Run(ctx, provider.Run{Thread: protocol.Thread{ID: "thread", ExecutionID: "execution", NativeID: tc.native, Model: "example", Effort: "medium", CodexPermissions: tc.preset}, Prompt: "test", Dir: t.TempDir(), BeforeLaunch: func() error { attempted = true; return launch }}, func(string, string, any) error { return nil })
			if tc.expectLaunch {
				if !attempted || !errors.Is(err, launch) {
					t.Fatalf("preset did not reach native turn boundary: %v", err)
				}
			} else if attempted || err == nil || !strings.Contains(err.Error(), "did not apply") {
				t.Fatalf("unapplied preset launched turn: %v attempted=%v", err, attempted)
			}
		})
	}
}

func TestPrepareWindowsSandboxUsesNativeDefaultOnlyWhenMissing(t *testing.T) {
	for _, tc := range []struct {
		backend     string
		wantDefault bool
	}{
		{"", true}, {"unelevated", false}, {"elevated", false}, {"mxc", false}, {"legacy", false}, {"legacy-unelevated", false},
	} {
		name := tc.backend
		if name == "" {
			name = "unset"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("STRANDOCK_FAKE_CODEX", "1")
			t.Setenv("STRANDOCK_FAKE_WINDOWS_BACKEND", tc.backend)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			native, err := (Engine{Binary: exe}).Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer native.Close()
			overrides := map[string]any{"model_reasoning_effort": "medium"}
			if err := native.(*session).prepareWindowsSandbox(ctx, t.TempDir(), overrides); err != nil {
				t.Fatal(err)
			}
			v, exists := overrides["windows.sandbox"]
			if exists != tc.wantDefault || (exists && v != "unelevated") || overrides["model_reasoning_effort"] != "medium" {
				t.Fatalf("unexpected override: %v", overrides)
			}
		})
	}
}
