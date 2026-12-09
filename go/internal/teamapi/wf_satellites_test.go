package teamapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// wfFakeTextGenerator is the hermetic WorkflowTextGenerator: it
// records calls, answers from a queue (then "ok"), and can block
// on a gate while tracking peak concurrency for the generation
// lock test.
type wfFakeTextGenerator struct {
	mu       sync.Mutex
	calls    []WorkflowTextRequest
	queue    []string
	err      error
	gate     chan struct{}
	entered  chan struct{}
	inflight atomic.Int32
	peak     atomic.Int32
	started  atomic.Int32
}

func (f *wfFakeTextGenerator) GenerateWorkflowText(ctx context.Context, req WorkflowTextRequest) (string, error) {
	f.started.Add(1)
	current := f.inflight.Add(1)
	for {
		peak := f.peak.Load()
		if current <= peak || f.peak.CompareAndSwap(peak, current) {
			break
		}
	}
	defer f.inflight.Add(-1)
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	if f.entered != nil {
		select {
		case f.entered <- struct{}{}:
		default:
		}
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	if len(f.queue) > 0 {
		answer := f.queue[0]
		f.queue = f.queue[1:]
		return answer, nil
	}
	return "ok", nil
}

func (f *wfFakeTextGenerator) snapshot() []WorkflowTextRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WorkflowTextRequest(nil), f.calls...)
}

type wfFakeMediaGenerator struct {
	mu    sync.Mutex
	calls []WorkflowMediaRequest
	id    string
	err   error
}

func (f *wfFakeMediaGenerator) GenerateWorkflowMedia(_ context.Context, req WorkflowMediaRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if f.err != nil {
		return "", f.err
	}
	return f.id, nil
}

func (f *wfFakeMediaGenerator) snapshot() []WorkflowMediaRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WorkflowMediaRequest(nil), f.calls...)
}

type wfFakeOutputPoster struct {
	mu     sync.Mutex
	calls  []WorkflowOutputRequest
	result WorkflowOutputResult
	err    error
}

func (f *wfFakeOutputPoster) PostWorkflowOutput(_ context.Context, req WorkflowOutputRequest) (WorkflowOutputResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	return f.result, f.err
}

func (f *wfFakeOutputPoster) snapshot() []WorkflowOutputRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WorkflowOutputRequest(nil), f.calls...)
}

type wfFakeAnswerSource struct {
	mu     sync.Mutex
	calls  int
	answer map[string]any
	err    error
}

func (f *wfFakeAnswerSource) WorkflowAnswers(_ context.Context, _ WorkflowTurnRequest) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.answer, f.err
}

type wfFakeAgentRunner struct {
	mu    sync.Mutex
	calls []WorkflowTurnRequest
}

func (f *wfFakeAgentRunner) RunStep(_ context.Context, req WorkflowTurnRequest) (WorkflowTurnResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	return WorkflowTurnResult{Status: workflowTurnCompleted, Output: "agent-ok"}, nil
}

func (f *wfFakeAgentRunner) InterruptStep(_ context.Context, _ WorkflowInterruptRequest) bool {
	return true
}

func wfSatelliteRequest(kind, input string, fields map[string]any) WorkflowTurnRequest {
	if fields == nil {
		fields = map[string]any{}
	}
	return WorkflowTurnRequest{
		WorkflowID: "wf-1",
		StepID:     "step-1",
		NodeID:     "node-1",
		Kind:       kind,
		Input:      input,
		Node:       WorkflowNode{ID: "node-1", Kind: kind, Fields: fields},
		Timeout:    time.Second,
	}
}

func TestWorkflowSatelliteLLMPlain(t *testing.T) {
	text := &wfFakeTextGenerator{queue: []string{"the reply"}}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Text: text})
	req := wfSatelliteRequest("llm", "payload", map[string]any{
		"system": "sys", "prompt": "do it", "effort": "turbo", "model": "m1",
	})
	result, err := runner.RunStep(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != workflowTurnCompleted || result.Output != "the reply" {
		t.Fatalf("result = %+v, want completed verbatim reply", result)
	}
	calls := text.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	if calls[0].Prompt != "sys\n\ndo it\n\n--- input ---\npayload" {
		t.Fatalf("prompt = %q", calls[0].Prompt)
	}
	if calls[0].Model == nil || *calls[0].Model != "m1" || calls[0].Effort != nil {
		t.Fatalf("choice = %+v, want model m1 and nil effort for an unknown effort word", calls[0])
	}
}

func TestWorkflowSatelliteLLMAnswerSpec(t *testing.T) {
	text := &wfFakeTextGenerator{queue: []string{`{"count":2,"name":"x"}`}}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Text: text})
	req := wfSatelliteRequest("llm", "", map[string]any{
		"prompt": "go", "answer": "name: text\ncount: integer",
	})
	result, _ := runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnCompleted || result.Output != `{"name":"x","count":2}` {
		t.Fatalf("result = %+v, want checked answer JSON in field order", result)
	}
	calls := text.snapshot()
	if len(calls) != 1 || !strings.Contains(calls[0].Prompt, "Answer with only one JSON object") ||
		len(calls[0].AnswerFields) != 2 {
		t.Fatalf("calls = %+v, want one contract-carrying call", calls)
	}
}

func TestWorkflowSatelliteLLMAnswerFixRetry(t *testing.T) {
	text := &wfFakeTextGenerator{queue: []string{"not json", `{"name":"x","count":2}`}}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Text: text})
	req := wfSatelliteRequest("llm", "", map[string]any{
		"prompt": "go", "answer": "name: text\ncount: integer",
	})
	result, _ := runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnCompleted || result.Output != `{"name":"x","count":2}` {
		t.Fatalf("result = %+v, want completed after one fix", result)
	}
	calls := text.snapshot()
	if len(calls) != 2 || !strings.Contains(calls[1].Prompt, "--- your answer ---\nnot json") {
		t.Fatalf("calls = %d prompts %q, want fix prompt quoting the first reply", len(calls), calls[1].Prompt)
	}
}

func TestWorkflowSatelliteLLMAnswerInvalidTwice(t *testing.T) {
	text := &wfFakeTextGenerator{queue: []string{`{}`, `{}`}}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Text: text})
	req := wfSatelliteRequest("llm", "", map[string]any{
		"prompt": "go", "answer": "name: text\ncount: integer",
	})
	result, _ := runner.RunStep(context.Background(), req)
	want := "The answer did not have the fields that this step asks for: name, count. Run the step again."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q", result, want)
	}
}

func TestWorkflowSatelliteLLMNoProducerAndInterrupt(t *testing.T) {
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{})
	result, _ := runner.RunStep(context.Background(), wfSatelliteRequest("llm", "x", nil))
	if result.Status != workflowTurnFailed ||
		result.Error != "workflow step kind llm has no producer in this host" {
		t.Fatalf("result = %+v, want honest no-producer failure", result)
	}

	cancelled := &wfFakeTextGenerator{err: fmt.Errorf("prompt: %w", context.Canceled)}
	runner = NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Text: cancelled})
	result, _ = runner.RunStep(context.Background(), wfSatelliteRequest("llm", "x", nil))
	if result.Status != workflowTurnInterrupted {
		t.Fatalf("result = %+v, want interrupted on context cancel", result)
	}
}

func TestWorkflowSatelliteGenerationLockSerializes(t *testing.T) {
	text := &wfFakeTextGenerator{gate: make(chan struct{}), entered: make(chan struct{}, 8)}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Text: text})
	var attempted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			attempted.Add(1)
			_, _ = runner.RunStep(context.Background(), wfSatelliteRequest("llm", "x", nil))
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for attempted.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if attempted.Load() != 4 {
		close(text.gate)
		wg.Wait()
		t.Fatalf("attempted = %d goroutines never started", attempted.Load())
	}
	// Give every goroutine the chance to pile into the generator;
	// the generation lock must keep exactly one inside.
	time.Sleep(50 * time.Millisecond)
	close(text.gate)
	wg.Wait()
	if peak := text.peak.Load(); peak != 1 {
		t.Fatalf("peak concurrent generations = %d, want 1 (Bun generationLock)", peak)
	}
	if calls := text.snapshot(); len(calls) != 4 {
		t.Fatalf("calls = %d, want 4 serialized generations", len(calls))
	}
}

func TestWorkflowSatelliteConditionCheck(t *testing.T) {
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{})
	req := wfSatelliteRequest("condition", `{"priority":"high","count":3}`, map[string]any{
		"check": "priority = high and count > 2",
	})
	result, _ := runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnCompleted || result.Branch == nil || *result.Branch != "yes" ||
		result.Output != req.Input {
		t.Fatalf("result = %+v, want completed branch yes with input output", result)
	}

	req.Node.Fields["check"] = "priority = low"
	result, _ = runner.RunStep(context.Background(), req)
	if result.Branch == nil || *result.Branch != "no" {
		t.Fatalf("result = %+v, want branch no", result)
	}

	req.Node.Fields["check"] = "priority ="
	result, _ = runner.RunStep(context.Background(), req)
	want := "The check of this step is not valid. Correct it, then run the step again."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q", result, want)
	}
}

func TestWorkflowSatelliteConditionCheckAnswerSeam(t *testing.T) {
	answers := &wfFakeAnswerSource{answer: map[string]any{"urgent": true}}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Answers: answers})
	req := wfSatelliteRequest("condition", "plain text input", map[string]any{"check": "urgent"})
	result, _ := runner.RunStep(context.Background(), req)
	if result.Branch == nil || *result.Branch != "yes" {
		t.Fatalf("result = %+v, want branch yes from the answer seam", result)
	}
	answers.mu.Lock()
	defer answers.mu.Unlock()
	if answers.calls != 1 {
		t.Fatalf("answer seam calls = %d, want 1", answers.calls)
	}
}

func TestWorkflowSatelliteConditionRule(t *testing.T) {
	text := &wfFakeTextGenerator{queue: []string{"Yes, it does."}}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Text: text})
	req := wfSatelliteRequest("condition", "the data", map[string]any{"rule": "the data is ready"})
	result, _ := runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnCompleted || result.Branch == nil || *result.Branch != "yes" ||
		result.Output != "the data" {
		t.Fatalf("result = %+v, want branch yes with input output", result)
	}
	prompt := text.snapshot()[0].Prompt
	if !strings.Contains(prompt, "Condition: the data is ready") || !strings.Contains(prompt, "--- input ---\nthe data") {
		t.Fatalf("prompt = %q", prompt)
	}

	unclear := &wfFakeTextGenerator{queue: []string{"maybe"}}
	runner = NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Text: unclear})
	result, _ = runner.RunStep(context.Background(), req)
	want := "The model did not answer yes or no."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q", result, want)
	}

	runner = NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{})
	result, _ = runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnFailed ||
		result.Error != "workflow step kind condition has no producer in this host" {
		t.Fatalf("result = %+v, want honest no-producer failure", result)
	}
}

func TestWorkflowSatelliteImage(t *testing.T) {
	media := &wfFakeMediaGenerator{id: "att-1"}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Media: media})

	// Empty request settles before any producer question (Bun order).
	result, _ := runner.RunStep(context.Background(), wfSatelliteRequest("image", "", map[string]any{}))
	wantEmpty := "Write a description, or run the steps before this one so that a text or a picture comes in."
	if result.Status != workflowTurnFailed || result.Error != wantEmpty {
		t.Fatalf("result = %+v, want failed %q", result, wantEmpty)
	}

	// No producer wired: Bun's nodeUnsupported branch.
	noProducer := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{})
	result, _ = noProducer.RunStep(context.Background(),
		wfSatelliteRequest("image", "", map[string]any{"prompt": "a cat"}))
	wantUnsupported := "This version of OpenBot cannot run image, file and message steps yet."
	if result.Status != workflowTurnFailed || result.Error != wantUnsupported {
		t.Fatalf("result = %+v, want failed %q", result, wantUnsupported)
	}

	// Unknown model id (not in the built-in table, no live catalog).
	result, _ = runner.RunStep(context.Background(),
		wfSatelliteRequest("image", "", map[string]any{"prompt": "a cat", "model": "nope-model"}))
	wantUnavailable := "The model of this step is not available. Choose a different model for this step."
	if result.Status != workflowTurnFailed || result.Error != wantUnavailable {
		t.Fatalf("result = %+v, want failed %q", result, wantUnavailable)
	}
	if calls := media.snapshot(); len(calls) != 0 {
		t.Fatalf("media calls = %d, want none before model resolution", len(calls))
	}

	// Happy path: default built-in image model.
	result, _ = runner.RunStep(context.Background(),
		wfSatelliteRequest("image", "furry", map[string]any{"prompt": "a cat"}))
	if result.Status != workflowTurnCompleted || result.Output != "att-1" {
		t.Fatalf("result = %+v, want completed att-1", result)
	}
	calls := media.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	call := calls[0]
	if call.Provider != "codex" || call.Model != "gpt-image" || call.CatalogID != "gpt-image" ||
		call.Kind != "image" || call.JobID != "step-1" || call.Specs.Aspect != "1:1" {
		t.Fatalf("media request = %+v", call)
	}
	if !strings.Contains(call.Prompt, "Make one image, aspect ratio 1:1.") ||
		!strings.Contains(call.Prompt, "a cat") || !strings.Contains(call.Prompt, "--- input ---\nfurry") {
		t.Fatalf("media prompt = %q", call.Prompt)
	}
}

func TestWorkflowSatelliteImageVideoVoiceAndErrors(t *testing.T) {
	media := &wfFakeMediaGenerator{id: "att-v"}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Media: media})
	req := wfSatelliteRequest("image", "", map[string]any{
		"media": "video", "model": "grok-imagine", "prompt": "wave", "voice": "ara", "duration": float64(9),
	})
	result, _ := runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnCompleted || result.Output != "att-v" {
		t.Fatalf("result = %+v, want completed att-v", result)
	}
	call := media.snapshot()[0]
	if call.Kind != "video" || call.Provider != "grok" || call.Voice == nil || *call.Voice != "ara" ||
		call.Specs.Duration != 10 {
		t.Fatalf("media request = %+v, want grok video voice ara 10s", call)
	}
	if call.Prompt != "Make one video of 10 seconds at 720p, aspect ratio 1:1.\n\nwave" {
		t.Fatalf("media prompt = %q", call.Prompt)
	}

	failing := &wfFakeMediaGenerator{err: errors.New("provider down")}
	runner = NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Media: failing})
	result, _ = runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnFailed || result.Error != "provider down" {
		t.Fatalf("result = %+v, want failed with seam text", result)
	}

	empty := &wfFakeMediaGenerator{id: ""}
	runner = NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Media: empty})
	result, _ = runner.RunStep(context.Background(), req)
	want := "The model could not make the image or video. Run the step again."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q for an empty attachment id", result, want)
	}
}

func TestWorkflowSatelliteOutputChannel(t *testing.T) {
	poster := &wfFakeOutputPoster{result: WorkflowOutputResult{Outcome: WorkflowOutputPosted}}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{
		Outputs: poster,
		TitleOf: func(string) string { return "My Workflow" },
	})
	req := wfSatelliteRequest("output", "hello", map[string]any{
		"target": "channel", "connectionId": "conn-1", "placeId": "place-1",
	})
	result, _ := runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnCompleted || result.Output != "hello" {
		t.Fatalf("result = %+v, want completed with input output", result)
	}
	calls := poster.snapshot()
	if len(calls) != 1 || calls[0].Text != "**My Workflow**\n\nhello" ||
		calls[0].ConnectionID != "conn-1" || calls[0].PlaceID != "place-1" {
		t.Fatalf("poster calls = %+v, want one resultText post", calls)
	}

	// Missing place settles before posting.
	req.Node.Fields["placeId"] = ""
	result, _ = runner.RunStep(context.Background(), req)
	want := "Choose a messaging place for this output."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q", result, want)
	}

	// Blank input settles done with "" and never posts.
	req.Node.Fields["placeId"] = "place-1"
	req.Input = "   "
	result, _ = runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnCompleted || result.Output != "" {
		t.Fatalf("result = %+v, want completed empty", result)
	}
	if calls := poster.snapshot(); len(calls) != 1 {
		t.Fatalf("poster calls = %d, want still 1 (blank input never posts)", len(calls))
	}

	// A gone poster outcome maps through Bun's outputError texts.
	poster.result = WorkflowOutputResult{Outcome: WorkflowOutputGone}
	req.Input = "hello"
	result, _ = runner.RunStep(context.Background(), req)
	want = "The messaging connection of this output is off or removed. Choose a place again."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q", result, want)
	}

	// No poster wired: the connection reads as off.
	noPoster := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{})
	result, _ = noPoster.RunStep(context.Background(), req)
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q with no poster", result, want)
	}
}

func TestWorkflowSatelliteOutputChatChannel(t *testing.T) {
	poster := &wfFakeOutputPoster{result: WorkflowOutputResult{Outcome: WorkflowOutputPosted}}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{
		Outputs: poster,
		TitleOf: func(string) string { return strings.Repeat("T", 200) },
	})
	req := wfSatelliteRequest("output", "note text", map[string]any{
		"target": "chat-channel", "channelId": "chan-1",
	})
	result, _ := runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnCompleted || result.Output != "note text" {
		t.Fatalf("result = %+v, want completed with input output", result)
	}
	calls := poster.snapshot()
	if len(calls) != 1 || calls[0].Text != "note text" || calls[0].ChannelID != "chan-1" ||
		calls[0].AuthorID != "workflow:wf-1" || len(calls[0].Title) != wfSatelliteAccountNameLimit {
		t.Fatalf("poster calls = %+v, want one note with sliced author title", calls)
	}

	req.Node.Fields["channelId"] = ""
	result, _ = runner.RunStep(context.Background(), req)
	want := "Choose a channel for this output."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q", result, want)
	}
	req.Node.Fields["channelId"] = "chan-1"

	poster.result = WorkflowOutputResult{Outcome: WorkflowOutputArchived}
	result, _ = runner.RunStep(context.Background(), req)
	want = "Restore this channel before sending messages or changing tasks."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q", result, want)
	}

	noPoster := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{})
	result, _ = noPoster.RunStep(context.Background(), req)
	want = "OpenBot could not post the result in the channel. Run the step again."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q with no poster (Bun branch)", result, want)
	}
}

func TestWorkflowSatelliteOutputGitHubAndChatApps(t *testing.T) {
	req := wfSatelliteRequest("output", "did a thing", map[string]any{
		"target": "github", "repository": "o/r", "action": "comment",
	})
	noPoster := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{})
	result, _ := noPoster.RunStep(context.Background(), req)
	want := "Connect GitHub on the computer that runs this workflow."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q with no poster", result, want)
	}

	poster := &wfFakeOutputPoster{result: WorkflowOutputResult{Outcome: WorkflowOutputPosted, Output: "issue #7"}}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Outputs: poster})
	result, _ = runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnCompleted || result.Output != "issue #7" {
		t.Fatalf("result = %+v, want completed with the poster output", result)
	}

	poster.result = WorkflowOutputResult{Outcome: WorkflowOutputFailed, Message: "GitHub refused the change: nope"}
	result, _ = runner.RunStep(context.Background(), req)
	if result.Status != workflowTurnFailed || result.Error != "GitHub refused the change: nope" {
		t.Fatalf("result = %+v, want the poster message verbatim", result)
	}

	chatReq := wfSatelliteRequest("output", "hi", map[string]any{
		"target": "discord", "connectionId": "conn-9", "action": "post", "channelId": "chan-9",
	})
	result, _ = noPoster.RunStep(context.Background(), chatReq)
	want = "The messaging connection does not run now. Try again when it runs."
	if result.Status != workflowTurnFailed || result.Error != want {
		t.Fatalf("result = %+v, want failed %q with no poster (Bun not-running branch)", result, want)
	}
	poster.result = WorkflowOutputResult{Outcome: WorkflowOutputPosted}
	result, _ = runner.RunStep(context.Background(), chatReq)
	if result.Status != workflowTurnCompleted || result.Output != "hi" {
		t.Fatalf("result = %+v, want completed with input output", result)
	}
	calls := poster.snapshot()
	last := calls[len(calls)-1]
	if last.Target != "discord" || last.ConnectionID != "conn-9" || last.Action != "post" {
		t.Fatalf("last poster call = %+v, want the raw discord fields", last)
	}
}

func TestWorkflowSatelliteOutputNotifyAndAgentDelegate(t *testing.T) {
	poster := &wfFakeOutputPoster{result: WorkflowOutputResult{Outcome: WorkflowOutputPosted}}
	agent := &wfFakeAgentRunner{}
	runner := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Agent: agent, Outputs: poster})

	notify := wfSatelliteRequest("output", "ping", map[string]any{"target": "notify"})
	result, _ := runner.RunStep(context.Background(), notify)
	if result.Status != workflowTurnCompleted || result.Output != "ping" {
		t.Fatalf("result = %+v, want completed input (Bun default branch)", result)
	}
	if calls := poster.snapshot(); len(calls) != 0 {
		t.Fatalf("poster calls = %d, want none for notify", len(calls))
	}

	result, _ = runner.RunStep(context.Background(), wfSatelliteRequest("agent", "work", nil))
	if result.Status != workflowTurnCompleted || result.Output != "agent-ok" {
		t.Fatalf("result = %+v, want the agent delegate answer", result)
	}
	agent.mu.Lock()
	agentCalls := len(agent.calls)
	agent.mu.Unlock()
	if agentCalls != 1 {
		t.Fatalf("agent delegate calls = %d, want 1", agentCalls)
	}

	if !runner.InterruptStep(context.Background(), WorkflowInterruptRequest{Kind: "agent"}) {
		t.Fatal("agent interrupt must delegate")
	}
	if runner.InterruptStep(context.Background(), WorkflowInterruptRequest{Kind: "llm"}) {
		t.Fatal("llm interrupt must report false (context-driven)")
	}

	bare := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{})
	result, _ = bare.RunStep(context.Background(), wfSatelliteRequest("agent", "work", nil))
	if result.Status != workflowTurnFailed ||
		result.Error != "workflow step kind agent has no producer in this host" {
		t.Fatalf("result = %+v, want honest no-agent failure", result)
	}
	result, _ = bare.RunStep(context.Background(), wfSatelliteRequest("prompt", "x", nil))
	if result.Status != workflowTurnFailed ||
		result.Error != "workflow step kind prompt has no producer in this host" {
		t.Fatalf("result = %+v, want honest unknown-kind failure", result)
	}
}
