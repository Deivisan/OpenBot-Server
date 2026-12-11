package remote

import (
	"errors"
	"net/url"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Binary REF handlers for attachment preview and byte ranges: the
// wire seam the storage lane's producers (teamapi
// ResolveAttachmentPreview / ResolveAttachmentRange) were waiting
// for. They follow the refAttachmentDownload precedent in rpc.go
// exactly: the answer rides rpc as result.file (webrtc.FileMeta,
// extended by the coordinator with mimeType+inline — see
// webrtc/bridge_binary_filemeta.go) and, unless the body rides
// inline, the bytes stream over the files channel in the `after`
// callback (64 KiB chunks + file-complete).
//
// Gates, in order (handleRequest in rpc.go already refuses
// unauthenticated peers before dispatch; the handlers re-check so
// no other caller can bypass):
//
//  1. an authenticated peer in g.peers, else 401 `unauthenticated`;
//  2. producer errors map through teamapi.Error (404 unknown id,
//     415 non-image / no preview, 400 invalid range) in the wire
//     shape teamapi.errorResult renders (structured error object);
//  3. inline bodies only when the peer claims
//     inline-file-bodies-v1 on this request and the body fits
//     teamapi.InlineFileBodyMaxBytes — otherwise streamed, like
//     the Bun host-peer (team-webrtc-host-peer.ts).
//
// Announcement (coordinator-owned, not done here): these REF
// handlers are not Router routes, so attachment-preview-v1 /
// attachment-ranges-v1 / inline-file-bodies-v1 announce only once
// the coordinator flips them via Router.WithAttachmentBinaryREF
// (teamapi/bridge_binary_facts.go) in the same batch as the
// dispatch wiring in rpc.go and the FileMeta fields in frames.go.

// errBridgeBinaryUnauthenticated is the handler-level peer gate
// (401), mirroring handleRequest's unauthenticated refusal.
var errBridgeBinaryUnauthenticated = &teamapi.Error{Code: "unauthenticated", Message: "peer is not authenticated", Status: 401}

func bridgeBinaryHostError() *teamapi.Error {
	return &teamapi.Error{Code: "host_error", Message: "internal error", Status: 500}
}

// bridgeBinaryPreviewID extracts the attachment id from
// GET /v1/attachments/{id}/preview. The id is one path segment
// (no slash); anything else is not a preview request and the
// download REF keeps its old behaviour for it.
func bridgeBinaryPreviewID(path string) (string, bool) {
	const prefix = "/v1/attachments/"
	const suffix = "/preview"
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(path, prefix)
	if !strings.HasSuffix(rest, suffix) {
		return "", false
	}
	id := strings.TrimSuffix(rest, suffix)
	if id == "" || strings.Contains(id, "/") {
		return "", false
	}
	return id, true
}

// bridgeBinaryRangeQueryPresent reports whether the request query
// carries offset and/or length (attachment-ranges-v1.ts reads
// query parameters, not a Range header). A present-but-empty value
// counts as present and answers 400 in the range handler.
func bridgeBinaryRangeQueryPresent(query url.Values) bool {
	if query == nil {
		return false
	}
	_, hasOffset := query["offset"]
	_, hasLength := query["length"]
	return hasOffset || hasLength
}

func peerClaimsInlineFileBodies(peer teamapi.PeerContext) bool {
	for _, capability := range peer.Capabilities {
		if capability == teamapi.InlineFileBodiesCapability {
			return true
		}
	}
	return false
}

// bridgeBinaryAuthedPeer reports whether peerID is an
// authenticated peer (the handleFileText/handleFileChunk gate).
func bridgeBinaryAuthedPeer(g *Glue, peerID string) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.peers[peerID]
	return ok && p != nil && p.authenticated
}

// bridgeBinaryErrorResult maps a producer error to the REF answer:
// a *teamapi.Error keeps its code/message/status in the wire shape
// teamapi.errorResult renders; anything else is a 500 host_error
// (the producers' contract is *teamapi.Error, so this is only the
// defensive arm).
func bridgeBinaryErrorResult(err error) (int, any) {
	var rpcErr *teamapi.Error
	if errors.As(err, &rpcErr) && rpcErr != nil {
		return rpcErr.Status, map[string]any{
			"error": map[string]any{
				"code":      rpcErr.Code,
				"message":   rpcErr.Message,
				"retryable": rpcErr.Status >= 500,
				"status":    rpcErr.Status,
			},
		}
	}
	fault := bridgeBinaryHostError()
	return fault.Status, map[string]any{
		"error": map[string]any{
			"code":      fault.Code,
			"message":   fault.Message,
			"retryable": true,
			"status":    fault.Status,
		},
	}
}

// bridgeBinaryFileResult turns resolved bytes into the REF answer:
// result.file inline when the peer claims inline-file-bodies-v1
// and the body fits, else result.file streamed over the files
// channel after the response (the download precedent).
func (g *Glue) bridgeBinaryFileResult(peerID string, peer teamapi.PeerContext, name, mimeType string, data []byte) (int, any, *webrtc.FileMeta, func()) {
	inline := peerClaimsInlineFileBodies(peer) && len(data) <= teamapi.InlineFileBodyMaxBytes
	meta, err := webrtc.FileMetaForBytes(name, mimeType, data, inline)
	if err != nil {
		status, body := bridgeBinaryErrorResult(err)
		return status, body, nil, nil
	}
	if err := meta.Validate(); err != nil {
		status, body := bridgeBinaryErrorResult(err)
		return status, body, nil, nil
	}
	if meta.IsInline() {
		return 200, nil, &meta, nil
	}
	transferID := "dl-" + randHex(6)
	meta.TransferID = transferID
	meta.SHA256 = sha256HexBytes(data)
	after := func() {
		// Bun framing: file-open (sha256 + stamped requestId),
		// 60 KiB binary chunks, file-complete. An empty body
		// sends open+complete with no chunks.
		var requestAny any
		if meta.RequestID != "" {
			requestAny = meta.RequestID
		}
		g.sendJSON(peerID, webrtc.ChannelFiles, map[string]any{
			"version":    2,
			"type":       "file-open",
			"transferId": transferID,
			"name":       meta.Name,
			"size":       meta.Size,
			"mimeType":   meta.MimeType,
			"sha256":     meta.SHA256,
			"requestId":  requestAny,
		})
		const chunkSize = 60 * 1024
		for off := 0; off < len(data); off += chunkSize {
			end := off + chunkSize
			if end > len(data) {
				end = len(data)
			}
			chunk := webrtc.EncodeFileChunk(transferID, uint64(off), data[off:end])
			_ = g.b.Send(peerID, webrtc.ChannelFiles, chunk)
		}
		g.sendJSON(peerID, webrtc.ChannelFiles, map[string]any{
			"version": 2, "type": "file-complete", "transferId": transferID,
		})
	}
	return 200, nil, &meta, after
}

// refAttachmentPreview serves GET /v1/attachments/{id}/preview:
// the resized preview bytes (or the small source itself) as a
// file result, 404 for an unknown id and 415 for a non-image or a
// source with no preview (route-files.ts parity, via
// teamapi.ResolveAttachmentPreview).
func (g *Glue) refAttachmentPreview(peerID string, peer teamapi.PeerContext, id string) (int, any, *webrtc.FileMeta, func()) {
	if !bridgeBinaryAuthedPeer(g, peerID) {
		status, body := bridgeBinaryErrorResult(errBridgeBinaryUnauthenticated)
		return status, body, nil, nil
	}
	if g.files == nil {
		status, body := bridgeBinaryErrorResult(bridgeBinaryHostError())
		return status, body, nil, nil
	}
	preview, err := teamapi.ResolveAttachmentPreview(g.files, id)
	if err != nil {
		status, body := bridgeBinaryErrorResult(err)
		return status, body, nil, nil
	}
	return g.bridgeBinaryFileResult(peerID, peer, preview.Name, preview.MimeType, preview.Bytes)
}

// refAttachmentRange serves GET /v1/attachments/{id} with
// ?offset=&length= (attachment-ranges-v1.ts): the clamped slice
// as a file result (result.file size is the slice length), 400
// for a malformed range, 404 for an unknown id (via
// teamapi.ReadAttachmentRange / ResolveAttachmentRange). Without
// range parameters it delegates to the plain download REF, which
// streams from disk unbounded.
func (g *Glue) refAttachmentRange(peerID string, peer teamapi.PeerContext, id string, query url.Values) (int, any, *webrtc.FileMeta, func()) {
	if !bridgeBinaryAuthedPeer(g, peerID) {
		status, body := bridgeBinaryErrorResult(errBridgeBinaryUnauthenticated)
		return status, body, nil, nil
	}
	if g.files == nil {
		status, body := bridgeBinaryErrorResult(bridgeBinaryHostError())
		return status, body, nil, nil
	}
	rng, present, invalid := teamapi.ReadAttachmentRange(query)
	if invalid {
		status, body := bridgeBinaryErrorResult(teamapi.ErrAttachmentRangeInvalid)
		return status, body, nil, nil
	}
	if !present {
		return g.refAttachmentDownload(peerID, id)
	}
	slice, err := teamapi.ResolveAttachmentRange(g.files, id, rng)
	if err != nil {
		status, body := bridgeBinaryErrorResult(err)
		return status, body, nil, nil
	}
	return g.bridgeBinaryFileResult(peerID, peer, slice.Name, slice.MimeType, slice.Bytes)
}
