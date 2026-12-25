// Native response constraints follow the official Codex app-server generated
// JSON schemas (the schemas directory). Additional rules bind input answers and
// provider-offered approval decisions to the exact pending request.
package protocol

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
)

//go:embed schemas/*.json
var responseSchemas embed.FS

var responseFiles = map[string]string{
	"item/tool/requestUserInput":            "ToolRequestUserInputResponse",
	"tool/requestUserInput":                 "ToolRequestUserInputResponse",
	"item/commandExecution/requestApproval": "CommandExecutionRequestApprovalResponse",
	"item/fileChange/requestApproval":       "FileChangeRequestApprovalResponse",
	"item/permissions/requestApproval":      "PermissionsRequestApprovalResponse",
	"mcpServer/elicitation/request":         "McpServerElicitationRequestResponse",
}
var compiledSchemas sync.Map

// NativeRequestMethod recognizes the supported Codex request contracts.
func NativeRequestMethod(method string) bool {
	_, ok := responseFiles[method]
	return ok
}

// OperatorQuestionMethod keeps actual permission grants, external elicitation
// and secret inputs operator-only. Ordinary provider questions can be answered
// by the authorized requesting client.
func OperatorQuestionMethod(method string, params json.RawMessage) bool {
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval", "mcpServer/elicitation/request":
		return true
	case "item/tool/requestUserInput", "tool/requestUserInput":
		var request struct {
			Questions []struct {
				IsSecret bool `json:"isSecret"`
			} `json:"questions"`
		}
		if json.Unmarshal(params, &request) != nil {
			return true
		}
		for _, question := range request.Questions {
			if question.IsSecret {
				return true
			}
		}
	}
	return false
}

// An offered native approval decision can be relayed exactly, including a
// session-scoped grant or a provider-proposed policy amendment.
func validateApprovalDecision(params, decision json.RawMessage) error {
	var request struct {
		AvailableDecisions *[]json.RawMessage `json:"availableDecisions"`
	}
	var selected any
	if json.Unmarshal(decision, &selected) != nil {
		return errors.New("invalid approval decision")
	}
	if json.Unmarshal(params, &request) == nil && request.AvailableDecisions != nil {
		for _, item := range *request.AvailableDecisions {
			var offered any
			if json.Unmarshal(item, &offered) == nil && reflect.DeepEqual(offered, selected) {
				return nil
			}
		}
		return errors.New("approval decision was not offered by the provider")
	}
	if _, ok := selected.(string); !ok {
		return errors.New("policy amendment must be offered by the provider")
	}
	return nil
}

func ValidateQuestionResponse(method string, params, answer json.RawMessage) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(answer, &obj); err != nil || obj == nil {
		return errors.New("answer must be a JSON object")
	}
	file, known := responseFiles[method]
	if !known {
		return nil
	} // Other providers validate their own documented payloads.
	var validator *jsonschema.Resolved
	if v, ok := compiledSchemas.Load(file); ok {
		validator = v.(*jsonschema.Resolved)
	} else {
		data, err := responseSchemas.ReadFile("schemas/" + file + ".json")
		if err != nil {
			return err
		}
		var schema jsonschema.Schema
		if err = json.Unmarshal(data, &schema); err != nil {
			return err
		}
		validator, err = schema.Resolve(nil)
		if err != nil {
			return err
		}
		compiledSchemas.Store(file, validator)
	}
	var value any
	if err := json.Unmarshal(answer, &value); err != nil {
		return err
	}
	if err := validator.Validate(value); err != nil {
		return fmt.Errorf("invalid native response: %w", err)
	}
	switch method {
	case "item/tool/requestUserInput", "tool/requestUserInput":
		if len(obj) != 1 {
			return errors.New("unexpected input response fields")
		}
		var request struct {
			Questions []struct {
				ID string `json:"id"`
			} `json:"questions"`
		}
		var response struct {
			Answers map[string]map[string]json.RawMessage `json:"answers"`
		}
		if json.Unmarshal(params, &request) != nil || json.Unmarshal(answer, &response) != nil || len(request.Questions) == 0 || len(response.Answers) != len(request.Questions) {
			return errors.New("answers must match the requested question IDs")
		}
		for _, q := range request.Questions {
			a, ok := response.Answers[q.ID]
			if q.ID == "" || !ok || len(a) != 1 || a["answers"] == nil {
				return errors.New("answers must match the requested question IDs")
			}
		}
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		if len(obj) != 1 {
			return errors.New("unexpected approval response fields")
		}
		return validateApprovalDecision(params, obj["decision"])
	case "item/permissions/requestApproval":
		for key := range obj {
			if key != "permissions" && key != "scope" && key != "strictAutoReview" {
				return errors.New("unexpected permission response field")
			}
		}
	case "mcpServer/elicitation/request":
		for key := range obj {
			if key != "action" && key != "content" && key != "_meta" {
				return errors.New("unexpected elicitation response field")
			}
		}
	}
	return nil
}

const (
	MaxPendingQuestions     = 16
	MaxQuestionBytes        = 64 << 10
	MaxPendingQuestionBytes = 256 << 10
)

// NormalizeQuestionEvent binds a pending request to the authoritative event
// identities before either the Worker or Server validates its size. Provider
// text must not supply an execution identity, approval classification, or URL.
func NormalizeQuestionEvent(event *Event) (Question, error) {
	var payload struct {
		Question *Question `json:"question"`
	}
	if event.Type != "thread.input_required" && event.Type != "thread.approval_required" {
		return Question{}, errors.New("not a provider question event")
	}
	if len(event.Data) > MaxQuestionBytes+1024 || json.Unmarshal(event.Data, &payload) != nil || payload.Question == nil {
		return Question{}, errors.New("invalid provider question event")
	}
	q := *payload.Question
	q.ExecutionID = event.ExecutionID
	q.TurnID = event.TurnID
	q.ReviewURL = ""
	q.Kind = "question"
	if event.Type == "thread.approval_required" || OperatorQuestionMethod(q.Method, q.Params) {
		q.Kind = "approval"
		event.Type = "thread.approval_required"
	}
	if _, err := AddPendingQuestion(nil, q); err != nil {
		return Question{}, err
	}
	payload.Question = &q
	encoded, err := json.Marshal(payload)
	if err != nil {
		return Question{}, err
	}
	event.Data = encoded
	return q, nil
}

// AddPendingQuestion bounds the materialized pending-request set (server and Worker).
func AddPendingQuestion(existing []Question, q Question) ([]Question, error) {
	if q.ID == "" || len(q.ID) > 128 || len(q.Method) > 256 || !json.Valid(q.Params) {
		return nil, errors.New("invalid provider question")
	}
	encoded, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	if len(encoded) > MaxQuestionBytes {
		return nil, errors.New("provider question exceeds size limit")
	}
	total := len(encoded)
	for _, prior := range existing {
		if prior.ID == q.ID {
			return existing, nil
		}
		b, err := json.Marshal(prior)
		if err != nil {
			return nil, err
		}
		total += len(b)
	}
	if len(existing) >= MaxPendingQuestions || total > MaxPendingQuestionBytes {
		return nil, errors.New("pending question limit reached")
	}
	return append(existing, q), nil
}

// QuestionResponseTemplate avoids presenting an incompatible command decision
// in the operator UI for native input and elicitation requests.
func QuestionResponseTemplate(method string, params json.RawMessage) (string, string) {
	switch method {
	case "item/tool/requestUserInput", "tool/requestUserInput":
		var req struct {
			Questions []struct {
				ID string `json:"id"`
			} `json:"questions"`
		}
		_ = json.Unmarshal(params, &req)
		answers := map[string]map[string][]string{}
		for _, q := range req.Questions {
			answers[q.ID] = map[string][]string{"answers": {"your answer"}}
		}
		b, _ := json.Marshal(map[string]any{"answers": answers})
		return "", string(b)
	case "AskUserQuestion":
		var req struct {
			Questions []struct {
				Question string `json:"question"`
			} `json:"questions"`
		}
		_ = json.Unmarshal(params, &req)
		answers := map[string]string{}
		for _, q := range req.Questions {
			answers[q.Question] = "your answer"
		}
		b, _ := json.Marshal(map[string]any{"answers": answers})
		return "", string(b)
	case "item/permissions/requestApproval":
		return `{"permissions":{},"scope":"turn"}`, "Provider permission response"
	case "mcpServer/elicitation/request":
		return `{"action":"decline"}`, "Provider elicitation response"
	default:
		return `{"decision":"decline"}`, "One-time decision"
	}
}
