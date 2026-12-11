package remote

import (
	"context"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Channel-picture binary REF seam (lane chat_wire): the wire half
// for GET/PUT/DELETE /v1/channels/image (channel-picture-v1), the
// route the previous lanes left producer-less on the wire. Bun
// producer: route-channels.ts routeChannelImage (lines 415-445)
// over ChannelService.setImage; the Go producer already exists
// (teamapi.ChatHistoryChannelPicture over ChanExtChannelImages +
// ChannelStore, lane chat_history) — this file only moves bytes.
//
// Transport follows the bridge_binary.go / instance_binary.go
// precedent exactly:
//
//   - GET answers result.file via bridgeBinaryFileResult (inline
//     when the peer claims inline-file-bodies-v1, else streamed
//     over the files channel in the after callback). The meta name
//     is channel-image.{png,jpg,webp} by mime; Bun serves raw HTTP
//     bytes with Content-Type + immutable cache headers, which the
//     Go file-result shape has no field for (the mime rides meta).
//   - PUT bytes arrive the way the app sends every binary body
//     (team-webrtc-client-transport.ts:592-644): a files-channel
//     upload first, then the RPC frame carries bodyTransferId (and
//     contentType when the client set one). The staged file's mime
//     wins over the payload contentType as the Content-Type (Bun
//     host-peer forwards uploaded.mimeType ?? input.contentType,
//     team-webrtc-host-peer.ts:916). A PUT with no transfer id
//     reaches the producer with no bytes: a bad mime still answers
//     415 and a good mime with no bytes answers the producer's 400,
//     exactly like an empty HTTP body in Bun.
//   - DELETE answers the peer channel wire as the JSON body.
//
// Gates, in Bun order (route-channels.ts:94-102 + routeChannelImage):
//
//  1. an authenticated peer in g.peers, else 401 unauthenticated
//     (handleRequest already refuses before dispatch; re-checked);
//  2. the peer claimed channel-picture-v1 on this request, else the
//     route does not match at all: 404 route not found (the Router's
//     unmatched shape, teamapi.go);
//  3. the producer wired AND the peer claimed channel-chats-v1, else
//     400 error.team.channelsUnsupported verbatim ("Channel chats
//     are not supported by this connection." — Bun folds host-without-
//     channels and claim-missing into this one refusal);
//  4. PUT body over AVATAR_IMAGE_LIMITS.storedBytes (512 KiB,
//     input-limits.ts:116): 413 before the producer runs (Bun
//     readBinary limit; its message is the helper's hardcoded
//     "Attachment exceeds the 100 MB limit." — mirrored verbatim);
//  5. the producer (teamapi.ChatHistoryChannelPicture): channelId
//     400, unknown/invisible channel 404, version 404, mime 415,
//     invalid bytes 400 — all via bridgeBinaryErrorResult.
//
// Concurrency: handlers run on the per-frame RPC goroutine (rpc.go)
// and spawn none. The service pointer lives in a package registry
// keyed by Glue (below) so this lane needs no Glue struct edit;
// reads/writes are short critical sections and no lock is held
// across producer calls or sends. The daemon builds one Glue for
// the process lifetime, so the registry entry is never stale.
//
// Coordinator wiring (shared files this lane must not touch; exact
// lines in docs/lanes/chat_wire.md): the REF dispatch block in
// rpc.go dispatch (ahead of the Router), threading
// req.Payload.ContentType through dispatch, and one
// SetChatWireChannelPicture call in the daemon with the same
// producer instance given to teamapi.WithChatWireChannelPicture.
// Until then these handlers are unreachable and nothing announces.

// ChatWireChannelPictureService is the seam over
// teamapi.ChatHistoryChannelPicture (which satisfies it exactly;
// tests inject a fake). Request carries the authenticated peer for
// the producer's channel-visibility gate.
type ChatWireChannelPictureService interface {
	GetImage(ctx context.Context, req teamapi.Request, channelID, version string) ([]byte, string, error)
	PutImage(ctx context.Context, req teamapi.Request, channelID, contentType string, data []byte) (map[string]any, error)
	DeleteImage(ctx context.Context, req teamapi.Request, channelID string) (map[string]any, error)
}

// Compile-time check: the real producer satisfies the seam.
var _ ChatWireChannelPictureService = (*teamapi.ChatHistoryChannelPicture)(nil)

// Channel chats capability name (ipc-chat-channels.ts
// CHANNEL_CHATS_CAPABILITY). The constant lives in the contracts;
// the Go channels attaches gate on their own producer wiring.
const chatWireChannelChatsCapability = "channel-chats-v1"

// chatWireChannelImageMaxBytes is AVATAR_IMAGE_LIMITS.storedBytes
// (input-limits.ts:116): the PUT body cap Bun enforces in readBinary.
const chatWireChannelImageMaxBytes = 512 * 1024

// REF-side refusals (Bun texts; teamapi's equivalents are unexported
// there, and the 404 shape mirrors the Router's unmatched answer).
var (
	chatWirePictureUnmatched = &teamapi.Error{Code: "not_found", Message: "Route not found.", Status: 404}
	chatWireChannelsNo       = &teamapi.Error{Code: "unsupported", Message: "Channel chats are not supported by this connection.", Status: 400}
	chatWireImageBytesBad    = &teamapi.Error{Code: "invalid_request", Message: "Choose a valid PNG, JPEG, or WebP image up to 512 KB.", Status: 400}
	chatWireImageTooLarge    = &teamapi.Error{Code: "invalid_request", Message: "Attachment exceeds the 100 MB limit.", Status: 413}
)

// chatWirePictureRegistry holds the wired producer per Glue. It
// exists so this lane adds no field to the Glue struct in
// remote.go; the coordinator may later move the service into a
// struct field and delete the registry (exact lines in the lane
// report) — the handlers below read through chatWirePictureSvc
// either way.
var (
	chatWirePictureMu       sync.Mutex
	chatWirePictureRegistry = map[*Glue]ChatWireChannelPictureService{}
)

// SetChatWireChannelPicture wires the channel-picture producer
// into the glue (the daemon calls it once at startup, after
// NewGlue, with the same instance given to
// teamapi.WithChatWireChannelPicture). A nil glue is a safe no-op;
// a nil service unwires (handlers answer the channels-unsupported
// 400). Until it runs, the image REF handlers refuse honestly.
func (g *Glue) SetChatWireChannelPicture(svc ChatWireChannelPictureService) {
	if g == nil {
		return
	}
	chatWirePictureMu.Lock()
	defer chatWirePictureMu.Unlock()
	if svc == nil {
		delete(chatWirePictureRegistry, g)
		return
	}
	chatWirePictureRegistry[g] = svc
}

// chatWirePictureSvc copies the wired service out (short critical
// section; callers use it without holding the lock).
func (g *Glue) chatWirePictureSvc() ChatWireChannelPictureService {
	if g == nil {
		return nil
	}
	chatWirePictureMu.Lock()
	defer chatWirePictureMu.Unlock()
	return chatWirePictureRegistry[g]
}

// ChatWireIsChannelImageDispatch reports whether method+path is one
// of the three binary picture routes (the coordinator's dispatch
// block keys on it). The path is the query-stripped route path.
func ChatWireIsChannelImageDispatch(method, path string) bool {
	if path != teamapi.ChannelImageRoute {
		return false
	}
	switch method {
	case "GET", "PUT", "DELETE":
		return true
	}
	return false
}

// chatWirePictureGate runs the peer-auth, claim and producer gates
// in Bun order and returns the wired service. A non-nil error is
// already a *teamapi.Error for bridgeBinaryErrorResult.
func (g *Glue) chatWirePictureGate(peerID string, peer teamapi.PeerContext) (ChatWireChannelPictureService, *teamapi.Error) {
	if !bridgeBinaryAuthedPeer(g, peerID) {
		return nil, errBridgeBinaryUnauthenticated
	}
	if !instanceBinaryClaims(peer, teamapi.ChannelPictureCapability) {
		return nil, chatWirePictureUnmatched
	}
	svc := g.chatWirePictureSvc()
	if svc == nil || !instanceBinaryClaims(peer, chatWireChannelChatsCapability) {
		return nil, chatWireChannelsNo
	}
	return svc, nil
}

// chatWirePictureRequest builds the producer request for one REF
// call: the authenticated peer (visibility gate reads it) and the
// raw query (channelId / v).
func chatWirePictureRequest(method string, peer teamapi.PeerContext, query url.Values) teamapi.Request {
	return teamapi.Request{
		Method: method,
		Path:   teamapi.ChannelImageRoute,
		Peer:   peer,
		Member: peer.MemberID,
		Query:  query,
		Params: map[string]string{},
	}
}

// chatWireContext is the producer context (the glue ctx when the
// glue is running, else Background — the instance_binary precedent).
func (g *Glue) chatWireContext() context.Context {
	if g != nil && g.ctx != nil {
		return g.ctx
	}
	return context.Background()
}

// chatWireImageName is the result.file name for one picture mime
// (Bun's HTTP GET sends no filename; the Go meta carries one).
func chatWireImageName(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0])) {
	case "image/png":
		return "channel-image.png"
	case "image/jpeg":
		return "channel-image.jpg"
	case "image/webp":
		return "channel-image.webp"
	default:
		return "channel-image"
	}
}

// chatWireStagedImage consumes one completed files-channel upload
// and returns its bytes plus the staged mime, capped at the avatar
// limit. A missing/incomplete/consumed transfer answers badBytes
// (the producer's invalid-image 400 — Bun's useReceived failure
// surfaces as a failed upload, and an absent body validates as no
// image); more than the cap answers tooLarge before the producer
// runs (Bun readBinary). The staged file is removed either way
// (instanceBinaryStagedBody precedent).
func (g *Glue) chatWireStagedImage(transferID string) ([]byte, string, *teamapi.Error) {
	if g == nil || g.files == nil || transferID == "" {
		return nil, "", chatWireImageBytesBad
	}
	staged, ok := g.files.TakeStaged(transferID)
	if !ok {
		return nil, "", chatWireImageBytesBad
	}
	defer os.Remove(staged.Path)
	file, err := os.Open(staged.Path)
	if err != nil {
		return nil, "", chatWireImageBytesBad
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, chatWireChannelImageMaxBytes+1))
	if err != nil {
		return nil, "", chatWireImageBytesBad
	}
	if len(data) > chatWireChannelImageMaxBytes {
		return nil, "", chatWireImageTooLarge
	}
	return data, staged.Mime, nil
}

// refChatWireChannelImageGet serves GET /v1/channels/image?channelId=&v=:
// the stored bytes as a file result (inline or streamed), the
// producer's 400/404 refusals first.
func (g *Glue) refChatWireChannelImageGet(peerID string, peer teamapi.PeerContext, query url.Values) (int, any, *webrtc.FileMeta, func()) {
	svc, gateErr := g.chatWirePictureGate(peerID, peer)
	if gateErr != nil {
		status, out := bridgeBinaryErrorResult(gateErr)
		return status, out, nil, nil
	}
	if query == nil {
		query = url.Values{}
	}
	data, mimeType, err := svc.GetImage(g.chatWireContext(), chatWirePictureRequest("GET", peer, query), query.Get("channelId"), query.Get("v"))
	if err != nil {
		status, out := bridgeBinaryErrorResult(err)
		return status, out, nil, nil
	}
	return g.bridgeBinaryFileResult(peerID, peer, chatWireImageName(mimeType), mimeType, data)
}

// refChatWireChannelImagePut serves PUT /v1/channels/image?channelId=:
// staged bytes (512 KiB cap) + Content-Type (staged mime wins, else
// the payload contentType) into the producer, answering the peer
// channel wire as the JSON body.
func (g *Glue) refChatWireChannelImagePut(peerID string, peer teamapi.PeerContext, query url.Values, contentType, bodyTransferID string) (int, any, *webrtc.FileMeta, func()) {
	svc, gateErr := g.chatWirePictureGate(peerID, peer)
	if gateErr != nil {
		status, out := bridgeBinaryErrorResult(gateErr)
		return status, out, nil, nil
	}
	if query == nil {
		query = url.Values{}
	}
	var data []byte
	mimeType := contentType
	if bodyTransferID != "" {
		staged, stagedMime, readErr := g.chatWireStagedImage(bodyTransferID)
		if readErr != nil {
			status, out := bridgeBinaryErrorResult(readErr)
			return status, out, nil, nil
		}
		data = staged
		if stagedMime != "" {
			mimeType = stagedMime
		}
	}
	wire, err := svc.PutImage(g.chatWireContext(), chatWirePictureRequest("PUT", peer, query), query.Get("channelId"), mimeType, data)
	if err != nil {
		status, out := bridgeBinaryErrorResult(err)
		return status, out, nil, nil
	}
	return 200, wire, nil, nil
}

// refChatWireChannelImageDelete serves DELETE
// /v1/channels/image?channelId=: clears the picture, answering the
// peer channel wire as the JSON body.
func (g *Glue) refChatWireChannelImageDelete(peerID string, peer teamapi.PeerContext, query url.Values) (int, any, *webrtc.FileMeta, func()) {
	svc, gateErr := g.chatWirePictureGate(peerID, peer)
	if gateErr != nil {
		status, out := bridgeBinaryErrorResult(gateErr)
		return status, out, nil, nil
	}
	if query == nil {
		query = url.Values{}
	}
	wire, err := svc.DeleteImage(g.chatWireContext(), chatWirePictureRequest("DELETE", peer, query), query.Get("channelId"))
	if err != nil {
		status, out := bridgeBinaryErrorResult(err)
		return status, out, nil, nil
	}
	return 200, wire, nil, nil
}
