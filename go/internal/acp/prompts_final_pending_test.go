package acp

import (
	"encoding/json"
	"strings"
	"testing"
)

// promptsFinalAskUserInput decodes one ask_user-shaped rawInput the
// way registerPending decodes toolCall.rawInput (a generic any).
func promptsFinalAskUserInput(t *testing.T, text string) any {
	t.Helper()
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		t.Fatalf("fixture decode: %v", err)
	}
	return decoded
}

func TestPromptsFinalParseAskUserQuestions(t *testing.T) {
	raw := promptsFinalAskUserInput(t, `{"questions":[
		{"id":"q-color","header":"Color","question":"Pick colors","detail":"  context here  ","isSecret":true,"multiSelect":true,"options":[{"label":"Red","description":"warm"},{"label":"Blue"}]},
		{"question":"Second?","detail":"   ","multiSelect":"yes"},
		{"question":"Third?","multiSelect":1}
	]}`)
	questions := PromptsFinalParseQuestions(raw)
	if len(questions) != 3 {
		t.Fatalf("questions = %+v, want 3", questions)
	}
	first := questions[0]
	if first.ID != "q-color" || first.Header != "Color" || first.Question != "Pick colors" {
		t.Errorf("first identity = %+v", first)
	}
	if first.Detail == nil || *first.Detail != "context here" {
		t.Errorf("first detail = %v, want trimmed %q", first.Detail, "context here")
	}
	if !first.IsSecret || !first.MultiSelect {
		t.Errorf("first flags secret/multi = %v/%v, want true/true", first.IsSecret, first.MultiSelect)
	}
	if len(first.Options) != 2 || first.Options[0].Label != "Red" || first.Options[0].Description != "warm" || first.Options[1].Description != "" {
		t.Errorf("first options = %+v", first.Options)
	}
	second := questions[1]
	if second.ID != "" || second.Header != "Question" || second.Detail != nil {
		t.Errorf("second = %+v, want id fallback empty, header default, detail nil (whitespace)", second)
	}
	if second.MultiSelect {
		t.Errorf("second multiSelect = true, want false (only === true counts)")
	}
	if second.Options != nil {
		t.Errorf("second options = %v, want nil (absent)", second.Options)
	}
	if questions[2].MultiSelect {
		t.Errorf("third multiSelect = true, want false (numeric 1 is not true)")
	}
}

func TestPromptsFinalParseDetailBounds(t *testing.T) {
	long := strings.Repeat("a", PromptsFinalPromptQuestionMaxUTF16+5)
	raw := map[string]any{"questions": []any{
		map[string]any{"question": "Q?", "detail": long},
		map[string]any{"question": "Q2?", "detail": 42},
	}}
	questions := PromptsFinalParseQuestions(raw)
	if len(questions) != 2 {
		t.Fatalf("questions = %+v, want 2", questions)
	}
	if questions[0].Detail == nil || utf16LenCount(*questions[0].Detail) != PromptsFinalPromptQuestionMaxUTF16 {
		t.Errorf("long detail units = %v, want %d", questions[0].Detail, PromptsFinalPromptQuestionMaxUTF16)
	}
	if questions[1].Detail != nil {
		t.Errorf("numeric detail = %v, want nil", questions[1].Detail)
	}

	// A cut through a surrogate pair drops the lone high half.
	emoji := strings.Repeat("a", PromptsFinalPromptQuestionMaxUTF16-1) + "😀"
	raw = map[string]any{"questions": []any{map[string]any{"question": "Q?", "detail": emoji}}}
	questions = PromptsFinalParseQuestions(raw)
	if questions[0].Detail == nil || utf16LenCount(*questions[0].Detail) != PromptsFinalPromptQuestionMaxUTF16-1 {
		t.Errorf("surrogate-cut detail units = %v, want %d", questions[0].Detail, PromptsFinalPromptQuestionMaxUTF16-1)
	}
}

func TestPromptsFinalParseShapes(t *testing.T) {
	tcs := []struct {
		name string
		raw  any
		want int
	}{
		{"bare array", []any{map[string]any{"question": "One?"}}, 1},
		{"single record", map[string]any{"question": "One?", "multiSelect": true}, 1},
		{"detail-only record", map[string]any{"detail": "ctx"}, 1},
		{"json string", `{"questions":[{"question":"One?","detail":"ctx"}]}`, 1},
		{"json bytes", []byte(`{"question":"One?"}`), 1},
		{"nested rawInput key", map[string]any{"rawInput": map[string]any{"questions": []any{map[string]any{"question": "One?"}}}}, 1},
		{"command string", "ls -la", 0},
		{"permission args", map[string]any{"command": "ls"}, 0},
		{"empty questions", map[string]any{"questions": []any{}}, 0},
		{"questions not array", map[string]any{"questions": "nope"}, 0},
		{"nil", nil, 0},
		{"bad json string", "{nope", 0},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			got := PromptsFinalParseQuestions(tc.raw)
			if len(got) != tc.want {
				t.Errorf("len = %d (%+v), want %d", len(got), got, tc.want)
			}
		})
	}

	single := PromptsFinalParseQuestions(map[string]any{"question": "One?", "multiSelect": true})
	if len(single) != 1 || !single[0].MultiSelect || single[0].Question != "One?" {
		t.Errorf("single = %+v, want the record parsed as one multi question", single)
	}
}

func TestPromptsFinalParseElicitation(t *testing.T) {
	raw := promptsFinalAskUserInput(t, `{
		"message":"Sign-in details",
		"requestedSchema":{"properties":{
			"scopes":{"title":"Scopes","description":"Choose scopes","type":"array","items":{"enum":["read","write"]}},
			"nickname":{"title":"Nickname","type":"string"},
			"api_token":{"title":"Token","type":"string","format":"password"},
			"agree":{"type":"boolean"}
		}}
	}`)
	questions := PromptsFinalParseQuestions(raw)
	if len(questions) != 4 {
		t.Fatalf("questions = %+v, want 4 (one per property)", questions)
	}
	byID := map[string]PromptsFinalQuestion{}
	for _, q := range questions {
		byID[q.ID] = q
	}
	// Sorted-key order: agree, api_token, nickname, scopes. Only the
	// first field (index 0) can carry the message detail piece.
	scopes := byID["scopes"]
	if !scopes.MultiSelect {
		t.Errorf("scopes multi = false, want true (array + enum choices)")
	}
	if scopes.Question != "Choose scopes" || scopes.Header != "Scopes" {
		t.Errorf("scopes text = %+v", scopes)
	}
	if len(scopes.Options) != 2 || scopes.Options[0].Label != "read" {
		t.Errorf("scopes options = %+v", scopes.Options)
	}
	if !byID["api_token"].IsSecret {
		t.Errorf("api_token secret = false, want true (password format)")
	}
	if byID["nickname"].IsSecret || byID["nickname"].MultiSelect {
		t.Errorf("nickname = %+v, want plain single", byID["nickname"])
	}
	if byID["nickname"].Question != "Sign-in details" {
		t.Errorf("nickname question = %q, want the schema message fallback", byID["nickname"].Question)
	}
	agree := byID["agree"]
	if len(agree.Options) != 2 || agree.Options[0].Label != "Yes" || agree.Options[1].Label != "No" {
		t.Errorf("agree options = %+v, want Yes/No", agree.Options)
	}
	if agree.Question != "Sign-in details" {
		t.Errorf("agree question = %q, want message fallback", agree.Question)
	}
}

func TestPromptsFinalParsePendingParams(t *testing.T) {
	params := json.RawMessage(`{"sessionId":"s1","toolCall":{"toolCallId":"tc1","kind":"ask","title":"Pick","rawInput":{"questions":[{"question":"Which?","detail":"why","multiSelect":true}]}},"options":[{"optionId":"o1","name":"A","kind":"option"}]}`)
	questions := PromptsFinalParsePendingParams(params)
	if len(questions) != 1 || questions[0].Detail == nil || *questions[0].Detail != "why" || !questions[0].MultiSelect {
		t.Fatalf("params questions = %+v, want one with detail+multi from rawInput", questions)
	}

	// Precedence: rawInput beats a top-level questions array.
	params = json.RawMessage(`{"questions":[{"question":"top?"}],"toolCall":{"rawInput":{"questions":[{"question":"raw?"}]}}}`)
	questions = PromptsFinalParsePendingParams(params)
	if len(questions) != 1 || questions[0].Question != "raw?" {
		t.Fatalf("precedence = %+v, want rawInput first", questions)
	}

	// Approval-shaped params and garbage parse to nothing.
	params = json.RawMessage(`{"sessionId":"s1","toolCall":{"toolCallId":"tc1","kind":"execute","rawInput":"rm -rf /"},"options":[]}`)
	if got := PromptsFinalParsePendingParams(params); len(got) != 0 {
		t.Errorf("approval params = %+v, want none", got)
	}
	if got := PromptsFinalParsePendingParams(json.RawMessage(`{nope`)); len(got) != 0 {
		t.Errorf("garbage params = %+v, want none", got)
	}
}

func TestPromptsFinalPendingRequestMethods(t *testing.T) {
	hold := &PendingRequest{RawInput: promptsFinalAskUserInput(t, `{"questions":[{"question":"Which?","detail":"ctx","multiSelect":true}]}`)}
	questions := hold.PromptsFinalQuestions()
	if len(questions) != 1 {
		t.Fatalf("hold questions = %+v, want 1", questions)
	}
	primary, ok := hold.PromptsFinalPrimary()
	if !ok || primary.Question != "Which?" || primary.Detail == nil || *primary.Detail != "ctx" || !primary.MultiSelect {
		t.Errorf("primary = %+v ok=%v", primary, ok)
	}

	plain := &PendingRequest{RawInput: "ls -la"}
	if got := plain.PromptsFinalQuestions(); len(got) != 0 {
		t.Errorf("plain hold questions = %+v, want none", got)
	}
	if _, ok := plain.PromptsFinalPrimary(); ok {
		t.Errorf("plain primary ok = true, want false")
	}

	var nilHold *PendingRequest
	if got := nilHold.PromptsFinalQuestions(); got != nil {
		t.Errorf("nil hold questions = %v, want nil", got)
	}
	if _, ok := nilHold.PromptsFinalPrimary(); ok {
		t.Errorf("nil primary ok = true, want false")
	}
}

func TestPromptsFinalParseCap(t *testing.T) {
	list := make([]any, 0, PromptsFinalPromptQuestionsMax+10)
	for i := 0; i < PromptsFinalPromptQuestionsMax+10; i++ {
		list = append(list, map[string]any{"question": "Q?"})
	}
	got := PromptsFinalParseQuestions(map[string]any{"questions": list})
	if len(got) != PromptsFinalPromptQuestionsMax {
		t.Errorf("len = %d, want cap %d", len(got), PromptsFinalPromptQuestionsMax)
	}
}
