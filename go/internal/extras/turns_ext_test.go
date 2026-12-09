package extras

import (
	"testing"
)

// Hermetic tests for the library-folders-events hook (turns_ext.go):
// a real store in t.TempDir(), the fake library context, no network.

func TestTurnsExtLibraryHookFiresOnMutate(t *testing.T) {
	store, err := LoadLibraryFolders(t.TempDir())
	if err != nil {
		t.Fatalf("load library: %v", err)
	}
	calls := 0
	store.SetTurnsExtOnChanged(func() { calls++ })
	if _, err := store.Mutate(LibraryFolderAction{Type: "create", ID: "f1", AgentID: "agent-1", Name: "Docs"}, testLibraryCtx()); err != nil {
		t.Fatalf("create: %v", err)
	}
	if calls != 1 {
		t.Fatalf("hook calls = %d, want 1 after a persisted create", calls)
	}
	// A refused action changes nothing and emits nothing.
	if _, err := store.Mutate(LibraryFolderAction{Type: "create", ID: "f2", AgentID: "agent-1", Name: ""}, testLibraryCtx()); err == nil {
		t.Fatal("invalid create accepted")
	}
	if calls != 1 {
		t.Fatalf("hook calls = %d after refused action, want still 1", calls)
	}
	// RemoveAgent on an agent with folders is a persisted change.
	if err := store.RemoveAgent("agent-1"); err != nil {
		t.Fatalf("remove agent: %v", err)
	}
	if calls != 2 {
		t.Fatalf("hook calls = %d, want 2 after RemoveAgent", calls)
	}
	// RemoveAgent for an agent without folders is a no-op: no fire.
	if err := store.RemoveAgent("ghost"); err != nil {
		t.Fatalf("remove ghost: %v", err)
	}
	if calls != 2 {
		t.Fatalf("hook calls = %d after no-op RemoveAgent, want still 2", calls)
	}
	// Nil detaches; mutations then emit nothing and never panic.
	store.SetTurnsExtOnChanged(nil)
	if _, err := store.Mutate(LibraryFolderAction{Type: "create", ID: "f3", AgentID: "agent-1", Name: "More"}, testLibraryCtx()); err != nil {
		t.Fatalf("create after detach: %v", err)
	}
	if calls != 2 {
		t.Fatalf("detached hook still called: %d", calls)
	}
	// A nil store setter/notify is a no-op.
	var nilStore *LibraryFoldersStore
	nilStore.SetTurnsExtOnChanged(func() { calls++ })
	nilStore.turnsExtNotifyChanged()
	if calls != 2 {
		t.Fatalf("nil store hook fired: %d", calls)
	}
}
