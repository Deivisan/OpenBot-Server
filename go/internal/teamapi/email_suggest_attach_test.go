package teamapi

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Lane email_suggest tests (teamapi side): hermetic over
// the email_imap/email_attach fakes (TempDir store, fake
// dialer/session, fake model) — zero network, zero real
// model. The turns-side producer is covered in
// turns/email_suggest_driver_test.go through the fake ACP
// transport.

// TestEmailSuggestModelFuncAdapter pins the func adapter:
// a nil func is a nil interface (so Model != nil gates
// stay truthful), a live func sees the exact request, its
// errors propagate, and a nil ctx is replaced.
func TestEmailSuggestModelFuncAdapter(t *testing.T) {
	if model := NewEmailSuggestModel(nil); model != nil {
		t.Fatalf("NewEmailSuggestModel(nil) = %v (%T), want nil interface", model, model)
	}

	var gotReq EmailIMAPSuggestModelRequest
	var gotCtx context.Context
	model := NewEmailSuggestModel(func(ctx context.Context, req EmailIMAPSuggestModelRequest) (string, error) {
		gotCtx, gotReq = ctx, req
		return "reply-text", nil
	})
	if model == nil {
		t.Fatal("non-nil func must build a model")
	}
	reply, err := model.GenerateEmailSuggestion(nil, EmailIMAPSuggestModelRequest{Prompt: "p"})
	if err != nil || reply != "reply-text" {
		t.Fatalf("adapter call: reply %q err %v", reply, err)
	}
	if gotCtx == nil {
		t.Fatal("nil ctx must be replaced before reaching the func")
	}
	if gotReq.Prompt != "p" {
		t.Fatalf("request forwarded = %+v, want prompt p", gotReq)
	}

	boom := errors.New("boom")
	failing := NewEmailSuggestModel(func(context.Context, EmailIMAPSuggestModelRequest) (string, error) {
		return "", boom
	})
	if _, err := failing.GenerateEmailSuggestion(context.Background(), EmailIMAPSuggestModelRequest{Prompt: "p"}); !errors.Is(err, boom) {
		t.Fatalf("adapter error = %v, want boom propagated", err)
	}

	// Hand-built zero wrapper fails closed instead of panicking.
	var zero *emailSuggestModelFunc
	if _, err := zero.GenerateEmailSuggestion(context.Background(), EmailIMAPSuggestModelRequest{Prompt: "p"}); !errors.Is(err, errEmailSuggestModelUnavailable) {
		t.Fatalf("zero wrapper err = %v, want errEmailSuggestModelUnavailable", err)
	}
}

// TestEmailSuggestWithEmailSuggestOptions pins the gated
// option copy: a present model forces Suggest:true; nil
// and typed-nil models force Suggest:false and clear
// Model; a pre-set Suggest:true never survives a missing
// model.
func TestEmailSuggestWithEmailSuggestOptions(t *testing.T) {
	fake := &fakeEmailIMAPSuggestModel{reply: "{}"}

	opts := EmailIMAPWiringOptions{}.WithEmailSuggest(fake)
	if !opts.Suggest || opts.Model == nil {
		t.Fatalf("present model must link Suggest: %+v", opts)
	}

	for name, model := range map[string]EmailIMAPSuggestModel{
		"nil":       nil,
		"typed nil": (*fakeEmailIMAPSuggestModel)(nil),
	} {
		t.Run(name, func(t *testing.T) {
			opts := EmailIMAPWiringOptions{Suggest: true, Model: fake}.WithEmailSuggest(model)
			if opts.Suggest || opts.Model != nil {
				t.Fatalf("absent model must withhold Suggest: %+v", opts)
			}
		})
	}
}

// TestEmailSuggestAttachRoundTrip drives the full route
// through the one-call wiring: the func-built model
// announces email-suggest-v1 (plus domain-rules over the
// shared Dial+Access seams) and answers /v1/email/suggest
// with the parsed replies; the assembled prompt carries
// the thread text and the requested provider/model.
func TestEmailSuggestAttachRoundTrip(t *testing.T) {
	router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)

	session := &fakeEmailIMAPSession{messages: []EmailIMAPThreadMessage{{
		From:    EmailIMAPPerson{Name: "Bob", Address: "bob@example.com"},
		To:      []EmailIMAPPerson{{Address: "ana@example.com"}},
		Subject: "Friday",
		At:      "2026-12-09T10:00:00.000Z",
		Text:    "Are you coming Friday?",
	}}}

	var gotReq EmailIMAPSuggestModelRequest
	model := NewEmailSuggestModel(func(_ context.Context, req EmailIMAPSuggestModelRequest) (string, error) {
		gotReq = req
		return `{"replies":[{"label":"Yes","text":"Yes, Friday works."}]}`, nil
	})

	announced := AttachEmailSuggestWiring(router, emailStore, EmailIMAPWiringOptions{
		Dial:   &fakeEmailIMAPDialer{session: session},
		Access: emailAttachFakeAccess(),
	}, model)
	if !emailIMAPContainsString(announced, EmailSuggestCapability) {
		t.Fatalf("announced=%v, want %s", announced, EmailSuggestCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	status, body := crmEmailCall(t, router, EmailSuggestRoute,
		`{"accountId":"acct-1","refs":[{"folderPath":"INBOX","uid":42}],"from":"ana@example.com","instruction":"","draft":"","rewrite":null,"provider":"opencode","model":"gpt-test"}`)
	crmEmailOK(t, "suggest via func model", status, body)
	replies, _ := body["replies"].([]any)
	if len(replies) != 1 {
		t.Fatalf("suggest replies: %v, want 1", body)
	}
	first, _ := replies[0].(map[string]any)
	if first["label"] != "Yes" || first["text"] != "Yes, Friday works." {
		t.Fatalf("suggest[0]: %v", first)
	}
	if gotReq.Provider == nil || *gotReq.Provider != "opencode" || gotReq.Model == nil || *gotReq.Model != "gpt-test" {
		t.Fatalf("model request provider/model = %v/%v, want opencode/gpt-test", gotReq.Provider, gotReq.Model)
	}
	if !strings.Contains(gotReq.Prompt, "Are you coming Friday?") {
		t.Fatalf("model prompt must carry the thread:\n%s", gotReq.Prompt)
	}
}

// TestEmailSuggestAttachHonestOff: without a model the
// one-call wiring attaches nothing for suggest (the
// pre-existing deferral keeps answering) and a nil router
// is a safe no-op.
func TestEmailSuggestAttachHonestOff(t *testing.T) {
	router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)

	announced := AttachEmailSuggestWiring(router, emailStore, EmailIMAPWiringOptions{
		Dial:   emailAttachFakeDialer(),
		Access: emailAttachFakeAccess(),
	}, nil)
	if emailIMAPContainsString(announced, EmailSuggestCapability) {
		t.Fatalf("announced=%v, suggest must stay unannounced without a model", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	if got := AttachEmailSuggestWiring(nil, emailStore, EmailIMAPWiringOptions{}, &fakeEmailIMAPSuggestModel{}); got != nil {
		t.Fatalf("nil router attach = %v, want nil", got)
	}
}
