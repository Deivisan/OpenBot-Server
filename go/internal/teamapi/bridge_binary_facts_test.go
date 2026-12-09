package teamapi

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

func bridgeBinaryCapAnnounced(router *Router, name string) bool {
	for _, capability := range router.Capabilities() {
		if capability == name {
			return true
		}
	}
	return false
}

func bridgeBinaryCapCount(router *Router, name string) int {
	count := 0
	for _, capability := range router.Capabilities() {
		if capability == name {
			count++
		}
	}
	return count
}

func TestBridgeBinaryWithAttachmentFactsAnnouncesAndEnriches(t *testing.T) {
	store := files.New(t.TempDir())
	id := saveExtrasAttachment(t, store, "photo.png", "image/png", smallTestPNG(t, 3, 2))

	router := NewRouter(nil, "0.0.0-test")
	if bridgeBinaryCapAnnounced(router, AttachmentDimensionsCapability) ||
		bridgeBinaryCapAnnounced(router, AttachmentThumbhashCapability) {
		t.Fatal("facts capabilities announced before attach")
	}

	announced := router.WithAttachmentFacts(NewAttachmentFacts(store))
	if len(announced) != 2 {
		t.Fatalf("announced = %v, want dims+thumbhash", announced)
	}
	if !bridgeBinaryCapAnnounced(router, AttachmentDimensionsCapability) ||
		!bridgeBinaryCapAnnounced(router, AttachmentThumbhashCapability) {
		t.Fatalf("capabilities = %v", router.Capabilities())
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Enrichment helper stamps width/height/thumbhash on a 2xx body.
	attachment := map[string]any{
		"id": id, "kind": "image", "mimeType": "image/png",
		"previewKind": "image", "size": float64(123),
	}
	body := map[string]any{"attachments": []any{attachment}}
	result := router.applyAttachmentFactsEnrichment(Result{Status: 200, Body: body})
	if result.Status != 200 {
		t.Fatalf("status = %d", result.Status)
	}
	if attachment["width"] != 3 || attachment["height"] != 2 {
		t.Fatalf("enriched attachment = %v, want width 3 height 2", attachment)
	}
	if hash, _ := attachment["thumbhash"].(string); !IsAttachmentThumbhash(hash) {
		t.Fatalf("thumbhash = %v, want valid hash", attachment["thumbhash"])
	}

	// Non-2xx results are left untouched.
	plain := map[string]any{
		"id": id, "kind": "image", "mimeType": "image/png",
		"previewKind": "image", "size": float64(123),
	}
	router.applyAttachmentFactsEnrichment(Result{Status: 404, Body: plain})
	if _, ok := plain["width"]; ok {
		t.Fatal("non-2xx body was enriched")
	}

	// Idempotent re-attach: no duplicate manifest entries.
	router.WithAttachmentFacts(NewAttachmentFacts(store))
	if got := bridgeBinaryCapCount(router, AttachmentDimensionsCapability); got != 1 {
		t.Fatalf("dims announced %d times, want 1", got)
	}
}

func TestBridgeBinaryWithAttachmentFactsNilAttachesNothing(t *testing.T) {
	router := NewRouter(nil, "0.0.0-test")
	if announced := router.WithAttachmentFacts(nil); announced != nil {
		t.Fatalf("nil facts announced %v", announced)
	}
	if announced := router.WithAttachmentFacts(NewAttachmentFacts(nil)); announced != nil {
		t.Fatalf("nil-source facts announced %v", announced)
	}
	if bridgeBinaryCapAnnounced(router, AttachmentDimensionsCapability) {
		t.Fatal("dims announced without a live facts source")
	}
	body := map[string]any{"id": "x"}
	result := router.applyAttachmentFactsEnrichment(Result{Status: 200, Body: body})
	if result.Body == nil {
		t.Fatal("enrichment without facts altered the result")
	}
}

func TestBridgeBinaryWithAttachmentBinaryREFAnnounces(t *testing.T) {
	router := NewRouter(nil, "0.0.0-test")
	for _, name := range []string{AttachmentPreviewCapability, AttachmentRangesCapability, InlineFileBodiesCapability} {
		if bridgeBinaryCapAnnounced(router, name) {
			t.Fatalf("%s announced before REF attach", name)
		}
	}
	announced := router.WithAttachmentBinaryREF()
	if len(announced) != 3 {
		t.Fatalf("announced = %v, want preview+ranges+inline", announced)
	}
	for _, name := range []string{AttachmentPreviewCapability, AttachmentRangesCapability, InlineFileBodiesCapability} {
		if !bridgeBinaryCapAnnounced(router, name) {
			t.Fatalf("%s not announced after REF attach: %v", name, router.Capabilities())
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	router.WithAttachmentBinaryREF()
	if got := bridgeBinaryCapCount(router, AttachmentPreviewCapability); got != 1 {
		t.Fatalf("preview announced %d times, want 1", got)
	}
}
