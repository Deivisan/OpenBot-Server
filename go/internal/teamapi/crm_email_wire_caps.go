// Capability manifest entries for the six email-v1 side-projection
// strings (lane crm_email_wire): email-order-v1, email-suggest-v1,
// email-files-v1, email-sync-v1, email-domain-rules-v1 and
// email-multi-account-v1.
//
// Pinned contracts (fork Deivisan/openbot @ 5221b9a222):
// packages/contracts/src/team-protocol/email-v1.ts exports nine
// capability strings over EMAIL_ROUTES / EMAIL_TEMPLATE_ROUTES /
// EMAIL_SIGNATURE_CARD_ROUTES. The base string (email-v1), the two
// template strings and email-drafts-v1 / crm-v1 already have defs in
// WithCrmEmail (crm_email.go); the six side strings had no manifest
// entry at all — that is the gap this file closes. In Bun
// (src/main/team-api-server.ts #servedCapabilities) all nine strings
// (plus crm-v1) are gated on a single options.email / options.crm
// object, and the side strings are projections of that one service:
// fields of the overview (order, domainRules, sync, accounts), apply
// kinds (tag-order, folder-order, domain-rule-set), the suggest and
// attachment routes, and the email-sync-changed event filtered per
// peer capability (src/main/team-api/email-single-mailbox.ts).
//
// Producer state in this host (audited against crm_email_*.go; see
// docs/lanes/crm_email_wire.md):
//
//   - email-order-v1: REAL. overview carries order and the apply
//     kinds tag-order / folder-order persist through EmailStore
//     (email-preferences.json) and round-trip in the next overview.
//     Documented divergence: folder-order accepts every sent path
//     because this host has no IMAP folder cache to filter against
//     (Bun filters to cachedFolders). Announceable.
//   - email-domain-rules-v1: PARTIAL. overview carries domainRules
//     and domain-rule-set removal (folderPath:null) is a real local
//     write, but setting a rule needs the IMAP folder list and is
//     deferred ({ok:false,error:"auth"}). Do not attest yet.
//   - email-multi-account-v1: PARTIAL. overview lists every stored
//     account (no single-mailbox filtering here) and update/remove
//     are real local writes, but add-account needs IMAP/SMTP
//     verification (Bun testAccount) and currently saves nothing
//     ({ok:false,error:"network"}). Do not attest yet.
//   - email-sync-v1: ABSENT. overview.sync is a zero-only pre-sync
//     shape (loaded/total 0, retryAt null per account); there is no
//     watcher and no email-sync-changed event producer. Do not attest.
//   - email-suggest-v1: ABSENT. The route is declared with a nil
//     handler (Bun runs a one-shot model call over the IMAP thread;
//     this host has neither seam). The handler gate below keeps it
//     unannounced even if attested early.
//   - email-files-v1: ABSENT. The attachment route is declared with
//     a nil handler (the Bun response is the raw part bytes; the
//     dispatcher Result model is JSON, and no IMAP part producer
//     exists). The handler gate below keeps it unannounced.
//
// WithCrmEmailCapabilities therefore takes one bool per producer: the
// caller (daemon) attests presence, and this file additionally
// refuses to announce any capability whose carrying routes lack a
// handler. Attestation is a one-way switch (like the other With*
// caps attaches): flags only ever announce, never revoke, so call it
// once at startup, AFTER WithCrmEmail.
package teamapi

// Side-projection capability names (email-v1.ts).
const (
	EmailOrderCapability        = "email-order-v1"
	EmailSuggestCapability      = "email-suggest-v1"
	EmailFilesCapability        = "email-files-v1"
	EmailSyncCapability         = "email-sync-v1"
	EmailDomainRulesCapability  = "email-domain-rules-v1"
	EmailMultiAccountCapability = "email-multi-account-v1"
)

// Carrying routes per side string: the contract routes whose
// request/response (or event) the projection lives on. These are
// already registered by WithCrmEmail under email-v1; the refs here
// only feed the manifest and the handler-presence gate.
var (
	crmEmailWireOrderRouteRefs = []RouteRef{
		{Method: "POST", Path: EmailOverviewRoute},
		{Method: "POST", Path: EmailApplyRoute},
	}
	crmEmailWireSuggestRouteRefs = []RouteRef{
		{Method: "POST", Path: EmailSuggestRoute},
	}
	crmEmailWireFilesRouteRefs = []RouteRef{
		{Method: "POST", Path: EmailAttachmentRoute},
	}
	crmEmailWireSyncRouteRefs = []RouteRef{
		{Method: "POST", Path: EmailOverviewRoute},
	}
	crmEmailWireDomainRulesRouteRefs = []RouteRef{
		{Method: "POST", Path: EmailOverviewRoute},
		{Method: "POST", Path: EmailApplyRoute},
	}
	crmEmailWireMultiAccountRouteRefs = []RouteRef{
		{Method: "POST", Path: EmailOverviewRoute},
		{Method: "POST", Path: EmailAddAccountRoute},
		{Method: "POST", Path: EmailUpdateAccountRoute},
		{Method: "POST", Path: EmailRemoveAccountRoute},
	}
)

// CrmEmailCapabilityProducers attests which side-projection email
// producers are live (see the file header for each activation
// condition). The zero value attests nothing: every def is declared
// and none is announced.
type CrmEmailCapabilityProducers struct {
	// Order: overview.order plus apply tag-order/folder-order over
	// the local preference store. True in the current host.
	Order bool
	// Suggest: a one-shot model producer over an IMAP thread behind
	// /v1/email/suggest. False until that seam exists.
	Suggest bool
	// Files: an IMAP attachment producer behind /v1/email/attachment
	// (raw part bytes). False until the raw-body result and the
	// producer exist.
	Files bool
	// Sync: an IMAP watcher producing real overview.sync statuses
	// and email-sync-changed events. False until the watcher lands;
	// the zero-only sync shape in overview is not a producer.
	Sync bool
	// DomainRules: domain-rule-set with a folder validated against
	// a live IMAP folder list. False until that producer lands;
	// removal-only is not enough to attest.
	DomainRules bool
	// MultiAccount: verified account creation (IMAP/SMTP
	// testAccount behind add-account). False until verification
	// exists; listing stored accounts is not enough to attest.
	MultiAccount bool
}

// WithCrmEmailCapabilities declares the six side-projection defs with
// their carrying routes and announces each one only when its producer
// is attested in p AND every carrying route has a handler. It is
// idempotent (ensureCapabilityDefLocked never duplicates defs or
// refs) and returns the names it announced, for the daemon log. Call
// it once at startup after WithCrmEmail; calling it before
// WithCrmEmail declares the defs but announces nothing (the handler
// gate), and a later call can still announce.
func (r *Router) WithCrmEmailCapabilities(p CrmEmailCapabilityProducers) []string {
	specs := []struct {
		name     string
		refs     []RouteRef
		producer bool
	}{
		{EmailOrderCapability, crmEmailWireOrderRouteRefs, p.Order},
		{EmailSuggestCapability, crmEmailWireSuggestRouteRefs, p.Suggest},
		{EmailFilesCapability, crmEmailWireFilesRouteRefs, p.Files},
		{EmailSyncCapability, crmEmailWireSyncRouteRefs, p.Sync},
		{EmailDomainRulesCapability, crmEmailWireDomainRulesRouteRefs, p.DomainRules},
		{EmailMultiAccountCapability, crmEmailWireMultiAccountRouteRefs, p.MultiAccount},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	announced := make([]string, 0, len(specs))
	for _, spec := range specs {
		r.ensureCapabilityDefLocked(spec.name, spec.refs)
		if !spec.producer {
			continue
		}
		if !r.crmEmailWireServedLocked(spec.refs) {
			continue
		}
		r.setAnnouncedLocked(spec.name)
		announced = append(announced, spec.name)
	}
	return announced
}

// crmEmailWireServedLocked reports whether every ref resolves to a
// registered route with a handler. The caller holds r.mu.
func (r *Router) crmEmailWireServedLocked(refs []RouteRef) bool {
	for _, ref := range refs {
		route, _, _ := r.lookupLocked(ref.Method, ref.Path)
		if route.Pattern == "" || route.Handler == nil {
			return false
		}
	}
	return true
}
