package turns

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Lane email_suggest tests: hermetic through the
// AttachToollessClientFactory fake (toolless_driver_test.go)
// — no network, no child process. The store is the real
// fixture store so the no-persistence assertions read
// actual message rows.

func strPtr(s string) *string { return &s }

// TestEmailSuggestModelID pins the Bun suggestReplies rule:
// the provider is honored only when it is a known agent
// provider; an unknown/absent provider drops the model
// with it; a known provider without a model rides the
// session default ("" here); an already-qualified model is
// used verbatim.
func TestEmailSuggestModelID(t *testing.T) {
	cases := []struct {
		name     string
		provider *string
		model    *string
		want     string
	}{
		{name: "known provider and bare model join", provider: strPtr("opencode"), model: strPtr("gpt-test"), want: "opencode/gpt-test"},
		{name: "known provider and qualified model verbatim", provider: strPtr("opencode"), model: strPtr("anthropic/claude-test"), want: "anthropic/claude-test"},
		{name: "known provider without model rides default", provider: strPtr("opencode"), model: nil, want: ""},
		{name: "known provider with blank model rides default", provider: strPtr("opencode"), model: strPtr("  "), want: ""},
		{name: "unknown provider drops model too", provider: strPtr("customprov"), model: strPtr("gpt-test"), want: ""},
		{name: "absent provider drops model", provider: nil, model: strPtr("gpt-test"), want: ""},
		{name: "neither set", provider: nil, model: nil, want: ""},
		{name: "provider match is exact (Bun isOneOf)", provider: strPtr("OpenCode"), model: strPtr("gpt-test"), want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := emailSuggestModelID(tc.provider, tc.model); got != tc.want {
				t.Fatalf("emailSuggestModelID(%v, %v) = %q, want %q", tc.provider, tc.model, got, tc.want)
			}
		})
	}
}

// TestEmailSuggestDriverGeneration drives one suggestion
// through the fake transport: the assembled prompt rides
// behind the toolless instruction, the resolved model is
// applied strictly, the reply passes through untouched,
// and nothing is persisted or emitted.
func TestEmailSuggestDriverGeneration(t *testing.T) {
	rec := &toollessFakeRecorder{reply: `{"replies":[{"label":"Yes","text":"Yes."}]}`}
	d, log, s, _ := newToollessTestDriver(t, rec)
	before := toollessSnapshot(t, s, "th1")

	got, err := d.GenerateEmailSuggestion(context.Background(), teamapi.EmailIMAPSuggestModelRequest{
		Provider: strPtr("opencode"),
		Model:    strPtr("gpt-test"),
		Prompt:   "Write the reply as JSON.",
	})
	if err != nil {
		t.Fatalf("GenerateEmailSuggestion: %v", err)
	}
	if got != rec.reply {
		t.Fatalf("reply = %q, want %q", got, rec.reply)
	}
	calls := rec.promptCalls()
	if len(calls) != 1 {
		t.Fatalf("prompt calls = %d, want 1", len(calls))
	}
	wantText := toollessSystemInstruction + "\n\nWrite the reply as JSON."
	if calls[0].Text != wantText {
		t.Fatalf("prompt text mismatch:\n got: %q\nwant: %q", calls[0].Text, wantText)
	}
	if models := rec.modelsSeen(); len(models) != 1 || models[0] != "opencode/gpt-test" {
		t.Fatalf("models seen = %v, want [opencode/gpt-test]", models)
	}
	clients, shutdowns, _ := rec.counts()
	if clients != 1 || shutdowns != 1 {
		t.Fatalf("clients/shutdowns = %d/%d, want 1/1", clients, shutdowns)
	}
	assertStoreUntouched(t, s, "th1", before)
	assertNoEvents(t, log)
}

// TestEmailSuggestDriverDefaultModel: an unknown provider
// (or none) must not reach SetModel at all — the session
// default model generates, exactly like Bun dropping the
// pair to null.
func TestEmailSuggestDriverDefaultModel(t *testing.T) {
	cases := []struct {
		name string
		req  teamapi.EmailIMAPSuggestModelRequest
	}{
		{name: "unknown provider", req: teamapi.EmailIMAPSuggestModelRequest{Provider: strPtr("customprov"), Model: strPtr("gpt-test"), Prompt: "hi?"}},
		{name: "no provider no model", req: teamapi.EmailIMAPSuggestModelRequest{Prompt: "hi?"}},
		{name: "known provider no model", req: teamapi.EmailIMAPSuggestModelRequest{Provider: strPtr("claude"), Prompt: "hi?"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &toollessFakeRecorder{reply: "ok"}
			d, _, _, _ := newToollessTestDriver(t, rec)
			if _, err := d.GenerateEmailSuggestion(context.Background(), tc.req); err != nil {
				t.Fatalf("GenerateEmailSuggestion: %v", err)
			}
			if models := rec.modelsSeen(); len(models) != 0 {
				t.Fatalf("models seen = %v, want none (session default)", models)
			}
		})
	}
}

// TestEmailSuggestDriverErrors pins the failure surface:
// nil driver, empty prompt, transport failure and caller
// cancellation all fail honestly (the teamapi handler maps
// any of these to its generic "server" code).
func TestEmailSuggestDriverErrors(t *testing.T) {
	var nilDriver *Driver
	if _, err := nilDriver.GenerateEmailSuggestion(context.Background(), teamapi.EmailIMAPSuggestModelRequest{Prompt: "hi?"}); !errors.Is(err, errToollessUnavailable) {
		t.Fatalf("nil driver err = %v, want errToollessUnavailable", err)
	}

	rec := &toollessFakeRecorder{reply: "unused"}
	d, _, _, _ := newToollessTestDriver(t, rec)
	if _, err := d.GenerateEmailSuggestion(context.Background(), teamapi.EmailIMAPSuggestModelRequest{Prompt: "  "}); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("empty prompt err = %v, want ErrInvalidText", err)
	}
	if clients, _, _ := rec.counts(); clients != 0 {
		t.Fatalf("empty prompt must not create a client, got %d", clients)
	}

	rec2 := &toollessFakeRecorder{err: errors.New("upstream exploded")}
	d2, _, _, _ := newToollessTestDriver(t, rec2)
	if _, err := d2.GenerateEmailSuggestion(context.Background(), teamapi.EmailIMAPSuggestModelRequest{Prompt: "hi?"}); err == nil {
		t.Fatal("transport failure must error, got nil")
	}
	if _, shutdowns, _ := rec2.counts(); shutdowns != 1 {
		t.Fatalf("shutdowns = %d, want 1 on the error path", shutdowns)
	}
}

// TestEmailSuggestDriverCallerCancellation: a cancelled
// caller context aborts the generation (route disconnect),
// still shutting the per-call client down.
func TestEmailSuggestDriverCallerCancellation(t *testing.T) {
	rec := &toollessFakeRecorder{reply: "late", blockCh: make(chan struct{}), entered: make(chan struct{}, 1)}
	d, _, _, _ := newToollessTestDriver(t, rec)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := d.GenerateEmailSuggestion(ctx, teamapi.EmailIMAPSuggestModelRequest{Prompt: "slow?"})
		done <- err
	}()
	select {
	case <-rec.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("suggestion prompt never entered")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("suggestion did not return after caller cancellation")
	}
	if _, shutdowns, _ := rec.counts(); shutdowns != 1 {
		t.Fatalf("shutdowns = %d, want 1", shutdowns)
	}
}

// TestEmailSuggestModelLazyResolver pins the daemon-order
// solution: the resolver handed to the email attach before
// turns.New exists fails closed while Get returns nil and
// delegates once the driver appears; a nil getter is a nil
// interface so capability gates cannot announce it.
func TestEmailSuggestModelLazyResolver(t *testing.T) {
	if model := NewEmailSuggestModel(nil); model != nil {
		t.Fatalf("NewEmailSuggestModel(nil) = %v (%T), want nil interface", model, model)
	}

	rec := &toollessFakeRecorder{reply: "lazy-ok"}
	d, _, _, _ := newToollessTestDriver(t, rec)

	var current *Driver
	model := NewEmailSuggestModel(func() *Driver { return current })
	if model == nil {
		t.Fatal("resolver with a getter must be a live model")
	}
	if _, err := model.GenerateEmailSuggestion(context.Background(), teamapi.EmailIMAPSuggestModelRequest{Prompt: "hi?"}); !errors.Is(err, errEmailSuggestUnavailable) {
		t.Fatalf("unresolved driver err = %v, want errEmailSuggestUnavailable", err)
	}
	current = d
	got, err := model.GenerateEmailSuggestion(context.Background(), teamapi.EmailIMAPSuggestModelRequest{Prompt: "hi?"})
	if err != nil || got != "lazy-ok" {
		t.Fatalf("resolved driver: got %q err %v, want lazy-ok", got, err)
	}
	if !strings.Contains(rec.promptCalls()[0].Text, "hi?") {
		t.Fatalf("prompt did not ride through the resolver: %q", rec.promptCalls()[0].Text)
	}

	// Zero resolver (no getter) fails closed too.
	if _, err := (EmailSuggestModel{}).GenerateEmailSuggestion(context.Background(), teamapi.EmailIMAPSuggestModelRequest{Prompt: "hi?"}); !errors.Is(err, errEmailSuggestUnavailable) {
		t.Fatalf("zero resolver err = %v, want errEmailSuggestUnavailable", err)
	}
}
