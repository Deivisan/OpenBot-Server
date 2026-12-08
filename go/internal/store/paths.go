package store

import (
	"os"
	"path/filepath"
)

// File names shared with the Bun host and the Rust blueprint.
const (
	// DBFileName is the SQLite projections database.
	DBFileName = "openbot.db"
	// KeyFileName is the obk1 file-key file.
	KeyFileName = "secret-storage.key"
	// SchemaVersion is AGENT_DATABASE_SCHEMA_VERSION in the Bun
	// agent-database-protocol (and SCHEMA_VERSION in agent-database-host).
	SchemaVersion = 1
)

// UserDataDir mirrors the Bun headless host (packages/server-headless/src/main.ts):
// OPENBOT_HEADLESS_USER_DATA, default ~/.config/openbot-headless-test.
// On the device the controller always sets the env var to the real userData.
func UserDataDir() string {
	if dir := os.Getenv("OPENBOT_HEADLESS_USER_DATA"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".config", "openbot-headless-test")
	}
	return filepath.Join(home, ".config", "openbot-headless-test")
}

// DBPath resolves the SQLite file for a userData dir, mirroring the Rust
// host's db_path (crates/openbot-core/src/rpc_shared.rs): when userData is a
// file it IS the database; otherwise <userData>/openbot.db when it exists,
// <userData>/.config/OpenBot/openbot.db when that exists, else
// <userData>/openbot.db (to be created).
func DBPath(userData string) string {
	if fi, err := os.Stat(userData); err == nil && !fi.IsDir() {
		return userData
	}
	direct := filepath.Join(userData, DBFileName)
	if _, err := os.Stat(direct); err == nil {
		return direct
	}
	nested := filepath.Join(userData, ".config", "OpenBot", DBFileName)
	if _, err := os.Stat(nested); err == nil {
		return nested
	}
	return direct
}

// KeyPath is the obk1 key file: <userData>/secret-storage.key, the same path
// the Bun host passes to createSecretStorage.
func KeyPath(userData string) string {
	return filepath.Join(userData, KeyFileName)
}
