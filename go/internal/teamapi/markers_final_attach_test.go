package teamapi

import (
	"context"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Hermetic tests for the markers_final attach
// (markers_final_attach.go): the announcement keys on a non-nil
// producer sink; the gated families never announce.

type markersFinalAttachSink struct{}

func (markersFinalAttachSink) AppendMarker(_ context.Context, _ string, _ routines.MarkerMessage) error {
	return nil
}

func markersFinalServed(router *Router, name string) bool {
	for _, capability := range router.Capabilities() {
		if capability == name {
			return true
		}
	}
	return false
}

func TestMarkersFinalAttachWithoutSinkAnnouncesNone(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMarkersFinalCapabilities(MarkersFinalDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without a producer sink", announced)
	}
	for _, name := range []string{
		RoutineEventMarkersCapability,
		RoutineRunEventMarkersCapability,
		RoutExtSettingLinkMarkersCapability,
		HostedSiteEventMarkersCapability,
		RoutinesMarkersNearPaymentCapability,
	} {
		if got := routinesMarkersDefCount(router, name); got != 1 {
			t.Errorf("def %q count = %d, want 1 (declared)", name, got)
		}
		if markersFinalServed(router, name) {
			t.Errorf("capability %q announced without a sink, want gated", name)
		}
	}
}

func TestMarkersFinalAttachTypedNilSinkAnnouncesNone(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMarkersFinalCapabilities(MarkersFinalDeps{Sink: (*MarkersFinalSink)(nil)})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none for a typed-nil sink", announced)
	}
	if markersFinalServed(router, RoutineEventMarkersCapability) {
		t.Fatalf("routine-event-markers announced for a typed-nil sink, want gated")
	}
}

func TestMarkersFinalAttachWithSinkAnnouncesRoutineMarkersOnly(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMarkersFinalCapabilities(MarkersFinalDeps{Sink: markersFinalAttachSink{}})
	want := []string{RoutineEventMarkersCapability, RoutineRunEventMarkersCapability}
	if len(announced) != len(want) || announced[0] != want[0] || announced[1] != want[1] {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	for _, name := range want {
		if !markersFinalServed(router, name) {
			t.Errorf("capability %q not served after attach with a sink", name)
		}
		if got := routinesMarkersDefCount(router, name); got != 1 {
			t.Errorf("def %q count = %d, want 1", name, got)
		}
	}
	// The gated families stay unannounced even with a routine sink.
	for _, name := range []string{
		RoutExtSettingLinkMarkersCapability,
		HostedSiteEventMarkersCapability,
		RoutinesMarkersNearPaymentCapability,
	} {
		if markersFinalServed(router, name) {
			t.Errorf("capability %q announced, want gated (no producer)", name)
		}
	}

	// Idempotent: a second attach merges defs, never duplicates.
	router.WithMarkersFinalCapabilities(MarkersFinalDeps{Sink: markersFinalAttachSink{}})
	for _, name := range []string{
		RoutineEventMarkersCapability,
		RoutineRunEventMarkersCapability,
		RoutExtSettingLinkMarkersCapability,
		HostedSiteEventMarkersCapability,
		RoutinesMarkersNearPaymentCapability,
	} {
		if got := routinesMarkersDefCount(router, name); got != 1 {
			t.Errorf("after re-attach def %q count = %d, want 1", name, got)
		}
	}
}
