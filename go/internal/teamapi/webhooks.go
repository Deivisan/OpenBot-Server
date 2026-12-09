package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// The four webhook management capabilities of
// docs/go-parity-inventory.md §6 (misc/webhooks), following the
// pinned contracts in
// packages/contracts/src/team-protocol/:
//
//   - webhook-agent-secret-v1: POST
//     /v1/admin/events/routines/give-secret-to-agent
//     {id, owner} -> {name}
//   - webhook-domain-v1: POST /v1/admin/events/webhook-domain {}
//     -> {domain}; POST .../webhook-domain/update {domain}
//     -> {domain}
//   - webhook-sender-secret-v1: POST
//     /v1/admin/events/routines/set-secret {id, owner, secret} -> {}
//   - webhook-tests-v1: POST /v1/admin/webhook-tests/send
//     {id, owner} -> {eventType, status, reason, runId}
//
// The producers live in internal/routines (WebhookStore, WebhookDomain);
// this file only translates the wire codecs. WebhookRoutes builds the
// route table from the deps actually wired, and WebhookCapabilities
// names the capabilities those deps honestly carry — announce only
// those (producer + hermetic test each, per the lane rule):
//
//   - webhook-sender-secret-v1 needs the store; webhook-tests-v1
//     needs the store AND its executor (without one the test route
//     answers an honest error from the store, never a fake run, so
//     the capability stays unannounced);
//   - webhook-agent-secret-v1 additionally needs the agent-key
//     producer inside the WebhookStore (KeysWired): without it the
//     route refuses before rotating anything, so the capability
//     stays unannounced;
//   - webhook-domain-v1 needs the domain service; setting a new
//     domain additionally needs its checker (a nil checker refuses
//     honestly instead of saving an unprobed domain).
//
// All five routes are Admin (Bun adminRoute; docs/webhooks.md:
// "Only host administrators can manage webhook routines") — the
// Router's Admin gate answers 403 to a remote non-admin peer.
//
// Coordinator wiring (shared files this lane must not edit):
// manifest entries in teamapi.go capabilityDefs for the four names
// with the RouteRefs below, `router.AddRoutes(WebhookRoutes(deps))`
// at startup, and building the WebhookStore/WebhookDomain in the
// daemon. Until then the routes simply do not exist (404), like the
// other AddRoutes seams.
const (
	WebhookAgentSecretCapability  = "webhook-agent-secret-v1"
	WebhookDomainCapability       = "webhook-domain-v1"
	WebhookSenderSecretCapability = "webhook-sender-secret-v1"
	WebhookTestsCapability        = "webhook-tests-v1"
)

// WebhookRoutesStore is the store surface the secret/test routes
// call. *routines.WebhookStore implements it.
type WebhookRoutesStore interface {
	ResolveOwner(ctx context.Context, kind, id string) (routines.Owner, error)
	RotateWebhookSecret(ctx context.Context, owner routines.Owner, routineID string) (string, error)
	SetWebhookSecret(ctx context.Context, owner routines.Owner, routineID, secret string) error
	GiveSecretToAgent(ctx context.Context, owner routines.Owner, routineID string) (string, error)
	SendWebhookTest(ctx context.Context, owner routines.Owner, routineID string) (routines.WebhookTestResult, error)
	KeysWired() bool
	ExecutorWired() bool
}

// WebhookDomainService is the domain surface (Get/Save/Check).
// *routines.WebhookDomain implements it.
type WebhookDomainService interface {
	Get() (*string, error)
	Save(domain *string) error
	Check(ctx context.Context, domain string) error
}

// WebhookDeps is everything the webhook routes need. A nil Store
// drops the four routine routes; a nil Domain drops the two domain
// routes.
type WebhookDeps struct {
	Store  WebhookRoutesStore
	Domain WebhookDomainService
}

// WebhookCapabilities returns the capability names this deps set can
// honestly announce (see the file doc for the gates).
func WebhookCapabilities(deps WebhookDeps) []string {
	names := []string{}
	if deps.Store != nil {
		names = append(names, WebhookSenderSecretCapability)
		if deps.Store.ExecutorWired() {
			names = append(names, WebhookTestsCapability)
		}
		if deps.Store.KeysWired() {
			names = append(names, WebhookAgentSecretCapability)
		}
	}
	if deps.Domain != nil {
		names = append(names, WebhookDomainCapability)
	}
	return names
}

// WebhookRoutes builds the admin routes for the producers present.
// Every route is Admin; the manager gates by peer role in
// DispatchQuery before any handler runs.
func WebhookRoutes(deps WebhookDeps) []Route {
	routes := []Route{}
	if deps.Store != nil {
		routes = append(routes,
			Route{Method: "POST", Pattern: "/v1/admin/events/routines/give-secret-to-agent", Capability: WebhookAgentSecretCapability, Admin: true, Handler: giveWebhookSecretToAgent(deps.Store)},
			Route{Method: "POST", Pattern: "/v1/admin/events/routines/set-secret", Capability: WebhookSenderSecretCapability, Admin: true, Handler: setWebhookSenderSecret(deps.Store)},
			Route{Method: "POST", Pattern: "/v1/admin/webhook-tests/send", Capability: WebhookTestsCapability, Admin: true, Handler: sendWebhookTest(deps.Store)},
		)
	}
	if deps.Domain != nil {
		routes = append(routes,
			Route{Method: "POST", Pattern: "/v1/admin/events/webhook-domain", Capability: WebhookDomainCapability, Admin: true, Handler: getWebhookDomain(deps.Domain)},
			Route{Method: "POST", Pattern: "/v1/admin/events/webhook-domain/update", Capability: WebhookDomainCapability, Admin: true, Handler: updateWebhookDomain(deps.Domain)},
		)
	}
	return routes
}

// decodeWebhookRef decodes the `{id, owner}` routine reference every
// routine-scoped webhook route takes.
func decodeWebhookRef(raw map[string]json.RawMessage) (string, routines.Owner, error) {
	encoded, ok := raw["id"]
	if !ok {
		return "", routines.Owner{}, errInvalid("request body is missing id")
	}
	var id string
	if err := json.Unmarshal(encoded, &id); err != nil {
		return "", routines.Owner{}, errInvalid("id must be a string")
	}
	if !validIdentifier(id) || utf16Len(id) > 128 {
		return "", routines.Owner{}, errInvalid("invalid id")
	}
	owner, err := decodeOnceOwner(raw)
	if err != nil {
		return "", routines.Owner{}, err
	}
	return id, owner, nil
}

// resolveWebhookOwner resolves the decoded owner against the store:
// an unknown agent and a channel owner are 404 (this host has no
// channel store), the once routes' rule.
func resolveWebhookOwner(ctx context.Context, s WebhookRoutesStore, owner routines.Owner) (routines.Owner, error) {
	resolved, err := s.ResolveOwner(ctx, owner.Kind, owner.ID)
	if err != nil {
		return routines.Owner{}, routineError(err)
	}
	return resolved, nil
}

// giveWebhookSecretToAgent serves POST
// /v1/admin/events/routines/give-secret-to-agent {id, owner} ->
// {name}: the routine's secret is rotated and saved as an API key
// of the owning agent; only the key name comes back, never the
// secret. Without an agent-key producer the store refuses (400)
// before rotating anything.
func giveWebhookSecretToAgent(s WebhookRoutesStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"id", "owner"}, nil)
		if err != nil {
			return Result{}, err
		}
		id, owner, err := decodeWebhookRef(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveWebhookOwner(ctx, s, owner)
		if err != nil {
			return Result{}, err
		}
		name, err := s.GiveSecretToAgent(ctx, owner, id)
		if err != nil {
			return Result{}, routineError(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"name": name}}, nil
	}
}

// setWebhookSenderSecret serves POST
// /v1/admin/events/routines/set-secret {id, owner, secret} -> {}:
// the routine adopts the sender's own signing secret (the store
// trims it and enforces the printable 16..1024 pattern).
func setWebhookSenderSecret(s WebhookRoutesStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"id", "owner", "secret"}, nil)
		if err != nil {
			return Result{}, err
		}
		id, owner, err := decodeWebhookRef(raw)
		if err != nil {
			return Result{}, err
		}
		var secret string
		if err := json.Unmarshal(raw["secret"], &secret); err != nil {
			return Result{}, errInvalid("secret must be a string")
		}
		if utf16Len(secret) > 1024 {
			return Result{}, errInvalid("secret is too long")
		}
		owner, err = resolveWebhookOwner(ctx, s, owner)
		if err != nil {
			return Result{}, err
		}
		if err := s.SetWebhookSecret(ctx, owner, id, secret); err != nil {
			return Result{}, routineError(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// sendWebhookTest serves POST /v1/admin/webhook-tests/send
// {id, owner} -> {eventType, status, reason, runId}: the editor's
// test event, signed with the routine secret and delivered
// in-process. A paused or mismatching routine answers `ignored`
// honestly; it never invents a run.
func sendWebhookTest(s WebhookRoutesStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"id", "owner"}, nil)
		if err != nil {
			return Result{}, err
		}
		id, owner, err := decodeWebhookRef(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveWebhookOwner(ctx, s, owner)
		if err != nil {
			return Result{}, err
		}
		result, err := s.SendWebhookTest(ctx, owner, id)
		if err != nil {
			return Result{}, routineError(err)
		}
		return Result{Status: http.StatusOK, Body: result}, nil
	}
}

// getWebhookDomain serves POST /v1/admin/events/webhook-domain {}
// -> {domain} (null = the default relay domain).
func getWebhookDomain(d WebhookDomainService) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
			return Result{}, err
		}
		domain, err := d.Get()
		if err != nil {
			return Result{}, webhookDomainError(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"domain": untypedStringPtr(domain)}}, nil
	}
}

// updateWebhookDomain serves POST
// /v1/admin/events/webhook-domain/update {domain} -> {domain}.
// A non-null domain must normalize (else 400) and, when it changes,
// pass the checker's probe (else 400, never saved); clearing the
// domain always saves. Re-saving the current domain skips the probe
// like the Bun host.
func updateWebhookDomain(d WebhookDomainService) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"domain"}, nil)
		if err != nil {
			return Result{}, err
		}
		var domain *string
		if string(raw["domain"]) != "null" {
			var value string
			if err := json.Unmarshal(raw["domain"], &value); err != nil {
				return Result{}, errInvalid("domain must be a string or null")
			}
			if utf16Len(value) > routines.WebhookDomainMaxLength {
				return Result{}, errInvalid("domain is too long")
			}
			domain = routines.NormalizeWebhookDomain(value)
			if domain == nil {
				return Result{}, errInvalid("webhook domain is invalid")
			}
		}
		current, err := d.Get()
		if err != nil {
			return Result{}, webhookDomainError(err)
		}
		same := (current == nil && domain == nil) ||
			(current != nil && domain != nil && *current == *domain)
		if domain != nil && !same {
			if err := d.Check(ctx, *domain); err != nil {
				// A failed probe refuses the update with the Bun
				// HostEventsFailure 400 (the check error is the
				// domain-safe reason).
				return Result{}, errInvalid(err.Error())
			}
		}
		if !same {
			if err := d.Save(domain); err != nil {
				return Result{}, webhookDomainError(err)
			}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"domain": untypedStringPtr(domain)}}, nil
	}
}

// webhookDomainError maps domain failures onto the dispatcher error:
// invalid/unreachable/not-forwarded/check-unavailable are honest
// 400s (the Bun HostEventsFailure answers), anything else passes
// through as an internal error.
func webhookDomainError(err error) error {
	for _, known := range []error{
		routines.ErrWebhookDomainUnreachable,
		routines.ErrWebhookDomainNotForwarded,
		routines.ErrWebhookDomainCheckUnavailable,
	} {
		if errors.Is(err, known) {
			return errInvalid(err.Error())
		}
	}
	if routines.IsInvalid(err) {
		return routineError(err)
	}
	return err
}
