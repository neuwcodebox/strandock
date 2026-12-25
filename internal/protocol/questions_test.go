package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestNativeInputBindsExactAnswers(t *testing.T) {
	method := "item/tool/requestUserInput"
	params := json.RawMessage(`{"questions":[{"id":"consent","question":"Proceed?","options":[{"label":"Yes"},{"label":"No"}]}]}`)
	if !NativeRequestMethod(method) || OperatorQuestionMethod(method, params) || OperatorQuestionMethod("AskUserQuestion", params) {
		t.Fatal("ordinary provider question was classified as operator-only")
	}
	if !OperatorQuestionMethod(method, json.RawMessage(`{"questions":[{"id":"secret","isSecret":true}]}`)) || !OperatorQuestionMethod("item/commandExecution/requestApproval", nil) {
		t.Fatal("secret or permission request was not operator-only")
	}
	if err := ValidateQuestionResponse(method, params, json.RawMessage(`{"answers":{"consent":{"answers":["Yes"]}}}`)); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{
		`{"answers":{"other":{"answers":["Yes"]}}}`,
		`{"answers":{"consent":{"answers":[true]}}}`,
		`{"answers":{"consent":{"answers":["Yes"]}},"decision":"accept"}`,
		`{"decision":"accept"}`,
	} {
		if err := ValidateQuestionResponse(method, params, json.RawMessage(invalid)); err == nil {
			t.Fatalf("accepted invalid response %s", invalid)
		}
	}
}

func TestOfficialApprovalSchemasSupportSessionGrants(t *testing.T) {
	for _, tc := range []struct{ method, valid, invalid string }{
		{"item/commandExecution/requestApproval", `{"decision":"acceptForSession"}`, `{"decision":"invalid"}`},
		{"item/fileChange/requestApproval", `{"decision":"decline"}`, `{"decision":true}`},
		{"item/permissions/requestApproval", `{"permissions":{},"scope":"session"}`, `{"permissions":{},"scope":"invalid"}`},
		{"mcpServer/elicitation/request", `{"action":"decline"}`, `{"action":"execute"}`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			if err := ValidateQuestionResponse(tc.method, nil, json.RawMessage(tc.valid)); err != nil {
				t.Fatal(err)
			}
			if err := ValidateQuestionResponse(tc.method, nil, json.RawMessage(tc.invalid)); err == nil {
				t.Fatal("invalid approval accepted")
			}
		})
	}
}

func TestPendingQuestionsBounded(t *testing.T) {
	var qs []Question
	for i := 0; i < MaxPendingQuestions; i++ {
		var err error
		qs, err = AddPendingQuestion(qs, Question{ID: fmt.Sprint(i), Method: "fixture", Params: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := AddPendingQuestion(qs, Question{ID: "overflow", Params: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("unbounded question count")
	}
	oversized := Question{ID: "large", Params: json.RawMessage(`"` + strings.Repeat("a", MaxQuestionBytes) + `"`)}
	if _, err := AddPendingQuestion(nil, oversized); err == nil {
		t.Fatal("oversized question accepted")
	}
}
