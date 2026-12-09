package teamapi

import (
	"encoding/json"
	"strings"
	"testing"
)

// subagentsWire builds one valid subagent as decoded JSON, with the
// given id/title/prompt sizes for the budget tests.
func subagentsWire(id, title, prompt string) map[string]any {
	return map[string]any{
		"id":        id,
		"title":     title,
		"agentType": "explore",
		"prompt":    prompt,
		"status":    "completed",
		"startedAt": "2026-12-09T00:00:00Z",
		"endedAt":   "2026-12-09T00:01:00Z",
		"steps": []any{
			map[string]any{"id": id + ":1", "kind": "search", "text": "pattern"},
			map[string]any{"id": id + ":2", "kind": "text", "text": "done"},
		},
		"error": nil,
	}
}

func TestIsConversationSubagents(t *testing.T) {
	valid := []any{subagentsWire("sub-1", "Look", "find it")}
	if !IsConversationSubagents(valid) {
		t.Fatal("one valid subagent rejected")
	}
	bad := map[string]func(map[string]any){
		"bad status":       func(m map[string]any) { m["status"] = "paused" },
		"background false": func(m map[string]any) { m["background"] = false },
		"empty id":         func(m map[string]any) { m["id"] = "" },
		"title over limit": func(m map[string]any) { m["title"] = strings.Repeat("t", ConversationSubagentTitleLimit+1) },
		"prompt over limit": func(m map[string]any) {
			m["prompt"] = strings.Repeat("p", subagentPromptLimit+1)
		},
		"steps not list": func(m map[string]any) { m["steps"] = "none" },
		"bad step kind": func(m map[string]any) {
			m["steps"] = []any{map[string]any{"id": "s1", "kind": "dance", "text": "x"}}
		},
		"missing startedAt": func(m map[string]any) { delete(m, "startedAt") },
		"missing prompt":    func(m map[string]any) { delete(m, "prompt") },
	}
	for name, mutate := range bad {
		record := subagentsWire("sub-1", "Look", "find it")
		mutate(record)
		if IsConversationSubagents([]any{record}) {
			t.Errorf("%s: invalid list accepted", name)
		}
	}
	// Over the 24-list and 40-step caps.
	many := make([]any, 0, ConversationSubagentLimit+1)
	for i := 0; i < ConversationSubagentLimit+1; i++ {
		many = append(many, subagentsWire("sub-x", "t", "p"))
	}
	if IsConversationSubagents(many) {
		t.Errorf("%d subagents accepted, want rejection over %d", len(many), ConversationSubagentLimit)
	}
	steps := make([]any, 0, ConversationSubagentStepLimit+1)
	for i := 0; i < ConversationSubagentStepLimit+1; i++ {
		steps = append(steps, map[string]any{"id": "s", "kind": "text", "text": "x"})
	}
	record := subagentsWire("sub-1", "Look", "find it")
	record["steps"] = steps
	if IsConversationSubagents([]any{record}) {
		t.Errorf("%d steps accepted, want rejection over %d", len(steps), ConversationSubagentStepLimit)
	}
	// background: true is the one allowed present value.
	record = subagentsWire("sub-1", "Look", "find it")
	record["background"] = true
	if !IsConversationSubagents([]any{record}) {
		t.Errorf("background:true rejected, want accepted")
	}
	if IsConversationSubagents("nope") || IsConversationSubagents(nil) {
		t.Errorf("non-list accepted as a subagent list")
	}
}

func strPtrProbe(s string) *string { return &s }

func TestClampConversationSubagents(t *testing.T) {
	input := []ConversationSubagent{
		{
			ID: "sub-1", Title: "  multi\n\tline   title  ",
			AgentType: strPtrProbe("  explore  "), Prompt: strPtrProbe("  keep\nnewlines  "),
			Status: SubagentStatusRunning, StartedAt: strings.Repeat("s", 200),
			Error: strPtrProbe("   "),
			Steps: []ConversationSubagentStep{
				{ID: "s1", Kind: SubagentStepText, Text: "  hello   world "},
				{ID: "s2", Kind: SubagentStepTool, Text: "   "},
				{ID: "", Kind: SubagentStepTool, Text: "no id"},
			},
		},
		{ID: "sub-1", Title: "duplicate id"}, // dropped: dedupe
		{ID: "", Title: "invalid id"},        // dropped: no identifier
	}
	clamped := ClampConversationSubagents(input)
	if len(clamped) != 1 {
		t.Fatalf("clamped = %d entries, want 1 (dedupe + invalid id)", len(clamped))
	}
	got := clamped[0]
	if got.Title != "multi line title" {
		t.Errorf("title = %q, want collapsed one-line", got.Title)
	}
	if got.Prompt == nil || *got.Prompt != "keep\nnewlines" {
		t.Errorf("prompt = %v, want trimmed but not collapsed", got.Prompt)
	}
	if got.Error != nil {
		t.Errorf("blank error = %q, want nil (clamped to empty then nulled)", *got.Error)
	}
	if utf16Len(got.StartedAt) != subagentTimeLimit {
		t.Errorf("startedAt length = %d, want raw cut at %d", utf16Len(got.StartedAt), subagentTimeLimit)
	}
	if len(got.Steps) != 1 || got.Steps[0].Text != "hello world" {
		t.Errorf("steps = %+v, want only the collapsed s1 step", got.Steps)
	}
	if got.Background {
		t.Errorf("background = true, want false (absent on the wire)")
	}
	encoded, _ := json.Marshal(got)
	if strings.Contains(string(encoded), `"background"`) {
		t.Errorf("wire = %s, want no background key when false", encoded)
	}
	if !strings.Contains(string(encoded), `"steps":[{"id":"s1"`) {
		t.Errorf("wire = %s, want the steps array", encoded)
	}
	if ClampConversationSubagents(nil) != nil {
		t.Errorf("clamp(nil) != nil, want the Bun null")
	}
	if ClampConversationSubagents([]ConversationSubagent{{ID: ""}}) != nil {
		t.Errorf("clamp(all invalid) != nil, want nil so callers omit the key")
	}
}

func TestClampConversationSubagentsCaps(t *testing.T) {
	input := make([]ConversationSubagent, 0, ConversationSubagentLimit+5)
	for i := 0; i < ConversationSubagentLimit+5; i++ {
		input = append(input, ConversationSubagent{
			ID:        "sub-" + string(rune('a'+i)) + string(rune('0'+i%10)),
			Title:     strings.Repeat("t", ConversationSubagentTitleLimit+50),
			Status:    SubagentStatusRunning,
			StartedAt: "now",
			Steps: []ConversationSubagentStep{
				{ID: "first", Kind: SubagentStepText, Text: "first"},
				{ID: "last", Kind: SubagentStepText, Text: "last"},
			},
		})
	}
	// 45 steps on the first entry: only the last 40 survive.
	steps := make([]ConversationSubagentStep, 0, 45)
	for i := 0; i < 45; i++ {
		steps = append(steps, ConversationSubagentStep{ID: "s", Kind: SubagentStepText, Text: "x"})
	}
	input[0].Steps = steps
	clamped := ClampConversationSubagents(input)
	if len(clamped) != ConversationSubagentLimit {
		t.Fatalf("clamped = %d entries, want the %d cap", len(clamped), ConversationSubagentLimit)
	}
	if utf16Len(clamped[0].Title) != ConversationSubagentTitleLimit {
		t.Errorf("title length = %d, want cut at %d", utf16Len(clamped[0].Title), ConversationSubagentTitleLimit)
	}
	if len(clamped[0].Steps) != ConversationSubagentStepLimit {
		t.Errorf("steps = %d, want the last %d kept", len(clamped[0].Steps), ConversationSubagentStepLimit)
	}
}

func TestConversationSubagentsText(t *testing.T) {
	agentType := "explore"
	text := ConversationSubagentsText([]ConversationSubagent{
		{ID: "a", Title: "First"},
		{ID: "b", AgentType: &agentType},
		{ID: "c"},
	})
	if text != "- First\n- explore\n- c" {
		t.Errorf("text = %q, want title/agentType/id fallback lines", text)
	}
}

func TestWithConversationSubagentsAttachesByMessageID(t *testing.T) {
	projected := map[string]any{
		"messages": []any{
			map[string]any{"id": "m1", "text": "oldest"},
			map[string]any{"id": "m2", "text": "newest"},
		},
		"references": map[string]any{
			"m3": map[string]any{"id": "m3", "text": "referenced"},
		},
	}
	source := map[string]any{
		"messages": []any{
			map[string]any{"id": "m1", "subagents": []any{subagentsWire("sub-old", "Old", "p")}},
			map[string]any{"id": "m2", "subagents": []any{subagentsWire("sub-new", "New", "p")}},
			// Duplicate id: newest-first collection means m2's
			// later duplicate (earlier in the array) never wins
			// over the first candidate taken in the budget loop;
			// here the same message id appears twice and the
			// reversed (newest) occurrence is collected first.
			map[string]any{"id": "m2", "subagents": []any{subagentsWire("sub-dup", "Dup", "p")}},
			map[string]any{"id": "m-gone", "subagents": []any{subagentsWire("sub-x", "X", "p")}},
		},
		"references": map[string]any{
			"m3": map[string]any{"id": "m3", "subagents": []any{subagentsWire("sub-ref", "Ref", "p")}},
		},
	}
	out, err := WithConversationSubagents(projected, source)
	if err != nil {
		t.Fatal(err)
	}
	record, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("out type %T, want map", out)
	}
	messages := record["messages"].([]any)
	first := messages[0].(map[string]any)
	second := messages[1].(map[string]any)
	if _, present := first["subagents"]; !present {
		t.Errorf("m1 has no subagents after attach: %v", first)
	}
	secondList, _ := second["subagents"].([]any)
	if len(secondList) != 1 {
		t.Fatalf("m2 subagents = %v, want one entry", second["subagents"])
	}
	if got := secondList[0].(map[string]any)["id"]; got != "sub-dup" {
		t.Errorf("m2 subagent id = %v, want sub-dup (newest source occurrence wins)", got)
	}
	references := record["references"].(map[string]any)
	if _, present := references["m3"].(map[string]any)["subagents"]; !present {
		t.Errorf("referenced m3 has no subagents after attach: %v", references["m3"])
	}
	// Inputs must not be mutated.
	original := projected["messages"].([]any)[0].(map[string]any)
	if _, present := original["subagents"]; present {
		t.Errorf("projected input mutated: %v", original)
	}
}

func TestWithConversationSubagentsInvalidSourceErrors(t *testing.T) {
	projected := map[string]any{"messages": []any{map[string]any{"id": "m1"}}}
	bad := subagentsWire("sub-1", "t", "p")
	bad["status"] = "bogus"
	source := map[string]any{
		"messages": []any{map[string]any{"id": "m1", "subagents": []any{bad}}},
	}
	if _, err := WithConversationSubagents(projected, source); err != ErrInvalidConversationSubagents {
		t.Errorf("err = %v, want ErrInvalidConversationSubagents (the Bun throw)", err)
	}
	// Non-object inputs pass the projected value through untouched.
	out, err := WithConversationSubagents("nope", source)
	if err != nil || out != "nope" {
		t.Errorf("non-record projected: out=%v err=%v, want passthrough", out, err)
	}
	out, err = WithConversationSubagents(projected, "nope")
	if err != nil {
		t.Errorf("non-record source: err=%v, want nil", err)
	}
	if record, ok := out.(map[string]any); !ok || record["messages"] == nil {
		t.Errorf("non-record source: out=%v, want projected unchanged", out)
	}
}

func TestWithConversationSubagentsWireBudget(t *testing.T) {
	// One max-size list marshals to roughly half the 1M budget
	// (24 subagents × (40 steps × 500 chars + 2_000 prompt)), so
	// the second message's list must be dropped by the budget
	// while the first (newest-collected) survives — the Bun rule
	// (candidates newest-first, skip when over budget).
	bigList := func(prefix string) []any {
		list := make([]any, 0, ConversationSubagentLimit)
		for i := 0; i < ConversationSubagentLimit; i++ {
			record := subagentsWire(prefix+"-"+string(rune('a'+i)), strings.Repeat("t", ConversationSubagentTitleLimit), strings.Repeat("p", subagentPromptLimit))
			steps := make([]any, 0, ConversationSubagentStepLimit)
			for s := 0; s < ConversationSubagentStepLimit; s++ {
				steps = append(steps, map[string]any{
					"id":   prefix + "-step",
					"kind": "text",
					"text": strings.Repeat("x", subagentStepTextLimit),
				})
			}
			record["steps"] = steps
			list = append(list, record)
		}
		return list
	}
	projected := map[string]any{
		"messages": []any{
			map[string]any{"id": "m-old"},
			map[string]any{"id": "m-new"},
		},
	}
	source := map[string]any{
		"messages": []any{
			map[string]any{"id": "m-old", "subagents": bigList("old")},
			map[string]any{"id": "m-new", "subagents": bigList("new")},
		},
	}
	out, err := WithConversationSubagents(projected, source)
	if err != nil {
		t.Fatal(err)
	}
	messages := out.(map[string]any)["messages"].([]any)
	newest := messages[1].(map[string]any)
	oldest := messages[0].(map[string]any)
	if _, present := newest["subagents"]; !present {
		t.Errorf("newest message lost its subagents to the budget; newest-first collection must keep it")
	}
	if _, present := oldest["subagents"]; present {
		t.Errorf("oldest message kept subagents over the 1M budget; want it dropped")
	}
}

func TestDeclareSubagentsCapabilityStaysUnannounced(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.DeclareSubagentsCapability()
	for _, capability := range router.Capabilities() {
		if capability == SubagentsCapability {
			t.Fatalf("subagents-v1 announced without a producer (turns/acp folding does not exist yet)")
		}
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil for an unannounced entry", err)
	}
	// Idempotent: a second declaration must not duplicate the entry.
	router.DeclareSubagentsCapability()
	count := 0
	for _, def := range router.defs {
		if def.Name == SubagentsCapability {
			count++
		}
	}
	if count != 1 {
		t.Errorf("subagents-v1 defs = %d, want exactly 1", count)
	}
}
