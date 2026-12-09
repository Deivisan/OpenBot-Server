// Attach helper for email-suggest-v1 (lane
// email_suggest): turns a one-shot generate func into the
// EmailIMAPSuggestModel seam (lane email_imap) and links
// it into EmailIMAPWiringOptions with Suggest:true — or,
// when the daemon attaches through WithEmailSyncCapabilities
// (email_sync_attach.go, which already forwards Model),
// the same model value drops straight into EmailSyncDeps.
//
// Pinned contracts (fork @ 5221b9a222):
// team-protocol/email-v1.ts (/email/suggest,
// email-suggest-v1) and ipc-email.ts EmailSuggestInput.
// The prompt builder and reply parser are already ported
// (email_imap_suggest.go); the real model producer is the
// turns.Driver adapter (turns/email_suggest_driver.go)
// over PromptToolless. This helper never constructs a
// model by itself: a nil func/model yields a nil seam, so
// the downstream gates in NewEmailIMAPWiring /
// WithEmailIMAPCapabilities keep email-suggest-v1
// unannounced instead of announcing a dead producer.
//
// Honesty gates, mirroring email_attach_wiring.go:
//   - NewEmailSuggestModel(nil) returns a nil interface
//     (never a wrapper around a nil func), so
//     `Model != nil` checks stay truthful.
//   - WithEmailSuggest withholds the link for a nil or
//     typed-nil model (emailAttachNonNil): Suggest is
//     forced false on the copy, whatever the caller set.
//   - AttachEmailSuggestWiring is the one-call form:
//     build the gated wiring with the model linked and
//     attach it to the router, returning the announced
//     names for the daemon log. A nil router attaches
//     nothing.
//
// Shared-seam note (inherited from email_attach): linking
// Suggest also puts Dial+Access into the deps, which is
// exactly the email-domain-rules-v1 producer downstream —
// announcing both is truthful, not a leak.
package teamapi

import (
	"context"
	"errors"
)

// errEmailSuggestModelUnavailable is returned by a model
// built from a nil generate func. NewEmailSuggestModel
// never returns such a model (it returns nil instead);
// the sentinel only guards a hand-built zero wrapper.
var errEmailSuggestModelUnavailable = errors.New("teamapi: email suggest model unavailable")

// EmailSuggestGenerateFunc is one toolless generation over
// the assembled suggest request — the shape of
// turns.Driver.PromptToolless adapted to the suggest seam.
type EmailSuggestGenerateFunc func(ctx context.Context, req EmailIMAPSuggestModelRequest) (string, error)

// emailSuggestModelFunc adapts EmailSuggestGenerateFunc to
// EmailIMAPSuggestModel.
type emailSuggestModelFunc struct {
	fn EmailSuggestGenerateFunc
}

// NewEmailSuggestModel wraps fn as an
// EmailIMAPSuggestModel. A nil fn returns a nil interface:
// no wrapper, no link, no announcement.
func NewEmailSuggestModel(fn EmailSuggestGenerateFunc) EmailIMAPSuggestModel {
	if fn == nil {
		return nil
	}
	return &emailSuggestModelFunc{fn: fn}
}

// GenerateEmailSuggestion implements EmailIMAPSuggestModel.
func (m *emailSuggestModelFunc) GenerateEmailSuggestion(ctx context.Context, req EmailIMAPSuggestModelRequest) (string, error) {
	if m == nil || m.fn == nil {
		return "", errEmailSuggestModelUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.fn(ctx, req)
}

// WithEmailSuggest returns a copy of opts with model linked
// and Suggest set from the model's presence: a present
// (non-typed-nil) model forces Suggest:true; an absent one
// forces Suggest:false. The receiver is unchanged.
func (opts EmailIMAPWiringOptions) WithEmailSuggest(model EmailIMAPSuggestModel) EmailIMAPWiringOptions {
	if !emailAttachNonNil(model) {
		opts.Model = nil
		opts.Suggest = false
		return opts
	}
	opts.Model = model
	opts.Suggest = true
	return opts
}

// AttachEmailSuggestWiring builds the gated
// EmailIMAPWiring over opts with model linked
// (WithEmailSuggest) and attaches it to r, returning the
// announced capability names for the daemon log. A nil
// router attaches nothing; a nil/typed-nil model links
// nothing (the pre-existing suggest deferral stays). Call
// once at startup instead of a hand-built
// NewEmailIMAPWiring(...).Attach(...) when the suggest
// producer is the turns adapter.
func AttachEmailSuggestWiring(r *Router, store *EmailStore, opts EmailIMAPWiringOptions, model EmailIMAPSuggestModel) []string {
	if r == nil {
		return nil
	}
	return NewEmailIMAPWiring(store, opts.WithEmailSuggest(model)).Attach(r)
}
