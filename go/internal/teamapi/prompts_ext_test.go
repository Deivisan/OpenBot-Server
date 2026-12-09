package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// Hermetic tests for the prompts2 surface (prompts_ext.go): the
// ConvExtContextOps adapter (reserve store + Bun refusals) over a fake
// session port, the combined per-peer prompt projector, and the gated
// announcement matrix. No network, no real userData, no real keys.

// promptsExtFakePort is the in-memory PromptsExtSessionPort. entered,
// when set, receives one tick per CompactSession call; release, when
// non-nil, blocks CompactSession until closed.
type promptsExtFakePort struct {
	mu           sync.Mutex
	compactErr   error
	resetErr     error
	compactCalls []string
	resetCalls   []string
	entered      chan struct{}
	release      chan struct{}
}

func (f *promptsExtFakePort) CompactSession(_ context.Context, agentID, threadID string) error {
	f.mu.Lock()
	f.compactCalls = append(f.compactCalls, agentID+"|"+threadID)
	err := f.compactErr
	f.mu.Unlock()
	if f.entered != nil {
		f.entered <- struct{}{}
	}
	if f.release != nil {
		<-f.release
	}
	return err
}

func (f *promptsExtFakePort) ResetSession(_ context.Context, agentID, threadID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resetCalls = append(f.resetCalls, agentID+"|"+threadID)
	return f.resetErr
}

func (f *promptsExtFakePort) calls() (compact, reset []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.compactCalls...), append([]string(nil), f.resetCalls...)
}

func TestPromptsExtContextOpsRequiresPort(t *testing.T) {
	if ops := NewPromptsExtContextOps(nil); ops != nil {
		t.Fatalf("NewPromptsExtContextOps(nil) = %v, want nil (no producer)", ops)
	}
	var nilOps *PromptsExtContextOps
	if nilOps.Ready() {
		t.Fatal("nil ops Ready() = true, want false")
	}
	ctx := context.Background()
	if err := nilOps.CompactAgentContext(ctx, "a1", "th1"); err != ErrConvExtCompactUnavail {
		t.Fatalf("nil ops compact: err %v, want ErrConvExtCompactUnavail", err)
	}
	if err := nilOps.ClearAgentContext(ctx, "a1", "th1"); err != ErrConvExtContextRefused {
		t.Fatalf("nil ops clear: err %v, want ErrConvExtContextRefused", err)
	}
}

func TestPromptsExtContextOpsCompactRefusals(t *testing.T) {
	ctx := context.Background()
	port := &promptsExtFakePort{}
	ops := NewPromptsExtContextOps(port)
	if ops == nil || !ops.Ready() {
		t.Fatal("ops with a port must be ready")
	}

	// Happy paths reach the port for agent, task and channel forms.
	if err := ops.CompactAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("compact agent: %v", err)
	}
	if err := ops.CompactTaskContext(ctx, "a1", "task1", "th1"); err != nil {
		t.Fatalf("compact task: %v", err)
	}
	if err := ops.CompactChannelContext(ctx, "c1", "a1", "th1"); err != nil {
		t.Fatalf("compact channel: %v", err)
	}
	compact, _ := port.calls()
	if len(compact) != 3 {
		t.Fatalf("port compact calls %v, want 3", compact)
	}

	// No thread: unavailable without touching the port.
	if err := ops.CompactAgentContext(ctx, "a1", ""); err != ErrConvExtCompactUnavail {
		t.Fatalf("compact empty thread: err %v, want ErrConvExtCompactUnavail", err)
	}
	if got, _ := port.calls(); len(got) != 3 {
		t.Fatalf("port calls after empty-thread compact: %v, want still 3", got)
	}

	// Sentinel (no live session / cannot compact) -> the Bun 409.
	port.mu.Lock()
	port.compactErr = ErrPromptsExtSessionUnavailable
	port.mu.Unlock()
	if err := ops.CompactAgentContext(ctx, "a1", "th1"); err != ErrConvExtCompactUnavail {
		t.Fatalf("compact unavailable: err %v, want ErrConvExtCompactUnavail", err)
	}

	// Generic failure wraps (errors.Is preserved), and the hold is
	// released so the next attempt can succeed.
	boom := errors.New("boom")
	port.mu.Lock()
	port.compactErr = boom
	port.mu.Unlock()
	err := ops.CompactAgentContext(ctx, "a1", "th1")
	if !errors.Is(err, boom) {
		t.Fatalf("compact generic: err %v, want wrap of boom", err)
	}
	port.mu.Lock()
	port.compactErr = nil
	port.mu.Unlock()
	if err := ops.CompactAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("compact after refusal (hold released): %v", err)
	}
}

func TestPromptsExtContextOpsReserveHold(t *testing.T) {
	ctx := context.Background()
	port := &promptsExtFakePort{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	ops := NewPromptsExtContextOps(port)
	done := make(chan error, 2)
	go func() { done <- ops.CompactAgentContext(ctx, "a1", "th1") }()
	select {
	case <-port.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first compact never reached the port")
	}

	// Same (agent, thread) while held: reserve refused, port untouched.
	if err := ops.CompactAgentContext(ctx, "a1", "th1"); err != ErrConvExtCompactUnavail {
		t.Fatalf("compact while held: err %v, want ErrConvExtCompactUnavail", err)
	}
	// Clear while held: waitBeforeClearContext.
	if err := ops.ClearAgentContext(ctx, "a1", "th1"); err != ErrConvExtWaitClearContext {
		t.Fatalf("clear while held: err %v, want ErrConvExtWaitClearContext", err)
	}
	if compact, reset := port.calls(); len(compact) != 1 || len(reset) != 0 {
		t.Fatalf("port calls while held: compact %v reset %v, want 1/0", compact, reset)
	}

	// A different thread is a different hold and reaches the port.
	go func() { done <- ops.CompactAgentContext(ctx, "a1", "th2") }()
	select {
	case <-port.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("second-thread compact never reached the port")
	}
	close(port.release)
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("held compact %d: %v", i, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("held compact never finished")
		}
	}
	// Holds released: the same compact works again.
	if err := ops.CompactAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("compact after holds released: %v", err)
	}
}

func TestPromptsExtContextOpsClear(t *testing.T) {
	ctx := context.Background()
	port := &promptsExtFakePort{}
	ops := NewPromptsExtContextOps(port)

	if err := ops.ClearAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	// Absent session is already clear (Bun endThreadContext no-op).
	port.mu.Lock()
	port.resetErr = ErrPromptsExtSessionUnavailable
	port.mu.Unlock()
	if err := ops.ClearAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("clear absent session: %v, want nil", err)
	}
	// Generic failure wraps.
	boom := errors.New("boom")
	port.mu.Lock()
	port.resetErr = boom
	port.mu.Unlock()
	if err := ops.ClearAgentContext(ctx, "a1", "th1"); !errors.Is(err, boom) {
		t.Fatalf("clear generic: err %v, want wrap of boom", err)
	}
	if _, reset := port.calls(); len(reset) != 3 {
		t.Fatalf("reset calls %v, want 3", reset)
	}
}

// promptsExtPromptFixture is one prompt event in projected form (no
// detail/multiSelect) and in source form (detail + multiSelect on q1).
func promptsExtPromptFixture() (encoded string, source map[string]any) {
	projected := map[string]any{
		"type": "prompt", "agentId": "a1", "threadId": "th1", "turnId": "t1",
		"requestId": float64(7),
		"questions": []any{map[string]any{"id": "q1", "question": "Pick one"}},
	}
	raw, _ := json.Marshal(projected)
	source = map[string]any{
		"type": "prompt", "agentId": "a1", "threadId": "th1", "turnId": "t1",
		"requestId": float64(7),
		"questions": []any{map[string]any{
			"id": "q1", "question": "Pick one",
			"detail": "detail for q1", "multiSelect": true,
		}},
	}
	return string(raw), source
}

func promptsExtFirstQuestion(t *testing.T, payload any) map[string]any {
	t.Helper()
	record, ok := payload.(map[string]any)
	if !ok {
		t.Fatalf("payload %T, want map", payload)
	}
	questions, ok := record["questions"].([]any)
	if !ok || len(questions) == 0 {
		t.Fatalf("payload questions %v, want one question", record["questions"])
	}
	question, ok := questions[0].(map[string]any)
	if !ok {
		t.Fatalf("question %T, want map", questions[0])
	}
	return question
}

func TestPromptsExtPromptProjectionsForPeer(t *testing.T) {
	encoded, source := promptsExtPromptFixture()
	both := PeerContext{Capabilities: []string{ConvExtPromptDetailCapability, ConvExtPromptMultiSelectCapability}}
	detailOnly := PeerContext{Capabilities: []string{ConvExtPromptDetailCapability}}
	multiOnly := PeerContext{Capabilities: []string{ConvExtPromptMultiSelectCapability}}
	none := PeerContext{}

	cases := []struct {
		name       string
		peer       PeerContext
		wantDetail bool
		wantMulti  bool
	}{
		{"both", both, true, true},
		{"detail only", detailOnly, true, false},
		{"multi only", multiOnly, false, true},
		{"none", none, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := PromptsExtWithPromptProjectionsForPeer(encoded, source, tc.peer)
			if err != nil {
				t.Fatalf("project: %v", err)
			}
			if !tc.wantDetail && !tc.wantMulti && out != encoded {
				t.Fatalf("capability-less peer changed the payload:\n got %s\nwant %s", out, encoded)
			}
			var decoded any
			if err := json.Unmarshal([]byte(out), &decoded); err != nil {
				t.Fatalf("decode out: %v", err)
			}
			q := promptsExtFirstQuestion(t, decoded)
			if got := q["detail"]; tc.wantDetail && got != "detail for q1" {
				t.Fatalf("detail %v, want copied", got)
			}
			if !tc.wantDetail {
				if _, present := q["detail"]; present {
					t.Fatalf("detail %v leaked to a peer without prompt-detail-v1", q["detail"])
				}
			}
			if got := q["multiSelect"]; tc.wantMulti && got != true {
				t.Fatalf("multiSelect %v, want true", got)
			}
			if !tc.wantMulti {
				if _, present := q["multiSelect"]; present {
					t.Fatalf("multiSelect leaked to a peer without prompt-multi-select-v1")
				}
			}
		})
	}

	// Invalid source multiSelect flag errors only for a capable peer.
	_, badSourceMap := promptsExtPromptFixture()
	badSourceMap["questions"].([]any)[0].(map[string]any)["multiSelect"] = "yes"
	if _, err := PromptsExtWithPromptProjectionsForPeer(encoded, badSourceMap, multiOnly); err == nil || !strings.Contains(err.Error(), "Invalid prompt multi-select flag") {
		t.Fatalf("invalid multiSelect for capable peer: err %v", err)
	}
	if out, err := PromptsExtWithPromptProjectionsForPeer(encoded, badSourceMap, none); err != nil || out != encoded {
		t.Fatalf("invalid multiSelect for incapable peer: out %q err %v, want passthrough", out, err)
	}

	// Malformed payload errors for a capable peer, passes for none.
	if _, err := PromptsExtWithPromptProjectionsForPeer("{broken", source, both); err == nil {
		t.Fatal("malformed payload for capable peer: want error")
	}
	if out, err := PromptsExtWithPromptProjectionsForPeer("{broken", source, none); err != nil || out != "{broken" {
		t.Fatalf("malformed payload for incapable peer: out %q err %v, want passthrough", out, err)
	}
}

func TestPromptsExtPromptProjectionsTreeForPeer(t *testing.T) {
	_, source := promptsExtPromptFixture()
	projected := map[string]any{
		"type": "prompt", "agentId": "a1", "threadId": "th1", "turnId": "t1",
		"requestId": float64(7),
		"questions": []any{map[string]any{"id": "q1", "question": "Pick one"}},
	}
	both := PeerContext{Capabilities: []string{ConvExtPromptDetailCapability, ConvExtPromptMultiSelectCapability}}

	out, err := PromptsExtWithPromptProjectionsTreeForPeer(projected, source, both)
	if err != nil {
		t.Fatalf("project tree: %v", err)
	}
	q := promptsExtFirstQuestion(t, out)
	if q["detail"] != "detail for q1" || q["multiSelect"] != true {
		t.Fatalf("projected question %v, want detail+multiSelect", q)
	}
	// The caller's tree is never mutated (detail applies in place).
	orig := promptsExtFirstQuestion(t, projected)
	if _, present := orig["detail"]; present {
		t.Fatalf("input tree mutated: detail %v", orig["detail"])
	}
	if _, present := orig["multiSelect"]; present {
		t.Fatalf("input tree mutated: multiSelect %v", orig["multiSelect"])
	}

	// Capability-less peer: input returned untouched.
	same, err := PromptsExtWithPromptProjectionsTreeForPeer(projected, source, PeerContext{})
	if err != nil {
		t.Fatalf("project tree capable-less: %v", err)
	}
	if got, _ := same.(map[string]any)["questions"].([]any)[0].(map[string]any)["detail"]; got != nil {
		t.Fatalf("capability-less tree gained detail %v", got)
	}
}

func TestPromptsExtAnnounceMatrix(t *testing.T) {
	announcedSet := func(router *Router) map[string]bool {
		set := map[string]bool{}
		for _, name := range router.Capabilities() {
			set[name] = true
		}
		return set
	}
	promptsCaps := []string{ConvExtPromptDetailCapability, ConvExtPromptMultiSelectCapability, ConvExtUserAnswerTurnCapability}

	t.Run("no deps announces nothing", func(t *testing.T) {
		sqlStore, _ := sqlStoreFixture(t)
		router := NewRouter(sqlStore, "test")
		att := router.WithPromptsExt(PromptsExtDeps{})
		if att.ContextOps != nil {
			t.Fatalf("ContextOps %v, want nil without a port", att.ContextOps)
		}
		if len(att.Announced) != 0 {
			t.Fatalf("Announced %v, want empty", att.Announced)
		}
		set := announcedSet(router)
		for _, name := range promptsCaps {
			if set[name] {
				t.Fatalf("%s announced without its producer", name)
			}
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("projector wired announces user-answer only", func(t *testing.T) {
		sqlStore, _ := sqlStoreFixture(t)
		router := NewRouter(sqlStore, "test")
		att := router.WithPromptsExt(PromptsExtDeps{UserAnswerTurnProjector: true})
		if len(att.Announced) != 1 || att.Announced[0] != ConvExtUserAnswerTurnCapability {
			t.Fatalf("Announced %v, want [user-answer-turn-v1]", att.Announced)
		}
		set := announcedSet(router)
		if !set[ConvExtUserAnswerTurnCapability] {
			t.Fatal("user-answer-turn-v1 not announced with the projector wired")
		}
		for _, name := range []string{ConvExtPromptDetailCapability, ConvExtPromptMultiSelectCapability} {
			if set[name] {
				t.Fatalf("%s announced without a producer", name)
			}
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		// Idempotent second attach.
		again := router.WithPromptsExt(PromptsExtDeps{UserAnswerTurnProjector: true})
		if len(again.Announced) != 1 {
			t.Fatalf("second attach Announced %v, want 1", again.Announced)
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate after second attach: %v", err)
		}
	})

	t.Run("port ops announce context caps through WithConvExt", func(t *testing.T) {
		sqlStore, _ := sqlStoreFixture(t)
		router := NewRouter(sqlStore, "test")
		att := router.WithPromptsExt(PromptsExtDeps{ContextPort: &promptsExtFakePort{}})
		if att.ContextOps == nil || !att.ContextOps.Ready() {
			t.Fatal("ContextOps must be ready with a port")
		}
		// WithPromptsExt itself announces no context capability.
		set := announcedSet(router)
		if set[ConvExtContextCompactCapability] || set[ConvExtContextResetCapability] {
			t.Fatal("context caps announced by WithPromptsExt; WithConvExt owns that")
		}
		router.WithConvExt(sqlStore, ConvExtDeps{ContextOps: att.ContextOps})
		set = announcedSet(router)
		for _, name := range []string{ConvExtContextCompactCapability, ConvExtContextResetCapability} {
			if !set[name] {
				t.Fatalf("%s not announced after WithConvExt with the adapter", name)
			}
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
}
