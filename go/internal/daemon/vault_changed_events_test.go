package daemon

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

func TestEmitVaultChangedWithoutBridge(t *testing.T) {
	var logged []string
	d := &Daemon{cfg: Config{Logf: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}}

	// No bridge (remoteGlue is nil): the event goes to the log, like
	// the other changed events, and nothing panics — including the
	// empty-vault state a reset produces.
	d.emitVaultChanged(vault.State{
		Status: vault.StatusReady,
		Items: []vault.ItemSummary{
			{ID: "id-1", Kind: vault.KindLogin},
			{ID: "id-2", Kind: vault.KindCard},
		},
	})
	d.emitVaultChanged(vault.State{Status: vault.StatusReady, Items: []vault.ItemSummary{}})
	if len(logged) != 2 {
		t.Fatalf("logged = %v, want 2 lines", logged)
	}
	if !strings.Contains(logged[0], "vault changed items=2") {
		t.Fatalf("logged[0] = %q, want vault changed items=2", logged[0])
	}
	if !strings.Contains(logged[1], "vault changed items=0") {
		t.Fatalf("logged[1] = %q, want vault changed items=0", logged[1])
	}
}

// TestEmitVaultChangedAsHook pins that the emitter satisfies the
// vault.ChangedHook signature directly (so the daemon wiring is a
// plain method value) and tolerates a zero-value state.
func TestEmitVaultChangedAsHook(t *testing.T) {
	var logged []string
	d := &Daemon{cfg: Config{Logf: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}}
	var hook vault.ChangedHook = d.emitVaultChanged
	hook(vault.State{})
	if len(logged) != 1 || !strings.Contains(logged[0], "vault changed items=0") {
		t.Fatalf("logged = %v, want one vault changed items=0 line", logged)
	}
}
