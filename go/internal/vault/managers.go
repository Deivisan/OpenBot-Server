package vault

// Password manager (external) status, mirroring
// packages/contracts/src/ipc-password-managers.ts. The headless host has
// no external password-manager CLI, so every manager reports honest
// "disconnected" — never a fake connected state. If an external connector
// CLI appears later, the connect path belongs here, behind a real producer.

// PasswordManagerID is one of the contract's PASSWORD_MANAGER_IDS.
type PasswordManagerID string

const (
	ManagerOnePassword PasswordManagerID = "onepassword"
	ManagerBitwarden   PasswordManagerID = "bitwarden"
	ManagerProtonPass  PasswordManagerID = "protonpass"
)

// PasswordManagerState is one of the contract's PASSWORD_MANAGER_STATES.
type PasswordManagerState string

const (
	ManagerDisconnected PasswordManagerState = "disconnected"
	ManagerSigningIn    PasswordManagerState = "signing-in"
	ManagerConnected    PasswordManagerState = "connected"
	ManagerFailed       PasswordManagerState = "failed"
)

// PasswordManagerStatus is the contract's PasswordManagerStatus shape.
type PasswordManagerStatus struct {
	Manager    PasswordManagerID    `json:"manager"`
	State      PasswordManagerState `json:"state"`
	Step       *string              `json:"step"`
	Methods    []string             `json:"methods"`
	SignInURL  *string              `json:"signInUrl"`
	VaultNames []string             `json:"vaultNames"`
	LoginCount *int                 `json:"loginCount"`
	ExpiresAt  *int64               `json:"expiresAt"`
	Error      *string              `json:"error"`
	ErrorCode  *string              `json:"errorCode"`
}

// DisconnectedManager returns the honest disconnected status for one
// manager (mirrors disconnectedPasswordManager in
// ipc-password-managers.ts).
func DisconnectedManager(id PasswordManagerID) PasswordManagerStatus {
	return PasswordManagerStatus{
		Manager:    id,
		State:      ManagerDisconnected,
		Methods:    []string{},
		VaultNames: []string{},
	}
}

// DisconnectedManagers returns the disconnected status for all three
// external managers, in the contract's PASSWORD_MANAGER_IDS order.
func DisconnectedManagers() []PasswordManagerStatus {
	return []PasswordManagerStatus{
		DisconnectedManager(ManagerOnePassword),
		DisconnectedManager(ManagerBitwarden),
		DisconnectedManager(ManagerProtonPass),
	}
}
