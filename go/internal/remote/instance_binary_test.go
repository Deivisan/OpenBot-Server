package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// instanceBinaryFakeSvc is the fake InstanceTransferBinaryService:
// canned producer answers plus a record of every call. The real
// producer is exercised end to end in
// TestInstanceBinaryRealServiceRoundTrip; this fake pins the wire
// shapes, gates and error passthrough.
type instanceBinaryFakeSvc struct {
	mu sync.Mutex

	beginResult teamapi.InstanceTransferExportBeginResult
	beginErr    error
	beginCalls  int
	beginOwner  string
	beginIDs    []string

	parts     map[int64][]byte
	partErrs  map[int64]error
	partCalls []int64
	partOwner string

	finished []string

	stagePreview teamapi.InstanceTransferPreview
	stageErr     error
	stageCalls   int
	stageOwner   string
	stagedData   []byte

	writeReceived int64
	writeErr      error
	writeCalls    int
	writeOwner    string
	writeUploadID string
	writeIndex    int64
	writeData     []byte
	writeSHA      string
}

func (f *instanceBinaryFakeSvc) BeginExport(_ context.Context, owner string, agentIDs []string, _, _ bool) (teamapi.InstanceTransferExportBeginResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beginCalls++
	f.beginOwner = owner
	f.beginIDs = append([]string(nil), agentIDs...)
	return f.beginResult, f.beginErr
}

func (f *instanceBinaryFakeSvc) ExportPart(owner, _ string, index int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.partOwner = owner
	f.partCalls = append(f.partCalls, index)
	if err, ok := f.partErrs[index]; ok {
		return nil, err
	}
	part, ok := f.parts[index]
	if !ok {
		return nil, &teamapi.Error{Code: "invalid_request", Message: "Part of the transfer file did not arrive correctly. Try again.", Status: 400}
	}
	return part, nil
}

func (f *instanceBinaryFakeSvc) FinishExport(_, exportID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finished = append(f.finished, exportID)
}

func (f *instanceBinaryFakeSvc) WriteUploadPart(owner, uploadID string, index int64, data []byte, sha string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeCalls++
	f.writeOwner = owner
	f.writeUploadID = uploadID
	f.writeIndex = index
	f.writeData = append([]byte(nil), data...)
	f.writeSHA = sha
	return f.writeReceived, f.writeErr
}

func (f *instanceBinaryFakeSvc) StageBundle(owner string, data []byte) (teamapi.InstanceTransferPreview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stageCalls++
	f.stageOwner = owner
	f.stagedData = append([]byte(nil), data...)
	return f.stagePreview, f.stageErr
}

func instanceBinaryPeer(role string, caps ...string) teamapi.PeerContext {
	return teamapi.PeerContext{
		SessionID: "session-1", MemberID: "member-1", Role: role, Capabilities: caps,
	}
}

func instanceBinaryAdminV1() teamapi.PeerContext {
	return instanceBinaryPeer(teamapi.RoleAdmin, teamapi.InstanceTransferCapability)
}

func instanceBinaryAdminChunks() teamapi.PeerContext {
	return instanceBinaryPeer(teamapi.RoleAdmin, teamapi.InstanceTransferChunksCapability)
}

func instanceBinaryErrParts(t *testing.T, body any) (string, string) {
	t.Helper()
	obj, _ := body.(map[string]any)
	inner, _ := obj["error"].(map[string]any)
	code, _ := inner["code"].(string)
	msg, _ := inner["message"].(string)
	return code, msg
}

func instanceBinarySHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// instanceBinaryStageUpload drives one real files-channel upload
// (file-open + chunk + file-complete) so the handlers consume it
// through files.Store.TakeStaged exactly like a phone upload.
func instanceBinaryStageUpload(t *testing.T, g *Glue, transferID string, data []byte) {
	t.Helper()
	replies := g.files.Control(map[string]any{
		"type": "file-open", "transferId": transferID, "name": "openbot-transfer.zip",
		"mimeType": "application/octet-stream", "size": float64(len(data)),
		"sha256": instanceBinarySHA256(data),
	})
	if len(replies) == 0 || replies[0]["type"] != "file-ack" {
		t.Fatalf("file-open replies = %v, want ack", replies)
	}
	if len(data) > 0 {
		if replies := g.files.Chunk(webrtc.EncodeFileChunk(transferID, 0, data)); len(replies) != 0 {
			t.Fatalf("file chunk replies = %v, want none", replies)
		}
	}
	if replies := g.files.Control(map[string]any{"type": "file-complete", "transferId": transferID}); len(replies) != 0 {
		t.Fatalf("file-complete replies = %v, want none", replies)
	}
}

func TestInstanceBinaryExportStreamedAndInline(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	bundle := []byte("0123456789")
	fake := &instanceBinaryFakeSvc{
		beginResult: teamapi.InstanceTransferExportBeginResult{
			ExportID: "exp-1", Size: int64(len(bundle)), ChunkBytes: 4,
			SHA256: instanceBinarySHA256(bundle),
		},
		parts: map[int64][]byte{0: bundle[0:4], 1: bundle[4:8], 2: bundle[8:10]},
	}
	g.SetInstanceBinary(fake)
	body := json.RawMessage(`{"agentIds":["a1"],"includeFiles":true,"includeSettings":false}`)

	before := len(br.sentBytes(webrtc.ChannelFiles))
	beforeFrames := len(br.sentFrames(webrtc.ChannelFiles))
	status, out, meta, after := g.refInstanceTransferExport("peer-1", instanceBinaryAdminV1(), body)
	if status != 200 || out != nil || meta == nil || after == nil {
		t.Fatalf("export streamed = %d, %v, %+v, after %v", status, out, meta, after != nil)
	}
	if meta.Name != "openbot-transfer.zip" || meta.MimeType != "application/zip" || meta.Size != int64(len(bundle)) {
		t.Fatalf("export meta = %+v", meta)
	}
	after()
	got, _ := bridgeBinaryCollect(t, br, before, beforeFrames)
	if string(got) != string(bundle) {
		t.Fatalf("streamed export = %q, want %q", got, bundle)
	}
	fake.mu.Lock()
	if fake.beginCalls != 1 || fake.beginOwner != "member-1" || len(fake.beginIDs) != 1 ||
		len(fake.partCalls) != 3 || len(fake.finished) != 1 || fake.finished[0] != "exp-1" {
		t.Fatalf("fake calls: begin=%d owner=%q ids=%v parts=%v finished=%v",
			fake.beginCalls, fake.beginOwner, fake.beginIDs, fake.partCalls, fake.finished)
	}
	fake.mu.Unlock()

	// Inline claim: the whole bundle rides result.file.
	status, _, meta, after = g.refInstanceTransferExport("peer-1",
		instanceBinaryPeer(teamapi.RoleAdmin, teamapi.InstanceTransferCapability, teamapi.InlineFileBodiesCapability), body)
	if status != 200 || meta == nil || !meta.IsInline() || after != nil {
		t.Fatalf("export inline = %d, %+v, after %v", status, meta, after != nil)
	}
	if data, err := meta.InlineBytes(); err != nil || string(data) != string(bundle) {
		t.Fatalf("inline export = %q, %v", data, err)
	}
}

func TestInstanceBinaryExportErrors(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	fake := &instanceBinaryFakeSvc{
		beginResult: teamapi.InstanceTransferExportBeginResult{
			ExportID: "exp-1", Size: 10, ChunkBytes: 5, SHA256: strings.Repeat("a", 64),
		},
		parts: map[int64][]byte{0: []byte("01234")},
		partErrs: map[int64]error{
			1: &teamapi.Error{Code: "invalid_request", Message: "Part of the transfer file did not arrive correctly. Try again.", Status: 400},
		},
	}
	g.SetInstanceBinary(fake)
	admin := instanceBinaryAdminV1()
	body := json.RawMessage(`{"agentIds":["a1"],"includeFiles":true,"includeSettings":false}`)

	// A failing part aborts the assembly (producer error
	// passthrough) and the pending export is still finished.
	status, out, meta, _ := g.refInstanceTransferExport("peer-1", admin, body)
	if status != 400 || meta != nil {
		t.Fatalf("export failing part = %d, %+v", status, meta)
	}
	if code, msg := instanceBinaryErrParts(t, out); code != "invalid_request" ||
		msg != "Part of the transfer file did not arrive correctly. Try again." {
		t.Fatalf("export failing part error = %q/%q", code, msg)
	}
	fake.mu.Lock()
	finished := len(fake.finished)
	fake.mu.Unlock()
	if finished != 1 {
		t.Fatalf("finished exports = %d, want cleanup even on part failure", finished)
	}

	// Body validation, Bun route texts.
	cases := []struct {
		name string
		body string
		want string
	}{
		{"not json", `nope`, "A valid JSON object is required."},
		{"empty body", ``, "A valid JSON object is required."},
		{"missing ids", `{"includeFiles":true,"includeSettings":false}`, "Invalid agent selection."},
		{"empty ids", `{"agentIds":[],"includeFiles":true,"includeSettings":false}`, "Invalid agent selection."},
		{"duplicate ids", `{"agentIds":["a1","a1"],"includeFiles":true,"includeSettings":false}`, "Invalid agent selection."},
		{"bad flag", `{"agentIds":["a1"],"includeFiles":"yes","includeSettings":false}`, "Invalid export request."},
		{"unknown key", `{"agentIds":["a1"],"includeFiles":true,"includeSettings":false,"bogus":1}`, "Invalid export request."},
	}
	for _, tc := range cases {
		status, out, meta, _ := g.refInstanceTransferExport("peer-1", admin, json.RawMessage(tc.body))
		if status != 400 || meta != nil {
			t.Errorf("%s: status %d, want 400", tc.name, status)
			continue
		}
		if _, msg := instanceBinaryErrParts(t, out); msg != tc.want {
			t.Errorf("%s: message %q, want %q", tc.name, msg, tc.want)
		}
	}
}

func TestInstanceBinaryStage(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	preview := teamapi.InstanceTransferPreview{
		Token: "tok-1", AppVersion: "test",
		Agents:   []teamapi.InstanceTransferPreviewAgent{{Key: "a1", Name: "Ada"}},
		Warnings: []string{},
	}
	fake := &instanceBinaryFakeSvc{stagePreview: preview}
	g.SetInstanceBinary(fake)
	bundle := []byte("synthetic-bundle-bytes")
	instanceBinaryStageUpload(t, g, "instage1", bundle)

	status, out, meta, after := g.refInstanceTransferStage("peer-1", instanceBinaryAdminV1(), "instage1")
	if status != 200 || meta != nil || after != nil {
		t.Fatalf("stage = %d, %+v, after %v", status, meta, after != nil)
	}
	got, ok := out.(teamapi.InstanceTransferPreview)
	if !ok || got.Token != "tok-1" || len(got.Agents) != 1 || got.Agents[0].Key != "a1" {
		t.Fatalf("stage preview = %+v", out)
	}
	fake.mu.Lock()
	if fake.stageCalls != 1 || fake.stageOwner != "member-1" || string(fake.stagedData) != string(bundle) {
		t.Fatalf("stage calls=%d owner=%q data=%q", fake.stageCalls, fake.stageOwner, fake.stagedData)
	}
	fake.mu.Unlock()

	// Missing staged body: transferNotFile, producer not called.
	fake.mu.Lock()
	before := fake.stageCalls
	fake.mu.Unlock()
	status, out, meta, _ = g.refInstanceTransferStage("peer-1", instanceBinaryAdminV1(), "no-such-transfer")
	if status != 400 || meta != nil {
		t.Fatalf("stage missing = %d, %+v", status, meta)
	}
	if _, msg := instanceBinaryErrParts(t, out); msg != "This file is not an OpenBot transfer file." {
		t.Fatalf("stage missing message = %q", msg)
	}
	fake.mu.Lock()
	calls := fake.stageCalls
	fake.mu.Unlock()
	if calls != before {
		t.Fatalf("stage missing called the producer (%d -> %d)", before, calls)
	}

	// Producer refusal passes through untouched.
	fake.mu.Lock()
	fake.stageErr = &teamapi.Error{Code: "invalid_request", Message: "This file is not an OpenBot transfer file.", Status: 400}
	fake.mu.Unlock()
	instanceBinaryStageUpload(t, g, "instage2", []byte("garbage"))
	status, out, _, _ = g.refInstanceTransferStage("peer-1", instanceBinaryAdminV1(), "instage2")
	if status != 400 {
		t.Fatalf("stage producer error = %d, want 400", status)
	}
	if _, msg := instanceBinaryErrParts(t, out); msg != "This file is not an OpenBot transfer file." {
		t.Fatalf("stage producer message = %q", msg)
	}
}

func TestInstanceBinaryUploadChunk(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	fake := &instanceBinaryFakeSvc{writeReceived: 40}
	g.SetInstanceBinary(fake)
	part := []byte("0123456789")
	sha := instanceBinarySHA256(part)
	instanceBinaryStageUpload(t, g, "inpart1", part)
	query := url.Values{"uploadId": {"up-1"}, "index": {"2"}, "sha256": {sha}}

	status, out, meta, _ := g.refInstanceTransferUploadChunk("peer-1", instanceBinaryAdminChunks(), query, "inpart1")
	if status != 200 || meta != nil {
		t.Fatalf("upload chunk = %d, %v, %+v", status, out, meta)
	}
	body, _ := out.(map[string]any)
	if body["receivedBytes"] != int64(40) {
		t.Fatalf("upload chunk body = %v, want receivedBytes 40", out)
	}
	fake.mu.Lock()
	if fake.writeCalls != 1 || fake.writeOwner != "member-1" || fake.writeUploadID != "up-1" ||
		fake.writeIndex != 2 || string(fake.writeData) != string(part) || fake.writeSHA != sha {
		t.Fatalf("write call = owner %q upload %q index %d data %q sha %q",
			fake.writeOwner, fake.writeUploadID, fake.writeIndex, fake.writeData, fake.writeSHA)
	}
	fake.mu.Unlock()

	// Query validation in Bun order, with the Bun texts.
	cases := []struct {
		name  string
		query url.Values
		want  string
	}{
		{"missing uploadId", url.Values{"index": {"0"}, "sha256": {sha}}, "uploadId is required."},
		{"long uploadId", url.Values{"uploadId": {strings.Repeat("u", 129)}, "index": {"0"}, "sha256": {sha}}, "uploadId is required."},
		{"missing index", url.Values{"uploadId": {"up-1"}, "sha256": {sha}}, "index is required."},
		{"alpha index", url.Values{"uploadId": {"up-1"}, "index": {"x"}, "sha256": {sha}}, "index is required."},
		{"wide index", url.Values{"uploadId": {"up-1"}, "index": {"12345"}, "sha256": {sha}}, "index is required."},
		{"negative index", url.Values{"uploadId": {"up-1"}, "index": {"-1"}, "sha256": {sha}}, "index is required."},
		{"short sha", url.Values{"uploadId": {"up-1"}, "index": {"0"}, "sha256": {"abcd"}}, "sha256 is required."},
		{"upper sha", url.Values{"uploadId": {"up-1"}, "index": {"0"}, "sha256": {strings.ToUpper(sha)}}, "sha256 is required."},
	}
	for _, tc := range cases {
		status, out, meta, _ := g.refInstanceTransferUploadChunk("peer-1", instanceBinaryAdminChunks(), tc.query, "inpart1")
		if status != 400 || meta != nil {
			t.Errorf("%s: status %d, want 400", tc.name, status)
			continue
		}
		if _, msg := instanceBinaryErrParts(t, out); msg != tc.want {
			t.Errorf("%s: message %q, want %q", tc.name, msg, tc.want)
		}
	}

	// Missing staged part: part-invalid, producer not called.
	fake.mu.Lock()
	before := fake.writeCalls
	fake.mu.Unlock()
	status, out, _, _ = g.refInstanceTransferUploadChunk("peer-1", instanceBinaryAdminChunks(), query, "no-such-transfer")
	if status != 400 {
		t.Fatalf("upload chunk missing part = %d, want 400", status)
	}
	if _, msg := instanceBinaryErrParts(t, out); msg != "Part of the transfer file did not arrive correctly. Try again." {
		t.Fatalf("upload chunk missing message = %q", msg)
	}
	fake.mu.Lock()
	calls := fake.writeCalls
	fake.mu.Unlock()
	if calls != before {
		t.Fatalf("missing part called the producer (%d -> %d)", before, calls)
	}
}

func TestInstanceBinaryExportChunk(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	part := []byte("PART-BYTES")
	fake := &instanceBinaryFakeSvc{parts: map[int64][]byte{2: part}}
	g.SetInstanceBinary(fake)

	before := len(br.sentBytes(webrtc.ChannelFiles))
	beforeFrames := len(br.sentFrames(webrtc.ChannelFiles))
	status, out, meta, after := g.refInstanceTransferExportChunk("peer-1", instanceBinaryAdminChunks(),
		json.RawMessage(`{"exportId":"exp-1","index":2}`))
	if status != 200 || out != nil || meta == nil || after == nil {
		t.Fatalf("export chunk = %d, %v, %+v", status, out, meta)
	}
	if meta.Name != "openbot-transfer-2.part" || meta.MimeType != "application/octet-stream" || meta.Size != int64(len(part)) {
		t.Fatalf("export chunk meta = %+v", meta)
	}
	after()
	got, _ := bridgeBinaryCollect(t, br, before, beforeFrames)
	if string(got) != string(part) {
		t.Fatalf("export chunk bytes = %q, want %q", got, part)
	}

	// Missing exportId / over-long exportId: stringField texts.
	status, out, _, _ = g.refInstanceTransferExportChunk("peer-1", instanceBinaryAdminChunks(), json.RawMessage(`{"index":0}`))
	if status != 400 {
		t.Fatalf("export chunk no id = %d, want 400", status)
	}
	if _, msg := instanceBinaryErrParts(t, out); msg != "exportId is required." {
		t.Fatalf("export chunk no id message = %q", msg)
	}
	long := `{"exportId":"` + strings.Repeat("e", 129) + `","index":0}`
	status, out, _, _ = g.refInstanceTransferExportChunk("peer-1", instanceBinaryAdminChunks(), json.RawMessage(long))
	if status != 400 {
		t.Fatalf("export chunk long id = %d, want 400", status)
	}
	if _, msg := instanceBinaryErrParts(t, out); msg != "exportId is too long." {
		t.Fatalf("export chunk long id message = %q", msg)
	}

	// Missing index rides to the producer as -1 (part-invalid).
	status, out, _, _ = g.refInstanceTransferExportChunk("peer-1", instanceBinaryAdminChunks(), json.RawMessage(`{"exportId":"exp-1"}`))
	if status != 400 {
		t.Fatalf("export chunk no index = %d, want 400", status)
	}
	if _, msg := instanceBinaryErrParts(t, out); msg != "Part of the transfer file did not arrive correctly. Try again." {
		t.Fatalf("export chunk no index message = %q", msg)
	}
	fake.mu.Lock()
	last := fake.partCalls[len(fake.partCalls)-1]
	fake.mu.Unlock()
	if last != -1 {
		t.Fatalf("missing index reached producer as %d, want -1", last)
	}
}

func TestInstanceBinaryGates(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	fake := &instanceBinaryFakeSvc{}
	g.SetInstanceBinary(fake)

	// Unauthenticated peer: refused before anything else.
	status, out, meta, _ := g.refInstanceTransferStage("peer-ghost", instanceBinaryAdminV1(), "instage1")
	if status != 401 || meta != nil || bridgeBinaryErrorCode(t, out) != "unauthenticated" {
		t.Fatalf("unauthenticated stage = %d, %v", status, out)
	}
	// Capability not claimed on this request: Bun unsupported 400.
	status, out, _, _ = g.refInstanceTransferStage("peer-1",
		instanceBinaryPeer(teamapi.RoleAdmin, teamapi.InstanceTransferChunksCapability), "instage1")
	if status != 400 {
		t.Fatalf("unclaimed stage = %d, want 400", status)
	}
	if code, msg := instanceBinaryErrParts(t, out); code != "unsupported" ||
		msg != "Transferring agents is not supported by this connection." {
		t.Fatalf("unclaimed stage error = %q/%q", code, msg)
	}
	// Claimed but plain member: admin gate 403.
	status, out, _, _ = g.refInstanceTransferStage("peer-1",
		instanceBinaryPeer(teamapi.RoleMember, teamapi.InstanceTransferCapability), "instage1")
	if status != 403 || bridgeBinaryErrorCode(t, out) != "admin_required" {
		t.Fatalf("member stage = %d, %v", status, out)
	}
	// Owner role administers too (no claim still refuses first:
	// claim precedes admin in Bun order).
	status, _, _, _ = g.refInstanceTransferStage("peer-1",
		instanceBinaryPeer(teamapi.RoleOwner), "instage1")
	if status != 400 {
		t.Fatalf("owner unclaimed stage = %d, want claim refusal 400", status)
	}
	fake.mu.Lock()
	calls := fake.stageCalls
	fake.mu.Unlock()
	if calls != 0 {
		t.Fatalf("gate failures reached the producer %d times", calls)
	}

	// Per-route capability: the v1 claim does not open a chunk route.
	part := []byte("x")
	instanceBinaryStageUpload(t, g, "ingate1", part)
	query := url.Values{"uploadId": {"up-1"}, "index": {"0"}, "sha256": {instanceBinarySHA256(part)}}
	status, out, _, _ = g.refInstanceTransferUploadChunk("peer-1", instanceBinaryAdminV1(), query, "ingate1")
	if status != 400 || bridgeBinaryErrorCode(t, out) != "unsupported" {
		t.Fatalf("v1 claim on chunk route = %d, %v", status, out)
	}

	// No service wired: the same Bun unsupported refusal.
	bare, _ := bridgeBinaryTestGlue(t)
	bare.SetInstanceBinary(nil)
	status, out, _, _ = bare.refInstanceTransferStage("peer-1", instanceBinaryAdminV1(), "instage1")
	if status != 400 || bridgeBinaryErrorCode(t, out) != "unsupported" {
		t.Fatalf("unwired stage = %d, %v", status, out)
	}
	// A nil glue setter/handler path stays safe.
	(&Glue{}).SetInstanceBinary(fake)
}

// instanceBinaryStore is a one-agent teamapi.Store fake for the
// real-producer round trip (the coordinator's shared-instance
// wiring is exercised against the real service here). Only
// ListAgents is implemented; the embedded nil interface answers
// the rest and the producer never calls them.
type instanceBinaryStore struct{ teamapi.Store }

func (instanceBinaryStore) ListAgents(context.Context) ([]json.RawMessage, error) {
	return []json.RawMessage{
		json.RawMessage(`{"id":"a1","name":"Ada","title":"Helper","avatarSeed":"seed-1","avatarHue":42,"skills":["s1"],"routines":[],"memories":[]}`),
	}, nil
}

// TestInstanceBinaryRealServiceRoundTrip runs the REF handlers
// over the REAL teamapi.InstanceTransferService in temp dirs
// only: export a synthetic userData tree, stage the exported
// bytes back, and push one chunked upload through the real
// hashing chain — no real userData is ever touched.
func TestInstanceBinaryRealServiceRoundTrip(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello transfer"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := teamapi.NewInstanceTransferService(teamapi.InstanceTransferDeps{
		Store: instanceBinaryStore{}, UserData: root, AppVersion: "test", TempDir: t.TempDir(),
	})
	g.SetInstanceBinary(svc)

	// Export (v1): streamed bytes decode as a snapshot manifest
	// naming a1 and hashing a.txt.
	before := len(br.sentBytes(webrtc.ChannelFiles))
	beforeFrames := len(br.sentFrames(webrtc.ChannelFiles))
	status, out, meta, after := g.refInstanceTransferExport("peer-1", instanceBinaryAdminV1(),
		json.RawMessage(`{"agentIds":["a1"],"includeFiles":true,"includeSettings":false}`))
	if status != 200 || out != nil || meta == nil || after == nil {
		t.Fatalf("real export = %d, %v, %+v", status, out, meta)
	}
	after()
	bundle, _ := bridgeBinaryCollect(t, br, before, beforeFrames)
	manifest, err := teamapi.DecodeInstanceTransferManifest(bundle)
	if err != nil {
		t.Fatalf("exported bytes are not a manifest: %v", err)
	}
	if len(manifest.Agents) != 1 || manifest.Agents[0].ID != "a1" {
		t.Fatalf("manifest agents = %+v", manifest.Agents)
	}
	foundA := false
	for _, f := range manifest.Files {
		if f.Path == "a.txt" && f.SHA256 == instanceBinarySHA256([]byte("hello transfer")) {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("a.txt entry missing from manifest files %+v", manifest.Files)
	}

	// Stage the exported bytes back through the files store.
	instanceBinaryStageUpload(t, g, "inrealstage", bundle)
	status, out, _, _ = g.refInstanceTransferStage("peer-1", instanceBinaryAdminV1(), "inrealstage")
	if status != 200 {
		t.Fatalf("real stage = %d, %v", status, out)
	}
	preview, ok := out.(teamapi.InstanceTransferPreview)
	if !ok || preview.Token == "" || len(preview.Agents) != 1 || preview.Agents[0].Key != "a1" {
		t.Fatalf("real stage preview = %+v", out)
	}

	// Chunked upload of the same bundle over the real producer:
	// a foreign owner is refused parts-closed, then the owner
	// writes the single part and finishes into a preview.
	wholeSHA := instanceBinarySHA256(bundle)
	upload, err := svc.BeginUpload("member-1", int64(len(bundle)), wholeSHA)
	if err != nil {
		t.Fatalf("BeginUpload: %v", err)
	}
	instanceBinaryStageUpload(t, g, "inrealpart", bundle)
	query := url.Values{"uploadId": {upload.UploadID}, "index": {"0"}, "sha256": {wholeSHA}}

	foreign := instanceBinaryPeer(teamapi.RoleAdmin, teamapi.InstanceTransferChunksCapability)
	foreign.MemberID = "intruder"
	status, out, _, _ = g.refInstanceTransferUploadChunk("peer-1", foreign, query, "inrealpart")
	if status != 400 {
		t.Fatalf("foreign chunk = %d, %v, want parts-closed 400", status, out)
	}
	if _, msg := instanceBinaryErrParts(t, out); msg != "The transfer with the server stopped. Try again." {
		t.Fatalf("foreign chunk message = %q", msg)
	}
	// The foreign attempt consumed the staged file; re-stage for
	// the owner attempt (a phone would re-send the part too).
	instanceBinaryStageUpload(t, g, "inrealpart2", bundle)
	status, out, _, _ = g.refInstanceTransferUploadChunk("peer-1", instanceBinaryAdminChunks(), query, "inrealpart2")
	if status != 200 {
		t.Fatalf("owner chunk = %d, %v", status, out)
	}
	if body, _ := out.(map[string]any); body["receivedBytes"] != int64(len(bundle)) {
		t.Fatalf("owner chunk body = %v, want receivedBytes %d", out, len(bundle))
	}
	finished, err := svc.FinishUpload("member-1", upload.UploadID)
	if err != nil || finished.Token == "" || len(finished.Agents) != 1 {
		t.Fatalf("FinishUpload = %+v, %v", finished, err)
	}

	// Export/chunk over a fresh real export: part 0 is the whole
	// bundle (one 8 MiB chunk) and decodes as a manifest.
	begin, err := svc.BeginExport(context.Background(), "member-1", []string{"a1"}, true, false)
	if err != nil {
		t.Fatalf("BeginExport: %v", err)
	}
	defer svc.FinishExport("member-1", begin.ExportID)
	before = len(br.sentBytes(webrtc.ChannelFiles))
	beforeFrames = len(br.sentFrames(webrtc.ChannelFiles))
	status, out, meta, after = g.refInstanceTransferExportChunk("peer-1", instanceBinaryAdminChunks(),
		json.RawMessage(`{"exportId":"`+begin.ExportID+`","index":0}`))
	if status != 200 || out != nil || meta == nil || after == nil {
		t.Fatalf("real export chunk = %d, %v, %+v", status, out, meta)
	}
	after()
	partBytes, _ := bridgeBinaryCollect(t, br, before, beforeFrames)
	if _, err := teamapi.DecodeInstanceTransferManifest(partBytes); err != nil {
		t.Fatalf("export chunk part is not a manifest: %v", err)
	}
}

// TestInstanceBinaryIdentifierUTF16Limit pins the 128 identifier
// bound to UTF-16 units (the AdminDecoder identifier in
// admin-wire.ts and INPUT_LIMITS.identifier both use JS `.length`):
// 64 astral runes (128 units, 256 bytes) pass, 65 fail.
func TestInstanceBinaryIdentifierUTF16Limit(t *testing.T) {
	emoji := "\U0001F600"
	listBody := func(id string) json.RawMessage {
		return json.RawMessage(`["` + id + `"]`)
	}
	if _, err := instanceBinaryIDList(listBody(strings.Repeat(emoji, 64))); err != nil {
		t.Errorf("instanceBinaryIDList at limit: %v", err)
	}
	if _, err := instanceBinaryIDList(listBody(strings.Repeat(emoji, 65))); err == nil {
		t.Error("instanceBinaryIDList over limit: want error")
	}
	fieldBody := func(id string) json.RawMessage {
		return json.RawMessage(`{"token":"` + id + `"}`)
	}
	if _, err := instanceBinaryStringField(fieldBody(strings.Repeat(emoji, 64)), "token"); err != nil {
		t.Errorf("instanceBinaryStringField at limit: %v", err)
	}
	if _, err := instanceBinaryStringField(fieldBody(strings.Repeat(emoji, 65)), "token"); err == nil {
		t.Error("instanceBinaryStringField over limit: want error")
	}
}
