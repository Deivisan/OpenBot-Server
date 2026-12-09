package teamapi

import (
	"context"
	"net"
	"net/http"
	"time"
)

// CRM + email surface (inventory §6 crm/email, §11 L5): the
// `crm-v1`, `email-v1` and `email-drafts-v1` codec modules (11
// capability strings over the three modules: crm-v1; email-v1's
// nine — email-v1, email-order-v1, email-suggest-v1,
// email-files-v1, email-sync-v1, email-templates-v1,
// email-signature-cards-v1, email-domain-rules-v1,
// email-multi-account-v1; and email-drafts-v1). Fork pin
// 5221b9a222. Bun contracts:
// packages/contracts/src/team-protocol/{crm-v1,email-v1,
// email-drafts-v1}.ts over ipc-crm.ts / ipc-email.ts; Bun
// producers: src/backend/crm/crm-store.ts (+ migration
// 0063-crm.ts) and src/main/email/email-service.ts with its
// account/preferences/template stores.
//
// What is REAL here (a local producer exists in Bun and is
// mirrored over the same persistence):
//
//   - CRM people surface: SQLite tables crm_* in the shared
//     userData database (migration 0063 DDL verbatim, CREATE
//     TABLE IF NOT EXISTS) — overview, customers, payments,
//     activity (100-row pages), apply (every change kind,
//     including proposal-decide over crm_proposals), and the
//     enabled flag in openbot-crm-v1.json. A Bun-written
//     database reads here and vice versa. All routes are
//     Admin (Bun route-crm.ts requireAdmin on every route).
//   - Email local stores, in userData like the Bun host
//     (application-services.ts passes userData as the email
//     directory): settings (enabled in
//     email-preferences.json), the accounts file
//     (email-accounts.json; the `secret` stays opaque — this
//     host has no SecretStorageCipher seam, so passwords are
//     never decrypted, sealed or exposed), overview accounts/
//     tags/rules/domain rules/order/default account, the
//     preference-only apply kinds (tag-*, *-order, rule-set /
//     domain-rule-set removal, default-account), the
//     templates/signatures/cards/pictures library
//     (email-templates.json + email-template-pictures/), and
//     detect (provider presets + autoconfig fetch + MX/SRV
//     DNS, with the Bun timeouts).
//   - Gating mirrors Bun: every email operation except
//     settings/set-settings fails 404 `missing` while the
//     feature is disabled (email-service.ts `gated`), after
//     the body codec has run (route-email.ts parses first).
//     set-settings, detect and the account writes are Admin
//     (EMAIL_ADMIN_ROUTES); apply kind=default-account is
//     Admin-checked in the handler (the Bun route reads the
//     body kind for the same check). The per-request peer
//     capability claims (route-email.ts 400s) have no
//     dispatcher equivalent and stay ungated, like the
//     notification-rules lane documented.
//
// Honest deferrals (route registered, no producer — each is
// documented per route in crm_email_crm_routes.go /
// crm_email_routes.go):
//
//   - CRM source-connect/source-disconnect/source-sync: the
//     Stripe source. Bun validates the key against the Stripe
//     API and syncs over it (crm-source.ts / crm-stripe.ts);
//     this host has no Stripe seam. Declared with a nil
//     handler (honest 400 `unsupported`); crm_sources rows a
//     Bun host wrote still show in overview.sources and keep
//     their rows source-owned (editable() refusals).
//   - Email list/thread when an account exists, send,
//     save-draft, delete-draft, the IMAP apply kinds
//     (flags, tags, move, archive, trash, folder-create/
//     rename/delete/read, folder-icon, rule-set /
//     domain-rule-set with a folder): Bun drives IMAP/SMTP
//     sessions (email-imap.ts). This host has no IMAP/SMTP
//     client and cannot open account secrets, so — exactly
//     like a Bun account whose password fails to decrypt
//     (requireAccess -> "auth") — result-shaped operations
//     answer {ok:false,error:"auth"} (or "missing" for an
//     unknown account, checked first) and thrown-shaped
//     operations answer the Bun-mapped 502/404. Nothing is
//     faked as sent, moved or stored.
//   - add-account / update-account reconnect: Bun refuses to
//     save an account it could not verify against IMAP+SMTP
//     (testAccount). The local pre-checks (duplicate, limit,
//     server-moved-without-password) run for real; the
//     verification itself is deferred with
//     {ok:false,error:"network"} and nothing is saved. A
//     non-reconnect update (name/hue/aliases/catchAll only)
//     is a real local write preserving the stored secret.
//   - enhance and suggest: Bun runs a one-toolless model call
//     (generateText, wired to generateWorkflowText). This
//     host's TurnDriver has no one-shot text seam, and
//     suggest additionally needs the IMAP thread. Declared
//     with a nil handler.
//   - attachment: the file-download route (response is the
//     raw part bytes, not JSON). The dispatcher Result model
//     is JSON; deferred with a nil handler until a raw-body
//     result exists. This is also the deferral behind
//     email-files-v1.
//
// The Gmail question, answered from the Bun sources: the
// team-api email routes are an IMAP/SMTP mail client
// (route-email.ts -> TeamApiEmail -> email-service.ts), NOT
// the Gmail API. `send_gmail_draft` is a separate agent tool
// (src/backend/gmail-drafts.ts + openbot-tool-router.ts) that
// sends a draft already created through the Gmail MCP server
// after a user approval card. This host has no Gmail tool
// seam either (no send_gmail_draft in the Go tree), so both
// paths are deferred above; neither is faked.
//
// Announce policy (announce ONLY complete surfaces):
//   - email-templates-v1 and email-signature-cards-v1 are
//     ANNOUNCED: every route has a real local handler over
//     the template store (pictures included).
//   - crm-v1, email-v1 and email-drafts-v1 stay UNANNOUNCED
//     (deferred routes above). The side-projection strings
//     (email-order-v1, email-domain-rules-v1,
//     email-multi-account-v1, email-sync-v1, email-files-v1,
//     email-suggest-v1) get no manifest entry here: their
//     producers are fields of the deferred overview/apply/
//     attachment surface (overview does carry order,
//     domainRules and a zero sync status per account, the
//     honest pre-sync shape). The coordinator adds entries
//     if it wants them declared-unserved.
//
// Divergences, deliberate and noted where they bite:
//   - CRM activity actor name: the Bun route derives it from
//     the member record (name/email/username); this host's
//     PeerContext carries only the member id, so id and name
//     are the id (sliced to 200 UTF-16 units). Activity rows
//     written by a Bun host keep their stored actor.
//   - singleMailboxOverview / singleMailboxTemplates: Bun
//     filters overview/templates to the default account for
//     peers not claiming email-multi-account-v1. No
//     per-request capability gate exists here, so the full
//     overview/library is served (a peer that claims
//     multi-account gets exactly the Bun shape).
//   - Email account state: no watcher exists, so view()
//     always reports state "ok" / errorCode null (Bun
//     reports the last connection error). Folders are empty
//     and sync zeroes until an IMAP sync producer lands.
//   - search_text normalization is a Latin-focused NFKD-lite
//     (no x/text in go.mod); only the agent search reads it.
//   - Frame-size fitting (route-email.ts fitted/fittedList/
//     fittedThread, route-crm.ts fittedCustomers): the Go
//     Result model has no frame budget; pages are served at
//     contract size uncut.
//
// Coordinator wiring, exactly:
//
//  1. internal/daemon/daemon.go: next to the store open, build
//     crm := teamapi.NewCrmStore(db, userData) and
//     email := teamapi.LoadEmailStore(userData), then call
//     router.WithCrmEmail(teamapi.CrmEmailDeps{Crm: crm,
//     Email: email, OnCrmChanged: ..., OnEmailChanged: ...,
//     OnEmailTemplatesChanged: ...}) once. OnCrmChanged fires
//     after a successful apply / set-settings change (Bun
//     `crm-changed`); OnEmailChanged after settings, account,
//     preference-apply and template writes (Bun
//     `email-changed`); OnEmailTemplatesChanged after the
//     template-library writes (Bun `email-templates-changed`).
//     No capabilityDefs entries are needed for these five
//     capabilities — WithCrmEmail appends them (announced
//     only for the two complete template surfaces).
//  2. When an IMAP/SMTP producer lands, it replaces the
//     deferral handlers in crm_email_routes.go and flips
//     email-v1/email-drafts-v1 to announced; when a Stripe
//     producer lands, the three nil source routes get
//     handlers and crm-v1 flips. Router.Validate guards
//     both flips.

// Capability names (crm-v1.ts, email-v1.ts, email-drafts-v1.ts).
const (
	CrmCapability                 = "crm-v1"
	EmailCapability               = "email-v1"
	EmailDraftsCapability         = "email-drafts-v1"
	EmailTemplatesCapability      = "email-templates-v1"
	EmailSignatureCardsCapability = "email-signature-cards-v1"
)

// CRM routes (CRM_ROUTES).
const (
	CrmOverviewRoute         = "/v1/crm/overview"
	CrmCustomersRoute        = "/v1/crm/customers"
	CrmPaymentsRoute         = "/v1/crm/payments"
	CrmActivityRoute         = "/v1/crm/activity"
	CrmApplyRoute            = "/v1/crm/apply"
	CrmSourceConnectRoute    = "/v1/crm/source-connect"
	CrmSourceDisconnectRoute = "/v1/crm/source-disconnect"
	CrmSourceSyncRoute       = "/v1/crm/source-sync"
	CrmSettingsRoute         = "/v1/crm/settings"
	CrmSetSettingsRoute      = "/v1/crm/set-settings"
)

// Email routes (EMAIL_ROUTES, EMAIL_TEMPLATE_ROUTES,
// EMAIL_SIGNATURE_CARD_ROUTES, EMAIL_DRAFTS_ROUTES).
const (
	EmailSettingsRoute      = "/v1/email/settings"
	EmailSetSettingsRoute   = "/v1/email/set-settings"
	EmailOverviewRoute      = "/v1/email/overview"
	EmailDetectRoute        = "/v1/email/detect"
	EmailAddAccountRoute    = "/v1/email/add-account"
	EmailUpdateAccountRoute = "/v1/email/update-account"
	EmailRemoveAccountRoute = "/v1/email/remove-account"
	EmailListRoute          = "/v1/email/list"
	EmailThreadRoute        = "/v1/email/thread"
	EmailApplyRoute         = "/v1/email/apply"
	EmailSendRoute          = "/v1/email/send"
	EmailEnhanceRoute       = "/v1/email/enhance"
	EmailSuggestRoute       = "/v1/email/suggest"
	EmailAttachmentRoute    = "/v1/email/attachment"
	EmailSaveDraftRoute     = "/v1/email/save-draft"
	EmailDeleteDraftRoute   = "/v1/email/delete-draft"

	EmailTemplatesRoute           = "/v1/email/templates"
	EmailSaveTemplateRoute        = "/v1/email/save-template"
	EmailRemoveTemplateRoute      = "/v1/email/remove-template"
	EmailSaveSignatureRoute       = "/v1/email/save-signature"
	EmailRemoveSignatureRoute     = "/v1/email/remove-signature"
	EmailSetDefaultSignatureRoute = "/v1/email/set-default-signature"
	EmailAddPictureRoute          = "/v1/email/add-picture"
	EmailPictureRoute             = "/v1/email/picture"

	EmailSignatureCardsRoute    = "/v1/email/signature-cards"
	EmailSaveSignatureCardRoute = "/v1/email/save-signature-card"
)

// crmEmailDNS is the detect-time DNS seam (net.DefaultResolver
// satisfies it). Tests inject fakes; production uses the
// resolver default.
type crmEmailDNS interface {
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
}

// CrmEmailDeps is the attach surface for WithCrmEmail.
type CrmEmailDeps struct {
	Crm   *CrmStore
	Email *EmailStore

	// OnCrmChanged fires after a successful CRM apply and
	// after a set-settings change (the daemon emits the
	// `crm-changed` bridge event from it).
	OnCrmChanged func()
	// OnEmailChanged fires after settings, account and
	// preference-apply writes (`email-changed`).
	OnEmailChanged func()
	// OnEmailTemplatesChanged fires after template-library
	// writes (`email-templates-changed`).
	OnEmailTemplatesChanged func()

	// Now supplies timestamps (nil = time.Now). Tests pin it
	// for deterministic template updatedAt values.
	Now func() time.Time
	// DNS resolves MX/SRV for detect (nil = net.DefaultResolver).
	DNS crmEmailDNS
	// HTTPClient fetches autoconfig documents (nil = a client
	// with the Bun 5s timeouts applied per request).
	HTTPClient *http.Client
}

func (d CrmEmailDeps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// WithCrmEmail attaches the CRM and email routes and appends
// their capability defs (announced only where the surface is
// complete: email-templates-v1, email-signature-cards-v1).
// Call it once at startup, after NewRouter. Until it is
// called the routes do not exist (404) and no capability is
// announced.
func (r *Router) WithCrmEmail(deps CrmEmailDeps) []string {
	if deps.Crm == nil || deps.Email == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == CrmCapability {
			return []string{EmailTemplatesCapability, EmailSignatureCardsCapability}
		}
	}
	crm := func(pattern string, h Handler) Route {
		return Route{Method: "POST", Pattern: pattern, Capability: CrmCapability, Handler: h, Admin: true}
	}
	email := func(pattern string, h Handler) Route {
		return Route{Method: "POST", Pattern: pattern, Capability: EmailCapability, Handler: h}
	}
	emailAdmin := func(pattern string, h Handler) Route {
		return Route{Method: "POST", Pattern: pattern, Capability: EmailCapability, Handler: h, Admin: true}
	}
	r.routes = append(r.routes,
		// CRM (Bun requireAdmin on every route). The three
		// Stripe source routes stay declared with no handler
		// until a Stripe producer lands (honest 400).
		crm(CrmOverviewRoute, crmOverview(deps)),
		crm(CrmCustomersRoute, crmCustomers(deps)),
		crm(CrmPaymentsRoute, crmPayments(deps)),
		crm(CrmActivityRoute, crmActivity(deps)),
		crm(CrmApplyRoute, crmApply(deps)),
		Route{Method: "POST", Pattern: CrmSourceConnectRoute, Capability: CrmCapability},
		Route{Method: "POST", Pattern: CrmSourceDisconnectRoute, Capability: CrmCapability},
		Route{Method: "POST", Pattern: CrmSourceSyncRoute, Capability: CrmCapability},
		crm(CrmSettingsRoute, crmSettings(deps)),
		crm(CrmSetSettingsRoute, crmSetSettings(deps)),

		// Email base. settings is ungated; setSettings,
		// detect and the account writes are Admin
		// (EMAIL_ADMIN_ROUTES). enhance/suggest/attachment
		// stay declared with no handler (model / raw-file
		// producers deferred, see the header).
		email(EmailSettingsRoute, emailSettings(deps)),
		emailAdmin(EmailSetSettingsRoute, emailSetSettings(deps)),
		email(EmailOverviewRoute, emailOverview(deps)),
		emailAdmin(EmailDetectRoute, emailDetect(deps)),
		emailAdmin(EmailAddAccountRoute, emailAddAccount(deps)),
		emailAdmin(EmailUpdateAccountRoute, emailUpdateAccount(deps)),
		emailAdmin(EmailRemoveAccountRoute, emailRemoveAccount(deps)),
		email(EmailListRoute, emailList(deps)),
		email(EmailThreadRoute, emailThread(deps)),
		email(EmailApplyRoute, emailApply(deps)),
		email(EmailSendRoute, emailSend(deps)),
		Route{Method: "POST", Pattern: EmailEnhanceRoute, Capability: EmailCapability},
		Route{Method: "POST", Pattern: EmailSuggestRoute, Capability: EmailCapability},
		Route{Method: "POST", Pattern: EmailAttachmentRoute, Capability: EmailCapability},

		// Drafts (email-drafts-v1): IMAP APPEND/DELETE —
		// shaped deferrals in the handlers.
		Route{Method: "POST", Pattern: EmailSaveDraftRoute, Capability: EmailDraftsCapability, Handler: emailSaveDraft(deps)},
		Route{Method: "POST", Pattern: EmailDeleteDraftRoute, Capability: EmailDraftsCapability, Handler: emailDeleteDraft(deps)},

		// Templates + signature cards (complete local
		// surfaces: announced below).
		Route{Method: "POST", Pattern: EmailTemplatesRoute, Capability: EmailTemplatesCapability, Handler: emailTemplates(deps)},
		Route{Method: "POST", Pattern: EmailSaveTemplateRoute, Capability: EmailTemplatesCapability, Handler: emailSaveTemplate(deps)},
		Route{Method: "POST", Pattern: EmailRemoveTemplateRoute, Capability: EmailTemplatesCapability, Handler: emailRemoveTemplate(deps)},
		Route{Method: "POST", Pattern: EmailSaveSignatureRoute, Capability: EmailTemplatesCapability, Handler: emailSaveSignature(deps)},
		Route{Method: "POST", Pattern: EmailRemoveSignatureRoute, Capability: EmailTemplatesCapability, Handler: emailRemoveSignature(deps)},
		Route{Method: "POST", Pattern: EmailSetDefaultSignatureRoute, Capability: EmailTemplatesCapability, Handler: emailSetDefaultSignature(deps)},
		Route{Method: "POST", Pattern: EmailAddPictureRoute, Capability: EmailTemplatesCapability, Handler: emailAddPicture(deps)},
		Route{Method: "POST", Pattern: EmailPictureRoute, Capability: EmailTemplatesCapability, Handler: emailPicture(deps)},
		Route{Method: "POST", Pattern: EmailSignatureCardsRoute, Capability: EmailSignatureCardsCapability, Handler: emailSignatureCards(deps)},
		Route{Method: "POST", Pattern: EmailSaveSignatureCardRoute, Capability: EmailSignatureCardsCapability, Handler: emailSaveSignatureCard(deps)},
	)

	post := func(paths ...string) []RouteRef {
		refs := make([]RouteRef, 0, len(paths))
		for _, p := range paths {
			refs = append(refs, RouteRef{Method: "POST", Path: p})
		}
		return refs
	}
	r.defs = append(r.defs,
		CapabilityDef{Name: CrmCapability, Routes: post(
			CrmOverviewRoute, CrmCustomersRoute, CrmPaymentsRoute, CrmActivityRoute,
			CrmApplyRoute, CrmSourceConnectRoute, CrmSourceDisconnectRoute,
			CrmSourceSyncRoute, CrmSettingsRoute, CrmSetSettingsRoute)},
		CapabilityDef{Name: EmailCapability, Routes: post(
			EmailSettingsRoute, EmailSetSettingsRoute, EmailOverviewRoute, EmailDetectRoute,
			EmailAddAccountRoute, EmailUpdateAccountRoute, EmailRemoveAccountRoute,
			EmailListRoute, EmailThreadRoute, EmailApplyRoute, EmailSendRoute,
			EmailEnhanceRoute, EmailSuggestRoute, EmailAttachmentRoute)},
		CapabilityDef{Name: EmailDraftsCapability, Routes: post(
			EmailSaveDraftRoute, EmailDeleteDraftRoute)},
		CapabilityDef{Name: EmailTemplatesCapability, Routes: post(
			EmailTemplatesRoute, EmailSaveTemplateRoute, EmailRemoveTemplateRoute,
			EmailSaveSignatureRoute, EmailRemoveSignatureRoute,
			EmailSetDefaultSignatureRoute, EmailAddPictureRoute, EmailPictureRoute),
			Announced: true},
		CapabilityDef{Name: EmailSignatureCardsCapability, Routes: post(
			EmailSignatureCardsRoute, EmailSaveSignatureCardRoute),
			Announced: true},
	)
	return []string{EmailTemplatesCapability, EmailSignatureCardsCapability}
}
