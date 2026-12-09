package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Channel-tail attach surface (lane channel_tail): the Router entry
// point WithChannelTailCapabilities for the inventory tails the
// earlier lanes left deferred — channel-picture-v1 (binary image
// route), direct-messages (baseline literal), file-request-id-v1
// (framing marker), media-approval-choice-v1 (announcement gate) and
// the two no-route side-projections conversation-delta-item-type-v1 /
// message-client-id-v1. Entry point: WithChannelTailCapabilities.
// Handlers/store: channel_tail_direct.go + channel_tail_direct_routes.go.
//
// Announcement rule (repo invariant: route + real producer + hermetic
// test, or no announcement):
//
//   - direct-messages: announced when deps.Direct is wired (the
//     store in channel_tail_direct_store.go over the Bun
//     projection_direct_* tables). The routes join the Router table
//     in the same call; before that they are absent (404).
//   - channel-picture-v1: the icon half already rides the channels
//     surface; the image half is a binary route (GET/PUT/DELETE
//     /v1/channels/image, route-channels.ts:415-445) the JSON Router
//     cannot carry. The producer shipped here is
//     ChannelTailPictureService over the existing
//     ChanExtChannelImages file store + SetChanExtChannelImage; the
//     bytes ride the remote REF handlers like attachment preview
//     (bridge_binary.go precedent), so the capability def takes the
//     zero-route shape when announced (WithAttachmentBinaryREF
//     precedent in bridge_binary_facts.go: the chan_ext def's three
//     refs are normalized away at announce time, because Validate
//     cannot see REF handlers). Announced only when deps.Pictures
//     is wired — the coordinator passes it in the same batch that
//     wires the REF dispatch (exact lines in docs/lanes/
//     channel_tail.md).
//   - file-request-id-v1: framing marker with no HTTP routes
//     (webrtc-framing.ts:5). The pure gate (protocol >= 10 and the
//     peer claimed the capability, team-webrtc-host-peer.ts:971) and
//     the file-open frame builder ship here
//     (ChannelTailPeerFileRequestID / ChannelTailFileOpenFrame). The
//     capability announces only when deps.FileRequestID is wired:
//     the remote/webrtc layer still has to thread the RPC requestId
//     into dispatch and emit file-open before the streamed chunks
//     (FileMeta carries no requestId today), so an unconditional
//     announcement would advertise a correlation the wire drops.
//   - media-approval-choice-v1: the routes live in rout_ext.go
//     behind RoutExtMediaApprovalSource and announce there (and in
//     webhooks_misc_caps.go's gate) only with a wired source. This
//     attach re-checks the same condition — source wired AND all
//     five rout_ext media routes serving — and never re-registers
//     them. ChannelTailPendingMediaApproval is the pending-registry
//     adapter for the coordinator to pass: it answers from the real
//     pending-inputs registry + the muted preference store and
//     never fabricates a media offer (this host has no credit-media
//     gateway producing offers, so read answers {media:null,
//     hold:null} and respond/hold answer the Bun 409 inactive;
//     the muted half is fully real).
//   - conversation-delta-item-type-v1 / message-client-id-v1: pure
//     producers already shipped by conv_ext.go
//     (ConvExtWithConversationDeltaItemType /
//     ConvExtWithAgentTaskDeltaItemType /
//     ConvExtDecodeMessageClientID) but deliberately UNANNOUNCED
//     there and here: the Go host emits no conversation-delta events
//     (no application point in the turn/event sink) and has no
//     v5–v8 protocol adapter applying the strict client-id decode
//     to its wire (the send routes keep the silent-drop decode and
//     drop the id on the idle path). Announcing either now would
//     claim semantics no producer exercises. This attach ensures
//     their manifest entries stay explicit and unannounced.

// ChannelTailDeps is everything WithChannelTailCapabilities needs.
type ChannelTailDeps struct {
	// Direct is the direct-messages store (nil drops the five
	// routes, 404, and direct-messages stays unannounced).
	Direct *ChannelTailDirectStore
	// MemberAvailable, when set, is the team-roster availability
	// probe behind the Bun #requireDirectRecipient gate (sender
	// 403 / recipient 404). Nil skips the roster check (this host
	// has no roster; see channel_tail_direct_routes.go).
	MemberAvailable func(ctx context.Context, memberID string) (bool, error)
	// OnDirectMessage, when set, receives the Bun
	// team-direct-message event after a successful send
	// ({type, message, memberIds}); the daemon broadcasts it to
	// peers claiming direct-messages.
	OnDirectMessage func(event map[string]any)
	// Pictures is the channel-picture producer (nil keeps
	// channel-picture-v1 unannounced; the REF wiring requirement
	// is in the file header).
	Pictures *ChannelTailPictureService
	// MediaApproval is the pending media-approval registry handed
	// to WithRoutExt (media-approval-choice-v1 announces only with
	// it wired AND its routes serving; see the header).
	MediaApproval RoutExtMediaApprovalSource
	// FileRequestID is the remote/webrtc correlation seam (nil
	// keeps file-request-id-v1 unannounced).
	FileRequestID ChannelTailFileRequestIDSource
}

// channelTailMediaRefs is the media-approval-choice route set
// (MEDIA_APPROVAL_CHOICE_ROUTES, rout_ext.go owns the handlers).
var channelTailMediaRefs = []RouteRef{
	{Method: "POST", Path: "/v1/agent-approvals/media/read"},
	{Method: "POST", Path: "/v1/agent-approvals/media/respond"},
	{Method: "POST", Path: "/v1/agent-approvals/media/hold"},
	{Method: "POST", Path: "/v1/agent-approvals/media/muted"},
	{Method: "POST", Path: "/v1/agent-approvals/media/muted/read"},
}

// channelTailPictureRefs is the deferred channel-picture route set
// (CHANNEL_PICTURE_ROUTES.image × GET/PUT/DELETE) recorded while the
// capability is unannounced.
var channelTailPictureRefs = []RouteRef{
	{Method: "GET", Path: ChannelImageRoute},
	{Method: "PUT", Path: ChannelImageRoute},
	{Method: "DELETE", Path: ChannelImageRoute},
}

// WithChannelTailCapabilities attaches the direct-message routes
// for the producer present, ensures the six manifest entries, and
// announces each capability only when its producer is complete (see
// the file header). Call it once at startup, after WithChannels /
// WithChanExt (the picture def) and after WithRoutExt (the media
// routes); the delta/client-id entries stay unannounced. It returns
// the capability names it announced, for the daemon to log.
func (r *Router) WithChannelTailCapabilities(deps ChannelTailDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	if deps.Direct != nil {
		svc := &channelTailDirectService{
			store:           deps.Direct,
			memberAvailable: deps.MemberAvailable,
			onDirectMessage: deps.OnDirectMessage,
		}
		for _, route := range svc.routes() {
			replaced := false
			for i := range r.routes {
				if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
					r.routes[i].Handler = route.Handler
					r.routes[i].Capability = route.Capability
					replaced = true
				}
			}
			if !replaced {
				r.routes = append(r.routes, route)
			}
		}
	}

	r.ensureCapabilityDefLocked(DirectMessagesCapability, channelTailDirectRefs)
	r.ensureCapabilityDefLocked(FileRequestIDCapability, nil)
	r.ensureCapabilityDefLocked(RoutExtMediaApprovalChoiceCapability, channelTailMediaRefs)
	r.ensureCapabilityDefLocked(ConvExtConversationDeltaCapability, nil)
	r.ensureCapabilityDefLocked(ConvExtMessageClientIDCapability, nil)
	if deps.Pictures != nil {
		// Served by the binary REF handlers (see the header): the
		// def takes the zero-route shape so Validate does not demand
		// Router handlers for the raw-byte route.
		r.ensureCapabilityDefLocked(ChannelPictureCapability, nil)
		for i := range r.defs {
			if r.defs[i].Name == ChannelPictureCapability {
				r.defs[i].Routes = nil
			}
		}
		r.setAnnouncedLocked(ChannelPictureCapability)
	} else {
		r.ensureCapabilityDefLocked(ChannelPictureCapability, channelTailPictureRefs)
	}

	announce := func(name string, on bool) {
		if on {
			r.setAnnouncedLocked(name)
		}
	}
	announce(DirectMessagesCapability, deps.Direct != nil)
	announce(FileRequestIDCapability, deps.FileRequestID != nil)
	// media-approval-choice-v1: announce only with a real approval
	// source AND the rout_ext routes already serving (a claimed
	// capability whose handlers are absent would fail Validate) —
	// the webhooks_misc_caps.go gate, mirrored.
	mediaServed := deps.MediaApproval != nil
	if mediaServed {
		for _, ref := range channelTailMediaRefs {
			route, _, ok := r.lookupLocked(ref.Method, ref.Path)
			if !ok || route.Handler == nil {
				mediaServed = false
				break
			}
		}
	}
	announce(RoutExtMediaApprovalChoiceCapability, mediaServed)
	// conversation-delta-item-type-v1 / message-client-id-v1 stay
	// unannounced (see the header): entries ensured above only.
	return channelTailAnnouncedLocked(r.defs)
}

// channelTailAnnouncedLocked lists the channel_tail capabilities
// the manifest currently announces (the caller holds the lock).
func channelTailAnnouncedLocked(defs []CapabilityDef) []string {
	known := map[string]bool{
		DirectMessagesCapability:             true,
		ChannelPictureCapability:             true,
		FileRequestIDCapability:              true,
		RoutExtMediaApprovalChoiceCapability: true,
		ConvExtConversationDeltaCapability:   false,
		ConvExtMessageClientIDCapability:     false,
	}
	out := []string{}
	for _, def := range defs {
		if def.Announced && known[def.Name] {
			out = append(out, def.Name)
		}
	}
	return out
}

// --- channel-picture-v1 producer -------------------------------------------

// ChannelTailPictureViewer is the visibility input of the picture
// producer (Bun requireVisibleChannel over hiddenAgentIds).
type ChannelTailPictureViewer struct {
	HiddenAgents map[string]bool
	Privileged   bool
}

// ChannelTailPictureFile is one resolved channel image: the bytes
// to serve as a file result, their content type and version.
type ChannelTailPictureFile struct {
	Bytes    []byte
	MimeType string
	Version  string
	Name     string
}

var (
	errChannelTailAvatarNotFound = &Error{Code: "not_found", Message: "Agent avatar not found.", Status: 404}
	errChannelTailAvatarType     = &Error{Code: "unsupported_media_type", Message: "Choose a PNG, JPEG, or WebP image.", Status: 415}
	errChannelTailLogoInvalid    = &Error{Code: "invalid_request", Message: "Choose a valid PNG, JPEG, or WebP image up to 512 KB.", Status: 400}
)

// ChannelTailPictureService is the /v1/channels/image producer
// (Bun Channels.setImage + ChannelImages over ChanExtChannelImages):
// Put/Delete answer the updated channel, Resolve answers the stored
// bytes. The remote REF handlers call these (coordinator wiring);
// OnChanged fires after a successful put/delete with the channel id
// and post-change revision (the daemon's channels-changed emitter).
type ChannelTailPictureService struct {
	Channels  *ChannelStore
	Images    *ChanExtChannelImages
	OnChanged func(channelID string, revision int64)
}

// channelTailPictureVisible mirrors channelVisibleTo over the
// viewer's hidden set (privileged viewers see every channel).
func channelTailPictureVisible(viewer ChannelTailPictureViewer, channel *Channel) bool {
	if viewer.Privileged {
		return true
	}
	return seesChannelMembers(channel.Members, viewer.HiddenAgents)
}

// channelTailLoadPictureChannel is the route preamble: the id must
// be present and fit the identifier bound (400), the channel must
// exist and be visible (404, Bun requireVisibleChannel).
func (s *ChannelTailPictureService) channelTailLoadPictureChannel(ctx context.Context, viewer ChannelTailPictureViewer, channelID string) (*Channel, error) {
	if channelID == "" || utf16Len(channelID) > channelTailDirectIdentifierUTF16 {
		return nil, errInvalid("channelId is required.")
	}
	channel, found, err := s.Channels.Get(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if !found || !channelTailPictureVisible(viewer, channel) {
		return nil, ErrChannelNotFound
	}
	return channel, nil
}

// channelTailPreviousPicture resolves the channel's current stored
// image file (nil when it has none or the URL does not resolve).
func (s *ChannelTailPictureService) channelTailPreviousPicture(channel *Channel) (path, mimeType string, ok bool) {
	if channel.ImageURL == nil {
		return "", "", false
	}
	path, mimeType, _, resolved := s.Images.ResolveChanExt(channel.ID, *channel.ImageURL)
	return path, mimeType, resolved
}

func (s *ChannelTailPictureService) channelTailPictureChanged(channel *Channel) {
	if s.OnChanged != nil && channel != nil {
		s.OnChanged(channel.ID, channel.Revision)
	}
}

// PutChannelImage serves the PUT half: validate the content type
// (415 avatarType) and the image bytes (400 logoInvalid), store the
// file, point the channel at it, remove the previous file (Bun
// setImage order: write, update, remove previous; a failed update
// removes the just-written file).
func (s *ChannelTailPictureService) PutChannelImage(ctx context.Context, viewer ChannelTailPictureViewer, channelID, mimeType string, data []byte) (*Channel, error) {
	channel, err := s.channelTailLoadPictureChannel(ctx, viewer, channelID)
	if err != nil {
		return nil, err
	}
	mimeType = strings.TrimSpace(strings.Split(mimeType, ";")[0])
	if !chanExtValidAvatarMime(mimeType) {
		return nil, errChannelTailAvatarType
	}
	if !chanExtValidAvatarImage(mimeType, data) {
		return nil, errChannelTailLogoInvalid
	}
	previousPath, _, _ := s.channelTailPreviousPicture(channel)
	path, imageURL, err := s.Images.WriteChanExt(ctx, channelID, mimeType, data)
	if err != nil {
		return nil, err
	}
	updated, err := s.Channels.SetChanExtChannelImage(ctx, channelID, &imageURL)
	if err != nil {
		_ = s.Images.RemoveChanExt(path)
		return nil, err
	}
	if previousPath != "" {
		_ = s.Images.RemoveChanExt(previousPath)
	}
	s.channelTailPictureChanged(updated)
	return updated, nil
}

// DeleteChannelImage serves the DELETE half: clear the channel's
// imageUrl (revision bump) and remove the stored file.
func (s *ChannelTailPictureService) DeleteChannelImage(ctx context.Context, viewer ChannelTailPictureViewer, channelID string) (*Channel, error) {
	channel, err := s.channelTailLoadPictureChannel(ctx, viewer, channelID)
	if err != nil {
		return nil, err
	}
	previousPath, _, _ := s.channelTailPreviousPicture(channel)
	updated, err := s.Channels.SetChanExtChannelImage(ctx, channelID, nil)
	if err != nil {
		return nil, err
	}
	if previousPath != "" {
		_ = s.Images.RemoveChanExt(previousPath)
	}
	s.channelTailPictureChanged(updated)
	return updated, nil
}

// ResolveChannelImage serves the GET half: the stored image must
// resolve and its version must match the requested one (Bun: file
// missing or version mismatch answers 404 avatarNotFound).
func (s *ChannelTailPictureService) ResolveChannelImage(ctx context.Context, viewer ChannelTailPictureViewer, channelID, version string) (ChannelTailPictureFile, error) {
	channel, err := s.channelTailLoadPictureChannel(ctx, viewer, channelID)
	if err != nil {
		return ChannelTailPictureFile{}, err
	}
	if channel.ImageURL == nil {
		return ChannelTailPictureFile{}, errChannelTailAvatarNotFound
	}
	path, mimeType, resolvedVersion, ok := s.Images.ResolveChanExt(channelID, *channel.ImageURL)
	if !ok || resolvedVersion != version {
		return ChannelTailPictureFile{}, errChannelTailAvatarNotFound
	}
	data, err := readChannelTailPictureBytes(path)
	if err != nil {
		return ChannelTailPictureFile{}, err
	}
	return ChannelTailPictureFile{
		Bytes: data, MimeType: mimeType, Version: resolvedVersion,
		Name: filepath.Base(path),
	}, nil
}

// readChannelTailPictureBytes reads a stored channel image, capped
// at the avatar stored-bytes limit plus one probe byte.
func readChannelTailPictureBytes(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, ChanExtAvatarStoredBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > ChanExtAvatarStoredBytes {
		return nil, errChannelTailLogoInvalid
	}
	return data, nil
}

// --- file-request-id-v1 -----------------------------------------------------

// ChannelTailFileRequestIDSource is the remote/webrtc correlation
// seam: given the authenticated peer and the RPC request id, it
// returns the requestId to stamp on the file-open control frame
// ("" stamps none). The coordinator's adapter delegates to
// ChannelTailPeerFileRequestID once rpc.go threads the request id
// into dispatch and the files channel emits file-open before the
// streamed chunks (see the file header).
type ChannelTailFileRequestIDSource interface {
	FileOpenRequestID(peer PeerContext, requestID string) string
}

var channelTailIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9:_-]{1,128}$`)
var channelTailSHA256Pattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// ChannelTailPeerFileRequestID is the Bun sendStream gate
// (team-webrtc-host-peer.ts:971): protocol >= 10 and the peer
// claimed file-request-id-v1.
func ChannelTailPeerFileRequestID(peer PeerContext) bool {
	if peer.Protocol < 10 {
		return false
	}
	for _, claimed := range peer.Capabilities {
		if claimed == FileRequestIDCapability {
			return true
		}
	}
	return false
}

// ChannelTailFileOpenFrame builds the file-open control frame of
// webrtc-framing.ts (decodeTeamProtocolV2FileControlFrame with
// fileRequestId semantics): the requestId rides only when the peer
// gate passes and the id is a valid identifier (the Bun encoder
// drops it otherwise when the flag is off, and throws on a malformed
// one when on).
func ChannelTailFileOpenFrame(transferID, name, mimeType, sha256Hex string, size int64, requestID string, peer PeerContext) (map[string]any, error) {
	invalid := fmt.Errorf("Invalid Team protocol v2 file frame.")
	if !channelTailIdentifierPattern.MatchString(transferID) {
		return nil, invalid
	}
	if name == "" || utf16Len(name) > 255 || mimeType == "" || utf16Len(mimeType) > 255 {
		return nil, invalid
	}
	if size < 0 || size > 100*1024*1024 {
		return nil, invalid
	}
	if !channelTailSHA256Pattern.MatchString(sha256Hex) {
		return nil, invalid
	}
	frame := map[string]any{
		"version":    2,
		"type":       "file-open",
		"transferId": transferID,
		"name":       name,
		"size":       size,
		"mimeType":   mimeType,
		"sha256":     sha256Hex,
	}
	if ChannelTailPeerFileRequestID(peer) && requestID != "" {
		if !channelTailIdentifierPattern.MatchString(requestID) {
			return nil, invalid
		}
		frame["requestId"] = requestID
	}
	return frame, nil
}

// --- media-approval-choice-v1 pending-registry adapter ----------------------

// ChannelTailPendingMediaApproval adapts the pending-inputs
// registry (PendingInputSource: the live ACP holds) plus the
// credit-asks muted preference (WebhookMiscMediaMuted) to
// RoutExtMediaApprovalSource. No Go producer mints media offers
// (there is no credit-media tool gateway intercepting agent tool
// calls the way Bun's AttentionRegistry.awaitMediaApproval does),
// so the offer/hold answers are the truthful absence the Bun route
// serves for an unknown request: read -> {media:null, hold:null},
// respond/hold -> 409 inactive. The muted half delegates to the
// real preference store. Passing this adapter to WithRoutExt (and
// here) is what makes media-approval-choice-v1 announceable; when a
// credit-media gateway lands it replaces the absent answers, it
// does not edit them into existence today.
type ChannelTailPendingMediaApproval struct {
	// Pending is the live pending-inputs registry (may be nil: the
	// answers are absence either way today).
	Pending PendingInputSource
	// Muted is the credit-asks muted preference store (nil makes
	// the muted pair answer the honest unsupported error).
	Muted *WebhookMiscMediaMuted
}

// PendingMediaApproval answers the media read: no media offer can
// be pending in this host, so the offer and the credits hold are
// both absent (never fabricated from a generic ACP hold).
func (a *ChannelTailPendingMediaApproval) PendingMediaApproval(_ context.Context, _ string, _ json.RawMessage) (*RoutExtMediaOffer, *RoutExtCreditsHold, error) {
	return nil, nil, nil
}

// RespondToMediaApproval answers the inactive 409: with no pending
// media offer there is nothing to respond to (Bun
// InactiveAttentionRequest parity).
func (a *ChannelTailPendingMediaApproval) RespondToMediaApproval(_ context.Context, _ string, _ json.RawMessage, _ RoutExtMediaChoice, _ bool) error {
	return ErrRoutExtMediaApprovalInactive
}

// RespondToCreditsHold answers the inactive 409 for the same reason.
func (a *ChannelTailPendingMediaApproval) RespondToCreditsHold(_ context.Context, _ string, _ json.RawMessage, _ string, _ bool, _ bool) (*RoutExtCreditsHold, error) {
	return nil, ErrRoutExtMediaApprovalInactive
}

// MediaApprovalMuted delegates to the muted preference store.
func (a *ChannelTailPendingMediaApproval) MediaApprovalMuted(ctx context.Context, memberID string, canAdminister bool) (bool, error) {
	if a == nil || a.Muted == nil {
		return false, errUnsupported("media approval muted preference is not served by this host")
	}
	return a.Muted.MediaApprovalMuted(ctx, memberID, canAdminister)
}

// SetMediaApprovalMuted delegates to the muted preference store.
func (a *ChannelTailPendingMediaApproval) SetMediaApprovalMuted(ctx context.Context, memberID string, canAdminister bool, muted bool) error {
	if a == nil || a.Muted == nil {
		return errUnsupported("media approval muted preference is not served by this host")
	}
	return a.Muted.SetMediaApprovalMuted(ctx, memberID, canAdminister, muted)
}

// ensure the adapter satisfies the rout_ext seam at compile time.
var _ RoutExtMediaApprovalSource = (*ChannelTailPendingMediaApproval)(nil)
