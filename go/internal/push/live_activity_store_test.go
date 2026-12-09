package push

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func liveIOSRegistration() LiveActivityRegistration {
	return LiveActivityRegistration{
		ServerID:    "host-1",
		Token:       strings.Repeat("ab", 16),
		Environment: "production",
		Secret:      testSecret(),
		Locale:      "pt-BR",
		Away:        false,
		Photos:      []LiveActivityPhoto{{AgentID: "agent-1", File: "avatar-bloub-1.png"}},
	}
}

func liveAndroidRegistration() AndroidLiveActivityRegistration {
	return AndroidLiveActivityRegistration{
		ServerID: "host-1",
		Token:    androidToken(),
		Secret:   testSecret(),
		Locale:   "en",
		Away:     true,
		Photos:   []LiveActivityPhoto{},
	}
}

func loadedLiveActivityStore(t *testing.T, path string) *LiveActivityStore {
	t.Helper()
	s := NewLiveActivityStore(path)
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return s
}

func TestLiveActivityStoreRegisterReloadRemove(t *testing.T) {
	path := filepath.Join(t.TempDir(), LiveActivityFileName)
	s := loadedLiveActivityStore(t, path)

	ios := liveIOSRegistration()
	if err := s.RegisterIOS("sess-ios", "member-1", 10, []string{LiveActivityCapabilityIOS}, ios); err != nil {
		t.Fatalf("RegisterIOS: %v", err)
	}
	android := liveAndroidRegistration()
	if err := s.RegisterAndroid("sess-android", "member-1", 10, []string{LiveActivityCapabilityAndroid}, android); err != nil {
		t.Fatalf("RegisterAndroid: %v", err)
	}

	stored := s.List()
	if len(stored) != 2 {
		t.Fatalf("List = %d entries, want 2", len(stored))
	}
	if stored[0].SessionID != "sess-ios" || stored[0].MemberID != "member-1" || stored[0].Platform != LiveActivityPlatformIOS {
		t.Fatalf("stored[0] = %+v, want sess-ios/member-1/ios", stored[0])
	}
	var decoded LiveActivityRegistration
	if err := json.Unmarshal(stored[0].Value, &decoded); err != nil {
		t.Fatalf("Unmarshal stored value: %v", err)
	}
	if decoded.Token != ios.Token || decoded.Environment != "production" || len(decoded.Photos) != 1 || decoded.Photos[0].File != "avatar-bloub-1.png" {
		t.Fatalf("decoded = %+v, want the registered iOS value", decoded)
	}
	if stored[1].Platform != LiveActivityPlatformAndroid {
		t.Fatalf("stored[1] platform = %q, want android", stored[1].Platform)
	}

	// Persistence: a fresh store over the same file sees both.
	reloaded := loadedLiveActivityStore(t, path)
	if got := reloaded.List(); len(got) != 2 {
		t.Fatalf("reloaded List = %d entries, want 2", len(got))
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatalf("stat store file: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("store file mode = %o, want 0600 (holds secrets)", info.Mode().Perm())
	}

	// Identical re-registration is a no-op (app registers per burst).
	if err := reloaded.RegisterIOS("sess-ios", "member-1", 10, []string{LiveActivityCapabilityIOS}, ios); err != nil {
		t.Fatalf("re-RegisterIOS: %v", err)
	}
	if got := reloaded.List(); len(got) != 2 {
		t.Fatalf("after identical re-register List = %d, want 2", len(got))
	}

	// Remove is idempotent and platform-agnostic per session.
	if err := reloaded.Remove("sess-ios"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := reloaded.Remove("sess-ios"); err != nil {
		t.Fatalf("second Remove: %v", err)
	}
	if err := reloaded.Remove("sess-unknown"); err != nil {
		t.Fatalf("Remove unknown: %v", err)
	}
	if got := loadedLiveActivityStore(t, path).List(); len(got) != 1 || got[0].SessionID != "sess-android" {
		t.Fatalf("after remove reloaded = %+v, want only sess-android", got)
	}

	// List returns defensive copies: mutating a copy must not leak.
	got := reloaded.List()
	got[0].SessionID = "mutated"
	got[0].Capabilities[0] = "mutated"
	again := reloaded.List()
	if again[0].SessionID != "sess-android" || again[0].Capabilities[0] != LiveActivityCapabilityAndroid {
		t.Fatalf("List leaked mutation: %+v", again[0])
	}
}

func TestLiveActivityStoreTokenDedupe(t *testing.T) {
	s := loadedLiveActivityStore(t, filepath.Join(t.TempDir(), LiveActivityFileName))
	ios := liveIOSRegistration()
	if err := s.RegisterIOS("sess-1", "member-1", 10, nil, ios); err != nil {
		t.Fatalf("RegisterIOS sess-1: %v", err)
	}
	if err := s.RegisterIOS("sess-2", "member-2", 10, nil, ios); err != nil {
		t.Fatalf("RegisterIOS sess-2 same token: %v", err)
	}
	stored := s.List()
	if len(stored) != 1 || stored[0].SessionID != "sess-2" {
		t.Fatalf("stored = %+v, want only sess-2 (token dedupe)", stored)
	}
}

func TestLiveActivityStoreValidation(t *testing.T) {
	s := loadedLiveActivityStore(t, filepath.Join(t.TempDir(), LiveActivityFileName))

	badIOS := []struct {
		name   string
		mutate func(v *LiveActivityRegistration)
	}{
		{"token too short", func(v *LiveActivityRegistration) { v.Token = "abcd" }},
		{"token odd length", func(v *LiveActivityRegistration) { v.Token = strings.Repeat("a", 17) }},
		{"token uppercase hex", func(v *LiveActivityRegistration) { v.Token = strings.Repeat("AB", 16) }},
		{"token non hex", func(v *LiveActivityRegistration) { v.Token = strings.Repeat("zz", 16) }},
		{"bad environment", func(v *LiveActivityRegistration) { v.Environment = "staging" }},
		{"empty serverId", func(v *LiveActivityRegistration) { v.ServerID = "" }},
		{"locale too long", func(v *LiveActivityRegistration) { v.Locale = strings.Repeat("x", 36) }},
		{"secret too short", func(v *LiveActivityRegistration) { v.Secret = strings.Repeat("A", 42) }},
		{"secret bad charset", func(v *LiveActivityRegistration) { v.Secret = strings.Repeat("A", 42) + "!" }},
		{"photo bad file", func(v *LiveActivityRegistration) {
			v.Photos = []LiveActivityPhoto{{AgentID: "agent-1", File: "avatar-bloub-1.gif"}}
		}},
		{"photo missing prefix", func(v *LiveActivityRegistration) {
			v.Photos = []LiveActivityPhoto{{AgentID: "agent-1", File: "bloub-1.png"}}
		}},
		{"photo empty agentId", func(v *LiveActivityRegistration) {
			v.Photos = []LiveActivityPhoto{{AgentID: "", File: "avatar-bloub-1.png"}}
		}},
		{"too many photos", func(v *LiveActivityRegistration) {
			v.Photos = []LiveActivityPhoto{}
			for i := 0; i <= 500; i++ {
				v.Photos = append(v.Photos, LiveActivityPhoto{AgentID: "agent-1", File: "avatar-bloub-1.png"})
			}
		}},
	}
	for _, tt := range badIOS {
		t.Run("ios/"+tt.name, func(t *testing.T) {
			v := liveIOSRegistration()
			tt.mutate(&v)
			if err := s.RegisterIOS("sess-bad", "member-1", 10, nil, v); err == nil {
				t.Fatalf("RegisterIOS with %s succeeded, want error", tt.name)
			}
		})
	}

	badAndroid := []struct {
		name   string
		mutate func(v *AndroidLiveActivityRegistration)
	}{
		{"token too short", func(v *AndroidLiveActivityRegistration) { v.Token = "short" }},
		{"token bad charset", func(v *AndroidLiveActivityRegistration) { v.Token = strings.Repeat("a", 31) + "/" }},
		{"bad secret", func(v *AndroidLiveActivityRegistration) { v.Secret = "nope" }},
	}
	for _, tt := range badAndroid {
		t.Run("android/"+tt.name, func(t *testing.T) {
			v := liveAndroidRegistration()
			tt.mutate(&v)
			if err := s.RegisterAndroid("sess-bad", "member-1", 10, nil, v); err == nil {
				t.Fatalf("RegisterAndroid with %s succeeded, want error", tt.name)
			}
		})
	}

	if got := s.List(); len(got) != 0 {
		t.Fatalf("List after invalid attempts = %d, want 0", len(got))
	}
}

func TestLiveActivityStoreLoadDropsInvalidEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, LiveActivityFileName)

	good, _ := json.Marshal(liveIOSRegistration())
	bad, _ := json.Marshal(LiveActivityRegistration{
		ServerID: "host-1", Token: "nope", Environment: "production",
		Secret: testSecret(), Locale: "en",
	})
	shape := map[string]any{
		"version": 1,
		"registrations": []map[string]any{
			{"sessionId": "sess-good", "memberId": "member-1", "protocol": 10,
				"capabilities": []string{LiveActivityCapabilityIOS},
				"platform":     "ios", "value": json.RawMessage(good)},
			{"sessionId": "sess-bad", "memberId": "member-1", "protocol": 10,
				"capabilities": []string{LiveActivityCapabilityIOS},
				"platform":     "ios", "value": json.RawMessage(bad)},
			{"sessionId": "", "memberId": "member-1", "protocol": 10,
				"capabilities": []string{LiveActivityCapabilityIOS},
				"platform":     "ios", "value": json.RawMessage(good)},
		},
	}
	raw, _ := json.Marshal(shape)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	s := loadedLiveActivityStore(t, path)
	stored := s.List()
	if len(stored) != 1 || stored[0].SessionID != "sess-good" {
		t.Fatalf("stored = %+v, want only sess-good", stored)
	}
}

func TestLiveActivityStoreNotLoadedAndPersistError(t *testing.T) {
	unloaded := NewLiveActivityStore(filepath.Join(t.TempDir(), LiveActivityFileName))
	if err := unloaded.RegisterIOS("sess-1", "member-1", 10, nil, liveIOSRegistration()); err == nil {
		t.Fatal("RegisterIOS before Load succeeded, want error")
	}
	if err := unloaded.Remove("sess-1"); err == nil {
		t.Fatal("Remove before Load succeeded, want error")
	}

	// A store path under a regular file cannot be created: the write
	// failure must wrap ErrLiveActivityStorePersist (route 500).
	dir := t.TempDir()
	blocker := filepath.Join(dir, "afile")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	// Load itself would fail with the OS error (path under a file is
	// not "missing"), so mark the store loaded directly: the point
	// under test is the persist failure, not the load.
	s := NewLiveActivityStore(filepath.Join(blocker, LiveActivityFileName))
	s.loaded = true
	err := s.RegisterIOS("sess-1", "member-1", 10, nil, liveIOSRegistration())
	if !errors.Is(err, ErrLiveActivityStorePersist) {
		t.Fatalf("RegisterIOS under file err = %v, want ErrLiveActivityStorePersist", err)
	}
	if got := s.List(); len(got) != 0 {
		t.Fatalf("List after failed persist = %d, want 0 (in-memory untouched)", len(got))
	}
}
