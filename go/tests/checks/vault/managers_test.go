package vaultcheck

import (
	"reflect"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

func TestCheckPasswordManagersDisconnected(t *testing.T) {
	managers := vault.DisconnectedManagers()
	want := []vault.PasswordManagerID{
		vault.ManagerOnePassword, vault.ManagerBitwarden, vault.ManagerProtonPass,
	}
	if len(managers) != len(want) {
		t.Fatalf("DisconnectedManagers = %d, want %d", len(managers), len(want))
	}
	for i, id := range want {
		st := managers[i]
		if st.Manager != id {
			t.Fatalf("managers[%d].Manager = %q, want %q", i, st.Manager, id)
		}
		if st.State != vault.ManagerDisconnected {
			t.Fatalf("managers[%d].State = %q, want disconnected", i, st.State)
		}
		if st.Methods == nil || len(st.Methods) != 0 {
			t.Fatalf("managers[%d].Methods = %v, want empty non-nil", i, st.Methods)
		}
		if st.VaultNames == nil || len(st.VaultNames) != 0 {
			t.Fatalf("managers[%d].VaultNames = %v, want empty non-nil", i, st.VaultNames)
		}
		if st.Step != nil || st.SignInURL != nil || st.LoginCount != nil ||
			st.ExpiresAt != nil || st.Error != nil || st.ErrorCode != nil {
			t.Fatalf("managers[%d] carries optional fields: %+v", i, st)
		}
	}

	// The single-manager helper agrees with the list.
	one := vault.DisconnectedManager(vault.ManagerBitwarden)
	if one.Manager != vault.ManagerBitwarden || one.State != vault.ManagerDisconnected {
		t.Fatalf("DisconnectedManager(bitwarden) = %+v", one)
	}
	if !reflect.DeepEqual(one, managers[1]) {
		t.Fatalf("DisconnectedManager(bitwarden) = %+v, want %+v", one, managers[1])
	}
}
