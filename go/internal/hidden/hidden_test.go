package hidden

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreEmptyAndSet(t *testing.T) {
	dir := t.TempDir()
	s := Load(dir)
	if got := s.Snapshot(); len(got) != 0 {
		t.Fatalf("Snapshot = %v, want empty", got)
	}
	if s.IsHidden("a1") {
		t.Fatal("IsHidden(a1) on an empty store")
	}

	snap, err := s.Set("a1", true)
	if err != nil {
		t.Fatalf("Set hide: %v", err)
	}
	if len(snap) != 1 || snap[0].AgentID != "a1" || snap[0].HiddenAt == "" {
		t.Fatalf("snapshot = %+v, want one entry with hiddenAt", snap)
	}
	if !s.IsHidden("a1") || len(s.HiddenSet()) != 1 {
		t.Fatal("a1 not hidden after Set")
	}

	// The file persists: a fresh Load reads the same entry back.
	s2 := Load(dir)
	if got := s2.Snapshot(); len(got) != 1 || got[0].AgentID != "a1" || got[0].HiddenAt != snap[0].HiddenAt {
		t.Fatalf("reloaded snapshot = %+v, want %+v", got, snap)
	}

	// Unhide removes the entry (and rewrites the file).
	snap, err = s.Set("a1", false)
	if err != nil {
		t.Fatalf("Set unhide: %v", err)
	}
	if len(snap) != 0 {
		t.Fatalf("snapshot after unhide = %v, want empty", snap)
	}
	if s.IsHidden("a1") {
		t.Fatal("a1 still hidden after unhide")
	}
	if got := Load(dir).Snapshot(); len(got) != 0 {
		t.Fatalf("reloaded snapshot after unhide = %v, want empty", got)
	}
}

func TestStoreInvalidID(t *testing.T) {
	s := Load(t.TempDir())
	for _, id := range []string{"", "a b", "a\tb"} {
		if _, err := s.Set(id, true); err == nil {
			t.Errorf("Set(%q): want an error", id)
		}
	}
}

func TestStoreCorruptFileStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Load(dir).Snapshot(); len(got) != 0 {
		t.Fatalf("corrupt file snapshot = %v, want empty", got)
	}
	// A later Set rewrites the file with a valid snapshot.
	s := Load(dir)
	if _, err := s.Set("a1", true); err != nil {
		t.Fatalf("Set after corrupt file: %v", err)
	}
	if got := Load(dir).Snapshot(); len(got) != 1 {
		t.Fatalf("reloaded snapshot = %v, want one entry", got)
	}
}

func TestStoreSnapshotSorted(t *testing.T) {
	s := Load(t.TempDir())
	for _, id := range []string{"c3", "a1", "b2"} {
		if _, err := s.Set(id, true); err != nil {
			t.Fatal(err)
		}
	}
	snap := s.Snapshot()
	for i, want := range []string{"a1", "b2", "c3"} {
		if snap[i].AgentID != want {
			t.Fatalf("snapshot[%d] = %q, want %q", i, snap[i].AgentID, want)
		}
	}
}

// TestStoreOnChanged fires only when the membership changes: hide a
// new agent and unhide a hidden one emit once each; re-hiding an
// already-hidden agent and unhiding an agent that is not hidden emit
// nothing (Bun parity: setAgentHidden returns without emitting when
// isHidden == input.hidden). The hook receives the persisted
// snapshot, and a failed Set calls nothing.
func TestStoreOnChanged(t *testing.T) {
	dir := t.TempDir()
	s := Load(dir)
	var calls [][]Entry
	s.OnChanged = func(snapshot []Entry) {
		calls = append(calls, snapshot)
	}

	if _, err := s.Set("a1", true); err != nil {
		t.Fatalf("hide a1: %v", err)
	}
	if _, err := s.Set("a1", true); err != nil {
		t.Fatalf("re-hide a1: %v", err)
	}
	if _, err := s.Set("b2", true); err != nil {
		t.Fatalf("hide b2: %v", err)
	}
	if _, err := s.Set("a1", false); err != nil {
		t.Fatalf("unhide a1: %v", err)
	}
	if _, err := s.Set("a1", false); err != nil {
		t.Fatalf("re-unhide a1: %v", err)
	}
	if _, err := s.Set("bad id", true); err == nil {
		t.Fatal("invalid id: want an error")
	}
	if len(calls) != 3 {
		t.Fatalf("OnChanged calls = %d, want 3 (hide a1, hide b2, unhide a1)", len(calls))
	}
	if got := idsOf(calls[0]); len(got) != 1 || got[0] != "a1" {
		t.Fatalf("call 0 = %v, want [a1]", got)
	}
	if got := idsOf(calls[1]); len(got) != 2 || got[0] != "a1" || got[1] != "b2" {
		t.Fatalf("call 1 = %v, want [a1 b2]", got)
	}
	if got := idsOf(calls[2]); len(got) != 1 || got[0] != "b2" {
		t.Fatalf("call 2 = %v, want [b2]", got)
	}

	// The snapshots the hook saw are what the file holds.
	if got := idsOf(Load(dir).Snapshot()); len(got) != 1 || got[0] != "b2" {
		t.Fatalf("reloaded snapshot = %v, want [b2]", got)
	}
}

func idsOf(snapshot []Entry) []string {
	out := make([]string, 0, len(snapshot))
	for _, e := range snapshot {
		out = append(out, e.AgentID)
	}
	return out
}
