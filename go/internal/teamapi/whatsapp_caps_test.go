package teamapi

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// Hermetic coverage for WithWhatsAppExtraCapabilities: the manifest
// side of whatsapp-read-only-v1 / whatsapp-every-message-v1. Routes
// are stubs (the real handlers are covered in the connectors
// package); everything here is in-memory, no store, no network.

func whatsappCapsStubRoutes() []Route {
	stub := func(_ context.Context, _ Request) (Result, error) {
		return Result{Status: 200, Body: map[string]any{}}, nil
	}
	return []Route{
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/read-only", Capability: WhatsAppReadOnlyCapability, Handler: stub},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/read-only/update", Capability: WhatsAppReadOnlyCapability, Handler: stub},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/every-message", Capability: WhatsAppEveryMessageCapability, Handler: stub},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/every-message/update", Capability: WhatsAppEveryMessageCapability, Handler: stub},
	}
}

func whatsappCapsDef(t *testing.T, r *Router, name string) CapabilityDef {
	t.Helper()
	for _, def := range r.defs {
		if def.Name == name {
			return def
		}
	}
	t.Fatalf("router declares no def for %q", name)
	return CapabilityDef{}
}

func whatsappCapsDefCount(r *Router, name string) int {
	n := 0
	for _, def := range r.defs {
		if def.Name == name {
			n++
		}
	}
	return n
}

func whatsappCapsAnnounced(r *Router) map[string]bool {
	out := map[string]bool{}
	for _, name := range r.Capabilities() {
		out[name] = true
	}
	return out
}

var whatsappCapsWantRefs = map[string][]RouteRef{
	WhatsAppReadOnlyCapability: {
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/read-only"},
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/read-only/update"},
	},
	WhatsAppEveryMessageCapability: {
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/every-message"},
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/every-message/update"},
	},
}

// TestWithWhatsAppExtraCapabilitiesAnnouncesWithEngine: contract
// present at the pin + real engine -> both capabilities announced
// with the exact pinned route sets, Validate passes, and a second
// call is idempotent (no duplicate defs or refs).
func TestWithWhatsAppExtraCapabilitiesAnnouncesWithEngine(t *testing.T) {
	if WhatsAppReadOnlyCapability != "whatsapp-read-only-v1" || WhatsAppEveryMessageCapability != "whatsapp-every-message-v1" {
		t.Fatalf("capability names = %q / %q", WhatsAppReadOnlyCapability, WhatsAppEveryMessageCapability)
	}
	router := NewRouter(newFakeStore(), "test")
	router.AddRoutes(whatsappCapsStubRoutes())

	announced := router.WithWhatsAppExtraCapabilities(true)
	want := []string{WhatsAppReadOnlyCapability, WhatsAppEveryMessageCapability}
	if !reflect.DeepEqual(announced, want) {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after announce: %v", err)
	}
	caps := whatsappCapsAnnounced(router)
	for _, name := range want {
		if !caps[name] {
			t.Errorf("capability %q not in Capabilities()", name)
		}
		def := whatsappCapsDef(t, router, name)
		if !def.Announced {
			t.Errorf("def %q Announced=false after engine attach", name)
		}
		if !reflect.DeepEqual(def.Routes, whatsappCapsWantRefs[name]) {
			t.Errorf("def %q routes = %v, want %v", name, def.Routes, whatsappCapsWantRefs[name])
		}
	}
	if res := router.Dispatch(context.Background(), "POST", "/v1/admin/connectors/whatsapp/read-only", nil); res.Status != 200 {
		t.Fatalf("read-only dispatch = %d, want 200 (stub)", res.Status)
	}

	// Idempotent: declaring again merges nothing.
	router.WithWhatsAppExtraCapabilities(true)
	for _, name := range want {
		if n := whatsappCapsDefCount(router, name); n != 1 {
			t.Errorf("def %q count after second call = %d, want 1", name, n)
		}
		if def := whatsappCapsDef(t, router, name); len(def.Routes) != 2 {
			t.Errorf("def %q routes after second call = %v, want 2 refs", name, def.Routes)
		}
	}
}

// TestWithWhatsAppExtraCapabilitiesNoEngineDeclaredUnannounced:
// contract present but no engine -> defs declared with the exact
// routes, announced by nobody, Validate still passes (unannounced
// defs need no handler, and the stub routes exist anyway).
func TestWithWhatsAppExtraCapabilitiesNoEngineDeclaredUnannounced(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.AddRoutes(whatsappCapsStubRoutes())

	if announced := router.WithWhatsAppExtraCapabilities(false); len(announced) != 0 {
		t.Fatalf("announced without engine = %v, want none", announced)
	}
	caps := whatsappCapsAnnounced(router)
	for _, name := range []string{WhatsAppReadOnlyCapability, WhatsAppEveryMessageCapability} {
		if caps[name] {
			t.Errorf("capability %q announced without an engine", name)
		}
		def := whatsappCapsDef(t, router, name)
		if def.Announced {
			t.Errorf("def %q Announced=true without an engine", name)
		}
		if !reflect.DeepEqual(def.Routes, whatsappCapsWantRefs[name]) {
			t.Errorf("def %q routes = %v, want %v", name, def.Routes, whatsappCapsWantRefs[name])
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate with unannounced defs: %v", err)
	}
}

// TestWithWhatsAppExtraCapabilitiesNoContractNoOp: when the pinned
// contracts do not exist the attach is a total no-op — no defs, no
// announcement, engine or not. The package seam is flipped for the
// duration of the test (never parallel: it is package state).
func TestWithWhatsAppExtraCapabilitiesNoContractNoOp(t *testing.T) {
	old := whatsappCapsContractPresent
	whatsappCapsContractPresent = false
	defer func() { whatsappCapsContractPresent = old }()

	for _, enginePresent := range []bool{true, false} {
		router := NewRouter(newFakeStore(), "test")
		router.AddRoutes(whatsappCapsStubRoutes())
		if announced := router.WithWhatsAppExtraCapabilities(enginePresent); len(announced) != 0 {
			t.Fatalf("enginePresent=%v announced = %v, want none without contract", enginePresent, announced)
		}
		for _, name := range []string{WhatsAppReadOnlyCapability, WhatsAppEveryMessageCapability} {
			if n := whatsappCapsDefCount(router, name); n != 0 {
				t.Errorf("enginePresent=%v def %q count = %d, want 0 (no-op)", enginePresent, name, n)
			}
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("enginePresent=%v Validate: %v", enginePresent, err)
		}
	}
}

// TestWithWhatsAppExtraCapabilitiesValidateGatesAnnouncement:
// announcing before the routes exist must fail Validate (the guard
// is what keeps an announced capability from advertising a dead
// button); once the stub routes land, Validate passes and both
// capabilities surface in Capabilities().
func TestWithWhatsAppExtraCapabilitiesValidateGatesAnnouncement(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")

	announced := router.WithWhatsAppExtraCapabilities(true)
	if len(announced) != 2 {
		t.Fatalf("announced = %v, want both capabilities", announced)
	}
	err := router.Validate()
	if err == nil {
		t.Fatal("Validate passed with announced capabilities but no routes")
	}
	if !strings.Contains(err.Error(), WhatsAppReadOnlyCapability) {
		t.Fatalf("Validate error = %q, want it to name %q", err.Error(), WhatsAppReadOnlyCapability)
	}
	caps := whatsappCapsAnnounced(router)
	for _, name := range []string{WhatsAppReadOnlyCapability, WhatsAppEveryMessageCapability} {
		if caps[name] {
			t.Errorf("capability %q listed by Capabilities() despite missing routes", name)
		}
	}

	router.AddRoutes(whatsappCapsStubRoutes())
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after routes landed: %v", err)
	}
	caps = whatsappCapsAnnounced(router)
	for _, name := range []string{WhatsAppReadOnlyCapability, WhatsAppEveryMessageCapability} {
		if !caps[name] {
			t.Errorf("capability %q not in Capabilities() after routes landed", name)
		}
	}
}
