package server

import (
	"encoding/json"
	"io"
	"sort"
	"strings"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

type reviewDetails struct {
	Fields, Blocks []reviewField
	Open           bool
}

// Provide a readable view of common operations without hiding unsupported
// details. Unknown fields or shapes keep the full, escaped request expanded.
func summarizeRequest(q protocol.Question, form reviewForm) reviewDetails {
	var params map[string]json.RawMessage
	if json.Unmarshal(q.Params, &params) != nil || params == nil {
		return reviewDetails{Open: true}
	}
	out := reviewDetails{}
	identity := []string{"threadId", "turnId", "itemId", "callId", "requestId"}
	for _, k := range identity {
		delete(params, k)
	}
	// These are represented by the actual selectable buttons or question form.
	if len(form.Choices) > 0 && q.Method == "item/commandExecution/requestApproval" {
		delete(params, "availableDecisions")
	}
	if len(form.Questions) > 0 && questionsFullyDescribed(params["questions"]) {
		delete(params, "questions")
	}
	for _, item := range []struct {
		Key, Label string
		Block      bool
	}{
		{"reason", "Reason", false}, {"description", "Description", false},
		{"message", "Message", false}, {"cwd", "Working directory", false},
		{"command", "Command", true}, {"commandActions", "Command actions", true},
		{"changes", "File changes", true}, {"fileChanges", "File changes", true}, {"patch", "File patch", true},
		{"file_path", "File path", false}, {"filePath", "File path", false}, {"path", "Path", false},
		{"grantRoot", "Requested file access root", false}, {"permissions", "Requested permissions", true},
		{"additionalPermissions", "Requested additional permissions", true}, {"networkApprovalContext", "Network approval", true},
		{"old_string", "Replace this text", true}, {"new_string", "With this text", true}, {"content", "File content", true},
	} {
		v, ok := params[item.Key]
		if !ok {
			continue
		}
		delete(params, item.Key)
		var decoded any
		decoder := json.NewDecoder(strings.NewReader(string(v)))
		decoder.UseNumber()
		if decoder.Decode(&decoded) != nil {
			out.Open = true
			continue
		}
		if decoded == nil {
			continue
		}
		var summary strings.Builder
		budget := 256
		if !describeValue(&summary, decoded, "", &budget) {
			out.Open = true
			continue
		}
		f := field(item.Label, summary.String(), "(Empty)")
		if item.Block {
			out.Blocks = append(out.Blocks, f)
		} else {
			out.Fields = append(out.Fields, f)
		}
	}
	// If any content could not be represented by this summary, present the
	// original request as well rather than making approval a blind decision.
	for _, v := range params {
		if string(v) != "null" {
			out.Open = true
			break
		}
	}
	if len(out.Fields)+len(out.Blocks)+len(form.Questions) == 0 {
		out.Open = true
	}
	return out
}

// Unknown question metadata may be safety-relevant; keep its raw representation
// expanded unless every non-null field is already part of the question form.
func questionsFullyDescribed(raw json.RawMessage) bool {
	var questions []map[string]json.RawMessage
	if json.Unmarshal(raw, &questions) != nil {
		return false
	}
	for _, question := range questions {
		for k, v := range question {
			if string(v) == "null" {
				continue
			}
			switch k {
			case "id", "question", "header", "multiSelect", "isOther", "isSecret":
			case "options":
				var options []map[string]json.RawMessage
				if json.Unmarshal(v, &options) != nil {
					return false
				}
				for _, option := range options {
					for key, val := range option {
						if key != "label" && key != "description" && string(val) != "null" {
							return false
						}
					}
				}
			default:
				return false
			}
		}
	}
	return true
}

// Describe nested file and permission profiles without JSON punctuation. Keep
// map keys and exact values so readers can check the full requested scope.
func describeValue(out *strings.Builder, value any, indent string, budget *int) bool {
	// Deeply nested or highly fragmented provider payloads must not expand
	// unboundedly in the HTML view. Fall back to the size-limited original.
	*budget--
	if *budget < 0 || len(indent) > 16 || out.Len() > protocol.MaxQuestionBytes {
		return false
	}
	switch v := value.(type) {
	case string:
		out.WriteString(v)
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for i, k := range keys {
			if i > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(indent + k + ":")
			switch v[k].(type) {
			case map[string]any, []any:
				out.WriteByte('\n')
				if !describeValue(out, v[k], indent+"  ", budget) {
					return false
				}
			default:
				out.WriteByte(' ')
				if !describeValue(out, v[k], indent+"  ", budget) {
					return false
				}
			}
		}
	case []any:
		for i, item := range v {
			if i > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(indent + "- ")
			switch item.(type) {
			case map[string]any, []any:
				out.WriteByte('\n')
				if !describeValue(out, item, indent+"  ", budget) {
					return false
				}
			default:
				if !describeValue(out, item, indent+"  ", budget) {
					return false
				}
			}
		}
	default:
		b, _ := json.Marshal(value)
		out.Write(b)
	}
	return out.Len() <= protocol.MaxQuestionBytes
}

// Indentation can amplify deeply nested untrusted provider JSON quadratically.
// Pretty-print modest shapes, retaining the original size-bounded JSON for
// unusual nesting or token counts.
func boundedReviewJSON(raw json.RawMessage) string {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	depth := 0
	for i := 0; ; i++ {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil || i >= 4096 {
			return string(raw)
		}
		if d, ok := token.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
				if depth > 8 {
					return string(raw)
				}
			case '}', ']':
				depth--
			}
		}
	}
	pretty, err := json.MarshalIndent(raw, "", "  ")
	if err != nil || len(pretty) > 2*protocol.MaxQuestionBytes {
		return string(raw)
	}
	return string(pretty)
}
