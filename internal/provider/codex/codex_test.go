package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
	enc := json.NewEncoder(os.Stdout)
	scan := bufio.NewScanner(os.Stdin)
	bg := 0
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
				Model  string            `json:"model"`
				Config map[string]string `json:"config"`
			}
			_ = json.Unmarshal(m.Params, &params)
			if params.Model != "example" || params.Config["model_reasoning_effort"] != "medium" {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "configured model/effort missing"}})
				continue
			}
			reply(m.ID, map[string]any{"thread": map[string]string{"id": "native"}, "model": "example", "reasoningEffort": "medium"})
		case "turn/start":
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
			if string(m.ID) == "77" && len(m.Result) > 0 {
				event("serverRequest/resolved", map[string]any{"threadId": "native", "requestId": 77})
				event("item/completed", map[string]any{"threadId": "native", "turnId": "turn-1", "item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": `{"status":"completed","summary":"result","evidence":"fixture check","retained_background":false}`}})
				event("turn/completed", map[string]any{"threadId": "native", "turn": map[string]string{"id": "turn-1", "status": "completed"}})
			}
		case "thread/goal/get":
			reply(m.ID, map[string]any{"goal": nil})
		case "thread/backgroundTerminals/list":
			bg++
			if bg == 1 {
				reply(m.ID, map[string]any{"data": []map[string]string{{"itemId": "background", "processId": "p"}}})
			} else if bg == 2 {
				// Native item completes, but a failed status call cannot prove the background ended.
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
