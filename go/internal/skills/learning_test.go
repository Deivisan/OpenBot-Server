package skills

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLearningStore(t *testing.T) {
	dir := t.TempDir()
	st := &LearningStore{Path: filepath.Join(dir, "openbot-skill-learning-v1.json")}
	pref, err := st.Load()
	if err != nil || pref.Mode != DefaultLearningMode {
		t.Fatalf("default = %+v, err = %v", pref, err)
	}
	pref, err = st.Set(ModeAsk)
	if err != nil || pref.Mode != ModeAsk {
		t.Fatalf("set = %+v, err = %v", pref, err)
	}
	pref, err = st.Load()
	if err != nil || pref.Mode != ModeAsk {
		t.Fatalf("load = %+v, err = %v", pref, err)
	}
	snap, err := st.Snapshot()
	if err != nil || snap.Mode != string(ModeAsk) || len(snap.Choices) != 3 {
		t.Fatalf("snapshot = %+v, err = %v", snap, err)
	}
	if _, err := st.Set("bogus"); err == nil {
		t.Fatal("expected error for an invalid mode")
	}
	// A corrupt file reads as the default, like the Bun store.
	if err := os.WriteFile(st.Path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	pref, err = st.Load()
	if err != nil || pref.Mode != DefaultLearningMode {
		t.Fatalf("corrupt load = %+v, err = %v", pref, err)
	}
	// Wrong-shaped JSON also reads as the default.
	if err := os.WriteFile(st.Path, []byte(`{"version":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	pref, err = st.Load()
	if err != nil || pref.Mode != DefaultLearningMode {
		t.Fatalf("wrong shape load = %+v, err = %v", pref, err)
	}
}

func TestSuggestionStore(t *testing.T) {
	dir := t.TempDir()
	st := &SuggestionStore{Path: filepath.Join(dir, "suggestions.json")}
	saved, err := st.Save("a1", "m1")
	if err != nil || !saved {
		t.Fatalf("saved = %v, err = %v", saved, err)
	}
	saved, err = st.Save("a1", "m1")
	if err != nil || saved {
		t.Fatalf("duplicate save = %v, err = %v", saved, err)
	}
	ok, err := st.Saved("a1", "m1")
	if err != nil || !ok {
		t.Fatalf("saved check = %v, err = %v", ok, err)
	}
	ok, err = st.Saved("a1", "m2")
	if err != nil || ok {
		t.Fatalf("unsaved check = %v, err = %v", ok, err)
	}
	if _, err := st.Save("", "m1"); err == nil {
		t.Fatal("expected error for an empty agent id")
	}
}
