package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"unicode/utf16"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Workspace/shared file REF routes (GET /v1/workspace-files,
// GET /v1/shared-files — Bun route-files.ts). The app opens
// message file chips through these (chat-file-actions
// downloadMessageFile); without them the tap answered
// host/404/not_found "route not found" (device bug E5,
// 2026-12-11). Resolution rules live in teamapi
// (ResolveWorkspaceFile / ResolveSharedFile); delivery mirrors
// the Bun edge: inline base64 in the result meta when the peer
// claims inline-file-bodies-v1 and the file fits, otherwise
// streamed over the files channel (file-open + 60 KiB chunks +
// file-complete, files.SendDownload).

const (
	workspaceFileIdentifierMaxUTF16 = 128  // INPUT_LIMITS.identifier
	workspaceFilePathMaxUTF16       = 4096 // INPUT_LIMITS.path
)

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// bridgeFileSender adapts the bridge to files.Sender for
// SendDownload (peer + files channel fixed here).
type bridgeFileSender struct {
	g *Glue
}

func (s bridgeFileSender) Send(peerID string, data any) error {
	return s.g.b.Send(peerID, webrtc.ChannelFiles, data)
}

// sha256HexBytes returns the SHA-256 of in-memory bytes
// (lowercase hex, the file-open frame's digest format).
func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// sha256FileHex streams a file's SHA-256 (lowercase hex, the
// file-open frame's digest format).
func sha256FileHex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// refFileBytes delivers one resolved on-disk file as a REF file
// result: inline when claimed+fits, else streamed with
// transferId/sha256 meta (stamped requestId rides into the
// file-open frame via meta at after() time — the dispatcher
// stamps meta.RequestID before invoking after).
func (g *Glue) refFileBytes(peerID string, peer teamapi.PeerContext, path, name, mimeType string, size int64) (int, any, *webrtc.FileMeta, func()) {
	if peerClaimsInlineFileBodies(peer) && size <= teamapi.InlineFileBodyMaxBytes {
		data, err := os.ReadFile(path)
		if err != nil {
			status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "internal", Message: err.Error(), Status: http.StatusInternalServerError})
			return status, body, nil, nil
		}
		return g.bridgeBinaryFileResult(peerID, peer, name, mimeType, data)
	}
	sha, err := sha256FileHex(path)
	if err != nil {
		status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "internal", Message: err.Error(), Status: http.StatusInternalServerError})
		return status, body, nil, nil
	}
	transferID := "dl-" + randHex(6)
	meta := &webrtc.FileMeta{
		Size:       size,
		Name:       name,
		MimeType:   mimeType,
		TransferID: transferID,
		SHA256:     sha,
	}
	staged := files.Staged{Path: path, Name: name, Mime: mimeType, Size: uint64(size)}
	after := func() {
		_ = files.SendDownload(bridgeFileSender{g}, peerID, staged, transferID, meta.RequestID)
	}
	return 200, nil, meta, after
}

// refSharedFile serves GET /v1/shared-files?path=.
func (g *Glue) refSharedFile(peerID string, peer teamapi.PeerContext, query url.Values) (int, any, *webrtc.FileMeta, func()) {
	if !bridgeBinaryAuthedPeer(g, peerID) {
		status, body := bridgeBinaryErrorResult(errBridgeBinaryUnauthenticated)
		return status, body, nil, nil
	}
	sharedPath := query.Get("path")
	if sharedPath == "" || utf16Len(sharedPath) > workspaceFilePathMaxUTF16 {
		status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "invalid_request", Message: "A valid shared file path is required.", Status: http.StatusBadRequest})
		return status, body, nil, nil
	}
	path, name, size, err := teamapi.ResolveSharedFile(filepath.Join(g.workDir, "Shared"), sharedPath)
	if err != nil {
		status, body := bridgeBinaryErrorResult(err)
		return status, body, nil, nil
	}
	if size > teamapi.WorkspaceFileMaxBytes {
		status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "payload_too_large", Message: "The shared file exceeds the 100 MB limit.", Status: http.StatusRequestEntityTooLarge})
		return status, body, nil, nil
	}
	return g.refFileBytes(peerID, peer, path, name, "application/octet-stream", size)
}

// refWorkspaceFile serves GET /v1/workspace-files?botId=&path=[&exact=1].
// Admin peers (owner/admin) resolve through the local view
// (outside-workspace allowed); other peers are sandboxed to the
// agent workspace (Bun route-files.ts branch).
func (g *Glue) refWorkspaceFile(peerID string, peer teamapi.PeerContext, query url.Values) (int, any, *webrtc.FileMeta, func()) {
	if !bridgeBinaryAuthedPeer(g, peerID) {
		status, body := bridgeBinaryErrorResult(errBridgeBinaryUnauthenticated)
		return status, body, nil, nil
	}
	agentID := query.Get("botId")
	if agentID == "" || utf16Len(agentID) > workspaceFileIdentifierMaxUTF16 {
		status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "invalid_request", Message: "A valid agent id is required.", Status: http.StatusBadRequest})
		return status, body, nil, nil
	}
	workspacePath := query.Get("path")
	if workspacePath == "" || utf16Len(workspacePath) > workspaceFilePathMaxUTF16 {
		status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "invalid_request", Message: "A valid workspace file path is required.", Status: http.StatusBadRequest})
		return status, body, nil, nil
	}
	store := g.router.Store()
	if store == nil {
		status, body := bridgeBinaryErrorResult(bridgeBinaryHostError())
		return status, body, nil, nil
	}
	root, found, err := teamapi.AgentWorkspacePath(context.Background(), store, agentID)
	if err != nil {
		status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "internal", Message: err.Error(), Status: http.StatusInternalServerError})
		return status, body, nil, nil
	}
	if !found {
		status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "agent_not_found", Message: "Agent not found.", Status: http.StatusNotFound})
		return status, body, nil, nil
	}
	admin := peer.IsAdmin()
	// Fallback root = the host workDir: the ACP agent's cwd is
	// the workDir root, so agent-written files land there, not
	// only under Agents/<id> (device evidence 2026-12-11).
	path, name, size, err := teamapi.ResolveWorkspaceFile(root, agentID, workspacePath, query.Get("exact") == "1", admin, g.workDir)
	if err != nil {
		status, body := bridgeBinaryErrorResult(err)
		return status, body, nil, nil
	}
	if size > teamapi.WorkspaceFileMaxBytes {
		status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "payload_too_large", Message: "The workspace file exceeds the 100 MB limit.", Status: http.StatusRequestEntityTooLarge})
		return status, body, nil, nil
	}
	return g.refFileBytes(peerID, peer, path, name, "application/octet-stream", size)
}
