package teamapi

import (
	"encoding/json"
	"strings"
	"testing"
)

func uiBlockTestJSON(t *testing.T, text string) any {
	t.Helper()
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return decoded
}

const uiBlockConfirmSpecJSON = `{
  "type":"confirm","title":"Send this?",
  "fields":[{"label":"To","value":"ann@example.com"},
            {"label":"Tone","select":"tone","options":["Warm","Short"]}],
  "preview":"Hi Ann",
  "actions":[{"id":"send","label":"Send","style":"primary"},{"id":"cancel","label":"Cancel"}]
}`

const uiBlockFormSpecJSON = `{
  "type":"form","title":"Your key",
  "fields":[{"id":"key","kind":"text","label":"OPENAI_API_KEY","required":true,"secret":true},
            {"id":"when","kind":"date","label":"When"}],
  "submit":"Save"
}`

func TestNormalizeUiBlockSpecValidForms(t *testing.T) {
	for name, text := range map[string]string{
		"confirm":       uiBlockConfirmSpecJSON,
		"form":          uiBlockFormSpecJSON,
		"quick_replies": `{"type":"quick_replies","options":[{"id":"yes","label":"Yes"},{"id":"no","label":"No"}]}`,
		"choice":        `{"type":"choice","title":"Pick","options":[{"id":"a","label":"A","selected":true},{"id":"b","label":"B"}]}`,
	} {
		spec, ok := NormalizeUiBlockSpec(uiBlockTestJSON(t, text))
		if !ok || spec == nil {
			t.Fatalf("%s: expected valid spec", name)
		}
	}
}

func TestNormalizeUiBlockSpecInvalid(t *testing.T) {
	cases := map[string]string{
		"duplicate action ids":     `{"type":"confirm","title":"T","actions":[{"id":"a","label":"A"},{"id":"a","label":"B"}]}`,
		"duplicate action labels":  `{"type":"confirm","title":"T","actions":[{"id":"a","label":"Go"},{"id":"b","label":" go "}]}`,
		"botId action id":          `{"type":"confirm","title":"T","actions":[{"id":"botId","label":"A"}]}`,
		"hold too small":           `{"type":"confirm","title":"T","confirmHold":100,"actions":[{"id":"a","label":"A"}]}`,
		"hold fractional":          `{"type":"confirm","title":"T","confirmHold":400.5,"actions":[{"id":"a","label":"A"}]}`,
		"two selected single":      `{"type":"choice","title":"T","options":[{"id":"a","label":"A","selected":true},{"id":"b","label":"B","selected":true}]}`,
		"secret with value":        `{"type":"form","title":"T","fields":[{"id":"k","kind":"text","label":"K","secret":true,"value":"x"}]}`,
		"secret textarea":          `{"type":"form","title":"T","fields":[{"id":"k","kind":"textarea","label":"K","secret":true}]}`,
		"select value not option":  `{"type":"form","title":"T","fields":[{"id":"s","kind":"select","label":"S","options":["a","b"],"value":"c"}]}`,
		"bad date":                 `{"type":"form","title":"T","fields":[{"id":"d","kind":"date","label":"D","value":"2026-02-30"}]}`,
		"blank title":              `{"type":"confirm","title":"  ","actions":[{"id":"a","label":"A"}]}`,
		"unknown type":             `{"type":"banner","title":"T"}`,
		"confirm select is action": `{"type":"confirm","title":"T","fields":[{"label":"L","select":"action","options":["a"]}],"actions":[{"id":"x","label":"X"}]}`,
	}
	for name, text := range cases {
		if spec, ok := NormalizeUiBlockSpec(uiBlockTestJSON(t, text)); ok || spec != nil {
			t.Errorf("%s: expected invalid spec, got %+v", name, spec)
		}
	}
}

func TestNormalizeUiBlockSpecUT16Limits(t *testing.T) {
	// 61 four-byte emoji = 122 UTF-16 units > label limit 120; a
	// byte/rune count would wrongly accept it.
	long := strings.Repeat("😀", 61)
	text := `{"type":"quick_replies","options":[{"id":"a","label":"` + long + `"}]}`
	if _, ok := NormalizeUiBlockSpec(uiBlockTestJSON(t, text)); ok {
		t.Fatal("expected label over the UTF-16 limit to be invalid")
	}
	exact := strings.Repeat("😀", 60)
	text = `{"type":"quick_replies","options":[{"id":"a","label":"` + exact + `"}]}`
	if _, ok := NormalizeUiBlockSpec(uiBlockTestJSON(t, text)); !ok {
		t.Fatal("expected label at exactly 120 UTF-16 units to be valid")
	}
	// Title limit is 200 UTF-16 units.
	text = `{"type":"confirm","title":"` + strings.Repeat("é", 201) + `","actions":[{"id":"a","label":"A"}]}`
	if _, ok := NormalizeUiBlockSpec(uiBlockTestJSON(t, text)); ok {
		t.Fatal("expected title over the UTF-16 limit to be invalid")
	}
}

func TestNormalizeConversationUiBlockStates(t *testing.T) {
	base := `{"version":1,"blockId":"b1","spec":` + uiBlockConfirmSpecJSON + `,"state":{"status":"pending"}}`
	block, ok := NormalizeConversationUiBlock(uiBlockTestJSON(t, base))
	if !ok || block.BlockID != "b1" || block.State.Status != "pending" {
		t.Fatalf("pending block: ok=%v block=%+v", ok, block)
	}
	answeredNoResponse := `{"version":1,"blockId":"b1","spec":` + uiBlockConfirmSpecJSON + `,"state":{"status":"answered"}}`
	if _, ok := NormalizeConversationUiBlock(uiBlockTestJSON(t, answeredNoResponse)); ok {
		t.Fatal("answered without response must be invalid")
	}
	answered := `{"version":1,"blockId":"b1","spec":` + uiBlockConfirmSpecJSON +
		`,"state":{"status":"answered","response":{"actionId":"send","values":{"tone":"Warm"}}}}`
	block, ok = NormalizeConversationUiBlock(uiBlockTestJSON(t, answered))
	if !ok || block.State.Response == nil || block.State.Response.Values["tone"] != "Warm" {
		t.Fatalf("answered block: ok=%v block=%+v", ok, block)
	}
	badResponse := `{"version":1,"blockId":"b1","spec":` + uiBlockConfirmSpecJSON +
		`,"state":{"status":"answered","response":{"actionId":"send","values":{"tone":"Loud"}}}}`
	if _, ok := NormalizeConversationUiBlock(uiBlockTestJSON(t, badResponse)); ok {
		t.Fatal("response value outside the select options must be invalid")
	}
	wrongVersion := `{"version":2,"blockId":"b1","spec":` + uiBlockConfirmSpecJSON + `,"state":{"status":"pending"}}`
	if _, ok := NormalizeConversationUiBlock(uiBlockTestJSON(t, wrongVersion)); ok {
		t.Fatal("version 2 must be invalid")
	}
	// vault requires a form spec.
	vaultOnConfirm := `{"version":1,"blockId":"b1","spec":` + uiBlockConfirmSpecJSON +
		`,"state":{"status":"pending"},"vault":{"kind":"login"}}`
	if _, ok := NormalizeConversationUiBlock(uiBlockTestJSON(t, vaultOnConfirm)); ok {
		t.Fatal("vault on a confirm spec must be invalid")
	}
	// apiKey on a non-form spec is dropped, not an error.
	apiKeyOnConfirm := `{"version":1,"blockId":"b1","spec":` + uiBlockConfirmSpecJSON +
		`,"state":{"status":"pending"},"apiKey":true}`
	block, ok = NormalizeConversationUiBlock(uiBlockTestJSON(t, apiKeyOnConfirm))
	if !ok || block.APIKey {
		t.Fatalf("apiKey on confirm: ok=%v apiKey=%v", ok, block.APIKey)
	}
}

func TestNormalizeConversationUiBlockFormFacets(t *testing.T) {
	text := `{"version":1,"blockId":"b2","spec":` + uiBlockFormSpecJSON +
		`,"state":{"status":"pending"},"apiKey":true,"location":true,` +
		`"vault":{"kind":"login","saved":{"id":"item1","name":"Site","last4":"1234"}}}` +
		`` // health added separately below
	block, ok := NormalizeConversationUiBlock(uiBlockTestJSON(t, text))
	if !ok {
		t.Fatal("form block with facets must be valid")
	}
	if !block.APIKey || !block.Location || block.Vault == nil || block.Vault.Saved == nil {
		t.Fatalf("facets lost: %+v", block)
	}
	if block.Vault.Saved.Last4 == nil || *block.Vault.Saved.Last4 != "1234" {
		t.Fatalf("saved last4: %+v", block.Vault.Saved)
	}
	text = `{"version":1,"blockId":"b3","spec":` + uiBlockFormSpecJSON +
		`,"state":{"status":"pending"},` +
		`"health":{"action":"read","types":["steps"],"start":"2026-01-01T00:00:00.000Z","end":"2026-01-08T00:00:00.000Z","interval":"day"}}`
	block, ok = NormalizeConversationUiBlock(uiBlockTestJSON(t, text))
	if !ok || block.Health == nil || block.Health.Action != "read" {
		t.Fatalf("health block: ok=%v block=%+v", ok, block)
	}
	// autoAnswer on a form spec has no confirm actions to name.
	text = `{"version":1,"blockId":"b4","spec":` + uiBlockFormSpecJSON +
		`,"state":{"status":"pending","autoAnswer":{"actionId":"start","at":"2026-01-01T00:00:00.000Z"}}}`
	if _, ok := NormalizeConversationUiBlock(uiBlockTestJSON(t, text)); ok {
		t.Fatal("autoAnswer on a form spec must be invalid")
	}
}

func TestValidateUiBlockResponseChoiceAndForm(t *testing.T) {
	choice, _ := NormalizeUiBlockSpec(uiBlockTestJSON(t, `{"type":"choice","title":"T","multiple":true,"options":[{"id":"a","label":"A"},{"id":"b","label":"B"}]}`))
	response, ok := ValidateUiBlockResponse(choice, uiBlockTestJSON(t, `{"actionId":"submit","values":{"selected":["a","b"]}}`))
	if !ok || response == nil {
		t.Fatal("choice response must validate")
	}
	if _, ok := ValidateUiBlockResponse(choice, uiBlockTestJSON(t, `{"actionId":"a","values":{"selected":["a"]}}`)); ok {
		t.Fatal("choice actionId other than submit must be invalid")
	}
	form, _ := NormalizeUiBlockSpec(uiBlockTestJSON(t, uiBlockFormSpecJSON))
	// The secret required field missing is invalid unstored, but a
	// stored (persisted) read forgives it — covered through
	// NormalizeConversationUiBlock with an answered state.
	if _, ok := ValidateUiBlockResponse(form, uiBlockTestJSON(t, `{"actionId":"submit","values":{"when":"2026-03-04"}}`)); ok {
		t.Fatal("missing required secret must be invalid unstored")
	}
	textResponse, ok := ValidateUiBlockResponse(form, uiBlockTestJSON(t, `{"actionId":"_text","text":"hello"}`))
	if !ok || textResponse.Text == nil || *textResponse.Text != "hello" {
		t.Fatalf("text response: ok=%v resp=%+v", ok, textResponse)
	}
}

func TestUiBlockFallbackQuestions(t *testing.T) {
	spec, _ := NormalizeUiBlockSpec(uiBlockTestJSON(t, `{"type":"choice","title":"Pick one","options":[{"id":"a","label":"Alpha"},{"id":"b","label":"Beta","meta":"soon"}]}`))
	questions := UiBlockFallbackQuestions(spec)
	if len(questions) != 1 || questions[0].ID != UiChoiceQuestionID || len(questions[0].Options) != 2 {
		t.Fatalf("choice questions: %+v", questions)
	}
	if questions[0].Options[1].Description != "soon" {
		t.Fatalf("choice meta description: %+v", questions[0].Options[1])
	}
	// More than 5 select options: options drop to null and the
	// labels ride the question text as a list.
	spec, _ = NormalizeUiBlockSpec(uiBlockTestJSON(t, `{"type":"form","title":"T","fields":[{"id":"s","kind":"select","label":"Stage","options":["one","two","three","four","five","six"]}]}`))
	questions = UiBlockFallbackQuestions(spec)
	if len(questions) != 1 || questions[0].Options != nil || !strings.Contains(questions[0].Question, "- six") {
		t.Fatalf("select fallback: %+v", questions)
	}
	// Secret text fields ask as secret questions.
	spec, _ = NormalizeUiBlockSpec(uiBlockTestJSON(t, uiBlockFormSpecJSON))
	questions = UiBlockFallbackQuestions(spec)
	if len(questions) != 2 || !questions[0].IsSecret || questions[1].IsSecret {
		t.Fatalf("form fallback secrecy: %+v", questions)
	}
}

func TestParseHealthRequest(t *testing.T) {
	read := `{"action":"read","types":["steps","sleep"],"start":"2026-01-01T00:00:00.000Z","end":"2026-01-08T00:00:00.000Z","interval":"day"}`
	req, ok := ParseHealthRequest(uiBlockTestJSON(t, read))
	if !ok || req.Action != "read" || len(req.Types) != 2 {
		t.Fatalf("read request: ok=%v req=%+v", ok, req)
	}
	dup := `{"action":"read","types":["steps","steps"],"start":"2026-01-01T00:00:00.000Z","end":"2026-01-08T00:00:00.000Z","interval":"day"}`
	if _, ok := ParseHealthRequest(uiBlockTestJSON(t, dup)); ok {
		t.Fatal("duplicate types must be invalid")
	}
	write := `{"action":"write","entries":[{"type":"steps","value":5000,"start":"2026-01-01T10:00:00.000Z"},{"type":"workouts","activity":"running","start":"2026-01-01T10:00:00.000Z","end":"2026-01-01T11:00:00.000Z"}]}`
	req, ok = ParseHealthRequest(uiBlockTestJSON(t, write))
	if !ok || len(req.Entries) != 2 {
		t.Fatalf("write request: ok=%v req=%+v", ok, req)
	}
	badRange := `{"action":"write","entries":[{"type":"heartRate","value":10,"start":"2026-01-01T10:00:00.000Z"}]}`
	if _, ok := ParseHealthRequest(uiBlockTestJSON(t, badRange)); ok {
		t.Fatal("heartRate below range must be invalid")
	}
	badSpan := `{"action":"write","entries":[{"type":"sleep","start":"2026-01-01T10:00:00.000Z","end":"2026-01-03T11:00:00.000Z"}]}`
	if _, ok := ParseHealthRequest(uiBlockTestJSON(t, badSpan)); ok {
		t.Fatal("sleep span over 24h must be invalid")
	}
	copied := CopyHealthRequest(req)
	copied.Entries[0].Type = "mutated"
	if req.Entries[0].Type == "mutated" {
		t.Fatal("CopyHealthRequest must deep-copy entries")
	}
}

func uiBlockSourceMessage(id, blockJSON string) string {
	return `{"id":"` + id + `","uiBlock":` + blockJSON + `}`
}

func TestWithConversationUiBlocksStripsHostFields(t *testing.T) {
	blockJSON := `{"version":1,"blockId":"b1","spec":` + uiBlockFormSpecJSON +
		`,"state":{"status":"pending"},"apiKey":true,"location":true,` +
		`"vault":{"kind":"login"}}`
	source := uiBlockTestJSON(t, `{"messages":[`+uiBlockSourceMessage("m1", blockJSON)+`]}`)
	projected := uiBlockTestJSON(t, `{"messages":[{"id":"m1","text":"hi"},{"id":"m2","text":"yo"}]}`)
	out, err := WithConversationUiBlocks(projected, source)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	record := out.(map[string]any)
	messages := record["messages"].([]any)
	first := messages[0].(map[string]any)
	rawBlock, ok := first["uiBlock"].(map[string]any)
	if !ok {
		t.Fatalf("uiBlock not attached: %+v", first)
	}
	for _, stripped := range []string{"vault", "apiKey", "location", "health"} {
		if _, present := rawBlock[stripped]; present {
			t.Fatalf("v1 projection must strip %s: %+v", stripped, rawBlock)
		}
	}
	second := messages[1].(map[string]any)
	if _, present := second["uiBlock"]; present {
		t.Fatal("message without source block must stay untouched")
	}
	// Source inputs are not mutated.
	sourceRecord := source.(map[string]any)
	if _, present := sourceRecord["messages"].([]any)[0].(map[string]any)["uiBlock"]; !present {
		t.Fatal("source was mutated")
	}
}

func TestWithConversationUiBlocksInvalidAndFirstWins(t *testing.T) {
	bad := uiBlockSourceMessage("m1", `{"version":9}`)
	source := uiBlockTestJSON(t, `{"messages":[`+bad+`]}`)
	projected := uiBlockTestJSON(t, `{"messages":[{"id":"m1"}]}`)
	if _, err := WithConversationUiBlocks(projected, source); err == nil {
		t.Fatal("malformed source block must error")
	}
	// Newest source message wins for a repeated id (reverse walk).
	older := uiBlockSourceMessage("m1", `{"version":1,"blockId":"old","spec":`+uiBlockFormSpecJSON+`,"state":{"status":"pending"}}`)
	newer := uiBlockSourceMessage("m1", `{"version":1,"blockId":"new","spec":`+uiBlockFormSpecJSON+`,"state":{"status":"pending"}}`)
	source = uiBlockTestJSON(t, `{"messages":[`+older+`,`+newer+`]}`)
	out, err := WithConversationUiBlocks(projected, source)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	block := out.(map[string]any)["messages"].([]any)[0].(map[string]any)["uiBlock"].(map[string]any)
	if block["blockId"] != "new" {
		t.Fatalf("newest candidate must win, got blockId=%v", block["blockId"])
	}
}

func TestUiBlockSiblingReattach(t *testing.T) {
	// autoAnswer needs a confirm spec (it names an action); the
	// form facets use a form block, the auto-answer facet below
	// uses a confirm block.
	formBlock := `{"version":1,"blockId":"b1","spec":` + uiBlockFormSpecJSON +
		`,"state":{"status":"pending"},"apiKey":true,"location":true,"vault":{"kind":"login"},` +
		`"health":{"action":"write","entries":[{"type":"steps","value":10,"start":"2026-01-01T10:00:00.000Z"}]}}`
	source := uiBlockTestJSON(t, `{"messages":[`+uiBlockSourceMessage("m1", formBlock)+`]}`)
	projected := uiBlockTestJSON(t, `{"messages":[{"id":"m1","uiBlock":{"version":1,"blockId":"b1","spec":`+uiBlockFormSpecJSON+`,"state":{"status":"pending"}}}]}`)
	out, err := WithConversationUiBlocks(projected, source)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	AddUiBlockVaultRequests(out, source)
	AddUiBlockHealthRequests(out, source)
	AddUiBlockLocationRequests(out, source)
	block := out.(map[string]any)["messages"].([]any)[0].(map[string]any)["uiBlock"].(map[string]any)
	if _, present := block["vault"]; !present {
		t.Fatal("vault facet not re-attached")
	}
	if _, present := block["health"]; !present {
		t.Fatal("health facet not re-attached")
	}
	if block["location"] != true {
		t.Fatalf("location facet: %v", block["location"])
	}
	if _, present := block["apiKey"]; present {
		t.Fatal("apiKey has no sibling re-attach in Bun contracts; it stays stripped")
	}
	// A blockId mismatch never attaches.
	other := uiBlockTestJSON(t, `{"messages":[{"id":"m1","uiBlock":{"version":1,"blockId":"zz","spec":`+uiBlockFormSpecJSON+`,"state":{"status":"pending"}}}]}`)
	AddUiBlockVaultRequests(other, source)
	otherBlock := other.(map[string]any)["messages"].([]any)[0].(map[string]any)["uiBlock"].(map[string]any)
	if _, present := otherBlock["vault"]; present {
		t.Fatal("mismatched blockId must not attach")
	}
	// Auto-answer facet on a confirm block.
	confirmBlock := `{"version":1,"blockId":"b9","spec":` + uiBlockConfirmSpecJSON +
		`,"state":{"status":"pending","autoAnswer":{"actionId":"send","at":"2026-01-01T00:00:00.000Z"}}}`
	confirmSource := uiBlockTestJSON(t, `{"messages":[`+uiBlockSourceMessage("m9", confirmBlock)+`]}`)
	confirmProjected := uiBlockTestJSON(t, `{"messages":[{"id":"m9","uiBlock":{"version":1,"blockId":"b9","spec":`+uiBlockConfirmSpecJSON+`,"state":{"status":"pending"}}}]}`)
	out2, err := WithConversationUiBlocks(confirmProjected, confirmSource)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	AddUiBlockAutoAnswers(out2, confirmSource)
	block2 := out2.(map[string]any)["messages"].([]any)[0].(map[string]any)["uiBlock"].(map[string]any)
	state := block2["state"].(map[string]any)
	auto, ok := state["autoAnswer"].(map[string]any)
	if !ok || auto["actionId"] != "send" {
		t.Fatalf("autoAnswer facet: %+v", state)
	}
}

func TestWithAgentTaskUiBlocksPathGateAndEvent(t *testing.T) {
	blockJSON := `{"version":1,"blockId":"b1","spec":` + uiBlockFormSpecJSON + `,"state":{"status":"pending"}}`
	source := uiBlockTestJSON(t, `{"messages":[`+uiBlockSourceMessage("m1", blockJSON)+`]}`)
	projected := uiBlockTestJSON(t, `{"messages":[{"id":"m1"}]}`)
	out, err := WithAgentTaskUiBlocks("/v1/agent-tasks/list", projected, source)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	if _, present := out.(map[string]any)["messages"].([]any)[0].(map[string]any)["uiBlock"]; present {
		t.Fatal("non-read path must not attach")
	}
	out, err = WithAgentTaskUiBlocks("/v1/agent-tasks/read", projected, source)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	if _, present := out.(map[string]any)["messages"].([]any)[0].(map[string]any)["uiBlock"]; !present {
		t.Fatal("read path must attach")
	}
	event := map[string]any{
		"type":     "agent-task-conversation",
		"snapshot": uiBlockTestJSON(t, `{"messages":[{"id":"m1"}]}`),
	}
	eventSource := map[string]any{"snapshot": source}
	got, err := WithAgentTaskEventUiBlocks(event, eventSource)
	if err != nil {
		t.Fatalf("event projection: %v", err)
	}
	snapshot := got["snapshot"].(map[string]any)
	if _, present := snapshot["messages"].([]any)[0].(map[string]any)["uiBlock"]; !present {
		t.Fatal("event snapshot must attach")
	}
	other := map[string]any{"type": "something-else"}
	got, err = WithAgentTaskEventUiBlocks(other, eventSource)
	if err != nil || got["type"] != "something-else" {
		t.Fatalf("other events pass through: %v %v", got, err)
	}
}

func TestSharedLocationCodec(t *testing.T) {
	accuracy := 12.5
	encoded := EncodeSharedLocationAnswer(SharedLocation{
		Latitude: 38.7, Longitude: -9.1, AccuracyMeters: &accuracy,
		CapturedAt: "2026-01-01T00:00:00.000Z",
	})
	decoded, ok := DecodeSharedLocationAnswer(encoded)
	if !ok || decoded.Latitude != 38.7 || decoded.AccuracyMeters == nil || *decoded.AccuracyMeters != 12.5 {
		t.Fatalf("round trip: ok=%v decoded=%+v encoded=%s", ok, decoded, encoded)
	}
	if _, ok := DecodeSharedLocationAnswer(`{"latitude":91,"longitude":0,"accuracyMeters":null,"capturedAt":"2026-01-01T00:00:00.000Z"}`); ok {
		t.Fatal("latitude out of range must be invalid")
	}
	if _, ok := DecodeSharedLocationAnswer(`{"latitude":0,"longitude":0,"accuracyMeters":200000,"capturedAt":"2026-01-01T00:00:00.000Z"}`); ok {
		t.Fatal("accuracy over the limit must be invalid")
	}
	if _, ok := DecodeSharedLocationAnswer(`{"latitude":0,"longitude":0,"accuracyMeters":null,"capturedAt":"not-a-date"}`); ok {
		t.Fatal("bad capturedAt must be invalid")
	}
}

func TestDeclareUiBlocksCapabilitiesUnannounced(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	names := router.DeclareUiBlocksCapabilities()
	if len(names) != 7 {
		t.Fatalf("expected 7 family entries, got %v", names)
	}
	for _, name := range names {
		for _, cap := range router.Capabilities() {
			if cap == name {
				t.Fatalf("%s announced without the live producer", name)
			}
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate must pass with unannounced entries: %v", err)
	}
}
