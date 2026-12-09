package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// fakePendingInputSource is a recording PendingInputSource: holds
// leave the list when answered, so a second respond naturally
// answers ErrUnknownHeld, like the real ACP clients.
type fakePendingInputSource struct {
	holds         []*acp.PendingRequest
	approvalErr   error
	promptErr     error
	approvalCalls []fakeApprovalCall
	promptCalls   []fakePromptCall
}

type fakeApprovalCall struct {
	id       string
	decision string
}

type fakePromptCall struct {
	id      string
	answers map[string][]string
}

func (f *fakePendingInputSource) PendingRequests() []*acp.PendingRequest {
	out := make([]*acp.PendingRequest, len(f.holds))
	copy(out, f.holds)
	return out
}

func (f *fakePendingInputSource) RespondToApproval(id json.RawMessage, decision string) error {
	f.approvalCalls = append(f.approvalCalls, fakeApprovalCall{id: string(id), decision: decision})
	if f.approvalErr != nil {
		return f.approvalErr
	}
	for i, hold := range f.holds {
		if pendingInputKey(hold.ID) == pendingInputKey(id) && !hold.IsQuestion() {
			f.holds = append(f.holds[:i], f.holds[i+1:]...)
			return nil
		}
	}
	return acp.ErrUnknownHeld
}

func (f *fakePendingInputSource) RespondToPrompt(id json.RawMessage, answers map[string][]string) error {
	f.promptCalls = append(f.promptCalls, fakePromptCall{id: string(id), answers: answers})
	if f.promptErr != nil {
		return f.promptErr
	}
	for i, hold := range f.holds {
		if pendingInputKey(hold.ID) == pendingInputKey(id) && hold.IsQuestion() {
			f.holds = append(f.holds[:i], f.holds[i+1:]...)
			return nil
		}
	}
	return acp.ErrUnknownHeld
}

// pendingHold builds one held request the way registerPending does:
// Key is the registry key of ID, QuestionID is q<seq>.
func pendingHold(id, agentID, toolKind, title string, rawInput any, options []acp.PendingOption) *acp.PendingRequest {
	var titlePtr *string
	if title != "" {
		titlePtr = &title
	}
	return &acp.PendingRequest{
		ID:         json.RawMessage(id),
		Key:        pendingInputKey(json.RawMessage(id)),
		QuestionID: "q1",
		AgentID:    agentID,
		ThreadID:   "th1",
		TurnID:     "turn1",
		Cwd:        "/work",
		ToolKind:   toolKind,
		Title:      titlePtr,
		RawInput:   rawInput,
		Options:    options,
	}
}

func approvalHold(id, agentID string) *acp.PendingRequest {
	return pendingHold(id, agentID, "execute", "Run ls", "ls -la", []acp.PendingOption{
		{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
		{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
	})
}

func questionHold(id, agentID string) *acp.PendingRequest {
	return pendingHold(id, agentID, "execute", "Which package manager?", nil, []acp.PendingOption{
		{OptionID: "npm", Name: "npm", Kind: "answer"},
		{OptionID: "bun", Name: "bun", Kind: "answer"},
	})
}

type resolvedCall struct {
	kind    string
	id      string
	agentID string
}

// pendingInputsFixture builds a router (fake store, agents a1/a2)
// with the pending-inputs surface attached over src. The resolved
// log is returned for assertions.
func pendingInputsFixture(t *testing.T, src *fakePendingInputSource) (*Router, *[]resolvedCall) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	store.addAgent("a2", `{"id":"a2","name":"Two"}`)
	router := NewRouter(store, "test")
	var resolved []resolvedCall
	attached := router.WithPendingInputs(src, nil, func(kind string, requestID json.RawMessage, agentID string) {
		resolved = append(resolved, resolvedCall{kind: kind, id: string(requestID), agentID: agentID})
	})
	if len(attached) != 2 || attached[0] != PendingApprovalCapability || attached[1] != PendingPromptsCapability {
		t.Fatalf("attached = %v, want the two pending capabilities", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithPendingInputs: %v", err)
	}
	return router, &resolved
}

func pendingBodyMap(t *testing.T, res Result) map[string]any {
	t.Helper()
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	return out
}

// TestPendingInputsUnattached: without WithPendingInputs the append
// pattern (WithAgentMemories mirror) leaves no routes — 404s — and
// a nil source attaches nothing.
func TestPendingInputsUnattached(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	for _, path := range []string{PendingApprovalReadRoute, PendingPromptsListRoute, PromptRespondRoute, ApprovalRespondRoute} {
		if res := dispatchJSON(t, router, "POST", path, `{}`); res.Status != 404 {
			t.Errorf("%s unattached status = %d, want 404", path, res.Status)
		}
	}
	if attached := router.WithPendingInputs(nil, nil, nil); attached != nil {
		t.Fatalf("nil source attached = %v, want nil", attached)
	}
	if res := dispatchJSON(t, router, "POST", PendingPromptsListRoute, `{}`); res.Status != 404 {
		t.Errorf("list after nil attach status = %d, want 404", res.Status)
	}
}

// TestPendingApprovalRead covers the read projection: numeric and
// string request ids pass through verbatim, and the command only
// rides for command holds with a string rawInput.
func TestPendingApprovalRead(t *testing.T) {
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{
		approvalHold("7", "a1"),
		pendingHold(`"req-9"`, "a1", "edit", "Edit file", nil, []acp.PendingOption{
			{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
		}),
	}}
	router, _ := pendingInputsFixture(t, src)

	res := dispatchJSON(t, router, "POST", PendingApprovalReadRoute, `{"agentId":"a1","requestId":7}`)
	if res.Status != 200 {
		t.Fatalf("read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	body := pendingBodyMap(t, res)
	approval, _ := body["approval"].(map[string]any)
	raw, _ := json.Marshal(approval["requestId"])
	if string(raw) != "7" {
		t.Fatalf("requestId = %s, want numeric 7 passthrough", raw)
	}
	if approval["agentId"] != "a1" || approval["threadId"] != "th1" || approval["turnId"] != "turn1" {
		t.Fatalf("approval identity = %v", approval)
	}
	if approval["kind"] != "command" || approval["command"] != "ls -la" || approval["cwd"] != "/work" {
		t.Fatalf("approval command shape = %v", approval)
	}
	if approval["reason"] != "Run ls" {
		t.Fatalf("reason = %v, want the tool title", approval["reason"])
	}
	if approval["grantRoot"] != nil || approval["permissions"] != nil {
		t.Fatalf("grantRoot/permissions = %v/%v, want null", approval["grantRoot"], approval["permissions"])
	}

	// String id stays a string; a non-command hold carries no command.
	res = dispatchJSON(t, router, "POST", PendingApprovalReadRoute, `{"agentId":"a1","requestId":"req-9"}`)
	if res.Status != 200 {
		t.Fatalf("string read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	approval, _ = pendingBodyMap(t, res)["approval"].(map[string]any)
	raw, _ = json.Marshal(approval["requestId"])
	if string(raw) != `"req-9"` {
		t.Fatalf("requestId = %s, want string passthrough", raw)
	}
	if approval["kind"] != "file-change" || approval["command"] != nil {
		t.Fatalf("file-change shape = %v, want command null", approval)
	}
}

// TestPendingApprovalReadInactive: unknown ids, another agent's
// approval and a question hold all answer the Bun 409.
func TestPendingApprovalReadInactive(t *testing.T) {
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{
		approvalHold("7", "a2"),
		questionHold("8", "a1"),
	}}
	router, _ := pendingInputsFixture(t, src)
	for _, tc := range []struct{ name, body string }{
		{"unknown id", `{"agentId":"a1","requestId":99}`},
		{"wrong agent", `{"agentId":"a1","requestId":7}`},
		{"question is not an approval", `{"agentId":"a1","requestId":8}`},
	} {
		if res := dispatchJSON(t, router, "POST", PendingApprovalReadRoute, tc.body); res.Status != 409 {
			t.Errorf("%s status = %d, want 409", tc.name, res.Status)
		}
	}
}

// TestPendingPromptsList covers the list projection: approvals are
// skipped, options cap at five present-labelled entries, and the
// question fields ride the contract shape.
func TestPendingPromptsList(t *testing.T) {
	hold := questionHold("42", "a1")
	hold.Options = []acp.PendingOption{
		{OptionID: "1", Name: "npm", Kind: "answer"},
		{OptionID: "2", Name: "bun", Kind: "answer"},
		{OptionID: "3", Name: "pnpm", Kind: "answer"},
		{OptionID: "4", Name: "yarn", Kind: "answer"},
		{OptionID: "5", Name: "deno", Kind: "answer"},
		{OptionID: "6", Name: "extra", Kind: "answer"},
	}
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{approvalHold("7", "a1"), hold}}
	router, _ := pendingInputsFixture(t, src)

	res := dispatchJSON(t, router, "POST", PendingPromptsListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200 (%v)", res.Status, res.Body)
	}
	prompts, _ := pendingBodyMap(t, res)["prompts"].([]any)
	if len(prompts) != 1 {
		t.Fatalf("prompts = %v, want only the question hold", prompts)
	}
	prompt, _ := prompts[0].(map[string]any)
	if prompt["agentId"] != "a1" || prompt["threadId"] != "th1" || prompt["turnId"] != "turn1" {
		t.Fatalf("prompt identity = %v", prompt)
	}
	raw, _ := json.Marshal(prompt["requestId"])
	if string(raw) != "42" {
		t.Fatalf("requestId = %s, want numeric 42", raw)
	}
	questions, _ := prompt["questions"].([]any)
	if len(questions) != 1 {
		t.Fatalf("questions = %v, want one per hold", questions)
	}
	question, _ := questions[0].(map[string]any)
	if question["id"] != "q1" || question["header"] != "Which package manager?" || question["question"] != "Which package manager?" {
		t.Fatalf("question = %v", question)
	}
	if question["isSecret"] != false || question["multiSelect"] != false {
		t.Fatalf("isSecret/multiSelect = %v/%v, want false/false", question["isSecret"], question["multiSelect"])
	}
	if _, present := question["detail"]; present {
		t.Fatalf("detail present in %v, want omitted", question)
	}
	options, _ := question["options"].([]any)
	if len(options) != 5 {
		t.Fatalf("options = %v, want capped at 5", options)
	}
	first, _ := options[0].(map[string]any)
	if first["label"] != "npm" || first["description"] != "" {
		t.Fatalf("first option = %v, want {npm, \"\"}", first)
	}
}

// TestPendingPromptsListCap: the list stops at 200 prompts.
func TestPendingPromptsListCap(t *testing.T) {
	src := &fakePendingInputSource{}
	for i := 0; i < 205; i++ {
		src.holds = append(src.holds, questionHold(fmt.Sprintf("%d", i+1), "a1"))
	}
	router, _ := pendingInputsFixture(t, src)
	res := dispatchJSON(t, router, "POST", PendingPromptsListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200", res.Status)
	}
	prompts, _ := pendingBodyMap(t, res)["prompts"].([]any)
	if len(prompts) != 200 {
		t.Fatalf("prompts = %d, want cap 200", len(prompts))
	}
}

// TestPendingInputsTruncation: approval command truncates at
// 100_000 UTF-16 units; a long prompt title truncates to the
// runtime bounds the app decoder keeps (header 80, question 240).
func TestPendingInputsTruncation(t *testing.T) {
	long := strings.Repeat("a", pendingApprovalTextLimit+5)
	approval := pendingHold("7", "a1", "execute", "Run", long, []acp.PendingOption{
		{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
	})
	question := questionHold("8", "a1")
	titlePtr := strings.Repeat("b", 300)
	question.Title = &titlePtr
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{approval, question}}
	router, _ := pendingInputsFixture(t, src)

	res := dispatchJSON(t, router, "POST", PendingApprovalReadRoute, `{"agentId":"a1","requestId":7}`)
	approvalBody, _ := pendingBodyMap(t, res)["approval"].(map[string]any)
	if cmd, _ := approvalBody["command"].(string); utf16Len(cmd) != pendingApprovalTextLimit {
		t.Fatalf("command units = %d, want %d", utf16Len(cmd), pendingApprovalTextLimit)
	}

	res = dispatchJSON(t, router, "POST", PendingPromptsListRoute, `{}`)
	prompts, _ := pendingBodyMap(t, res)["prompts"].([]any)
	questionBody, _ := prompts[0].(map[string]any)["questions"].([]any)[0].(map[string]any)
	if got := utf16Len(questionBody["header"].(string)); got != pendingPromptHeaderLimit {
		t.Fatalf("header units = %d, want %d", got, pendingPromptHeaderLimit)
	}
	if got := utf16Len(questionBody["question"].(string)); got != pendingPromptTextLimit {
		t.Fatalf("question units = %d, want %d", got, pendingPromptTextLimit)
	}
}

// TestRespondApprovalForwards: accept forwards to the source, the
// answer is 204, onResolved fires once, and a second answer to the
// same id is the 409 double-answer.
func TestRespondApprovalForwards(t *testing.T) {
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{approvalHold("7", "a1")}}
	router, resolved := pendingInputsFixture(t, src)

	res := dispatchJSON(t, router, "POST", ApprovalRespondRoute, `{"requestId":7,"decision":"accept"}`)
	if res.Status != 204 {
		t.Fatalf("respond status = %d, want 204 (%v)", res.Status, res.Body)
	}
	if res.Body != nil {
		t.Fatalf("respond body = %v, want nil", res.Body)
	}
	if len(src.approvalCalls) != 1 || src.approvalCalls[0].decision != "accept" || src.approvalCalls[0].id != "7" {
		t.Fatalf("approval calls = %+v, want one accept for 7", src.approvalCalls)
	}
	if len(*resolved) != 1 || (*resolved)[0].kind != "approval" || (*resolved)[0].id != "7" || (*resolved)[0].agentID != "a1" {
		t.Fatalf("resolved = %+v, want one approval/a1", *resolved)
	}

	// Double answer: the hold is gone, the source answers
	// ErrUnknownHeld and the route maps it to 409 without resolving.
	res = dispatchJSON(t, router, "POST", ApprovalRespondRoute, `{"requestId":7,"decision":"decline"}`)
	if res.Status != 409 {
		t.Fatalf("double respond status = %d, want 409", res.Status)
	}
	if len(*resolved) != 1 {
		t.Fatalf("resolved after double = %+v, want still one", *resolved)
	}
}

// TestRespondPromptForwards: answers forward verbatim to the source
// and resolve with kind prompt.
func TestRespondPromptForwards(t *testing.T) {
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{questionHold(`"q-req"`, "a2")}}
	router, resolved := pendingInputsFixture(t, src)

	res := dispatchJSON(t, router, "POST", PromptRespondRoute, `{"requestId":"q-req","answers":{"q1":["bun","npm"]}}`)
	if res.Status != 204 {
		t.Fatalf("respond status = %d, want 204 (%v)", res.Status, res.Body)
	}
	if len(src.promptCalls) != 1 {
		t.Fatalf("prompt calls = %+v, want one", src.promptCalls)
	}
	got := src.promptCalls[0].answers["q1"]
	if len(got) != 2 || got[0] != "bun" || got[1] != "npm" {
		t.Fatalf("answers[q1] = %v, want [bun npm]", got)
	}
	if len(*resolved) != 1 || (*resolved)[0].kind != "prompt" || (*resolved)[0].agentID != "a2" {
		t.Fatalf("resolved = %+v, want one prompt/a2", *resolved)
	}
}

// TestRespondUnknownHeld: both respond routes map ErrUnknownHeld to
// 409 — for an unknown id and for a hold of the other kind. A forced
// source error passes through as the dispatcher's 500.
func TestRespondUnknownHeld(t *testing.T) {
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{
		approvalHold("7", "a1"),
		questionHold("8", "a1"),
	}}
	router, resolved := pendingInputsFixture(t, src)
	for _, tc := range []struct{ name, path, body string }{
		{"unknown prompt", PromptRespondRoute, `{"requestId":99,"answers":{}}`},
		{"unknown approval", ApprovalRespondRoute, `{"requestId":99,"decision":"accept"}`},
		{"prompt route on approval hold", PromptRespondRoute, `{"requestId":7,"answers":{}}`},
		{"approval route on question hold", ApprovalRespondRoute, `{"requestId":8,"decision":"accept"}`},
	} {
		if res := dispatchJSON(t, router, "POST", tc.path, tc.body); res.Status != 409 {
			t.Errorf("%s status = %d, want 409", tc.name, res.Status)
		}
	}
	if len(*resolved) != 0 {
		t.Fatalf("resolved = %+v, want none", *resolved)
	}

	src.approvalErr = errors.New("boom")
	if res := dispatchJSON(t, router, "POST", ApprovalRespondRoute, `{"requestId":7,"decision":"accept"}`); res.Status != 500 {
		t.Fatalf("forced error status = %d, want 500", res.Status)
	}
}

// TestPendingInputsHidden: a hidden agent's approval reads 404, its
// prompt drops from the list, and responding to its hold is 404
// without the source ever being called.
func TestPendingInputsHidden(t *testing.T) {
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{
		approvalHold("7", "a1"),
		questionHold("8", "a1"),
		questionHold("9", "a2"),
	}}
	router, _ := pendingInputsFixture(t, src)
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	ctx := context.Background()

	if res := router.Dispatch(ctx, "POST", PendingApprovalReadRoute, json.RawMessage(`{"agentId":"a1","requestId":7}`)); res.Status != 404 {
		t.Fatalf("hidden read status = %d, want 404", res.Status)
	}
	res := router.Dispatch(ctx, "POST", PendingPromptsListRoute, json.RawMessage(`{}`))
	prompts, _ := pendingBodyMap(t, res)["prompts"].([]any)
	if len(prompts) != 1 {
		t.Fatalf("list with hidden = %v prompts, want only a2", len(prompts))
	}
	if res := router.Dispatch(ctx, "POST", ApprovalRespondRoute, json.RawMessage(`{"requestId":7,"decision":"accept"}`)); res.Status != 404 {
		t.Fatalf("hidden respond approval status = %d, want 404", res.Status)
	}
	if res := router.Dispatch(ctx, "POST", PromptRespondRoute, json.RawMessage(`{"requestId":8,"answers":{"q1":["npm"]}}`)); res.Status != 404 {
		t.Fatalf("hidden respond prompt status = %d, want 404", res.Status)
	}
	if len(src.approvalCalls) != 0 || len(src.promptCalls) != 0 {
		t.Fatalf("source called for hidden holds: %+v %+v", src.approvalCalls, src.promptCalls)
	}
}

// TestPendingInputsValidation: the contract decoders refuse bad
// decisions, bad request ids, oversize answers and oversize key
// counts with 400 before the source is touched.
func TestPendingInputsValidation(t *testing.T) {
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{questionHold("8", "a1")}}
	router, _ := pendingInputsFixture(t, src)

	manyKeys := make(map[string][]string, 33)
	for i := 0; i < 33; i++ {
		manyKeys[fmt.Sprintf("q%d", i)] = []string{"x"}
	}
	manyKeysRaw, _ := json.Marshal(manyKeys)
	oversizeTotal := strings.Repeat("x", pendingPromptAnswersTotal+1)

	for _, tc := range []struct{ name, path, body string }{
		{"bad decision", ApprovalRespondRoute, `{"requestId":8,"decision":"maybe"}`},
		{"bool requestId", ApprovalRespondRoute, `{"requestId":true,"decision":"accept"}`},
		{"empty string requestId", PromptRespondRoute, `{"requestId":"","answers":{}}`},
		{"object requestId", PromptRespondRoute, `{"requestId":{},"answers":{}}`},
		{"extra key", ApprovalRespondRoute, `{"requestId":8,"decision":"accept","x":1}`},
		{"missing answers", PromptRespondRoute, `{"requestId":8}`},
		{"answers not object", PromptRespondRoute, `{"requestId":8,"answers":[]}`},
		{"answer not strings", PromptRespondRoute, `{"requestId":8,"answers":{"q1":[1]}}`},
		{"too many keys", PromptRespondRoute, `{"requestId":8,"answers":` + string(manyKeysRaw) + `}`},
		{"oversize total", PromptRespondRoute, `{"requestId":8,"answers":{"q1":["` + oversizeTotal + `"]}}`},
		{"read missing requestId", PendingApprovalReadRoute, `{"agentId":"a1"}`},
		{"read bad agentId", PendingApprovalReadRoute, `{"agentId":"","requestId":8}`},
		{"list non-empty body", PendingPromptsListRoute, `{"x":1}`},
	} {
		if res := dispatchJSON(t, router, "POST", tc.path, tc.body); res.Status != 400 {
			t.Errorf("%s status = %d, want 400 (%v)", tc.name, res.Status, tc.body)
		}
	}
	if len(src.approvalCalls) != 0 || len(src.promptCalls) != 0 {
		t.Fatalf("source called on invalid input: %+v %+v", src.approvalCalls, src.promptCalls)
	}
}

// TestPendingInputsPeerGate: a peer whose claimed capabilities lack
// the pending capability gets the honest 400 on read/list; the
// baseline respond routes carry no gate. A nil capability list
// (local socket) passes, mirroring voice transcription.
func TestPendingInputsPeerGate(t *testing.T) {
	src := &fakePendingInputSource{holds: []*acp.PendingRequest{
		approvalHold("7", "a1"),
		questionHold("8", "a1"),
	}}
	router, _ := pendingInputsFixture(t, src)
	ctx := context.Background()
	noCaps := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Capabilities: []string{}}

	if res := router.DispatchPeer(ctx, "POST", PendingApprovalReadRoute, noCaps, json.RawMessage(`{"agentId":"a1","requestId":7}`)); res.Status != 400 {
		t.Errorf("read no-cap status = %d, want 400", res.Status)
	}
	if res := router.DispatchPeer(ctx, "POST", PendingPromptsListRoute, noCaps, json.RawMessage(`{}`)); res.Status != 400 {
		t.Errorf("list no-cap status = %d, want 400", res.Status)
	}
	// The baseline respond routes are ungated (Bun route-agents).
	if res := router.DispatchPeer(ctx, "POST", ApprovalRespondRoute, noCaps, json.RawMessage(`{"requestId":7,"decision":"decline"}`)); res.Status != 204 {
		t.Errorf("respond no-cap status = %d, want 204", res.Status)
	}

	withCaps := noCaps
	withCaps.Capabilities = []string{PendingApprovalCapability, PendingPromptsCapability}
	src.holds = append(src.holds, approvalHold("7", "a1"))
	if res := router.DispatchPeer(ctx, "POST", PendingApprovalReadRoute, withCaps, json.RawMessage(`{"agentId":"a1","requestId":7}`)); res.Status != 200 {
		t.Errorf("read with-cap status = %d, want 200", res.Status)
	}
	if res := router.Dispatch(ctx, "POST", PendingPromptsListRoute, json.RawMessage(`{}`)); res.Status != 200 {
		t.Errorf("list local status = %d, want 200", res.Status)
	}
}
