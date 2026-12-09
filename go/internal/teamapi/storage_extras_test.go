package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func storageBodyMap(t *testing.T, result Result) map[string]any {
	t.Helper()
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal body %s: %v", raw, err)
	}
	return body
}

func TestStorageDiskAndUserFilesRoutes(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "a.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatalf("write a: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "b.bin"), make([]byte, 250), 0o644); err != nil {
		t.Fatalf("write b: %v", err)
	}
	// Hermetic measurer: home root only, no docker guard, fixed clock.
	measurer := &userFilesMeasurer{
		dataRoot: base, home: home, tempRoots: []string{}, dockerMarkers: nil,
		entryLimit: 100_000, ttl: time.Minute, now: time.Now,
	}
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithStorageExtras(StorageExtrasDeps{DataRoot: base, measurer: measurer})
	if len(announced) != 2 {
		t.Fatalf("announced = %v, want disk+user-files", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	disk := router.Dispatch(ctx, "POST", StorageDiskRoute, json.RawMessage(`{}`))
	if disk.Status != 200 {
		t.Fatalf("disk status %d body %v, want 200", disk.Status, disk.Body)
	}
	diskBody := storageBodyMap(t, disk)
	free, freeOK := diskBody["freeBytes"].(float64)
	total, totalOK := diskBody["totalBytes"].(float64)
	if !freeOK || !totalOK || total <= 0 || free <= 0 || free > total {
		t.Fatalf("disk body %v, want real statfs numbers with 0 < free <= total", diskBody)
	}

	user := router.Dispatch(ctx, "POST", StorageUserFilesRoute, json.RawMessage(`{}`))
	if user.Status != 200 {
		t.Fatalf("user-files status %d body %v, want 200", user.Status, user.Body)
	}
	userBody := storageBodyMap(t, user)
	if userBody["userBytes"] != float64(350) {
		t.Fatalf("userBytes = %v, want 350 (100+250 home fixtures)", userBody["userBytes"])
	}
	if userBody["totalBytes"] != total {
		t.Fatalf("user-files total %v differs from disk total %v", userBody["totalBytes"], total)
	}
	for _, name := range []string{StorageDiskCapability, StorageUserFilesCapability} {
		found := false
		for _, cap := range router.Capabilities() {
			if cap == name {
				found = true
			}
		}
		if !found {
			t.Errorf("capabilities %v: %s not announced", router.Capabilities(), name)
		}
	}
}

func TestStorageRoutesClaimAndBodyChecks(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	router.WithStorageExtras(StorageExtrasDeps{DataRoot: t.TempDir()})

	// A peer with an explicit capability list that does not claim
	// the capability is refused (Bun route gate).
	stranger := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember, Capabilities: []string{}}
	refused := router.DispatchPeer(ctx, "POST", StorageDiskRoute, stranger, json.RawMessage(`{}`))
	if refused.Status != 400 {
		t.Fatalf("unclaimed disk status %d body %v, want 400", refused.Status, refused.Body)
	}
	claimed := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember, Capabilities: []string{StorageDiskCapability}}
	allowed := router.DispatchPeer(ctx, "POST", StorageDiskRoute, claimed, json.RawMessage(`{}`))
	if allowed.Status != 200 {
		t.Fatalf("claimed disk status %d body %v, want 200", allowed.Status, allowed.Body)
	}
	// Non-empty bodies answer invalid (the codec is `empty`).
	bad := router.Dispatch(ctx, "POST", StorageDiskRoute, json.RawMessage(`{"x":1}`))
	if bad.Status != 400 {
		t.Fatalf("non-empty disk body status %d, want 400", bad.Status)
	}
}

func TestUserFilesMeasurerCacheAndDockerGuard(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	target := filepath.Join(home, "f.bin")
	if err := os.WriteFile(target, make([]byte, 40), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	clock := time.Now()
	measurer := &userFilesMeasurer{
		dataRoot: base, home: home, tempRoots: []string{}, dockerMarkers: nil,
		entryLimit: 100_000, ttl: time.Minute, now: func() time.Time { return clock },
	}
	if got := measurer.Read(); got == nil || *got != 40 {
		t.Fatalf("first read = %v, want 40", got)
	}
	// Grow the file: within the TTL the cached value still answers.
	if err := os.WriteFile(target, make([]byte, 90), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if got := measurer.Read(); got == nil || *got != 40 {
		t.Fatalf("cached read = %v, want 40", got)
	}
	// Forget forces a remeasure (Bun's epoch bump).
	measurer.Forget()
	if got := measurer.Read(); got == nil || *got != 90 {
		t.Fatalf("post-forget read = %v, want 90", got)
	}
	// Docker marker present -> null, like Bun's guard.
	marker := filepath.Join(base, "docker.sock")
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatalf("marker: %v", err)
	}
	measurer.dockerMarkers = []string{marker}
	measurer.Forget()
	if got := measurer.Read(); got != nil {
		t.Fatalf("docker-guarded read = %v, want nil", *got)
	}
}

func TestUserFilesMeasurerHardlinkDedupe(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	orig := filepath.Join(home, "orig.bin")
	if err := os.WriteFile(orig, make([]byte, 70), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Link(orig, filepath.Join(home, "alias.bin")); err != nil {
		t.Fatalf("link: %v", err)
	}
	measurer := &userFilesMeasurer{
		dataRoot: base, home: home, tempRoots: []string{}, dockerMarkers: nil,
		entryLimit: 100_000, ttl: time.Minute, now: time.Now,
	}
	if got := measurer.measure(); got == nil || *got != 70 {
		t.Fatalf("measure = %v, want 70 (hard link counted once)", got)
	}
}

// storageHiddenFake is a minimal HiddenAgentStore for the channel
// scan test.
type storageHiddenFake struct{ set map[string]bool }

func (f storageHiddenFake) HiddenSet() map[string]bool { return f.set }
func (f storageHiddenFake) Snapshot() []hidden.Entry   { return nil }
func (f storageHiddenFake) Set(string, bool) ([]hidden.Entry, error) {
	return nil, nil
}

func TestStorageChannelFilesRoute(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	channels := NewChannelStore(db, func(context.Context, string) (bool, error) { return true, nil })
	if err := channels.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	fstore := files.New(t.TempDir())
	attA := saveExtrasAttachment(t, fstore, "a.txt", "text/plain", make([]byte, 500))
	attB := saveExtrasAttachment(t, fstore, "b.png", "image/png", smallTestPNG(t, 6, 6))
	// Make attB the largest row by size is awkward (PNG is small);
	// attA (500) > PNG bytes. Instead order assertions use desc order
	// generically below.
	attC := saveExtrasAttachment(t, fstore, "c.txt", "text/plain", make([]byte, 100))
	attD := saveExtrasAttachment(t, fstore, "d.txt", "text/plain", make([]byte, 10))
	// attD's file vanishes after save: metadata rows, status missing.
	stagedD, ok := fstore.Attachment(attD)
	if !ok {
		t.Fatal("attD missing before removal")
	}
	if err := os.Remove(stagedD.Path); err != nil {
		t.Fatalf("remove attD file: %v", err)
	}

	channelJSON := `{"id":"c1","name":"Ops","title":"Operations","instructions":"","members":[{"agentId":"a1"}],"leadAgentId":"a1","icon":null,"imageUrl":null,"archived":false,"revision":1,"createdAt":"2026-12-09T00:00:00.000Z"}`
	if _, err := db.Exec(ctx, `INSERT INTO projection_channels (channel_id, channel_json) VALUES (?, ?)`, "c1", channelJSON); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	attachmentJSON := func(id, name string) string {
		return `{"id":"` + id + `","name":"` + name + `","size":1,"kind":"file","mimeType":"text/plain","previewKind":"text","previewUrl":null}`
	}
	messages := []struct {
		id, author, body string
	}{
		{"m1", `{"kind":"member","id":"owner","name":"Owner"}`, `{"id":"m1","text":"see files","createdAt":"2026-12-09T00:00:00.000Z","author":"user","status":"completed","attachments":[` + attachmentJSON(attA, "a.txt") + `,` + attachmentJSON(attD, "d.txt") + `]}`},
		{"m2", `{"kind":"agent","id":"a1","name":"Agent One"}`, `{"id":"m2","text":"and this","createdAt":"2026-12-09T00:01:00.000Z","author":"assistant","status":"completed","attachments":[` + attachmentJSON(attB, "b.png") + `]}`},
		{"m3", `{"kind":"agent","id":"hidden1","name":"Hidden"}`, `{"id":"m3","text":"secret","createdAt":"2026-12-09T00:02:00.000Z","author":"assistant","status":"completed","attachments":[` + attachmentJSON(attC, "c.txt") + `]}`},
	}
	for i, msg := range messages {
		entry := `{"id":"` + msg.id + `","channelId":"c1","sequence":` + strconv.Itoa(i+1) + `,"author":` + msg.author + `,"taskId":null,"superseded":false,"message":` + msg.body + `}`
		if _, err := db.Exec(ctx, `INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json) VALUES (?, ?, ?, ?)`, "c1", msg.id, i+1, entry); err != nil {
			t.Fatalf("seed message %s: %v", msg.id, err)
		}
	}

	router := NewRouter(newFakeStore(), "test")
	router.WithHiddenAgents(storageHiddenFake{set: map[string]bool{"hidden1": true}})
	announced := router.WithStorageExtras(StorageExtrasDeps{DataRoot: t.TempDir(), Channels: channels, Files: fstore})
	found := false
	for _, name := range announced {
		if name == StorageChannelCapability {
			found = true
		}
	}
	if !found {
		t.Fatalf("announced = %v, want storage-channel-v1", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	result := router.Dispatch(ctx, "POST", StorageChannelFilesRoute, json.RawMessage(`{"channelId":"c1"}`))
	if result.Status != 200 {
		t.Fatalf("channel-files status %d body %v, want 200", result.Status, result.Body)
	}
	body := storageBodyMap(t, result)
	if body["channelId"] != "c1" || body["truncated"] != false {
		t.Fatalf("channel-files meta = %v, want c1/false", body)
	}
	if scannedAt, _ := body["scannedAt"].(string); scannedAt == "" {
		t.Fatalf("scannedAt missing in %v", body)
	}
	filesList, ok := body["files"].([]any)
	if !ok || len(filesList) != 3 {
		t.Fatalf("files = %v, want 3 rows (attC hidden-filtered)", body["files"])
	}
	rows := make([]map[string]any, 0, 3)
	for _, item := range filesList {
		row, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("file row not an object: %v", item)
		}
		rows = append(rows, row)
	}
	// Largest first: attA (500) leads; attD (10) trails.
	if rows[0]["id"] != attA || rows[1]["id"] != attB || rows[2]["id"] != attD {
		t.Fatalf("row order = %v/%v/%v, want attA/attB/attD largest-first", rows[0]["id"], rows[1]["id"], rows[2]["id"])
	}
	if rows[0]["messageId"] != "m1" || rows[0]["source"] != "attachment" || rows[0]["status"] != "available" || rows[0]["deletable"] != true {
		t.Fatalf("attA row = %v", rows[0])
	}
	if rows[1]["messageId"] != "m2" || rows[1]["kind"] != "image" {
		t.Fatalf("attB row = %v", rows[1])
	}
	if rows[2]["status"] != "missing" {
		t.Fatalf("attD row status = %v, want missing", rows[2]["status"])
	}
	for _, row := range rows {
		if row["id"] == attC {
			t.Fatal("hidden author's file leaked into channel files")
		}
	}

	unknown := router.Dispatch(ctx, "POST", StorageChannelFilesRoute, json.RawMessage(`{"channelId":"nope"}`))
	if unknown.Status != 404 {
		t.Fatalf("unknown channel status %d, want 404", unknown.Status)
	}
}

func TestStorageChannelFilesAbsentWithoutDeps(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	router.WithStorageExtras(StorageExtrasDeps{DataRoot: t.TempDir()})
	result := router.Dispatch(ctx, "POST", StorageChannelFilesRoute, json.RawMessage(`{"channelId":"c1"}`))
	if result.Status != 404 {
		t.Fatalf("channel-files without deps status %d, want 404", result.Status)
	}
	for _, name := range router.Capabilities() {
		if name == StorageChannelCapability {
			t.Fatal("storage-channel-v1 announced without channels/files deps")
		}
	}
}
