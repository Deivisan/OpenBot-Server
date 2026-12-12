package remote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// RPC dispatches http.request frames from an authenticated peer to the
// Team API Router (or a reference handler for the routes the Router
// does not serve), and answers on the rpc channel. Each frame runs in
// its own goroutine: a chat turn blocks its RPC in the Router for up to
// 240s, and an interrupt arriving on the same channel must still get
// through. Unauthenticated peers get an error frame, never a dispatch.
//
// The raw path may carry a query string (the app posts attachments as
// POST /v1/attachments?name=...); the query is stripped before routing
// (Rust rpc.rs parity: raw_path.split('?')) and the name is read from
// it for the upload.

// handleRPC routes one rpc-channel text frame.
func (g *Glue) handleRPC(peerID, text string) {
	var frame map[string]any
	if err := json.Unmarshal([]byte(text), &frame); err != nil {
		return
	}
	typ, _ := frame["type"].(string)
	switch typ {
	case "auth-init":
		g.handleAuthInit(peerID, frame)
	case "auth-complete":
		g.handleAuthComplete(peerID, frame)
	case "request":
		g.handleRequest(peerID, frame)
	}
}

// handleRequest dispatches one http.request frame.
func (g *Glue) handleRequest(peerID string, frame map[string]any) {
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	var req webrtc.RPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return
	}
	requestID := req.RequestID

	g.mu.Lock()
	p, ok := g.peers[peerID]
	authed := ok && p.authenticated
	g.mu.Unlock()
	if !authed {
		// Events and rpc are only delivered post-auth (AGENTS.md).
		raw, _ := webrtc.MarshalRPCError(requestID, "unauthenticated", "peer is not authenticated", 401)
		_ = g.b.Send(peerID, webrtc.ChannelRPC, string(raw))
		return
	}

	// Strip the query string before routing; the upload name comes
	// from it (see the package note).
	rawPath := req.Payload.Path
	path := rawPath
	var query url.Values
	if i := strings.IndexByte(rawPath, '?'); i >= 0 {
		path = rawPath[:i]
		if u, err := url.Parse(rawPath); err == nil {
			query = u.Query()
		}
	}
	traceStatus := 500
	if debugFramesLog {
		start := time.Now()
		method, route := g.rpcTraceRoute(req.Payload.Method, path)
		defer func() {
			g.log("wire rpc method=%s route=%s status=%d elapsed_ms=%d", method, route, traceStatus, time.Since(start).Milliseconds())
		}()
	}
	body := req.Payload.Body
	bodyTransferID := req.Payload.BodyTransferID
	contentType := req.Payload.ContentType
	if bodyTransferID == "" {
		var parsed struct {
			BodyTransferID string `json:"bodyTransferId"`
		}
		_ = json.Unmarshal(body, &parsed)
		bodyTransferID = parsed.BodyTransferID
	}

	peerCtx := g.peerContext(peerID, req)
	status, bodyOut, file, after := g.dispatch(peerID, peerCtx, req.Payload.Method, path, query, body, bodyTransferID, contentType)
	// Bun parity: a non-OK local HTTP response becomes an RPC error
	// frame ({code,message,retryable,status}), never a result frame
	// with status >= 400. The phone's v1 HTTP-error decoder requires
	// body.error to be a string and throws "Invalid Team protocol v1
	// HTTP error response" on our {error:{...}} object bodies, which
	// drops the whole peer.
	if status >= 400 && file == nil {
		code, message := httpErrorFrameFields(status, bodyOut)
		raw, _ := webrtc.MarshalRPCError(requestID, code, message, status)
		traceStatus = status
		_ = g.b.Send(peerID, webrtc.ChannelRPC, string(raw))
		if after != nil {
			after()
		}
		return
	}
	if file != nil {
		if id := ChannelImageApplyStampFileRequestID(file, requestID, peerCtx); id != "" {
			file.RequestID = id
		}
	}
	resp := webrtc.RPCResponse{
		Version:   2,
		Type:      "response",
		RequestID: requestID,
		Result:    &webrtc.RPCResult{Status: status, File: file},
	}
	if bodyOut != nil {
		encoded, err := json.Marshal(bodyOut)
		if err != nil {
			raw, _ := webrtc.MarshalRPCError(requestID, "internal", err.Error(), 500)
			_ = g.b.Send(peerID, webrtc.ChannelRPC, string(raw))
			return
		}
		resp.Result.Body = encoded
	}
	raw, err = json.Marshal(resp)
	if err != nil {
		raw, _ := webrtc.MarshalRPCError(requestID, "internal", err.Error(), 500)
		_ = g.b.Send(peerID, webrtc.ChannelRPC, string(raw))
		return
	}
	traceStatus = status
	_ = g.b.Send(peerID, webrtc.ChannelRPC, string(raw))
	if after != nil {
		after()
	}
}

func (g *Glue) rpcTraceRoute(method, path string) (string, string) {
	switch method {
	case "GET", "POST", "PATCH", "PUT", "DELETE", "HEAD", "OPTIONS":
	default:
		method = "other"
	}
	if g.router != nil {
		if pattern := g.router.RoutePattern(method, path); pattern != "" {
			return method, pattern
		}
	}
	switch path {
	case "/v1/compatibility", "/v1/attachments", "/v1/workspace-files", "/v1/shared-files", "/v1/sidebar-folders":
		return method, path
	}
	if strings.HasPrefix(path, "/v1/attachments/") {
		return method, "/v1/attachments/{ref}"
	}
	return method, "unmatched"
}

// httpErrorFrameFields extracts the RPC error code/message from a
// dispatch error body: teamapi errors nest {error:{code,message}},
// loopback-style bodies carry {code,error:"..."}; anything else falls
// back to Bun's defaults (team_api_error / "The host returned N.").
func httpErrorFrameFields(status int, body any) (string, string) {
	code := "team_api_error"
	message := fmt.Sprintf("The host returned %d.", status)
	m, ok := body.(map[string]any)
	if !ok {
		return code, message
	}
	if e, ok := m["error"].(map[string]any); ok {
		if c, ok := e["code"].(string); ok && c != "" {
			code = c
		}
		if msg, ok := e["message"].(string); ok && msg != "" {
			message = msg
		}
		return code, message
	}
	if c, ok := m["code"].(string); ok && c != "" {
		code = c
	}
	if s, ok := m["error"].(string); ok && s != "" {
		message = s
	}
	return code, message
}

// dispatchResult is one dispatch outcome.
type dispatchResult struct {
	status int
	body   any
	file   *webrtc.FileMeta // download metadata (goes in result.file, not body)
	after  func()           // run after the RPC response is sent
}

// dispatch routes one http.request: reference handlers (REF) first for
// the routes the Router does not serve, then the Router. messages and
// interrupt are Router routes (turn driver) — they are NOT recreated
// here.
func (g *Glue) dispatch(peerID string, peer teamapi.PeerContext, method, path string, query url.Values, body json.RawMessage, bodyTransferID string, contentType string) (int, any, *webrtc.FileMeta, func()) {
	// REF: compatibility (the Router has only the Compatibility()
	// method, no route).
	if method == "GET" && path == "/v1/compatibility" {
		return 200, g.router.Compatibility(), nil, nil
	}
	// REF: attachments (no routes in the Router yet).
	if method == "POST" && path == "/v1/attachments" {
		return g.refAttachmentUpload(query, body, bodyTransferID)
	}
	if method == "GET" && strings.HasPrefix(path, "/v1/attachments/") {
		if id, ok := bridgeBinaryPreviewID(path); ok {
			return g.refAttachmentPreview(peerID, peer, id)
		}
		id := strings.TrimPrefix(path, "/v1/attachments/")
		if id != "" && !strings.Contains(id, "/") && bridgeBinaryRangeQueryPresent(query) {
			return g.refAttachmentRange(peerID, peer, id, query)
		}
		return g.refAttachmentDownload(peerID, id)
	}
	// REF: workspace/shared files (message file chips; Bun
	// route-files.ts). Without these the app's file tap answers
	// host/404/not_found (device bug E5).
	if method == "GET" && path == "/v1/workspace-files" {
		return g.refWorkspaceFile(peerID, peer, query)
	}
	if method == "GET" && path == "/v1/shared-files" {
		return g.refSharedFile(peerID, peer, query)
	}
	// REF: channel image bytes (the Router model is JSON).
	if status, body, file, after, handled := g.ChannelImageApplyDispatchChannelImage(peerID, peer, method, path, query, contentType, bodyTransferID); handled {
		return status, body, file, after
	}
	// REF: instance-transfer binary routes (export/stage/upload-chunk/
	// export-chunk): the Router serves only their JSON siblings; the
	// binary bodies ride the files channel (stage/upload-chunk) and
	// result.file (export/export-chunk). Capabilities stay
	// unannounced until the owner decides apply.
	if method == "POST" {
		switch path {
		case teamapi.InstanceTransferExportRoute:
			return g.refInstanceTransferExport(peerID, peer, body)
		case teamapi.InstanceTransferStageRoute:
			return g.refInstanceTransferStage(peerID, peer, bodyTransferID)
		case teamapi.InstanceTransferUploadChunkRoute:
			return g.refInstanceTransferUploadChunk(peerID, peer, query, bodyTransferID)
		case teamapi.InstanceTransferExportChunkRoute:
			return g.refInstanceTransferExportChunk(peerID, peer, body)
		}
	}
	// REF: email attachment raw body (the Router model is JSON).
	if EmailFilesIsDispatch(method, path) {
		return g.refEmailAttachment(peerID, peer, body)
	}

	// REF: sidebar-folders (the Router only serves the GET read; the
	// app reads with POST, as in the Bun route module).
	if method == "POST" && path == "/v1/sidebar-folders" {
		return g.refSidebarFolders()
	}

	// Everything else goes to the Router (served routes + honest 400s).
	// DispatchPeer carries the authenticated peer's context (session,
	// member, protocol, claimed capabilities); member-scoped routes
	// read it from Request.Peer and refuse unauthenticated calls.
	// DispatchQuery carries the query string the caller stripped before
	// routing (conversation-page pages by ?before=&around=&limit=).
	res := g.router.DispatchQuery(context.Background(), method, path, peer, query, body)
	return res.Status, res.Body, nil, nil
}

// refAttachmentUpload registers a staged upload as an attachment. The
// name comes from the ?name= query (the app's shape), then the body,
// then the staged file name. A staged upload that is unknown or
// incomplete answers 409 so the phone retries (app_sim semantics);
// the store verified size and sha256 when the upload completed.
func (g *Glue) refAttachmentUpload(query url.Values, body json.RawMessage, bodyTransferID string) (int, any, *webrtc.FileMeta, func()) {
	var parsed struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(body, &parsed)
	name := ""
	if query != nil {
		name = query.Get("name")
	}
	if name == "" {
		name = parsed.Name
	}
	staged, ok := g.files.TakeStaged(bodyTransferID)
	if !ok {
		return 409, map[string]any{"error": "staged upload incomplete"}, nil, nil
	}
	summary, fault := g.files.SaveAttachment(staged, name, staged.Mime)
	if fault != nil {
		if fault.Code == "invalid_name" {
			return 400, map[string]any{"error": fault.Message}, nil, nil
		}
		return 500, map[string]any{"error": fault.Message}, nil, nil
	}
	return 201, summary, nil, nil
}

// refAttachmentDownload returns the file metadata on rpc and streams
// the bytes over the files channel after the response (the `after`
// callback): Bun framing (file-open with sha256, 60 KiB chunks,
// file-complete) via files.SendDownload — the previous hand-rolled
// stream sent no file-open and 64 KiB payload chunks exceeding the
// 64 KiB max frame.
func (g *Glue) refAttachmentDownload(peerID, id string) (int, any, *webrtc.FileMeta, func()) {
	att, ok := g.files.Attachment(id)
	if !ok {
		return 404, map[string]any{"error": "attachment_not_found"}, nil, nil
	}
	sha, err := sha256FileHex(att.Path)
	if err != nil {
		status, body := bridgeBinaryErrorResult(&teamapi.Error{Code: "internal", Message: err.Error(), Status: 500})
		return status, body, nil, nil
	}
	transferID := "dl-" + randHex(6)
	meta := &webrtc.FileMeta{
		Size:       int64(att.Size),
		Name:       att.Name,
		MimeType:   att.Mime,
		TransferID: transferID,
		SHA256:     sha,
	}
	after := func() {
		_ = files.SendDownload(bridgeFileSender{g}, peerID, att, transferID, meta.RequestID)
	}
	return 200, nil, meta, after
}

// handleFileText routes one files-channel text frame through the
// files.Store (file-open / file-complete / file-cancel) and sends the
// replies back on the files channel. Gated on auth: the phone only
// uploads after authenticating (a deviation from the harness, which
// processes file frames regardless).
func (g *Glue) handleFileText(peerID, text string) {
	g.mu.Lock()
	p, ok := g.peers[peerID]
	authed := ok && p.authenticated
	g.mu.Unlock()
	if !authed {
		return
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(text), &frame); err != nil {
		return
	}
	for _, reply := range g.files.Control(frame) {
		g.sendJSON(peerID, webrtc.ChannelFiles, reply)
	}
}

// handleFileChunk routes one files-channel binary chunk through the
// files.Store and sends the replies back on the files channel.
// Gated on auth, like handleFileText.
func (g *Glue) handleFileChunk(peerID string, data []byte) {
	g.mu.Lock()
	p, ok := g.peers[peerID]
	authed := ok && p.authenticated
	g.mu.Unlock()
	if !ok || !authed {
		return
	}
	for _, reply := range g.files.Chunk(data) {
		g.sendJSON(peerID, webrtc.ChannelFiles, reply)
	}
}

// randHex returns n random hex characters.
func randHex(n int) string {
	b := make([]byte, (n+1)/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}
