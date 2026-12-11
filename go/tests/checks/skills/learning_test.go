package skillscheck

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

func TestCheckLearningPreference(t *testing.T) {
	dir := t.TempDir()
	store := &skills.LearningStore{Path: filepath.Join(dir, "openbot-skill-learning-v1.json")}

	// No file yet: the default mode is automatic.
	pref, err := store.Load()
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if pref.Mode != skills.ModeAutomatic {
		t.Fatalf("Load default mode = %q, want automatic", pref.Mode)
	}
	snap, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot default: %v", err)
	}
	if snap.Mode != "automatic" || len(snap.Choices) != 3 ||
		snap.Choices[0] != "automatic" || snap.Choices[1] != "ask" || snap.Choices[2] != "off" {
		t.Fatalf("Snapshot default = %+v", snap)
	}

	// Set round-trips through a fresh store (the file is the state).
	for _, mode := range []skills.LearningMode{skills.ModeAsk, skills.ModeOff, skills.ModeAutomatic} {
		saved, err := store.Set(mode)
		if err != nil {
			t.Fatalf("Set %s: %v", mode, err)
		}
		if saved.Mode != mode {
			t.Fatalf("Set %s returned %q", mode, saved.Mode)
		}
		fresh := &skills.LearningStore{Path: store.Path}
		loaded, err := fresh.Load()
		if err != nil {
			t.Fatalf("Load after Set %s: %v", mode, err)
		}
		if loaded.Mode != mode {
			t.Fatalf("Load after Set %s = %q", mode, loaded.Mode)
		}
	}

	// An invalid mode refuses and leaves the saved mode untouched.
	if _, err := store.Set("bogus"); err == nil {
		t.Fatalf("Set bogus mode: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	if pref, err := store.Load(); err != nil || pref.Mode != skills.ModeAutomatic {
		t.Fatalf("Load after bogus Set = %+v, %v, want automatic", pref, err)
	}

	// A corrupt or wrong-shaped file reads as the default, never an
	// error (the Bun store behaves the same).
	if err := os.WriteFile(store.Path, []byte("not json{"), 0o644); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if pref, err := store.Load(); err != nil || pref.Mode != skills.ModeAutomatic {
		t.Fatalf("Load corrupt = %+v, %v, want automatic", pref, err)
	}
	if err := os.WriteFile(store.Path, []byte(`{"version":99,"mode":"ask"}`), 0o644); err != nil {
		t.Fatalf("write wrong-version file: %v", err)
	}
	if pref, err := store.Load(); err != nil || pref.Mode != skills.ModeAutomatic {
		t.Fatalf("Load wrong version = %+v, %v, want automatic", pref, err)
	}

	if !skills.ValidLearningMode("ask") || skills.ValidLearningMode("bogus") {
		t.Fatalf("ValidLearningMode mismatch")
	}
	if got := skills.LearningModes(); len(got) != 3 {
		t.Fatalf("LearningModes = %v, want 3", got)
	}
}

func TestCheckSuggestions(t *testing.T) {
	dir := t.TempDir()
	store := &skills.SuggestionStore{Path: filepath.Join(dir, "openbot-skill-suggestions-v1.json")}

	// First save returns true, a repeat returns false (idempotent).
	saved, err := store.Save("agent-1", "msg-1")
	if err != nil || !saved {
		t.Fatalf("Save first = %v, %v, want true, nil", saved, err)
	}
	saved, err = store.Save("agent-1", "msg-1")
	if err != nil || saved {
		t.Fatalf("Save repeat = %v, %v, want false, nil", saved, err)
	}
	// A different pair saves independently.
	saved, err = store.Save("agent-1", "msg-2")
	if err != nil || !saved {
		t.Fatalf("Save second pair = %v, %v, want true, nil", saved, err)
	}
	was, err := store.Saved("agent-1", "msg-1")
	if err != nil || !was {
		t.Fatalf("Saved msg-1 = %v, %v, want true, nil", was, err)
	}
	was, err = store.Saved("agent-1", "msg-9")
	if err != nil || was {
		t.Fatalf("Saved msg-9 = %v, %v, want false, nil", was, err)
	}

	// The record survives a reload (the file is the state).
	fresh := &skills.SuggestionStore{Path: store.Path}
	if was, err := fresh.Saved("agent-1", "msg-2"); err != nil || !was {
		t.Fatalf("Saved after reload = %v, %v, want true, nil", was, err)
	}

	// Over-limit identifiers refuse (contract isIdentifier has no
	// charset rule, so spaced ids are legal).
	if _, err := store.Save(strings.Repeat("a", 200), "msg-3"); err == nil {
		t.Fatalf("Save bad agent id: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	if _, err := store.Save("agent-1", ""); err == nil {
		t.Fatalf("Save empty message id: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}

	// A corrupt suggestions file is an error (unlike the preference
	// file, which falls back to default).
	if err := os.WriteFile(store.Path, []byte("garbage{"), 0o644); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, err := store.Save("agent-1", "msg-4"); err == nil {
		t.Fatalf("Save corrupt file: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
}

func TestCheckSkillsChangedEvent(t *testing.T) {
	ev, err := skills.NewChangedEvent("agent-1")
	if err != nil {
		t.Fatalf("NewChangedEvent: %v", err)
	}
	if ev.Type != skills.EventSkillsChanged || ev.AgentID != "agent-1" {
		t.Fatalf("NewChangedEvent = %+v", ev)
	}
	if ev.Type != "skills-changed" {
		t.Fatalf("event type = %q, want skills-changed", ev.Type)
	}

	// JSON round-trip through Parse.
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal event: %v", err)
	}
	parsed, err := skills.ParseChangedEvent(raw)
	if err != nil {
		t.Fatalf("ParseChangedEvent: %v", err)
	}
	if parsed != ev {
		t.Fatalf("ParseChangedEvent = %+v, want %+v", parsed, ev)
	}

	// Validation: empty id, overlong id, wrong type, bad JSON.
	if _, err := skills.NewChangedEvent(""); err == nil {
		t.Fatalf("NewChangedEvent empty: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	long := ""
	for i := 0; i < 129; i++ {
		long += "a"
	}
	if _, err := skills.NewChangedEvent(long); err == nil {
		t.Fatalf("NewChangedEvent 129 chars: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	if _, err := skills.ParseChangedEvent([]byte(`{"type":"other","agentId":"agent-1"}`)); err == nil {
		t.Fatalf("ParseChangedEvent wrong type: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	if _, err := skills.ParseChangedEvent([]byte(`{bad`)); err == nil {
		t.Fatalf("ParseChangedEvent bad JSON: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
}
