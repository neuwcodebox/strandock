package server

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

type reviewChoice struct {
	Action, Label string
	Primary       bool
	Answer        json.RawMessage
}
type reviewOption struct {
	Index, Label, Description string
}
type reviewQuestion struct {
	Custom, Secret               bool
	Key, Title, Field, TextField string
	Options                      []reviewOption
}
type reviewForm struct {
	SecretFallback bool
	Unavailable    string
	Choices        []reviewChoice
	Questions      []reviewQuestion
	JSONFallback   bool
	Hint           string
	claude         bool
}

func choice(action, label string, primary bool, answer string) reviewChoice {
	return reviewChoice{action, label, primary, json.RawMessage(answer)}
}

// Only response formats supported by the actual provider adapters are exposed
// as buttons. Every action is reconstructed from the current pending request,
// rather than accepting arbitrary JSON in a hidden button value.
func providerReview(provider string, q protocol.Question) reviewForm {
	example, hint := protocol.QuestionResponseTemplate(q.Method, q.Params)
	if example != "" {
		hint = example
	}
	f := reviewForm{JSONFallback: true, Hint: hint, claude: provider == "claude"}
	if provider == "codex" {
		var request struct {
			Questions []struct {
				IsSecret bool `json:"isSecret"`
			} `json:"questions"`
		}
		if json.Unmarshal(q.Params, &request) == nil {
			for _, question := range request.Questions {
				f.SecretFallback = f.SecretFallback || question.IsSecret
			}
		}
	}
	if provider == "codex" {
		switch q.Method {
		case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
			f.JSONFallback = false
			f.Choices = []reviewChoice{
				choice("accept", "Approve once", true, `{"decision":"accept"}`),
				choice("acceptForSession", "Approve for this session", false, `{"decision":"acceptForSession"}`),
				choice("decline", "Decline (continue)", false, `{"decision":"decline"}`),
				choice("cancel", "Decline and stop turn", false, `{"decision":"cancel"}`),
			}
			if q.Method == "item/commandExecution/requestApproval" {
				f.Choices = availableChoices(q.Params, f.Choices)
				if len(f.Choices) == 0 {
					f.Unavailable = "This request does not offer a supported decision."
				}
			}
		case "item/permissions/requestApproval":
			// A deny response grants nothing. Approval copies the requested
			// profile without extending it; the operator chooses its native scope.
			f.Choices = []reviewChoice{choice("decline", "Decline permissions", false, `{"permissions":{},"scope":"turn"}`)}
			var params struct {
				Permissions map[string]json.RawMessage `json:"permissions"`
			}
			if json.Unmarshal(q.Params, &params) == nil && len(params.Permissions) != 0 {
				grant, _ := json.Marshal(map[string]any{"permissions": params.Permissions, "scope": "turn"})
				if protocol.ValidateQuestionResponse(q.Method, q.Params, grant) == nil {
					sessionGrant, _ := json.Marshal(map[string]any{"permissions": params.Permissions, "scope": "session"})
					f.Choices = append([]reviewChoice{choice("accept", "Grant for this turn", true, string(grant)), choice("session", "Grant for this session", false, string(sessionGrant))}, f.Choices...)
				}
			}
		case "item/tool/requestUserInput", "tool/requestUserInput":
			if questions := simpleQuestions(q.Params, false); len(questions) > 0 {
				f.Questions = questions
			}
		case "mcpServer/elicitation/request":
			// Acceptance may require provider-specific structured content.
			// Expose explicit decline/cancel and leave acceptance to JSON.
			f.Choices = []reviewChoice{
				choice("decline", "Decline", false, `{"action":"decline"}`),
				choice("cancel", "Cancel", false, `{"action":"cancel"}`),
			}
			f.Hint = `{"action":"accept","content":{}}`
		}
	} else if provider == "claude" {
		if q.Method == "AskUserQuestion" {
			if questions := simpleQuestions(q.Params, true); len(questions) > 0 {
				f.Questions = questions
				f.JSONFallback = false
			}
		} else if q.Kind == "approval" {
			// The Claude bridge only authorizes one tool invocation on
			// "accept"; other decisions are treated as denial.
			f.JSONFallback = false
			f.Choices = []reviewChoice{
				choice("accept", "Approve once", true, `{"decision":"accept"}`),
				choice("decline", "Decline", false, `{"decision":"decline"}`),
			}
		}
	}
	return f
}

func availableChoices(params json.RawMessage, defaults []reviewChoice) []reviewChoice {
	var p map[string]json.RawMessage
	if json.Unmarshal(params, &p) != nil {
		return defaults
	}
	raw, ok := p["availableDecisions"]
	if !ok || string(raw) == "null" {
		return defaults
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	allowed := map[string]bool{}
	for _, item := range items {
		var decision string
		if json.Unmarshal(item, &decision) == nil {
			allowed[decision] = true
		}
	}
	var selected []reviewChoice
	for _, c := range defaults {
		if allowed[c.Action] {
			selected = append(selected, c)
		}
	}
	for i, item := range items {
		var decision map[string]json.RawMessage
		if json.Unmarshal(item, &decision) != nil {
			continue
		}
		label := ""
		if _, ok := decision["acceptWithExecpolicyAmendment"]; ok {
			label = "Approve and apply proposed command policy"
		} else if _, ok := decision["applyNetworkPolicyAmendment"]; ok {
			label = "Apply proposed network policy"
		}
		if label != "" {
			answer, _ := json.Marshal(map[string]json.RawMessage{"decision": item})
			selected = append(selected, choice(fmt.Sprintf("native_%d", i), label, false, string(answer)))
		}
	}
	return selected
}

// Both providers have a simple textual single-choice contract. Multi-select
// Claude requests and ambiguous or unrecognized shapes keep the structured
// response fallback instead of guessing how to encode those answers.
func simpleQuestions(params json.RawMessage, claude bool) []reviewQuestion {
	var req struct {
		Questions []struct {
			ID          string `json:"id"`
			Question    string `json:"question"`
			Header      string `json:"header"`
			MultiSelect bool   `json:"multiSelect"`
			IsOther     *bool  `json:"isOther"`
			IsSecret    bool   `json:"isSecret"`
			Options     []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal(params, &req) != nil || len(req.Questions) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []reviewQuestion
	for i, q := range req.Questions {
		key := q.ID
		if claude {
			key = q.Question
		}
		if key == "" || q.Question == "" || seen[key] || q.MultiSelect {
			return nil
		}
		seen[key] = true
		title := q.Question
		if q.Header != "" {
			title = q.Header + ": " + title
		}
		item := reviewQuestion{
			Key: key, Title: title, Field: fmt.Sprintf("choice_%d", i), TextField: fmt.Sprintf("text_%d", i),
			Custom: len(q.Options) == 0 || claude || q.IsOther != nil && *q.IsOther, Secret: q.IsSecret,
		}
		for j, option := range q.Options {
			if option.Label == "" {
				return nil
			}
			item.Options = append(item.Options, reviewOption{strconv.Itoa(j), option.Label, option.Description})
		}
		out = append(out, item)
	}
	return out
}

func (q reviewQuestion) selected(values url.Values) (string, error) {
	option := values.Get(q.Field)
	custom := values.Get(q.TextField)
	if strings.TrimSpace(custom) != "" && !q.Custom {
		return "", problem("invalid", "this question requires a listed option")
	}
	if option == "" && strings.TrimSpace(custom) != "" {
		return custom, nil
	}
	if option != "" && strings.TrimSpace(custom) != "" {
		return "", problem("invalid", "choose an option or enter an answer, not both")
	}
	if option != "" {
		for _, o := range q.Options {
			if o.Index == option {
				return o.Label, nil
			}
		}
		return "", problem("invalid", "selected option is not available")
	}
	return "", problem("invalid", "answer every question before submitting")
}

func (f reviewForm) response(values url.Values, q protocol.Question) (json.RawMessage, error) {
	var answer json.RawMessage
	switch action := values.Get("action"); action {
	case "questions":
		if len(f.Questions) == 0 {
			return nil, problem("invalid", "question form is not available")
		}
		claudeAnswers := map[string]string{}
		codexAnswers := map[string]map[string][]string{}
		for _, question := range f.Questions {
			selected, err := question.selected(values)
			if err != nil {
				return nil, err
			}
			if f.claude {
				claudeAnswers[question.Key] = selected
			} else {
				codexAnswers[question.Key] = map[string][]string{"answers": {selected}}
			}
		}
		if f.claude {
			answer, _ = json.Marshal(map[string]any{"answers": claudeAnswers})
		} else {
			answer, _ = json.Marshal(map[string]any{"answers": codexAnswers})
		}
	case "json":
		if !f.JSONFallback {
			return nil, problem("invalid", "structured fallback is not available")
		}
		answer = json.RawMessage(values.Get("answer"))
	default:
		for _, c := range f.Choices {
			if c.Action == action {
				answer = c.Answer
				break
			}
		}
		if answer == nil {
			return nil, problem("invalid", "choose a supported response")
		}
	}
	if f.claude && q.Method == "AskUserQuestion" {
		if err := validateClaudeAnswers(q.Params, answer); err != nil {
			return nil, err
		}
	}
	if err := protocol.ValidateQuestionResponse(q.Method, q.Params, answer); err != nil {
		return nil, problem("invalid", err.Error())
	}
	return answer, nil
}

// The Claude bridge expects an answers object keyed by question text. The
// structured fallback permits the SDK's string representation for choices
// without inventing a multi-selection encoding.
func validateClaudeAnswers(params, answer json.RawMessage) error {
	var input struct {
		Questions []struct {
			Question string `json:"question"`
		} `json:"questions"`
	}
	var response struct {
		Answers map[string]string `json:"answers"`
	}
	if json.Unmarshal(answer, &response) != nil || len(response.Answers) == 0 {
		return problem("invalid", "provide a nonempty answers object with string values")
	}
	if json.Unmarshal(params, &input) == nil && len(input.Questions) > 0 {
		if len(input.Questions) != len(response.Answers) {
			return problem("invalid", "answer every requested question")
		}
		for _, q := range input.Questions {
			if q.Question == "" || strings.TrimSpace(response.Answers[q.Question]) == "" {
				return problem("invalid", "answers must match the requested question text")
			}
		}
	}
	return nil
}
