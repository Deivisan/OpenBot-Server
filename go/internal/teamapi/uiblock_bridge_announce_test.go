package teamapi

import (
	"errors"
	"testing"
)

// Hermetic tests for the ui-block bridge announce seam and
// responder derivation (lane uiblock_bridge): router-local
// state only, no store fixtures beyond the fake, no network.

func TestAnnounceUiBlockCapabilitiesAllowlistAndIdempotent(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	facets := []string{
		UiBlockVaultCapability, UiBlockHealthCapability,
		UiBlockLocationCapability, UiBlockAutoAnswerCapability,
		UiBlockPreviewEditCapability,
	}
	// A stray name in the batch must never flip: unknown names
	// are dropped, the five facets announced.
	router.AnnounceUiBlockCapabilities(append(append([]string{}, facets...), "ui-blocks-v1", "bogus-v1"))
	announced := map[string]bool{}
	for _, name := range router.Capabilities() {
		announced[name] = true
	}
	for _, name := range facets {
		if !announced[name] {
			t.Fatalf("capability %s not announced; announced=%v", name, router.Capabilities())
		}
	}
	if announced["bogus-v1"] {
		t.Fatal("bogus capability announced")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after announce: %v", err)
	}
	// Idempotent: a second call neither duplicates defs nor
	// route refs.
	defsBefore := len(router.defs)
	router.AnnounceUiBlockCapabilities(facets)
	if len(router.defs) != defsBefore {
		t.Fatalf("defs grew on re-announce: %d -> %d", defsBefore, len(router.defs))
	}
	for i := range router.defs {
		seen := map[RouteRef]bool{}
		for _, ref := range router.defs[i].Routes {
			if seen[ref] {
				t.Fatalf("capability %s has duplicate route ref %+v", router.defs[i].Name, ref)
			}
			seen[ref] = true
		}
	}
	// Nil router and empty batch are safe no-ops.
	var nilRouter *Router
	nilRouter.AnnounceUiBlockCapabilities(facets)
	router.AnnounceUiBlockCapabilities(nil)
}

func TestAnnounceUiBlockCapabilitiesSubsetOnly(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.AnnounceUiBlockCapabilities([]string{UiBlockLocationCapability})
	announced := map[string]bool{}
	for _, name := range router.Capabilities() {
		announced[name] = true
	}
	if !announced[UiBlockLocationCapability] {
		t.Fatalf("location facet not announced: %v", router.Capabilities())
	}
	for _, name := range []string{UiBlockVaultCapability, UiBlockHealthCapability, UiBlockAutoAnswerCapability, UiBlockPreviewEditCapability} {
		if announced[name] {
			t.Fatalf("facet %s announced without being named", name)
		}
	}
}

func TestUiBlockBridgeResponderForRequest(t *testing.T) {
	tests := []struct {
		name       string
		req        Request
		peerID     string
		privileged bool
	}{
		{
			name:       "local socket is the privileged operator",
			req:        Request{},
			peerID:     "",
			privileged: true,
		},
		{
			name:       "owner member is privileged",
			req:        Request{Peer: PeerContext{MemberID: "m-owner", Role: "owner"}},
			peerID:     "m-owner",
			privileged: true,
		},
		{
			name:       "admin member is privileged (role != member)",
			req:        Request{Peer: PeerContext{MemberID: "m-admin", Role: "admin"}},
			peerID:     "m-admin",
			privileged: true,
		},
		{
			name:       "plain member is not privileged",
			req:        Request{Peer: PeerContext{MemberID: "m-member", Role: "member"}},
			peerID:     "m-member",
			privileged: false,
		},
		{
			name:       "unknown legacy role is privileged like local",
			req:        Request{Peer: PeerContext{MemberID: "m-legacy"}},
			peerID:     "m-legacy",
			privileged: true,
		},
		{
			name:       "member stamp fills peer id",
			req:        Request{Member: "stamp-1", Peer: PeerContext{Role: "member"}},
			peerID:     "stamp-1",
			privileged: false,
		},
		{
			name:       "session id is the last peer fallback",
			req:        Request{Peer: PeerContext{SessionID: "sess-1", Role: "member"}},
			peerID:     "sess-1",
			privileged: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := UiBlockBridgeResponderForRequest(tt.req)
			if !info.HasInfo {
				t.Fatal("route-derived info must carry HasInfo")
			}
			if info.PeerID != tt.peerID || info.Privileged != tt.privileged {
				t.Fatalf("info=%+v want peer=%q privileged=%v", info, tt.peerID, tt.privileged)
			}
			if info.PeerName != "" {
				t.Fatalf("PeerName must stay empty (PeerContext carries no name), got %q", info.PeerName)
			}
		})
	}
}

type uiBlockBridgeStatusError struct{ status int }

func (e uiBlockBridgeStatusError) Error() string { return "bridge status" }
func (e uiBlockBridgeStatusError) HTTPStatus() int {
	return e.status
}

func TestUiBlockBridgeErrorStatusCarrier(t *testing.T) {
	if got := UiBlockBridgeErrorStatus(nil); got != 0 {
		t.Fatalf("nil err status=%d want 0", got)
	}
	if got := UiBlockBridgeErrorStatus(errors.New("plain")); got != 0 {
		t.Fatalf("plain err status=%d want 0", got)
	}
	wrapped := errors.Join(errors.New("ctx"), uiBlockBridgeStatusError{status: 403})
	if got := UiBlockBridgeErrorStatus(wrapped); got != 403 {
		t.Fatalf("wrapped carrier status=%d want 403", got)
	}
}
