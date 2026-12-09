package teamapi

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// crmEmailWireDef finds the single manifest entry for name (fails
// the test unless exactly one exists) and returns it.
func crmEmailWireDef(t *testing.T, router *Router, name string) CapabilityDef {
	t.Helper()
	var found *CapabilityDef
	count := 0
	for i := range router.defs {
		if router.defs[i].Name == name {
			count++
			found = &router.defs[i]
		}
	}
	if count != 1 {
		t.Fatalf("defs for %q: %d entries, want exactly 1", name, count)
	}
	return *found
}

func crmEmailWireAnnounced(router *Router, name string) bool {
	for _, capability := range router.Capabilities() {
		if capability == name {
			return true
		}
	}
	return false
}

func crmEmailWireRefsEqual(t *testing.T, name string, got, want []RouteRef) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s refs: %v, want %v", name, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s refs[%d]: %v, want %v (all: %v)", name, i, got[i], want[i], got)
		}
	}
}

// TestCrmEmailWireCapabilitiesDefaultUnannounced: with no producer
// attested, all six side-projection defs are declared with their
// carrying routes and none is announced; the pre-existing
// WithCrmEmail announcements (templates, signature cards) are
// untouched and Validate passes.
func TestCrmEmailWireCapabilitiesDefaultUnannounced(t *testing.T) {
	router, _, _, _ := crmEmailRouter(t)

	announced := router.WithCrmEmailCapabilities(CrmEmailCapabilityProducers{})
	if len(announced) != 0 {
		t.Fatalf("announced with no producers: %v, want none", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	wantRefs := map[string][]RouteRef{
		EmailOrderCapability: {
			{Method: "POST", Path: EmailOverviewRoute},
			{Method: "POST", Path: EmailApplyRoute},
		},
		EmailSuggestCapability: {
			{Method: "POST", Path: EmailSuggestRoute},
		},
		EmailFilesCapability: {
			{Method: "POST", Path: EmailAttachmentRoute},
		},
		EmailSyncCapability: {
			{Method: "POST", Path: EmailOverviewRoute},
		},
		EmailDomainRulesCapability: {
			{Method: "POST", Path: EmailOverviewRoute},
			{Method: "POST", Path: EmailApplyRoute},
		},
		EmailMultiAccountCapability: {
			{Method: "POST", Path: EmailOverviewRoute},
			{Method: "POST", Path: EmailAddAccountRoute},
			{Method: "POST", Path: EmailUpdateAccountRoute},
			{Method: "POST", Path: EmailRemoveAccountRoute},
		},
	}
	for _, name := range []string{
		EmailOrderCapability, EmailSuggestCapability, EmailFilesCapability,
		EmailSyncCapability, EmailDomainRulesCapability, EmailMultiAccountCapability,
	} {
		def := crmEmailWireDef(t, router, name)
		if def.Announced {
			t.Fatalf("def %s announced without a producer", name)
		}
		crmEmailWireRefsEqual(t, name, def.Routes, wantRefs[name])
		if crmEmailWireAnnounced(router, name) {
			t.Fatalf("capabilities: %s announced without a producer", name)
		}
	}

	// The complete local surfaces stay announced; the incomplete
	// base surfaces stay unannounced (WithCrmEmail policy, unchanged).
	for _, want := range []string{EmailTemplatesCapability, EmailSignatureCardsCapability} {
		if !crmEmailWireAnnounced(router, want) {
			t.Fatalf("capabilities: %s lost its announcement", want)
		}
	}
	for _, unwanted := range []string{CrmCapability, EmailCapability, EmailDraftsCapability} {
		if crmEmailWireAnnounced(router, unwanted) {
			t.Fatalf("capabilities: %s announced with deferred routes", unwanted)
		}
	}
}

// TestCrmEmailWireOrderProducerRoundTrip proves the email-order-v1
// producer end to end over the local store: tag-create + tag-order
// and folder-order writes persist and read back through the
// overview order field. It also pins the honest errors: an unknown
// account answers {ok:false,error:"missing"} and a malformed
// tag-order body answers 400.
func TestCrmEmailWireOrderProducerRoundTrip(t *testing.T) {
	router, _, _, _ := crmEmailRouterAt(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)

	announced := router.WithCrmEmailCapabilities(CrmEmailCapabilityProducers{Order: true})
	if len(announced) != 1 || announced[0] != EmailOrderCapability {
		t.Fatalf("announced: %v, want [%s]", announced, EmailOrderCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !crmEmailWireAnnounced(router, EmailOrderCapability) {
		t.Fatalf("capabilities: %s not announced with its producer", EmailOrderCapability)
	}
	for _, unwanted := range []string{
		EmailSuggestCapability, EmailFilesCapability, EmailSyncCapability,
		EmailDomainRulesCapability, EmailMultiAccountCapability,
	} {
		if crmEmailWireAnnounced(router, unwanted) {
			t.Fatalf("capabilities: %s announced without attestation", unwanted)
		}
	}

	// tag-order round-trip.
	status, body := crmEmailCall(t, router, EmailApplyRoute, `{"kind":"tag-create","name":"Wire","hue":10}`)
	crmEmailOK(t, "tag-create", status, body)
	tagID, _ := body["id"].(string)
	if tagID == "" {
		t.Fatalf("tag-create: %v, want id", body)
	}
	status, body = crmEmailCall(t, router, EmailApplyRoute, `{"kind":"tag-order","tagIds":["`+tagID+`"]}`)
	crmEmailOK(t, "tag-order", status, body)
	if body["ok"] != true {
		t.Fatalf("tag-order: %v, want ok", body)
	}
	status, body = crmEmailCall(t, router, EmailOverviewRoute, `{}`)
	crmEmailOK(t, "overview", status, body)
	order, _ := body["order"].(map[string]any)
	if tags, _ := order["tags"].([]any); len(tags) != 1 || tags[0] != tagID {
		t.Fatalf("overview order.tags: %v, want [%s]", order["tags"], tagID)
	}

	// folder-order round-trip (documented divergence: paths are
	// kept verbatim, there is no IMAP folder cache to filter by).
	status, body = crmEmailCall(t, router, EmailApplyRoute,
		`{"kind":"folder-order","accountId":"acct-1","paths":["INBOX","INBOX.Archive"]}`)
	crmEmailOK(t, "folder-order", status, body)
	if body["ok"] != true {
		t.Fatalf("folder-order: %v, want ok", body)
	}
	status, body = crmEmailCall(t, router, EmailOverviewRoute, `{}`)
	crmEmailOK(t, "overview after folder-order", status, body)
	order, _ = body["order"].(map[string]any)
	folders, _ := order["folders"].([]any)
	if len(folders) != 2 {
		t.Fatalf("overview order.folders: %v, want 2 entries", order["folders"])
	}
	for _, wantPath := range []string{"INBOX", "INBOX.Archive"} {
		matched := false
		for _, entry := range folders {
			place, _ := entry.(map[string]any)
			if place["accountId"] == "acct-1" && place["path"] == wantPath {
				matched = true
			}
		}
		if !matched {
			t.Fatalf("overview order.folders: %v, missing %s for acct-1", order["folders"], wantPath)
		}
	}

	// Errors: unknown account is a result-shaped refusal, a
	// malformed body is a 400 codec error.
	status, body = crmEmailCall(t, router, EmailApplyRoute,
		`{"kind":"folder-order","accountId":"ghost","paths":["INBOX"]}`)
	crmEmailOK(t, "folder-order ghost", status, body)
	if body["ok"] != false || body["error"] != "missing" {
		t.Fatalf("folder-order ghost: %v, want missing", body)
	}
	status, _ = crmEmailCall(t, router, EmailApplyRoute, `{"kind":"tag-order","tagIds":"nope"}`)
	if status != 400 {
		t.Fatalf("tag-order malformed: status %d, want 400", status)
	}
}

// TestCrmEmailWireCapabilitiesHandlerGate: attesting suggest/files
// before their producers land must NOT announce them — the carrying
// routes have nil handlers, so the gate in WithCrmEmailCapabilities
// refuses and Validate stays green. The routes themselves answer
// the honest 400.
func TestCrmEmailWireCapabilitiesHandlerGate(t *testing.T) {
	router, _, _, _ := crmEmailRouter(t)

	announced := router.WithCrmEmailCapabilities(CrmEmailCapabilityProducers{
		Suggest: true,
		Files:   true,
	})
	if len(announced) != 0 {
		t.Fatalf("announced: %v, want none (nil handlers must gate)", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, name := range []string{EmailSuggestCapability, EmailFilesCapability} {
		if crmEmailWireAnnounced(router, name) {
			t.Fatalf("capabilities: %s announced behind a nil handler", name)
		}
		if def := crmEmailWireDef(t, router, name); def.Announced {
			t.Fatalf("def %s announced behind a nil handler", name)
		}
	}
	for _, route := range []string{EmailSuggestRoute, EmailAttachmentRoute} {
		status, _ := crmEmailCall(t, router, route, `{}`)
		if status != 400 {
			t.Fatalf("%s without producer: status %d, want honest 400", route, status)
		}
	}
}

// TestCrmEmailWireCapabilitiesBeforeAttach: calling the caps attach
// before WithCrmEmail declares the defs but announces nothing (no
// handlers yet); after WithCrmEmail a second call announces order.
// Proves idempotency without duplicated defs or refs.
func TestCrmEmailWireCapabilitiesBeforeAttach(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")

	announced := router.WithCrmEmailCapabilities(CrmEmailCapabilityProducers{Order: true})
	if len(announced) != 0 {
		t.Fatalf("announced before WithCrmEmail: %v, want none", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if crmEmailWireAnnounced(router, EmailOrderCapability) {
		t.Fatalf("capabilities: %s announced before its routes exist", EmailOrderCapability)
	}
	_ = crmEmailWireDef(t, router, EmailOrderCapability)

	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	crmStore, err := NewCrmStore(db, dir)
	if err != nil {
		t.Fatalf("NewCrmStore: %v", err)
	}
	emailStore, err := LoadEmailStore(dir)
	if err != nil {
		t.Fatalf("LoadEmailStore: %v", err)
	}
	router.WithCrmEmail(CrmEmailDeps{Crm: crmStore, Email: emailStore})

	announced = router.WithCrmEmailCapabilities(CrmEmailCapabilityProducers{Order: true})
	if len(announced) != 1 || announced[0] != EmailOrderCapability {
		t.Fatalf("announced after WithCrmEmail: %v, want [%s]", announced, EmailOrderCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	def := crmEmailWireDef(t, router, EmailOrderCapability)
	crmEmailWireRefsEqual(t, EmailOrderCapability, def.Routes, []RouteRef{
		{Method: "POST", Path: EmailOverviewRoute},
		{Method: "POST", Path: EmailApplyRoute},
	})

	// Idempotent: a repeat call (and a later unattested call, which
	// never revokes) keeps exactly one def with the same refs.
	announced = router.WithCrmEmailCapabilities(CrmEmailCapabilityProducers{Order: true})
	if len(announced) != 1 || announced[0] != EmailOrderCapability {
		t.Fatalf("announced on repeat: %v, want [%s]", announced, EmailOrderCapability)
	}
	router.WithCrmEmailCapabilities(CrmEmailCapabilityProducers{})
	if !crmEmailWireAnnounced(router, EmailOrderCapability) {
		t.Fatalf("capabilities: %s revoked by an unattested call", EmailOrderCapability)
	}
	def = crmEmailWireDef(t, router, EmailOrderCapability)
	if len(def.Routes) != 2 {
		t.Fatalf("order refs after repeat calls: %v, want 2 refs, no duplicates", def.Routes)
	}
}
