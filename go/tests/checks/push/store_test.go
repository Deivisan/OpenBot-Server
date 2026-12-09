package pushcheck

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// storedAndroid builds a StoredRegistration with an Android value.
func storedAndroid(t *testing.T, sessionID string, away bool) push.StoredRegistration {
	t.Helper()
	raw, err := json.Marshal(push.AndroidRegistration{
		ServerID: "host-1", Token: androidToken, Secret: testSecret(t), Locale: "en",
		Away: away, Level: push.LevelAll, Sound: push.SoundDefault,
	})
	if err != nil {
		t.Fatalf("marshal android registration: %v", err)
	}
	return push.StoredRegistration{
		SessionID: sessionID, MemberID: "member-1", Protocol: 10,
		Capabilities: []string{}, Platform: "android", Value: raw,
	}
}

// readAndroidAway decodes a stored value and reports its away flag.
func readAndroidAway(t *testing.T, stored push.StoredRegistration) bool {
	t.Helper()
	var v push.AndroidRegistration
	if err := json.Unmarshal(stored.Value, &v); err != nil {
		t.Fatalf("unmarshal stored value: %v", err)
	}
	return v.Away
}

// itoa renders a small non-negative integer without fmt.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestCheckFileStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, push.PushFileName)

	// A missing file loads empty, no error.
	store := push.NewFileStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if list := store.List(); len(list) != 0 {
		t.Fatalf("List missing file = %d, want 0", len(list))
	}
	if push.DefaultPath(dir) != path {
		t.Fatalf("DefaultPath = %q, want %q", push.DefaultPath(dir), path)
	}

	// Replace persists; the file is written 0600.
	regs := []push.StoredRegistration{
		storedAndroid(t, "sess-1", false),
		storedAndroid(t, "sess-2", true),
	}
	if err := store.Replace(regs); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat store file: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("store file mode = %o, want 600", st.Mode().Perm())
	}

	// A fresh store loads both, with away forced true on reload (a
	// restart never suppresses pushes).
	fresh := push.NewFileStore(path)
	if err := fresh.Load(); err != nil {
		t.Fatalf("fresh Load: %v", err)
	}
	list := fresh.List()
	if len(list) != 2 {
		t.Fatalf("fresh List = %d, want 2", len(list))
	}
	for _, r := range list {
		if !readAndroidAway(t, r) {
			t.Fatalf("reloaded %s away = false, want true", r.SessionID)
		}
	}
	if list[0].SessionID != "sess-1" || list[1].SessionID != "sess-2" {
		t.Fatalf("fresh List order = %v, want sess-1, sess-2", list)
	}
}

func TestCheckFileStoreLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, push.PushFileName)
	store := push.NewFileStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	var regs []push.StoredRegistration
	for i := 0; i < push.RegistrationLimit+1; i++ {
		regs = append(regs, storedAndroid(t, "sess-"+itoa(i), true))
	}
	if err := store.Replace(regs); err != nil {
		t.Fatalf("Replace over limit: %v", err)
	}
	fresh := push.NewFileStore(path)
	if err := fresh.Load(); err != nil {
		t.Fatalf("fresh Load: %v", err)
	}
	list := fresh.List()
	if len(list) != push.RegistrationLimit {
		t.Fatalf("List after limit = %d, want %d", len(list), push.RegistrationLimit)
	}
	// The cap keeps the LAST entries: sess-0 fell off.
	if list[0].SessionID != "sess-1" {
		t.Fatalf("first kept = %q, want sess-1", list[0].SessionID)
	}
	if list[len(list)-1].SessionID != "sess-"+itoa(push.RegistrationLimit) {
		t.Fatalf("last kept = %q, want sess-%d", list[len(list)-1].SessionID, push.RegistrationLimit)
	}
}

func TestCheckFileStoreCorrupt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, push.PushFileName)

	// Corrupt JSON is swallowed: an empty store, no error (the Bun
	// load behaves the same).
	if err := os.WriteFile(path, []byte("not json{"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	store := push.NewFileStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("Load corrupt: %v", err)
	}
	if list := store.List(); len(list) != 0 {
		t.Fatalf("List corrupt = %d, want 0", len(list))
	}

	// A wrong version drops every entry.
	shape := `{"version":2,"registrations":[]}`
	if err := os.WriteFile(path, []byte(shape), 0o600); err != nil {
		t.Fatalf("write wrong-version file: %v", err)
	}
	store = push.NewFileStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("Load wrong version: %v", err)
	}
	if list := store.List(); len(list) != 0 {
		t.Fatalf("List wrong version = %d, want 0", len(list))
	}

	// Invalid entries are dropped on load, valid ones kept.
	good := storedAndroid(t, "sess-good", true)
	badRaw, err := json.Marshal(push.AndroidRegistration{
		ServerID: "host-1", Token: "short", Secret: testSecret(t), Locale: "en",
		Away: true, Level: push.LevelAll, Sound: push.SoundDefault,
	})
	if err != nil {
		t.Fatalf("marshal bad registration: %v", err)
	}
	bad := push.StoredRegistration{
		SessionID: "sess-bad", MemberID: "member-1", Protocol: 10,
		Capabilities: []string{}, Platform: "android", Value: badRaw,
	}
	doc, err := json.Marshal(map[string]any{
		"version": 1, "registrations": []push.StoredRegistration{good, bad},
	})
	if err != nil {
		t.Fatalf("marshal doc: %v", err)
	}
	if err := os.WriteFile(path, doc, 0o600); err != nil {
		t.Fatalf("write mixed file: %v", err)
	}
	store = push.NewFileStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("Load mixed: %v", err)
	}
	list := store.List()
	if len(list) != 1 || list[0].SessionID != "sess-good" {
		t.Fatalf("List mixed = %v, want only sess-good", list)
	}
}
