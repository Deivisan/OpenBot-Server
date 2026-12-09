package teamapi

import (
	"context"
	"net/url"
	"strings"
	"testing"
)

// Hermetic tests for lane channel_image_apply (teamapi halves):
// the Lote B attach gate matrix, the producer mount + hidden
// filtering builder, and the stamp-map wrapper. TempDir stores
// and fakes only — no network, no real userData, no real keys.

func channelImageApplyPicture(t *testing.T) *ChatHistoryChannelPicture {
	t.Helper()
	_, db := sqlStoreFixture(t)
	channels := NewChannelStore(db, channelAgentExists)
	return NewChatHistoryChannelPicture(channels, NewChanExtChannelImages(t.TempDir()), nil)
}

func TestChannelImageApplyAttachGates(t *testing.T) {
	ctx := context.Background()

	// Nil router: safe no-op.
	var nilRouter *Router
	if got := nilRouter.WithChannelImageApply(ChannelImageApplyDeps{FileRequestIDStampWired: true}); len(got) != 0 {
		t.Fatalf("nil router announced %v, want none", got)
	}

	// No producer (+ premature stamp claim): routes registered with
	// the honest REF stub, nothing announced — the joint gate.
	bare := NewRouter(newFakeStore(), "test")
	if got := bare.WithChannelImageApply(ChannelImageApplyDeps{FileRequestIDStampWired: true}); len(got) != 0 {
		t.Fatalf("nil picture announced %v, want none", got)
	}
	for _, name := range []string{ChannelImageApplyPictureCapability, ChannelImageApplyFileRequestIDCapability} {
		if chatHistoryAnnounced(t, bare, name) {
			t.Fatalf("%s announced without a producer", name)
		}
	}
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		res := bare.DispatchQuery(ctx, method, ChannelImageRoute, PeerContext{}, url.Values{"channelId": {"c1"}}, nil)
		if res.Status != 400 {
			t.Fatalf("stub %s status=%d body=%v, want honest REF 400", method, res.Status, res.Body)
		}
	}
	if err := bare.Validate(); err != nil {
		t.Fatalf("Validate after bare attach: %v", err)
	}

	// Unusable producer (one store missing) + stamp claim: nothing.
	half := NewRouter(newFakeStore(), "test")
	halfPicture := NewChatHistoryChannelPicture(nil, NewChanExtChannelImages(t.TempDir()), nil)
	if ChannelImageApplyUsable(halfPicture) {
		t.Fatal("half-wired producer reported usable")
	}
	if got := half.WithChannelImageApply(ChannelImageApplyDeps{Picture: halfPicture, FileRequestIDStampWired: true}); len(got) != 0 {
		t.Fatalf("half-wired picture announced %v, want none", got)
	}

	// Usable producer, stamp NOT wired: picture announces, file doesn't.
	picOnly := NewRouter(newFakeStore(), "test")
	got := picOnly.WithChannelImageApply(ChannelImageApplyDeps{Picture: channelImageApplyPicture(t)})
	if len(got) != 1 || got[0] != ChannelImageApplyPictureCapability {
		t.Fatalf("picture-only attach announced=%v, want [channel-picture-v1]", got)
	}
	if chatHistoryAnnounced(t, picOnly, ChannelImageApplyFileRequestIDCapability) {
		t.Fatal("file-request-id-v1 announced without the stamp claim")
	}
	if err := picOnly.Validate(); err != nil {
		t.Fatalf("Validate after picture-only attach: %v", err)
	}

	// Usable producer + stamp wired (the Lote B batch): both announce.
	full := NewRouter(newFakeStore(), "test")
	deps := ChannelImageApplyDeps{Picture: channelImageApplyPicture(t), FileRequestIDStampWired: true}
	got = full.WithChannelImageApply(deps)
	if len(got) != 2 || got[0] != ChannelImageApplyPictureCapability || got[1] != ChannelImageApplyFileRequestIDCapability {
		t.Fatalf("full attach announced=%v, want [channel-picture-v1 file-request-id-v1]", got)
	}
	for _, name := range []string{ChannelImageApplyPictureCapability, ChannelImageApplyFileRequestIDCapability} {
		if !chatHistoryAnnounced(t, full, name) {
			t.Fatalf("%s not announced after full attach: caps=%v", name, full.Capabilities())
		}
	}
	// Idempotent: a second call re-decides the same list.
	if again := full.WithChannelImageApply(deps); len(again) != 2 {
		t.Fatalf("second full attach announced=%v, want the same pair", again)
	}
	if err := full.Validate(); err != nil {
		t.Fatalf("Validate after full attach: %v", err)
	}
}

// TestChannelImageApplyPictureHiddenFiltering proves the builder
// mounts ONE producer behind both views: the raw instance keeps
// its REF-shaped fail-open on an all-hidden channel (the baseline
// chat_final documented), while the filtered twin built by
// NewChannelImageApplyPicture answers 404 on GET/PUT/DELETE.
func TestChannelImageApplyPictureHiddenFiltering(t *testing.T) {
	ctx := context.Background()
	router, channelStore, _ := openChannelRouter(t, ChannelsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic) // members a1, a2
	router.WithHiddenAgents(chatFinalHiddenFake{set: map[string]bool{"a1": true, "a2": true}})

	raw, filtered := NewChannelImageApplyPicture(channelStore, NewChanExtChannelImages(t.TempDir()), nil, router)
	if !ChannelImageApplyUsable(raw) {
		t.Fatal("mounted producer not usable")
	}
	if filtered.Inner != raw {
		t.Fatal("filtered view does not share the raw producer instance")
	}

	png := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, []byte("fake-pixels")...)
	wire, err := raw.PutImage(ctx, Request{}, "c1", "image/png", png)
	if err != nil {
		t.Fatalf("put png (privileged local): %v", err)
	}
	imageURL, _ := wire["imageUrl"].(string)
	parsed, err := url.Parse(imageURL)
	if err != nil {
		t.Fatalf("parse imageUrl: %v", err)
	}
	version := parsed.Query().Get("v")

	remoteReq := Request{Peer: PeerContext{SessionID: "s1", MemberID: "m1", Role: "member", Protocol: 10}}
	// Raw baseline: REF-shaped request (no hidden snapshot) fail-opens.
	if _, _, err := raw.GetImage(ctx, remoteReq, "c1", version); err != nil {
		t.Fatalf("raw producer on REF-shaped request: %v (baseline fail-open changed)", err)
	}
	// Filtered twin: hidden snapshot injected, all-hidden channel 404s.
	if _, _, err := filtered.GetImage(ctx, remoteReq, "c1", version); err == nil {
		t.Fatal("filtered GET served an all-hidden channel picture")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("filtered GET err=%v, want 404", err)
	}
	if _, err := filtered.PutImage(ctx, remoteReq, "c1", "image/png", png); err == nil {
		t.Fatal("filtered PUT accepted an all-hidden channel")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("filtered PUT err=%v, want 404", err)
	}
	if _, err := filtered.DeleteImage(ctx, remoteReq, "c1"); err == nil {
		t.Fatal("filtered DELETE accepted an all-hidden channel")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("filtered DELETE err=%v, want 404", err)
	}

	// A nil router leaves the filtered twin a passthrough
	// (requests untouched), over the same producer instance.
	_, bareFiltered := NewChannelImageApplyPicture(channelStore, raw.Images, nil, nil)
	if _, _, err := bareFiltered.GetImage(ctx, remoteReq, "c1", version); err != nil {
		t.Fatalf("nil-router filtered GET: %v (passthrough changed the request)", err)
	}
}

func TestChannelImageApplyStampFileMetaMap(t *testing.T) {
	claimed := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10,
		Capabilities: []string{ChannelImageApplyFileRequestIDCapability}}
	streamed := map[string]any{"size": int64(4), "name": "a.png", "mimeType": "image/png"}

	cases := []struct {
		name      string
		meta      map[string]any
		peer      PeerContext
		requestID string
		wantStamp bool
	}{
		{"streamed claimed p10", streamed, claimed, "req-1", true},
		{"inline never stamps", map[string]any{"size": int64(4), "inline": "eA=="}, claimed, "req-1", false},
		{"protocol 9", streamed, PeerContext{SessionID: "s1", Protocol: 9, Capabilities: claimed.Capabilities}, "req-1", false},
		{"no claim", streamed, PeerContext{SessionID: "s1", Protocol: 10, Capabilities: []string{"other-v1"}}, "req-1", false},
		{"bad id", streamed, claimed, "not an id", false},
		{"id too long", streamed, claimed, strings.Repeat("a", 129), false},
		{"empty id", streamed, claimed, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := ChannelImageApplyStampFileMetaMap(tc.meta, tc.requestID, tc.peer)
			_, present := out["requestId"]
			if present != tc.wantStamp {
				t.Fatalf("requestId present=%v, want %v (out=%v)", present, tc.wantStamp, out)
			}
			if tc.wantStamp && out["requestId"] != tc.requestID {
				t.Fatalf("requestId=%v, want %q", out["requestId"], tc.requestID)
			}
			if _, mutated := tc.meta["requestId"]; mutated {
				t.Fatal("input meta mutated")
			}
		})
	}
}
