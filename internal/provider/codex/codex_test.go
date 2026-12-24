package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		var dir string
		for i, arg := range os.Args {
			if arg == "--out" && i+1 < len(os.Args) {
				dir = os.Args[i+1]
			}
		}
		if dir == "" {
			os.Exit(1)
		}
		_ = os.MkdirAll(filepath.Join(dir, "v2"), 0700)
		params := `{"properties":{"disableImplicitProjectTrust":{"type":"boolean"}}}`
		if os.Getenv("STRANDOCK_FAKE_NO_TRUST_GUARD") == "1" {
			params = `{"properties":{}}`
		}
		_ = os.WriteFile(filepath.Join(dir, "v2", "ThreadStartParams.json"), []byte(params), 0600)
		_ = os.WriteFile(filepath.Join(dir, "ClientRequest.json"), []byte(`{"definitions":{"ThreadStartParams":`+params+`},"oneOf":[{"properties":{"method":{"enum":["thread/start"]},"params":{"$ref":"#/definitions/ThreadStartParams"}}}]}`), 0600)
		os.Exit(0)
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
			reply(m.ID, map[string]string{"userAgent": "fake"})
		case "initialized":
		case "model/list":
			reply(m.ID, map[string]any{"data": []map[string]any{{"id": "example", "model": "example", "displayName": "Example", "isDefault": true, "defaultReasoningEffort": "medium", "supportedReasoningEfforts": []map[string]string{{"reasoningEffort": "medium"}}}}})
		case "account/read":
			reply(m.ID, map[string]any{"account": map[string]string{"type": "chatgpt"}})
		case "thread/start", "thread/resume":
			var params struct {
				Model                       string         `json:"model"`
				CWD                         string         `json:"cwd"`
				DisableImplicitProjectTrust bool           `json:"disableImplicitProjectTrust"`
				Config                      map[string]any `json:"config"`
			}
			_ = json.Unmarshal(m.Params, &params)
			projects, _ := params.Config["projects"].(map[string]any)
			project, _ := projects[params.CWD].(map[string]any)
			if project["trust_level"] != "untrusted" || (m.Method == "thread/start") != params.DisableImplicitProjectTrust {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "unsafe workspace trust"}})
				continue
			}
			if params.Model != "example" || params.Config["model_reasoning_effort"] != "medium" {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "configured model/effort missing"}})
				continue
			}
			if nestedRecovery {
				cwd = params.CWD
			}
			reply(m.ID, map[string]any{"thread": map[string]string{"id": "native"}, "model": "example", "reasoningEffort": "medium"})
		case "thread/read":
			if recoveredNewTurn {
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
		case "thread/goal/get":
			if blockedGoal {
				reply(m.ID, map[string]any{"goal": map[string]string{"status": "blocked"}})
			} else {
				reply(m.ID, map[string]any{"goal": nil})
			}
		case "turn/interrupt":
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
			if nestedRecovery {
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
			if k == "thread.approval_required" {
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
			case "thread.approval_required":
				mu.Lock()
				id := question
				mu.Unlock()
				if e := session.Control(ctx, protocol.Command{Kind: "approve", Control: protocol.Control{QuestionID: id, Answer: json.RawMessage(`{"answers":{"q":{"answers":["path"]}}}`)}}); e != nil {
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
			if kind == "thread.approval_required" {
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
				err = s.Control(ctx, protocol.Command{Kind: "approve", Control: protocol.Control{QuestionID: strings.TrimPrefix(kind, "question:"), Answer: json.RawMessage(`{"answers":{"q":{"answers":["path"]}}}`)}})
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
			if k == "thread.approval_required" {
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
				if err = s.Control(ctx, protocol.Command{Kind: "approve", Control: protocol.Control{QuestionID: strings.TrimPrefix(k, "question:"), Answer: json.RawMessage(`{"answers":{"q":{"answers":["path"]}}}`)}}); err != nil {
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

func TestTrustGuardRequiredBeforeOpeningNativeProcess(t *testing.T) {
	t.Setenv("STRANDOCK_FAKE_CODEX", "1")
	t.Setenv("STRANDOCK_FAKE_NO_TRUST_GUARD", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s, err := (Engine{Binary: exe}).Open(context.Background())
	if s != nil {
		s.Close()
		t.Fatal("unsupported App Server was opened")
	}
	if !errors.Is(err, errTrustGuard) {
		t.Fatalf("unexpected error: %v", err)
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
		case "thread.approval_required":
			if turns != 1 || turn != "new-turn" {
				return fmt.Errorf("question preceded durable recovered turn: %d %s", turns, turn)
			}
			q := v.(map[string]any)["question"].(protocol.Question)
			if err := s.Control(ctx, protocol.Command{Kind: "approve", Control: protocol.Control{TurnID: turn, QuestionID: q.ID, Answer: json.RawMessage(`{"answers":{"q":{"answers":["yes"]}}}`)}}); err != nil {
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
		case "thread.approval_required":
			if !rejected || turn != "new-turn" {
				return errors.New("stale stop did not yield to recovered turn")
			}
			q := v.(map[string]any)["question"].(protocol.Question)
			return s.Control(ctx, protocol.Command{Kind: "approve", Control: protocol.Control{TurnID: turn, QuestionID: q.ID, Answer: json.RawMessage(`{"answers":{"q":{"answers":["yes"]}}}`)}})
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
