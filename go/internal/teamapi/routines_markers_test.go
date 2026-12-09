package teamapi

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Hermetic tests for the routines_markers lane: decision attach
// (defs declared, nothing announced), marker build/parse/gate,
// the pure near-payment projection and the provider-profile
// protocol mirror. No network, no store writes beyond the fake.

func routinesMarkersDefCount(router *Router, name string) int {
	count := 0
	for _, def := range router.defs {
		if def.Name == name {
			count++
		}
	}
	return count
}

func TestRoutinesMarkersAttachDeclaresAllAnnouncesNone(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithRoutineMarkerCapabilities()
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none (no marker has a complete producer)", announced)
	}
	for _, name := range routinesMarkersCapabilities() {
		if got := routinesMarkersDefCount(router, name); got != 1 {
			t.Errorf("def %q count = %d, want 1", name, got)
		}
	}
	served := router.Capabilities()
	for _, name := range routinesMarkersCapabilities() {
		for _, capability := range served {
			if capability == name {
				t.Errorf("capability %q announced in %v, want unannounced", name, served)
			}
		}
	}
	// Idempotent: a second attach merges instead of duplicating.
	router.WithRoutineMarkerCapabilities()
	for _, name := range routinesMarkersCapabilities() {
		if got := routinesMarkersDefCount(router, name); got != 1 {
			t.Errorf("after re-attach def %q count = %d, want 1", name, got)
		}
	}

	// Order-independent against the baseline attach (the eight
	// pre-existing defs merge as no-ops either way round).
	router2 := NewRouter(newFakeStore(), "test")
	router2.WithBaselineCapsExt(newFakeStore())
	router2.WithRoutineMarkerCapabilities()
	for _, name := range []string{
		RoutineEventMarkersCapability, RoutineRunEventMarkersCapability,
		HostedSiteEventMarkersCapability, OpenCodeCapability,
		LocalProvidersCapability, LocalProvidersV2Capability,
		LocalProvidersV3Capability, OpenProvidersV1Capability,
		RoutinesMarkersNearPaymentCapability,
	} {
		if got := routinesMarkersDefCount(router2, name); got != 1 {
			t.Errorf("baseline-first def %q count = %d, want 1", name, got)
		}
		for _, capability := range router2.Capabilities() {
			if capability == name {
				t.Errorf("baseline-first capability %q announced, want unannounced", name)
			}
		}
	}
}

func TestRoutinesMarkersRoutineEventBuildParse(t *testing.T) {
	t.Parallel()
	build := []struct {
		name       string
		action, id string
		want       string
		ok         bool
	}{
		{"created", "created", "r-1", "routine-event:created:r-1", true},
		{"updated", "updated", "r-1", "routine-event:updated:r-1", true},
		{"deleted", "deleted", "r-1", "routine-event:deleted:r-1", true},
		{"bad action", "paused", "r-1", "", false},
		{"empty id", "created", "", "", false},
		{"id over limit", "created", strings.Repeat("a", 129), "", false},
		{"itemType over limit", "created", strings.Repeat("a", 120), "", false},
	}
	for _, tt := range build {
		t.Run("build/"+tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := BuildRoutinesMarkersRoutineEventItemType(tt.action, tt.id)
			if ok != tt.ok || got != tt.want {
				t.Errorf("build(%q,%q) = %q,%v want %q,%v", tt.action, tt.id, got, ok, tt.want, tt.ok)
			}
		})
	}
	parse := []struct {
		name     string
		itemType string
		action   string
		id       string
		ok       bool
	}{
		{"plain", "routine-event:created:r-1", "created", "r-1", true},
		{"colon in id", "routine-event:deleted:a:b", "deleted", "a:b", true},
		{"bad action", "routine-event:paused:r-1", "", "", false},
		{"no separator", "routine-event:created", "", "", false},
		{"empty id", "routine-event:created:", "", "", false},
		{"id over limit", "routine-event:created:" + strings.Repeat("a", 129), "", "", false},
		{"wrong prefix", "routine-run-event:running:r-1:run-1", "", "", false},
		{"empty", "", "", "", false},
	}
	for _, tt := range parse {
		t.Run("parse/"+tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ParseRoutinesMarkersRoutineEventItemType(tt.itemType)
			if ok != tt.ok {
				t.Fatalf("parse(%q) ok = %v, want %v", tt.itemType, ok, tt.ok)
			}
			if ok && (got.Action != tt.action || got.RoutineID != tt.id) {
				t.Errorf("parse(%q) = %+v, want {%s %s}", tt.itemType, got, tt.action, tt.id)
			}
		})
	}
	// Text rule: trimmed routine name, 1..80 UTF-16 units.
	if _, name, ok := RoutinesMarkersRoutineEventFromText("routine-event:created:r-1", "  Morning run  "); !ok || name != "Morning run" {
		t.Errorf("FromText ok/name = %v/%q, want true/Morning run", ok, name)
	}
	if _, _, ok := RoutinesMarkersRoutineEventFromText("routine-event:created:r-1", "   "); ok {
		t.Error("FromText blank text ok = true, want false")
	}
	if _, _, ok := RoutinesMarkersRoutineEventFromText("routine-event:created:r-1", strings.Repeat("a", 81)); ok {
		t.Error("FromText 81-unit name ok = true, want false")
	}
}

func TestRoutinesMarkersRoutineRunEventBuildParse(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"running", "needs-attention", "succeeded", "failed", "interrupted", "cancelled"} {
		itemType, ok := BuildRoutinesMarkersRoutineRunEventItemType(status, "r-1", "run-9")
		if !ok || itemType != "routine-run-event:"+status+":r-1:run-9" {
			t.Errorf("build(%s) = %q,%v", status, itemType, ok)
		}
		got, ok := ParseRoutinesMarkersRoutineRunEventItemType(itemType)
		if !ok || got.Status != status || got.RoutineID != "r-1" || got.RunID != "run-9" {
			t.Errorf("parse(%q) = %+v,%v", itemType, got, ok)
		}
	}
	invalid := []string{
		"routine-run-event:queued:r-1:run-9",
		"routine-run-event:running:r-1",
		"routine-run-event:running:r-1:run-9:extra",
		"routine-run-event:running::run-9",
		"routine-run-event:running:r-1:",
		"routine-event:created:r-1",
	}
	for _, itemType := range invalid {
		if _, ok := ParseRoutinesMarkersRoutineRunEventItemType(itemType); ok {
			t.Errorf("parse(%q) ok = true, want false", itemType)
		}
	}
	if _, ok := BuildRoutinesMarkersRoutineRunEventItemType("queued", "r-1", "run-9"); ok {
		t.Error("build queued ok = true, want false (Bun never stamps queued)")
	}
	if _, name, ok := RoutinesMarkersRoutineRunEventFromText("routine-run-event:failed:r-1:run-9", "Nightly"); !ok || name != "Nightly" {
		t.Errorf("FromText = %v/%q, want true/Nightly", ok, name)
	}
}

func TestRoutinesMarkersHostedSiteBuildParseDetails(t *testing.T) {
	t.Parallel()
	itemType, ok := BuildRoutinesMarkersHostedSiteItemType("publish", "running", "op-1")
	if !ok || itemType != "hosted-site-event:publish:running:op-1" {
		t.Fatalf("build = %q,%v", itemType, ok)
	}
	action, status, opID, ok := ParseRoutinesMarkersHostedSiteItemType(itemType)
	if !ok || action != "publish" || status != "running" || opID != "op-1" {
		t.Errorf("parse = %q/%q/%q,%v", action, status, opID, ok)
	}
	for _, bad := range []string{
		"hosted-site-event:publish:running:op-1:extra",
		"hosted-site-event:publish:queued:op-1",
		"hosted-site-event:deploy:running:op-1",
		"routine-event:created:r-1",
	} {
		if _, _, _, ok := ParseRoutinesMarkersHostedSiteItemType(bad); ok {
			t.Errorf("parse(%q) ok = true, want false", bad)
		}
	}

	publishDetails := RoutinesMarkersHostedSiteDetails{Title: "My page"}
	text, ok := RoutinesMarkersHostedSiteEventText(publishDetails)
	if !ok {
		t.Fatal("publish-pending details must be valid")
	}
	event, ok := RoutinesMarkersHostedSiteEventFromText("hosted-site-event:publish:running:op-1", text)
	if !ok || event.Action != "publish" || event.Details.Title != "My page" {
		t.Errorf("FromText pending publish = %+v,%v", event, ok)
	}
	// The same details under a delete event miss the match rule
	// (every non-(publish,non-succeeded) event names its site).
	if _, ok := RoutinesMarkersHostedSiteEventFromText("hosted-site-event:delete:succeeded:op-1", text); ok {
		t.Error("delete without siteId ok = true, want false")
	}
	liveDetails := RoutinesMarkersHostedSiteDetails{
		SiteID: strPtr("site-1"), Title: "My page",
		Hostname: strPtr("site.openbot.site"), URL: strPtr("https://site.openbot.site"),
	}
	liveText, ok := RoutinesMarkersHostedSiteEventText(liveDetails)
	if !ok {
		t.Fatal("live details (https URL) must be valid")
	}
	if _, ok := RoutinesMarkersHostedSiteEventFromText("hosted-site-event:publish:succeeded:op-1", liveText); !ok {
		t.Error("succeeded publish with site ok = false, want true")
	}
	httpDetails := liveDetails
	httpDetails.URL = strPtr("http://site.openbot.localhost:8080")
	if _, ok := RoutinesMarkersHostedSiteEventText(httpDetails); !ok {
		t.Error("http localhost URL with port must be valid")
	}

	invalidDetails := []RoutinesMarkersHostedSiteDetails{
		{Title: "   "},
		{Title: strings.Repeat("a", 121)},
		{SiteID: strPtr(""), Title: "x"},
		{SiteID: strPtr("s-1"), Title: "x", Hostname: strPtr("Site.OpenBot.Site")},
		{SiteID: strPtr("s-1"), Title: "x", Hostname: strPtr("site.example.com")},
		{SiteID: strPtr("s-1"), Title: "x", Hostname: strPtr("site.openbot.site"), URL: strPtr("https://site.openbot.site:8443")},
		{SiteID: strPtr("s-1"), Title: "x", Hostname: strPtr("site.openbot.site"), URL: strPtr("http://site.openbot.localhost:80")},
		{SiteID: strPtr("s-1"), Title: "x", Hostname: strPtr("site.openbot.site"), URL: strPtr("https://site.openbot.site/path")},
		{SiteID: strPtr("s-1"), Title: "x", URL: strPtr("https://site.openbot.site")},
	}
	for i, details := range invalidDetails {
		if RoutinesMarkersHostedSiteDetailsValid(details) {
			t.Errorf("details[%d] %+v valid = true, want false", i, details)
		}
		if _, ok := RoutinesMarkersHostedSiteEventText(details); ok {
			t.Errorf("details[%d] text ok = true, want false", i)
		}
	}
	if _, ok := RoutinesMarkersHostedSiteEventFromText("hosted-site-event:publish:running:op-1", "{not json"); ok {
		t.Error("malformed details JSON ok = true, want false")
	}
}

func TestRoutinesMarkersMarkerGate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		itemType string
		caps     []string
		want     bool
	}{
		{"routine claimed", "routine-event:created:r-1", []string{RoutineEventMarkersCapability}, true},
		{"routine unclaimed", "routine-event:created:r-1", []string{"other-v1"}, false},
		{"routine nil caps", "routine-event:created:r-1", nil, false},
		{"marketplace rides routine cap", "marketplace-suggestion:abc", []string{RoutineEventMarkersCapability}, true},
		{"marketplace unclaimed", "marketplace-suggestion:abc", nil, false},
		{"run claimed", "routine-run-event:running:r-1:run-1", []string{RoutineRunEventMarkersCapability}, true},
		{"run wrong cap", "routine-run-event:running:r-1:run-1", []string{RoutineEventMarkersCapability}, false},
		{"hosted claimed", "hosted-site-event:publish:running:op-1", []string{HostedSiteEventMarkersCapability}, true},
		{"hosted unclaimed", "hosted-site-event:publish:running:op-1", []string{}, false},
		{"setting-link claimed", "setting-link:agent.model", []string{RoutExtSettingLinkMarkersCapability}, true},
		{"setting-link unclaimed", "setting-link:agent.model", nil, false},
		{"unknown passes", "commentary", nil, true},
		{"empty passes", "", nil, true},
		{"plain message passes", "final_answer", []string{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := RoutinesMarkersMarkerSupported(tt.itemType, tt.caps); got != tt.want {
				t.Errorf("supported(%q, %v) = %v, want %v", tt.itemType, tt.caps, got, tt.want)
			}
		})
	}
}

func routinesMarkersPaymentNode() map[string]any {
	return map[string]any{
		"domain": "pay.example.com", "amount": "12.5", "symbol": "NEAR",
		"reason": "invoice 9", "state": "paid", "automatic": true,
		"transactionHash": "11111111111111111111111111111111", "detail": nil,
	}
}

func TestRoutinesMarkersNearPaymentsProjection(t *testing.T) {
	t.Parallel()
	source := map[string]any{
		"messages": []any{
			map[string]any{"id": "m-1", "text": "paid", "nearPayment": routinesMarkersPaymentNode()},
			map[string]any{"id": "m-2", "text": "unpaid", "nearPayment": map[string]any{"domain": "not a domain"}},
		},
	}
	target := map[string]any{
		"snapshot": map[string]any{
			"messages": []any{
				map[string]any{"id": "m-1", "text": "paid"},
				map[string]any{"id": "m-2", "text": "unpaid"},
				map[string]any{"id": "m-1"}, // no text: never stamped
			},
		},
	}
	got := RoutinesMarkersWithNearPayments(target, source)
	messages := got.(map[string]any)["snapshot"].(map[string]any)["messages"].([]any)
	stamped := messages[0].(map[string]any)["nearPayment"].(map[string]any)
	if stamped["domain"] != "pay.example.com" || stamped["state"] != "paid" || stamped["automatic"] != true ||
		stamped["amount"] != "12.5" || stamped["detail"] != nil {
		t.Errorf("stamped payment = %v, want the source payment verbatim", stamped)
	}
	if _, present := messages[1].(map[string]any)["nearPayment"]; present {
		t.Error("invalid payment must not be collected/stamped")
	}
	if _, present := messages[2].(map[string]any)["nearPayment"]; present {
		t.Error("node without text must not be stamped (Bun apply rule)")
	}
	// Stamped copies are fresh per node: mutating one must not
	// alias the source or another stamp.
	stamped["state"] = "tampered"
	if source["messages"].([]any)[0].(map[string]any)["nearPayment"].(map[string]any)["state"] != "paid" {
		t.Error("stamp aliases the source payment")
	}

	// No valid payments: target returned untouched.
	plain := map[string]any{"id": "m-1", "text": "paid"}
	before := map[string]any{"id": "m-1", "text": "paid"}
	if out := RoutinesMarkersWithNearPayments(plain, map[string]any{"x": 1}); !reflect.DeepEqual(out, before) {
		t.Errorf("empty-source projection = %v, want untouched %v", out, before)
	}

	// Validator table (isConversationNearPayment mirror).
	valid := routinesMarkersPaymentNode()
	if !RoutinesMarkersIsNearPayment(valid) {
		t.Error("reference payment must validate")
	}
	invalidMutations := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"bad domain", func(m map[string]any) { m["domain"] = "Pay.Example.COM" }},
		{"single-label domain", func(m map[string]any) { m["domain"] = "localhost" }},
		{"bad state", func(m map[string]any) { m["state"] = "queued" }},
		{"amount over 80", func(m map[string]any) { m["amount"] = strings.Repeat("a", 81) }},
		{"bad tx hash", func(m map[string]any) { m["transactionHash"] = "0OIl-too-short" }},
		{"missing detail key", func(m map[string]any) { delete(m, "detail") }},
		{"automatic not bool", func(m map[string]any) { m["automatic"] = "yes" }},
		{"detail over 1000", func(m map[string]any) { m["detail"] = strings.Repeat("d", 1001) }},
	}
	for _, tt := range invalidMutations {
		t.Run("invalid/"+tt.name, func(t *testing.T) {
			t.Parallel()
			mutated := routinesMarkersPaymentNode()
			tt.mutate(mutated)
			if RoutinesMarkersIsNearPayment(mutated) {
				t.Errorf("payment with %s must not validate", tt.name)
			}
		})
	}
	// Typed struct form validates through the same fields.
	typed := RoutinesMarkersNearPayment{
		Domain: "pay.example.com", Amount: "1", Symbol: "NEAR", Reason: "r",
		State: "sending", Automatic: false,
	}
	if !RoutinesMarkersIsNearPayment(typed) {
		t.Error("typed payment must validate")
	}
	typed.State = "bogus"
	if RoutinesMarkersIsNearPayment(typed) {
		t.Error("typed payment with bogus state must not validate")
	}
}

func TestRoutinesMarkersNearPaymentsDepthCap(t *testing.T) {
	t.Parallel()
	message := map[string]any{
		"id": "m-1", "text": "paid", "nearPayment": routinesMarkersPaymentNode(),
	}
	wrap := func(value any, layers int) any {
		for i := 0; i < layers; i++ {
			value = map[string]any{"child": value}
		}
		return value
	}
	// Source payment at depth 12 is collected; at depth 13 the
	// contract walk stops before reaching it.
	targetAt := func() map[string]any { return map[string]any{"id": "m-1", "text": "paid"} }
	at12 := RoutinesMarkersWithNearPayments(targetAt(), wrap(message, 12))
	if _, present := at12.(map[string]any)["nearPayment"]; !present {
		t.Error("payment at depth 12 must be collected and stamped")
	}
	target := targetAt()
	out := RoutinesMarkersWithNearPayments(target, wrap(message, 13))
	if _, present := out.(map[string]any)["nearPayment"]; present {
		t.Error("payment deeper than the depth cap must not be stamped")
	}
}

func TestRoutinesMarkersEventProtocolMirror(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		claimed []string
		want    int
	}{
		{"open wins", []string{"opencode", OpenProvidersV1Capability}, 8},
		{"v3", []string{LocalProvidersV3Capability}, 7},
		{"v2 over local", []string{LocalProvidersCapability, LocalProvidersV2Capability}, 6},
		{"local over opencode", []string{OpenCodeCapability, LocalProvidersCapability}, 5},
		{"opencode only", []string{OpenCodeCapability}, 4},
		{"none", nil, 1},
		{"unknown markers", []string{"routines-once-v1"}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := RoutinesMarkersEventProtocol(tt.claimed); got != tt.want {
				t.Errorf("eventProtocol(%v) = %d, want %d", tt.claimed, got, tt.want)
			}
		})
	}
}

func TestRoutinesMarkersEmitterRoundTrip(t *testing.T) {
	t.Parallel()
	// The routines-package builders stamp values the teamapi
	// parsers/gate accept — the two halves of the seam agree.
	routineMsg, ok := routines.RoutineMarkerMessage("updated", routines.Routine{ID: "r-7", Name: "Nightly"})
	if !ok {
		t.Fatal("routine builder rejected a plain routine")
	}
	event, name, ok := RoutinesMarkersRoutineEventFromText(routineMsg.ItemType, routineMsg.Text)
	if !ok || event.Action != "updated" || event.RoutineID != "r-7" || name != "Nightly" {
		t.Errorf("round trip = %+v/%q,%v", event, name, ok)
	}
	if !RoutinesMarkersMarkerSupported(routineMsg.ItemType, []string{RoutineEventMarkersCapability}) {
		t.Error("claiming peer must support the routine marker")
	}
	if RoutinesMarkersMarkerSupported(routineMsg.ItemType, nil) {
		t.Error("unclaiming peer must not support the routine marker")
	}

	status := "succeeded"
	routineID := "r-7"
	routineName := "Nightly"
	runMsg, ok := routines.RoutineRunMarkerMessage(routines.RoutineRun{
		ID: "run-3", RoutineID: &routineID, RoutineName: &routineName, Status: &status,
	})
	if !ok {
		t.Fatal("run builder rejected a succeeded run")
	}
	runEvent, _, ok := RoutinesMarkersRoutineRunEventFromText(runMsg.ItemType, runMsg.Text)
	if !ok || runEvent.Status != "succeeded" || runEvent.RoutineID != "r-7" || runEvent.RunID != "run-3" {
		t.Errorf("run round trip = %+v,%v", runEvent, ok)
	}
}
