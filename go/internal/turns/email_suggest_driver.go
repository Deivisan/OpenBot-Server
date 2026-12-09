// Email reply-suggestion producer (lane email_suggest,
// capability email-suggest-v1): the real
// teamapi.EmailIMAPSuggestModel over this package's
// one-shot toolless generation.
//
// Pinned contracts (fork @ 5221b9a222):
// team-protocol/email-v1.ts (route /v1/email/suggest,
// guarded isEmailSuggestInput -> isEmailSuggestResult)
// and the Bun producer chain email-service.ts suggest() ->
// email-suggest.ts suggestReplies over a DictationGenerator,
// whose generateText is wired in application-services.ts to
// service.generateWorkflowText({effort: null, images: [],
// light: true}). The prompt builder and reply parser
// already live in teamapi (lane email_imap,
// email_imap_suggest.go); this file is only the model call
// behind that seam — one ephemeral, toolless generation via
// PromptToolless, nothing persisted, queued or emitted.
//
// Model selection mirrors the Bun rule in suggestReplies:
// the requested provider is honored only when it is a known
// agent provider (isAgentProvider over AGENT_PROVIDERS, here
// teamapi.ProviderMarkersIsAgentProvider); an unknown or
// absent provider drops BOTH provider and model, and a
// known provider with no model rides the session default.
// The last point is the same documented divergence
// GenerateWorkflowText already carries from Bun's
// chooseTextModel (the Go toolless path has no
// provider-default chooser): a provider without a model
// selects nothing here. `light: true` has no surface in
// ToollessRequest today and is not applied. A model already
// carrying a "/" is used verbatim (the GenerateWorkflowText
// precedent); otherwise the known provider prefixes it.
//
// Errors are returned to the teamapi suggest handler,
// which maps any failure to its generic "server" code —
// this adapter adds no prompt, thread or account content
// of its own to the error chain beyond what PromptToolless
// already wraps.
//
// Coordinator wiring (exact anchors in the lane report):
// the daemon's email block (daemon.go, the
// WithEmailSyncCapabilities literal) runs BEFORE
// turns.New assigns d.turns, so `Model: d.turns` there
// would capture a typed-nil *Driver and announce a dead
// producer. NewEmailSuggestModel below resolves the driver
// lazily at call time instead; after turns.New exists,
// passing the *Driver directly is equally fine.
package turns

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Compile-time seam checks: the driver and the lazy
// resolver are both real EmailIMAPSuggestModel producers.
var (
	_ teamapi.EmailIMAPSuggestModel = (*Driver)(nil)
	_ teamapi.EmailIMAPSuggestModel = EmailSuggestModel{}
)

// errEmailSuggestUnavailable marks a suggestion call whose
// driver could not be resolved (a lazy getter that still
// returns nil, e.g. early daemon wiring before turns.New).
var errEmailSuggestUnavailable = errors.New("turns: email suggestion model unavailable")

// GenerateEmailSuggestion implements
// teamapi.EmailIMAPSuggestModel: one toolless generation
// over the already-assembled suggest prompt. The caller's
// context propagates (PromptToolless semantics); a deadline
// already on ctx is ridden instead of the default timeout,
// mirroring GenerateWorkflowText.
func (d *Driver) GenerateEmailSuggestion(ctx context.Context, req teamapi.EmailIMAPSuggestModelRequest) (string, error) {
	if d == nil {
		return "", errToollessUnavailable
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return "", ErrInvalidText
	}
	timeout := time.Duration(0)
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			timeout = time.Until(deadline)
			if timeout <= 0 {
				timeout = time.Millisecond
			}
		}
	}
	reply, err := d.PromptToolless(ctx, ToollessRequest{
		Prompt:  req.Prompt,
		Model:   emailSuggestModelID(req.Provider, req.Model),
		Timeout: timeout,
	})
	if err != nil {
		return "", fmt.Errorf("turns: email suggestion: %w", err)
	}
	return reply, nil
}

// emailSuggestModelID resolves the Bun suggestReplies rule
// to the single model string PromptToolless applies
// strictly: a known provider with a model yields
// "provider/model" (verbatim when the model already carries
// a "/"); every other combination yields "" (the session
// default) — including a model paired with an unknown or
// absent provider, which Bun drops together with it.
func emailSuggestModelID(provider, model *string) string {
	if provider == nil || !teamapi.ProviderMarkersIsAgentProvider(*provider) {
		return ""
	}
	if model == nil {
		return ""
	}
	m := strings.TrimSpace(*model)
	if m == "" {
		return ""
	}
	if strings.Contains(m, "/") {
		return m
	}
	return strings.TrimSpace(*provider) + "/" + m
}

// EmailSuggestModel is a lazy EmailIMAPSuggestModel: it
// resolves the driver through Get on every call, so it can
// be handed to the daemon's email attach before turns.New
// has assigned the driver. A nil Get (or a nil resolution)
// fails closed with errEmailSuggestUnavailable.
type EmailSuggestModel struct {
	Get func() *Driver
}

// NewEmailSuggestModel wraps a driver getter as an
// EmailIMAPSuggestModel. A nil getter returns a nil
// interface, so capability gates that test Model != nil
// cannot announce a producer that can never run.
func NewEmailSuggestModel(get func() *Driver) teamapi.EmailIMAPSuggestModel {
	if get == nil {
		return nil
	}
	return EmailSuggestModel{Get: get}
}

// GenerateEmailSuggestion implements
// teamapi.EmailIMAPSuggestModel by resolving the driver at
// call time and delegating to it.
func (m EmailSuggestModel) GenerateEmailSuggestion(ctx context.Context, req teamapi.EmailIMAPSuggestModelRequest) (string, error) {
	if m.Get == nil {
		return "", errEmailSuggestUnavailable
	}
	d := m.Get()
	if d == nil {
		return "", errEmailSuggestUnavailable
	}
	return d.GenerateEmailSuggestion(ctx, req)
}
