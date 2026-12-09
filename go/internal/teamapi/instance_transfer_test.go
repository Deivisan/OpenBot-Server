package teamapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// instanceTransferFixture builds a hermetic userData tree in a
// temp dir (never the real /var/lib/openbot): two regular files, a
// secret key file and a WAL sidecar (both excluded), a symlink
// (excluded) and a real closed SQLite database.
func instanceTransferFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	write("a.txt", "hello transfer")
	write("sub/b.bin", "sub-bytes")
	write(store.KeyFileName, "secret-key-bytes")
	if err := os.Symlink(filepath.Join(root, "a.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	db, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open fixture: %v", err)
	}
	ctx := context.Background()
	if _, err := db.Exec(ctx, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatalf("fixture create: %v", err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO t (v) VALUES ('x')"); err != nil {
		t.Fatalf("fixture insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("fixture close: %v", err)
	}
	// Written after close so SQLite recovery cannot remove it.
	write("openbot.db-wal", "wal-bytes")
	return root
}

func instanceTransferTestStore() *fakeStore {
	st := newFakeStore()
	st.addAgent("a1", `{"id":"a1","name":"Ada","title":"Helper","avatarSeed":"seed-1","avatarHue":42,"skills":["s1"],"routines":[],"memories":[{"text":"m"}]}`)
	return st
}

func instanceTransferErrorBody(t *testing.T, result Result) map[string]any {
	t.Helper()
	body := storageBodyMap(t, result)
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error body = %v, want error object", body)
	}
	return errObj
}

func TestInstanceTransferManifestDeterministicAndRedacted(t *testing.T) {
	ctx := context.Background()
	root := instanceTransferFixture(t)
	st := instanceTransferTestStore()
	when := time.Date(2026, 12, 9, 10, 30, 0, 0, time.UTC)
	snap := filepath.Join(t.TempDir(), "snap")

	// Warm-up build: the first snapshot may create the SQLite -shm
	// sidecar, which the excluded list reports honestly; the
	// following builds compare the stabilized tree.
	if _, err := BuildInstanceTransferManifest(ctx, st, root, "1.2.3", when, snap, true, nil); err != nil {
		t.Fatalf("warm-up build: %v", err)
	}
	first, err := BuildInstanceTransferManifest(ctx, st, root, "1.2.3", when, snap, true, nil)
	if err != nil {
		t.Fatalf("build first: %v", err)
	}
	second, err := BuildInstanceTransferManifest(ctx, st, root, "1.2.3", when, snap, true, nil)
	if err != nil {
		t.Fatalf("build second: %v", err)
	}
	firstBytes, err := first.Marshal()
	if err != nil {
		t.Fatalf("marshal first: %v", err)
	}
	secondBytes, err := second.Marshal()
	if err != nil {
		t.Fatalf("marshal second: %v", err)
	}
	if string(firstBytes) != string(secondBytes) {
		t.Fatalf("manifests differ:\n%s\n%s", firstBytes, secondBytes)
	}
	d1, _ := first.Digest()
	d2, _ := second.Digest()
	if d1 != d2 || !validInstanceTransferSHA256(d1) {
		t.Fatalf("digests = %q/%q, want equal sha256 hex", d1, d2)
	}
	if len(first.Agents) != 1 || first.Agents[0].ID != "a1" || first.Agents[0].Name != "Ada" ||
		first.Agents[0].SkillCount != 1 || first.Agents[0].MemoryCount != 1 {
		t.Fatalf("agents = %+v", first.Agents)
	}
	// Sorted files, the db snapshot entry present, secret/WAL/
	// symlink excluded by name and never hashed into Files.
	for i := 1; i < len(first.Files); i++ {
		if first.Files[i-1].Path >= first.Files[i].Path {
			t.Fatalf("files not sorted: %+v", first.Files)
		}
	}
	sum := sha256.Sum256([]byte("hello transfer"))
	wantA := hex.EncodeToString(sum[:])
	found := map[string]InstanceTransferFileEntry{}
	for _, f := range first.Files {
		found[f.Path] = f
	}
	if found["a.txt"].SHA256 != wantA || found["a.txt"].Size != int64(len("hello transfer")) {
		t.Fatalf("a.txt entry = %+v, want sha %s", found["a.txt"], wantA)
	}
	if _, ok := found["openbot.db"]; !ok {
		t.Fatalf("openbot.db entry missing from %+v", first.Files)
	}
	for _, banned := range []string{store.KeyFileName, "openbot.db-wal", "link.txt"} {
		if _, ok := found[banned]; ok {
			t.Fatalf("%s leaked into Files", banned)
		}
		seen := false
		for _, ex := range first.Excluded {
			if ex == banned {
				seen = true
			}
		}
		if !seen {
			t.Fatalf("%s missing from Excluded %v", banned, first.Excluded)
		}
	}
	// The source tree is untouched: no snapshot files inside it.
	if entries, _ := os.ReadDir(root); entries == nil {
		t.Fatal("fixture root unreadable")
	}
	for _, f := range first.Files {
		if strings.HasPrefix(f.Path, "snapshots/") {
			t.Fatalf("snapshot copy leaked into tree: %s", f.Path)
		}
	}
}

func TestInstanceTransferVerifyCatchesTamper(t *testing.T) {
	ctx := context.Background()
	root := instanceTransferFixture(t)
	st := instanceTransferTestStore()
	when := time.Date(2026, 12, 9, 10, 30, 0, 0, time.UTC)

	manifest, err := BuildInstanceTransferManifest(ctx, st, root, "1.2.3", when, filepath.Join(t.TempDir(), "snap"), true, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if err := VerifyInstanceTransferManifest(ctx, root, filepath.Join(t.TempDir(), "snap2"), manifest); err != nil {
		t.Fatalf("verify clean tree: %v", err)
	}
	// Tamper a hashed file: verification must name it.
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("tampered!!"), 0o644); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	err = VerifyInstanceTransferManifest(ctx, root, filepath.Join(t.TempDir(), "snap3"), manifest)
	if err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Fatalf("verify tampered = %v, want a.txt named", err)
	}
	var rpcErr *Error
	if !errors.As(err, &rpcErr) || rpcErr.Status != 400 {
		t.Fatalf("verify tampered error = %T %v, want 400 *Error", err, err)
	}

	// Decode path: traversal in a manifest entry is rejected with
	// the Bun transferNotFile text.
	data, err := manifest.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	evil := strings.Replace(string(data), `"a.txt"`, `"../evil.txt"`, 1)
	if _, err := DecodeInstanceTransferManifest([]byte(evil)); err == nil ||
		!strings.Contains(err.Error(), instanceTransferNotFileText) {
		t.Fatalf("decode traversal = %v, want transferNotFile", err)
	}
	// A newer snapshot version answers the Bun transferNewer text.
	v2 := strings.Replace(string(data), `"version":1`, `"version":2`, 1)
	if _, err := DecodeInstanceTransferManifest([]byte(v2)); err == nil ||
		!strings.Contains(err.Error(), instanceTransferNewerText) {
		t.Fatalf("decode v2 = %v, want transferNewer", err)
	}
}

func TestInstanceTransferSummaryRouteAndGates(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	st := instanceTransferTestStore()
	announced := router.WithInstanceTransfer(InstanceTransferDeps{
		Store: st, UserData: instanceTransferFixture(t), AppVersion: "test", TempDir: t.TempDir(),
	})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none (owner decision pending)", announced)
	}
	for _, name := range []string{InstanceTransferCapability, InstanceTransferChunksCapability, InstanceTransferFullCopyCapability} {
		for _, capName := range router.Capabilities() {
			if capName == name {
				t.Fatalf("%s announced; apply must not be announced", name)
			}
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	ok := router.Dispatch(ctx, "POST", InstanceTransferSummaryRoute, json.RawMessage(`{}`))
	if ok.Status != 200 {
		t.Fatalf("summary status %d body %v, want 200", ok.Status, ok.Body)
	}
	body := storageBodyMap(t, ok)
	agents, okList := body["agents"].([]any)
	if !okList || len(agents) != 1 {
		t.Fatalf("summary agents = %v, want one row", body["agents"])
	}
	row, _ := agents[0].(map[string]any)
	if row["id"] != "a1" || row["name"] != "Ada" || row["avatarHue"] != float64(42) {
		t.Fatalf("summary row = %v", row)
	}

	// Unknown instance: no store wired -> honest 400 unsupported.
	bare := NewRouter(newFakeStore(), "test")
	bare.WithInstanceTransfer(InstanceTransferDeps{UserData: t.TempDir(), TempDir: t.TempDir()})
	noStore := bare.Dispatch(ctx, "POST", InstanceTransferSummaryRoute, json.RawMessage(`{}`))
	if noStore.Status != 400 {
		t.Fatalf("summary without store status %d, want 400", noStore.Status)
	}
	if e := instanceTransferErrorBody(t, noStore); e["message"] != instanceTransferUnsupportedText || e["code"] != "unsupported" {
		t.Fatalf("summary without store error = %v", e)
	}

	// Peer gates mirror Bun order: claim first (400), then admin (403).
	stranger := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember, Capabilities: []string{}}
	if res := router.DispatchPeer(ctx, "POST", InstanceTransferSummaryRoute, stranger, json.RawMessage(`{}`)); res.Status != 400 {
		t.Fatalf("unclaimed summary status %d, want 400", res.Status)
	}
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember, Capabilities: []string{InstanceTransferCapability}}
	if res := router.DispatchPeer(ctx, "POST", InstanceTransferSummaryRoute, member, json.RawMessage(`{}`)); res.Status != 403 {
		t.Fatalf("member summary status %d, want 403", res.Status)
	}
	admin := PeerContext{SessionID: "s1", MemberID: "boss", Role: RoleAdmin, Capabilities: []string{InstanceTransferCapability}}
	if res := router.DispatchPeer(ctx, "POST", InstanceTransferSummaryRoute, admin, json.RawMessage(`{}`)); res.Status != 200 {
		t.Fatalf("admin summary status %d body %v, want 200", res.Status, res.Body)
	}
	if res := router.Dispatch(ctx, "POST", InstanceTransferSummaryRoute, json.RawMessage(`{"x":1}`)); res.Status != 400 {
		t.Fatalf("non-empty summary body status %d, want 400", res.Status)
	}
}

func TestInstanceTransferApplyRefusalAndSeam(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	router.WithInstanceTransfer(InstanceTransferDeps{
		Store: instanceTransferTestStore(), UserData: instanceTransferFixture(t), TempDir: t.TempDir(),
	})
	for _, route := range []string{InstanceTransferApplyRoute, InstanceTransferFullCopyApplyRoute} {
		res := router.Dispatch(ctx, "POST", route, json.RawMessage(`{"token":"tok","keys":["a1"],"includeSettings":false,"timezone":"UTC"}`))
		if res.Status != 400 {
			t.Fatalf("%s status %d body %v, want 400 refusal", route, res.Status, res.Body)
		}
		e := instanceTransferErrorBody(t, res)
		if e["code"] != "unsupported" || e["message"] != instanceTransferUnsupportedText {
			t.Fatalf("%s refusal = %v, want Bun unsupported text", route, e)
		}
	}
	// The apply refusal fires before body validation and for a
	// remote member too (the Bun capability gate precedes admin).
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res := router.DispatchPeer(ctx, "POST", InstanceTransferApplyRoute, member, json.RawMessage(`not json`))
	if res.Status != 400 {
		t.Fatalf("member apply status %d, want 400 refusal before body checks", res.Status)
	}

	// Coordinator seam: a wired handler (owner decision) receives
	// the request; nil is the only state this lane ships.
	seamed := NewRouter(newFakeStore(), "test")
	seamed.WithInstanceTransfer(InstanceTransferDeps{
		Store: instanceTransferTestStore(), UserData: instanceTransferFixture(t), TempDir: t.TempDir(),
		ApplyHandler: func(_ context.Context, _ Request) (Result, error) {
			return Result{Status: 200, Body: map[string]any{"agents": []any{}}}, nil
		},
	})
	res = seamed.Dispatch(ctx, "POST", InstanceTransferApplyRoute, json.RawMessage(`{"token":"tok","keys":[],"includeSettings":false,"timezone":"UTC"}`))
	if res.Status != 200 {
		t.Fatalf("seamed apply status %d body %v, want 200 from seam", res.Status, res.Body)
	}
}

func TestInstanceTransferExportBeginRouteAndParts(t *testing.T) {
	ctx := context.Background()
	root := instanceTransferFixture(t)
	st := instanceTransferTestStore()
	router := NewRouter(newFakeStore(), "test")
	router.WithInstanceTransfer(InstanceTransferDeps{
		Store: st, UserData: root, AppVersion: "test", TempDir: t.TempDir(),
	})

	// Unknown agent in the selection: honest Bun error.
	bad := router.Dispatch(ctx, "POST", InstanceTransferExportBeginRoute,
		json.RawMessage(`{"agentIds":["ghost"],"includeFiles":true,"includeSettings":false}`))
	if bad.Status != 400 {
		t.Fatalf("export unknown agent status %d, want 400", bad.Status)
	}
	if e := instanceTransferErrorBody(t, bad); e["message"] != instanceTransferAgentNotInText {
		t.Fatalf("export unknown agent error = %v", e)
	}

	okRes := router.Dispatch(ctx, "POST", InstanceTransferExportBeginRoute,
		json.RawMessage(`{"agentIds":["a1"],"includeFiles":true,"includeSettings":false}`))
	if okRes.Status != 200 {
		t.Fatalf("export begin status %d body %v, want 200", okRes.Status, okRes.Body)
	}
	body := storageBodyMap(t, okRes)
	if _, isStr := body["exportId"].(string); !isStr || body["exportId"] == "" {
		t.Fatalf("exportId = %v", body["exportId"])
	}
	if body["chunkBytes"] != float64(InstanceTransferChunkBytes) {
		t.Fatalf("chunkBytes = %v, want %d", body["chunkBytes"], InstanceTransferChunkBytes)
	}
	if sha, _ := body["sha256"].(string); !validInstanceTransferSHA256(sha) {
		t.Fatalf("sha256 = %v, want lowercase hex64", body["sha256"])
	}
	chunks, _ := body["chunks"].([]any)
	sizeFloat, _ := body["size"].(float64)
	if int64(len(chunks)) != InstanceTransferPartCount(int64(sizeFloat), InstanceTransferChunkBytes) {
		t.Fatalf("chunks %v for size %v, want part count", chunks, sizeFloat)
	}

	// Service-level part flow with a small test chunk size.
	svc := NewInstanceTransferService(InstanceTransferDeps{Store: st, UserData: root, AppVersion: "test", TempDir: t.TempDir()})
	svc.chunkBytes = 16
	begin, err := svc.BeginExport(ctx, "owner1", []string{"a1"}, true, false)
	if err != nil {
		t.Fatalf("BeginExport: %v", err)
	}
	if begin.Size <= 16 || len(begin.Chunks) < 2 {
		t.Fatalf("begin = %+v, want multi-part small-chunk export", begin)
	}
	part, err := svc.ExportPart("owner1", begin.ExportID, 1)
	if err != nil || len(part) != 16 {
		t.Fatalf("ExportPart(1) = %d bytes, err %v", len(part), err)
	}
	if _, err := svc.ExportPart("intruder", begin.ExportID, 0); err == nil ||
		!strings.Contains(err.Error(), instanceTransferPartsClosedText) {
		t.Fatalf("foreign ExportPart = %v, want parts-closed", err)
	}
	if _, err := svc.ExportPart("owner1", begin.ExportID, 9999); err == nil ||
		!strings.Contains(err.Error(), instanceTransferPartInvalidText) {
		t.Fatalf("out-of-range ExportPart = %v, want part-invalid", err)
	}
	if _, err := svc.ExportPart("owner1", "no-such-export", 0); err == nil ||
		!strings.Contains(err.Error(), instanceTransferPartsClosedText) {
		t.Fatalf("unknown ExportPart = %v, want parts-closed", err)
	}
	// Foreign finish is a no-op (part still readable); owner finish
	// drops the export.
	svc.FinishExport("intruder", begin.ExportID)
	if _, err := svc.ExportPart("owner1", begin.ExportID, 0); err != nil {
		t.Fatalf("part after foreign finish: %v", err)
	}
	svc.FinishExport("owner1", begin.ExportID)
	if _, err := svc.ExportPart("owner1", begin.ExportID, 0); err == nil {
		t.Fatal("part after owner finish succeeded, want parts-closed")
	}

	// Route-level exportDone on an unknown id is idempotent 200.
	done := router.Dispatch(ctx, "POST", InstanceTransferExportDoneRoute, json.RawMessage(`{"exportId":"no-such-export"}`))
	if done.Status != 200 {
		t.Fatalf("exportDone unknown status %d, want 200", done.Status)
	}
}

func TestInstanceTransferUploadPartFlow(t *testing.T) {
	ctx := context.Background()
	root := instanceTransferFixture(t)
	st := instanceTransferTestStore()
	when := time.Date(2026, 12, 9, 10, 30, 0, 0, time.UTC)
	manifest, err := BuildInstanceTransferManifest(ctx, st, root, "1.2.3", when, filepath.Join(t.TempDir(), "snap"), true, nil)
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	bundle, err := manifest.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	svc := NewInstanceTransferService(InstanceTransferDeps{Store: st, UserData: root, AppVersion: "test", TempDir: t.TempDir()})
	svc.chunkBytes = 64
	whole := sha256HexOf(bundle)
	begin, err := svc.BeginUpload("owner1", int64(len(bundle)), whole)
	if err != nil {
		t.Fatalf("BeginUpload: %v", err)
	}
	parts := InstanceTransferPartCount(int64(len(bundle)), 64)
	if parts < 2 {
		t.Fatalf("parts = %d, want multi-part fixture bundle", parts)
	}
	// Bad part hash is rejected; unknown upload is parts-closed.
	first := bundle[:64]
	if _, err := svc.WriteUploadPart("owner1", begin.UploadID, 0, first, strings.Repeat("0", 64)); err == nil ||
		!strings.Contains(err.Error(), instanceTransferPartInvalidText) {
		t.Fatalf("bad-hash part = %v, want part-invalid", err)
	}
	if _, err := svc.WriteUploadPart("owner1", "no-such-upload", 0, first, sha256HexOf(first)); err == nil ||
		!strings.Contains(err.Error(), instanceTransferPartsClosedText) {
		t.Fatalf("unknown-upload part = %v, want parts-closed", err)
	}
	// Finish before completion is part-invalid, then completing
	// every part stages a preview.
	if _, err := svc.WriteUploadPart("owner1", begin.UploadID, 0, first, sha256HexOf(first)); err != nil {
		t.Fatalf("write part 0: %v", err)
	}
	if _, err := svc.FinishUpload("owner1", begin.UploadID); err == nil ||
		!strings.Contains(err.Error(), instanceTransferPartInvalidText) {
		t.Fatalf("early finish = %v, want part-invalid", err)
	}
	for i := int64(1); i < parts; i++ {
		start := i * 64
		end := start + InstanceTransferPartLength(int64(len(bundle)), 64, i)
		if _, err := svc.WriteUploadPart("owner1", begin.UploadID, i, bundle[start:end], sha256HexOf(bundle[start:end])); err != nil {
			t.Fatalf("write part %d: %v", i, err)
		}
	}
	preview, err := svc.FinishUpload("owner1", begin.UploadID)
	if err != nil {
		t.Fatalf("FinishUpload: %v", err)
	}
	if preview.Token == "" || len(preview.Agents) != 1 || preview.Agents[0].Key != "a1" {
		t.Fatalf("preview = %+v, want a1 staged with token", preview)
	}
	if preview.HasSettings {
		t.Fatal("preview.HasSettings = true, snapshot manifests carry no settings")
	}
	// Discard is owner-scoped and idempotent; the upload itself is
	// consumed by the finish.
	svc.DiscardStaged("intruder", preview.Token)
	svc.DiscardStaged("owner1", preview.Token)
	svc.DiscardStaged("owner1", preview.Token)
	if _, err := svc.FinishUpload("owner1", begin.UploadID); err == nil ||
		!strings.Contains(err.Error(), instanceTransferPartsClosedText) {
		t.Fatalf("second finish = %v, want parts-closed", err)
	}
	// Route-level begin validation: size 0 is transferNotFile.
	router := NewRouter(newFakeStore(), "test")
	router.WithInstanceTransfer(InstanceTransferDeps{Store: st, UserData: root, TempDir: t.TempDir()})
	zero := router.Dispatch(ctx, "POST", InstanceTransferUploadBeginRoute,
		json.RawMessage(`{"size":0,"sha256":"`+strings.Repeat("a", 64)+`"}`))
	if zero.Status != 400 || instanceTransferErrorBody(t, zero)["message"] != instanceTransferNotFileText {
		t.Fatalf("upload size 0 = %d %v, want transferNotFile", zero.Status, zero.Body)
	}
	discard := router.Dispatch(ctx, "POST", InstanceTransferDiscardRoute, json.RawMessage(`{"token":"no-such-token"}`))
	if discard.Status != 200 {
		t.Fatalf("discard unknown token status %d, want idempotent 200", discard.Status)
	}
}
