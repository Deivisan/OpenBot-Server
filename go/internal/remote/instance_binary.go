package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Instance-transfer binary REF seam: the wire half for the four
// binary-body routes the teamapi lane shipped producers for but the
// JSON Router cannot serve (instance_transfer.go header: "o Router
// Go só fala JSON" — BeginExport/ExportPart/FinishExport,
// BeginUpload/WriteUploadPart/FinishUpload, StageBundle,
// DiscardStaged):
//
//  1. POST /v1/instance-transfer/export        (export v1)
//  2. POST /v1/instance-transfer/stage         (stage)
//  3. POST /v1/instance-transfer-chunks/upload/chunk
//  4. POST /v1/instance-transfer-chunks/export/chunk
//
// Bun contracts (fork read-only, pin 5221b9a222):
// route-instance-transfer.ts and route-instance-transfer-chunks.ts
// in packages/server-headless/src/main/team-api/, codecs in
// packages/contracts/src/team-protocol/instance-transfer*.ts,
// parseExportInstanceInput in ipc-instance-transfer.ts, chunk
// service in src/main/instance-transfer-chunks.ts, i18n texts in
// packages/i18n/src/messages/en/error/{team,import}.ts.
//
// Transport follows the refAttachmentDownload / bridge_binary.go
// precedent exactly:
//
//   - Binary REQUEST bodies (stage, upload/chunk) arrive the way
//     the app sends every binary body (remote-peer.ts): a
//     files-channel upload, then the RPC frame carries
//     bodyTransferId and a null body. handleRequest already
//     extracts bodyTransferID and dispatch passes it in; the
//     handlers consume it via files.Store.TakeStaged, like
//     refAttachmentUpload. Sizes: stage is capped at
//     INSTANCE_TRANSFER_REMOTE_BYTES (100 MiB, route answers 413
//     with error.import.transferRemoteTooLarge); upload/chunk at
//     INSTANCE_TRANSFER_CHUNK_BYTES (8 MiB, the limit Bun's
//     writePart passes to readBinary; a 413 answers
//     error.import.transferPartInvalid). files.Store additionally
//     caps every single staged file at 100 MiB.
//   - Binary RESPONSE bodies (export, export/chunk) ride
//     result.file: inline when the peer claims
//     inline-file-bodies-v1 and the part fits
//     teamapi.InlineFileBodyMaxBytes, else streamed over the files
//     channel in the after callback — bridgeBinaryFileResult does
//     both, unchanged.
//
// Gates, in Bun order (route files above; handleRequest in rpc.go
// already refuses unauthenticated peers before dispatch, and the
// handlers re-check so no other caller can bypass):
//
//  1. an authenticated peer in g.peers, else 401 `unauthenticated`
//     (errBridgeBinaryUnauthenticated);
//  2. the service wired AND the route's capability claimed on this
//     request (instance-transfer-v1 for export/stage,
//     instance-transfer-chunks-v1 for the chunk routes), else the
//     Bun 400 error.team.instanceTransferUnsupported text — Bun
//     folds "no producer" and "capability not claimed" into this
//     one refusal, and so does this seam;
//  3. an administering peer (owner/admin role), else 403
//     `admin_required` (the Go wire shape of Bun's requireAdmin;
//     teamapi errAdminRequired is unexported, replicated here);
//  4. body/query validation with the Bun route texts, then the
//     producer, whose *teamapi.Error (code/message/status, Bun
//     texts) maps through bridgeBinaryErrorResult unchanged.
//
// The claim check here is stricter than teamapi's
// instanceTransferGate on purpose: the Router gate skips the claim
// when Capabilities is nil (the local control socket), but these
// REF handlers are only reachable from an authenticated WebRTC
// peer, where Bun requires the claim unconditionally.
//
// Owner scoping mirrors teamapi's instanceTransferOwner: the
// peer's MemberID, else "local". The producer enforces ownership
// per export/upload/token (foreign ids answer parts-closed).
//
// Announcement: NONE of this announces anything. The three
// capabilities (instance-transfer-v1, instance-transfer-chunks-v1,
// instance-transfer-full-copy-v1) stay UNANNOUNCED until the owner
// decides apply — announcing instance-transfer-v1 or
// instance-transfer-full-copy-v1 would advertise the destructive
// apply route, which still refuses honestly in teamapi. The REF
// handlers are not Router routes, so nothing here flips a
// capability def; the coordinator wires dispatch only.
//
// Honest format note: Bun's export answers a ZIP
// (application/zip, openbot-transfer.zip — the wire name/mime this
// seam keeps). The Go producer's bundle is its documented
// snapshot manifest (teamapi InstanceTransferSnapshotFormat), not
// an importable Bun ZIP; that format gap belongs to the teamapi
// lane and the owner decision, not to this transport seam.
//
// Concurrency: the handlers spawn no goroutines. They run on the
// per-frame RPC goroutine handleRequest starts; the streaming
// after callback runs on that same goroutine after the response
// is sent (rpc.go). The service pointer is written by
// SetInstanceBinary and read through instanceBinarySvc, both
// under Glue.mu with short critical sections; no lock is held
// across producer calls or sends. The producer itself serializes
// its maps and file writes internally.
//
// Coordinator wiring (shared files this lane must not touch;
// anchors verified against the current tree):
//
//  1. remote.go, Glue struct — after the syncTransport field:
//
//         // instanceTransfer, when set, serves the
//         // instance-transfer binary REF routes
//         // (instance_binary.go).
//         instanceTransfer InstanceTransferBinaryService
//
//  2. rpc.go, dispatch — inside the REF block, after the
//     attachments GET block and before the sidebar-folders REF:
//
//         // REF: instance-transfer binary routes ...
//         if method == "POST" {
//             switch path {
//             case teamapi.InstanceTransferExportRoute:
//                 return g.refInstanceTransferExport(peerID, peer, body)
//             case teamapi.InstanceTransferStageRoute:
//                 return g.refInstanceTransferStage(peerID, peer, bodyTransferID)
//             case teamapi.InstanceTransferUploadChunkRoute:
//                 return g.refInstanceTransferUploadChunk(peerID, peer, query, bodyTransferID)
//             case teamapi.InstanceTransferExportChunkRoute:
//                 return g.refInstanceTransferExportChunk(peerID, peer, body)
//             }
//         }
//
//     These four paths are registered in the Router with the
//     honest binary refusal, so the REF block must stay ahead of
//     the Router dispatch (it is: dispatch tries REF first).
//
//  3. teamapi: the Router and the bridge MUST share one
//     InstanceTransferService instance — export/begin and
//     upload/begin/finish are Router JSON routes over the
//     Router's service, while export/chunk and upload/chunk need
//     the same in-memory exports/uploads here; a second instance
//     would split the state and every part would answer
//     parts-closed. Coordinator lines:
//       a. teamapi.go Router struct, after attachmentFacts:
//
//              // instanceTransferSvc is the service
//              // WithInstanceTransfer built (nil before).
//              instanceTransferSvc *InstanceTransferService
//
//       b. instance_transfer.go WithInstanceTransfer, inside the
//          r.mu.Lock() section after the already-attached guard,
//          before the route appends:
//
//              r.instanceTransferSvc = svc
//
//       c. accessor next to WithInstanceTransfer:
//
//              func (r *Router) InstanceTransferSvc() *InstanceTransferService {
//                  r.mu.RLock()
//                  defer r.mu.RUnlock()
//                  return r.instanceTransferSvc
//              }
//
//  4. daemon.go — after remote.NewGlue succeeds (the
//     `if d.remoteGlue != nil` block beside SetPeerCapabilitiesHook):
//
//         d.remoteGlue.SetInstanceBinary(d.router.InstanceTransferSvc())
//
// Until SetInstanceBinary runs, every handler answers the Bun
// unsupported refusal, byte-identical to the Router's current
// binary refusal for these paths.

// InstanceTransferBinaryService is the seam over
// teamapi.InstanceTransferService (which satisfies it exactly;
// tests inject a fake). Only the producers the four binary routes
// need are listed: the JSON siblings (export/begin, upload/begin,
// upload/finish, upload/abort, export/done, discard, summary)
// stay Router routes over the same shared instance.
type InstanceTransferBinaryService interface {
	BeginExport(ctx context.Context, owner string, agentIDs []string, includeFiles, includeSettings bool) (teamapi.InstanceTransferExportBeginResult, error)
	ExportPart(owner, exportID string, index int64) ([]byte, error)
	FinishExport(owner, exportID string)
	WriteUploadPart(owner, uploadID string, index int64, data []byte, sha string) (int64, error)
	StageBundle(owner string, data []byte) (teamapi.InstanceTransferPreview, error)
}

// Bun refusal/limit texts (verbatim from the fork i18n tables and
// routes; the teamapi lane carries the same strings for its
// producer errors — they are unexported there, so the REF-side
// copies live here).
const (
	instanceBinaryUnsupportedText    = "Transferring agents is not supported by this connection."
	instanceBinaryNotFileText        = "This file is not an OpenBot transfer file."
	instanceBinaryRemoteTooLarge     = "A transfer file for a joined server must be under 100 MB. Turn off workspace files, or export fewer agents."
	instanceBinaryPartInvalidText    = "Part of the transfer file did not arrive correctly. Try again."
	instanceBinaryStageMaxBytes      = 100 * 1024 * 1024 // INSTANCE_TRANSFER_REMOTE_BYTES
	instanceBinaryMaxIdentifierUTF16 = 128               // INPUT_LIMITS.identifier (JS .length, UTF-16 units)
)

func instanceBinaryUnsupported() *teamapi.Error {
	return &teamapi.Error{Code: "unsupported", Message: instanceBinaryUnsupportedText, Status: 400}
}

func instanceBinaryInvalid(message string) *teamapi.Error {
	return &teamapi.Error{Code: "invalid_request", Message: message, Status: 400}
}

func instanceBinaryAdminRequired() *teamapi.Error {
	return &teamapi.Error{Code: "admin_required", Message: "Administrator access is required.", Status: 403}
}

func instanceBinaryNotFile() *teamapi.Error {
	return instanceBinaryInvalid(instanceBinaryNotFileText)
}

func instanceBinaryPartInvalid() *teamapi.Error {
	return instanceBinaryInvalid(instanceBinaryPartInvalidText)
}

// SetInstanceBinary wires the shared InstanceTransferService into
// the glue (the daemon calls it once at startup, after NewGlue,
// with Router.InstanceTransferSvc()). A nil glue or a nil service
// are safe no-ops; until it runs, the binary REF handlers answer
// the Bun unsupported refusal.
func (g *Glue) SetInstanceBinary(svc InstanceTransferBinaryService) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.instanceTransfer = svc
	g.mu.Unlock()
}

// instanceBinarySvc copies the wired service out under Glue.mu
// (short critical section; callers use it without holding the lock).
func (g *Glue) instanceBinarySvc() InstanceTransferBinaryService {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.instanceTransfer
}

// instanceBinaryClaims reports whether the peer claimed capability
// on this request (the peerClaimsInlineFileBodies loop, for the
// transfer capabilities).
func instanceBinaryClaims(peer teamapi.PeerContext, capability string) bool {
	for _, claimed := range peer.Capabilities {
		if claimed == capability {
			return true
		}
	}
	return false
}

// instanceBinaryOwner is the producer owner scope for one peer
// (teamapi's instanceTransferOwner, REF-side): the authenticated
// MemberID, else "local".
func instanceBinaryOwner(peer teamapi.PeerContext) string {
	if peer.MemberID != "" {
		return peer.MemberID
	}
	return "local"
}

// instanceBinaryGate runs the peer-auth, service/claim and admin
// gates in Bun order and returns the wired service. A non-nil
// error is already a *teamapi.Error for bridgeBinaryErrorResult.
func (g *Glue) instanceBinaryGate(peerID string, peer teamapi.PeerContext, capability string) (InstanceTransferBinaryService, *teamapi.Error) {
	if !bridgeBinaryAuthedPeer(g, peerID) {
		return nil, errBridgeBinaryUnauthenticated
	}
	svc := g.instanceBinarySvc()
	if svc == nil || !instanceBinaryClaims(peer, capability) {
		return nil, instanceBinaryUnsupported()
	}
	if !peer.IsAdmin() {
		return nil, instanceBinaryAdminRequired()
	}
	return svc, nil
}

// instanceBinaryStagedBody consumes one completed files-channel
// upload (bodyTransferID) and returns its bytes, capped at limit.
// A missing/incomplete/consumed transfer answers missing; more
// than limit bytes answers tooLarge. The staged file is removed
// either way (TakeStaged marked it consumed, so the store sweeper
// would too — removing here keeps the window where a concurrent
// sweep could delete it before the read as small as the
// refAttachmentUpload precedent allows; a vanished file reads as
// "did not arrive", never as a half body).
func (g *Glue) instanceBinaryStagedBody(transferID string, limit int64, missing, tooLarge *teamapi.Error) ([]byte, *teamapi.Error) {
	if g == nil || g.files == nil {
		return nil, bridgeBinaryHostError()
	}
	if transferID == "" {
		return nil, missing
	}
	staged, ok := g.files.TakeStaged(transferID)
	if !ok {
		return nil, missing
	}
	defer os.Remove(staged.Path)
	file, err := os.Open(staged.Path)
	if err != nil {
		return nil, missing
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, missing
	}
	if int64(len(data)) > limit {
		return nil, tooLarge
	}
	return data, nil
}

// instanceBinaryExportInput parses the v1 export body
// ({agentIds, includeFiles, includeSettings}, optional
// includeHistory/includeChannelMessages/includeServerPreferences
// tolerated as booleans and ignored, like Bun's
// parseExportInstanceInput). Texts follow the Bun route: a
// non-object body answers readJson's "A valid JSON object is
// required.", a bad selection "Invalid agent selection.", bad
// flags "Invalid export request.".
func instanceBinaryExportInput(body json.RawMessage) (agentIDs []string, includeFiles, includeSettings bool, rpcErr *teamapi.Error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, false, false, instanceBinaryInvalid("A valid JSON object is required.")
	}
	allowed := map[string]bool{
		"agentIds": true, "includeFiles": true, "includeSettings": true,
		"includeHistory": true, "includeChannelMessages": true, "includeServerPreferences": true,
	}
	for key := range raw {
		if !allowed[key] {
			return nil, false, false, instanceBinaryInvalid("Invalid export request.")
		}
	}
	agentIDs, rpcErr = instanceBinaryIDList(raw["agentIds"])
	if rpcErr != nil {
		return nil, false, false, rpcErr
	}
	var ok bool
	if includeFiles, ok = instanceBinaryBool(raw["includeFiles"]); !ok {
		return nil, false, false, instanceBinaryInvalid("Invalid export request.")
	}
	if includeSettings, ok = instanceBinaryBool(raw["includeSettings"]); !ok {
		return nil, false, false, instanceBinaryInvalid("Invalid export request.")
	}
	for _, key := range []string{"includeHistory", "includeChannelMessages", "includeServerPreferences"} {
		if _, present := raw[key]; present {
			if _, ok := instanceBinaryBool(raw[key]); !ok {
				return nil, false, false, instanceBinaryInvalid("Invalid export request.")
			}
		}
	}
	return agentIDs, includeFiles, includeSettings, nil
}

// instanceBinaryIDList decodes agentIds as Bun's
// parseExportInstanceInput does: a non-empty unique list (at most
// the summary cap of 500) of identifiers.
func instanceBinaryIDList(raw json.RawMessage) ([]string, *teamapi.Error) {
	invalid := func() ([]string, *teamapi.Error) {
		return nil, instanceBinaryInvalid("Invalid agent selection.")
	}
	var ids []string
	if raw == nil || json.Unmarshal(raw, &ids) != nil || len(ids) == 0 || len(ids) > 500 {
		return invalid()
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || utf16Len(id) > instanceBinaryMaxIdentifierUTF16 || seen[id] || !instanceBinaryIdentifier(id) {
			return invalid()
		}
		seen[id] = true
	}
	return ids, nil
}

// instanceBinaryIdentifier is the REF-side identifier shape
// (printable ASCII without whitespace, bounded by the caller):
// the producer matches ids against the roster itself, so this
// only rejects shape garbage early.
func instanceBinaryIdentifier(id string) bool {
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c <= ' ' || c == 0x7f {
			return false
		}
	}
	return true
}

func instanceBinaryBool(raw json.RawMessage) (bool, bool) {
	var v bool
	if raw == nil || json.Unmarshal(raw, &v) != nil {
		return false, false
	}
	return v, true
}

// instanceBinaryStringField mirrors Bun's stringField for one
// JSON-object body field: required, non-blank, at most 128.
func instanceBinaryStringField(body json.RawMessage, field string) (string, *teamapi.Error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return "", instanceBinaryInvalid("A valid JSON object is required.")
	}
	value, present := raw[field]
	if !present {
		return "", instanceBinaryInvalid(field + " is required.")
	}
	var s string
	if err := json.Unmarshal(value, &s); err != nil || strings.TrimSpace(s) == "" {
		return "", instanceBinaryInvalid(field + " is required.")
	}
	if utf16Len(s) > instanceBinaryMaxIdentifierUTF16 {
		return "", instanceBinaryInvalid(field + " is too long.")
	}
	return s, nil
}

// refInstanceTransferExport serves POST /v1/instance-transfer/
// export: BeginExport builds the bundle in the producer's temp
// dir, the parts are concatenated (the producer's ExportPart is
// the only reader of its temp file) and streamed as one file
// result; FinishExport drops the pending export either way, like
// Bun removing the ZIP in its finally.
func (g *Glue) refInstanceTransferExport(peerID string, peer teamapi.PeerContext, body json.RawMessage) (int, any, *webrtc.FileMeta, func()) {
	svc, gateErr := g.instanceBinaryGate(peerID, peer, teamapi.InstanceTransferCapability)
	if gateErr != nil {
		status, out := bridgeBinaryErrorResult(gateErr)
		return status, out, nil, nil
	}
	agentIDs, includeFiles, includeSettings, parseErr := instanceBinaryExportInput(body)
	if parseErr != nil {
		status, out := bridgeBinaryErrorResult(parseErr)
		return status, out, nil, nil
	}
	owner := instanceBinaryOwner(peer)
	ctx := context.Background()
	if g.ctx != nil {
		ctx = g.ctx
	}
	begin, err := svc.BeginExport(ctx, owner, agentIDs, includeFiles, includeSettings)
	if err != nil {
		status, out := bridgeBinaryErrorResult(err)
		return status, out, nil, nil
	}
	defer svc.FinishExport(owner, begin.ExportID)
	var bundle bytes.Buffer
	parts := teamapi.InstanceTransferPartCount(begin.Size, begin.ChunkBytes)
	for index := int64(0); index < parts; index++ {
		part, partErr := svc.ExportPart(owner, begin.ExportID, index)
		if partErr != nil {
			status, out := bridgeBinaryErrorResult(partErr)
			return status, out, nil, nil
		}
		bundle.Write(part)
	}
	return g.bridgeBinaryFileResult(peerID, peer, "openbot-transfer.zip", "application/zip", bundle.Bytes())
}

// refInstanceTransferStage serves POST /v1/instance-transfer/
// stage: the staged bundle bytes (100 MiB cap, Bun stage route)
// go to StageBundle and the preview rides the JSON body.
func (g *Glue) refInstanceTransferStage(peerID string, peer teamapi.PeerContext, bodyTransferID string) (int, any, *webrtc.FileMeta, func()) {
	svc, gateErr := g.instanceBinaryGate(peerID, peer, teamapi.InstanceTransferCapability)
	if gateErr != nil {
		status, out := bridgeBinaryErrorResult(gateErr)
		return status, out, nil, nil
	}
	tooLarge := &teamapi.Error{Code: "invalid_request", Message: instanceBinaryRemoteTooLarge, Status: 413}
	data, readErr := g.instanceBinaryStagedBody(bodyTransferID, instanceBinaryStageMaxBytes, instanceBinaryNotFile(), tooLarge)
	if readErr != nil {
		status, out := bridgeBinaryErrorResult(readErr)
		return status, out, nil, nil
	}
	preview, err := svc.StageBundle(instanceBinaryOwner(peer), data)
	if err != nil {
		status, out := bridgeBinaryErrorResult(err)
		return status, out, nil, nil
	}
	return 200, preview, nil, nil
}

// instanceBinaryQueryIndex mirrors Bun queryIndex: 1 to 4 ASCII
// digits, else the route's 400 "index is required.".
func instanceBinaryQueryIndex(query url.Values) (int64, *teamapi.Error) {
	value := query.Get("index")
	if len(value) == 0 || len(value) > 4 {
		return 0, instanceBinaryInvalid("index is required.")
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, instanceBinaryInvalid("index is required.")
		}
	}
	index, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, instanceBinaryInvalid("index is required.")
	}
	return index, nil
}

// instanceBinaryQuerySHA256 mirrors Bun querySha256: exactly 64
// lowercase hex characters, else "sha256 is required.".
func instanceBinaryQuerySHA256(query url.Values) (string, *teamapi.Error) {
	value := query.Get("sha256")
	if len(value) != 64 {
		return "", instanceBinaryInvalid("sha256 is required.")
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", instanceBinaryInvalid("sha256 is required.")
		}
	}
	return value, nil
}

// refInstanceTransferUploadChunk serves POST
// /v1/instance-transfer-chunks/upload/chunk?uploadId=&index=
// &sha256=: query validation in Bun order (uploadId, index,
// sha256), the staged part bytes capped at one chunk, then
// WriteUploadPart (which verifies length and part hash) and
// {receivedBytes} as the JSON body.
func (g *Glue) refInstanceTransferUploadChunk(peerID string, peer teamapi.PeerContext, query url.Values, bodyTransferID string) (int, any, *webrtc.FileMeta, func()) {
	svc, gateErr := g.instanceBinaryGate(peerID, peer, teamapi.InstanceTransferChunksCapability)
	if gateErr != nil {
		status, out := bridgeBinaryErrorResult(gateErr)
		return status, out, nil, nil
	}
	uploadID := query.Get("uploadId")
	if uploadID == "" || utf16Len(uploadID) > instanceBinaryMaxIdentifierUTF16 {
		status, out := bridgeBinaryErrorResult(instanceBinaryInvalid("uploadId is required."))
		return status, out, nil, nil
	}
	index, indexErr := instanceBinaryQueryIndex(query)
	if indexErr != nil {
		status, out := bridgeBinaryErrorResult(indexErr)
		return status, out, nil, nil
	}
	sha, shaErr := instanceBinaryQuerySHA256(query)
	if shaErr != nil {
		status, out := bridgeBinaryErrorResult(shaErr)
		return status, out, nil, nil
	}
	tooLarge := &teamapi.Error{Code: "invalid_request", Message: instanceBinaryPartInvalidText, Status: 413}
	data, readErr := g.instanceBinaryStagedBody(bodyTransferID, teamapi.InstanceTransferChunkBytes, instanceBinaryPartInvalid(), tooLarge)
	if readErr != nil {
		status, out := bridgeBinaryErrorResult(readErr)
		return status, out, nil, nil
	}
	received, err := svc.WriteUploadPart(instanceBinaryOwner(peer), uploadID, index, data, sha)
	if err != nil {
		status, out := bridgeBinaryErrorResult(err)
		return status, out, nil, nil
	}
	return 200, map[string]any{"receivedBytes": received}, nil, nil
}

// refInstanceTransferExportChunk serves POST
// /v1/instance-transfer-chunks/export/chunk ({exportId, index}):
// one producer part as a file result named
// openbot-transfer-{index}.part (Bun sendFile parity). A missing
// or non-integer index rides to the producer as -1, which answers
// the Bun part-invalid text exactly like an out-of-range index.
func (g *Glue) refInstanceTransferExportChunk(peerID string, peer teamapi.PeerContext, body json.RawMessage) (int, any, *webrtc.FileMeta, func()) {
	svc, gateErr := g.instanceBinaryGate(peerID, peer, teamapi.InstanceTransferChunksCapability)
	if gateErr != nil {
		status, out := bridgeBinaryErrorResult(gateErr)
		return status, out, nil, nil
	}
	exportID, fieldErr := instanceBinaryStringField(body, "exportId")
	if fieldErr != nil {
		status, out := bridgeBinaryErrorResult(fieldErr)
		return status, out, nil, nil
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(body, &raw)
	index := int64(-1)
	if value, present := raw["index"]; present {
		var number float64
		if err := json.Unmarshal(value, &number); err == nil && number == float64(int64(number)) {
			index = int64(number)
		}
	}
	part, err := svc.ExportPart(instanceBinaryOwner(peer), exportID, index)
	if err != nil {
		status, out := bridgeBinaryErrorResult(err)
		return status, out, nil, nil
	}
	name := "openbot-transfer-" + strconv.FormatInt(index, 10) + ".part"
	return g.bridgeBinaryFileResult(peerID, peer, name, "application/octet-stream", part)
}
