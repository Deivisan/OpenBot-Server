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

// TestStoreSnapshotSortedByHiddenAt: the snapshot is ordered by
// hiddenAt ascending, then agent id (Bun parity:
// listHiddenAgents sorts hiddenAt.localeCompare, then
// agentId.localeCompare). The file is written directly so the
// timestamps are exact — Set generates them from the clock and
// could straddle a second boundary.
func TestStoreSnapshotSortedByHiddenAt(t *testing.T) {
	dir := t.TempDir()
	raw := `{"version":1,"agents":[` +
		`{"agentId":"a1","hiddenAt":"2026-12-09T02:00:00Z"},` +
		`{"agentId":"b2","hiddenAt":"2026-12-09T00:00:00Z"},` +
		`{"agentId":"c3","hiddenAt":"2026-12-09T01:00:00Z"},` +
		`{"agentId":"d4","hiddenAt":"2026-12-09T00:30:00Z"},` +
		`{"agentId":"e5","hiddenAt":"2026-12-09T00:30:00Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := Load(dir).Snapshot()
	for i, want := range []string{"b2", "d4", "e5", "c3", "a1"} {
		if snap[i].AgentID != want {
			t.Fatalf("snapshot[%d] = %q, want %q (full snapshot %+v)", i, snap[i].AgentID, want, snap)
		}
	}
}

// TestStoreRehideKeepsTimestamp: re-hiding an already-hidden agent
// is a no-op — it does not refresh hiddenAt (Bun parity:
// setAgentHidden returns early when isHidden == input.hidden, and
// the agent store's setHidden is itself a no-op when the flag
// matches), so a re-hide never moves the agent in the snapshot
// order. Unhiding an agent that is not hidden is likewise a no-op.
func TestStoreRehideKeepsTimestamp(t *testing.T) {
	dir := t.TempDir()
	raw := `{"version":1,"agents":[{"agentId":"a1","hiddenAt":"2026-01-01T00:00:00Z"}]}`
	path := filepath.Join(dir, fileName)
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	s := Load(dir)
	snap, err := s.Set("a1", true)
	if err != nil {
		t.Fatalf("re-hide a1: %v", err)
	}
	if len(snap) != 1 || snap[0].HiddenAt != "2026-01-01T00:00:00Z" {
		t.Fatalf("snapshot after re-hide = %+v, want a1 with the original hiddenAt", snap)
	}
	snap, err = s.Set("b2", false)
	if err != nil {
		t.Fatalf("re-unhide b2: %v", err)
	}
	if len(snap) != 1 || snap[0].AgentID != "a1" || snap[0].HiddenAt != "2026-01-01T00:00:00Z" {
		t.Fatalf("snapshot after re-unhide = %+v, want only a1 with the original hiddenAt", snap)
	}
	// Neither no-op touched the file.
	if got, err := os.ReadFile(path); err != nil || string(got) != raw {
		t.Fatalf("file after no-ops = %q, want unchanged %q (err %v)", got, raw, err)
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
