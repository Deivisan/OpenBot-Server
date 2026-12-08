// Package store is the Go host's access layer to the userData files the Bun
// host reads and writes: the SQLite projections database (openbot.db) and
// the obk1-encrypted JSON stores (credentials, vault, connectors).
//
// Sources of truth (see docs/go-migration-prompt.md, decision 7 — data
// compatibility is P0):
//   - SQLite layout: the Bun DatabaseCore (src/backend/database/database-core.ts
//     in the fork, pin e65d5921e7) opens <userData>/openbot.db; the Rust
//     blueprint's db_path (crates/openbot-core/src/rpc_shared.rs) resolves
//     the same file, with the .config/OpenBot fallback.
//   - Cipher: the obk1 envelope in src/main/secret-storage-cipher.ts (fork,
//     same pin). On the headless Linux host Electron safeStorage is
//     unavailable, so the file-key path is the only one.
//   - JSON stores seal values as base64 of the raw envelope
//     (cipher.encrypt(x).toString("base64")), e.g. provider-credential-store.ts.
//
// The Bun-written fixture proof (fixture Bun→Go and Go→Bun in both
// directions) is pending: the orchestrator provides a fixture written by
// the Bun host. This package implements the codec and proves the byte
// layout against the TypeScript construction in obk1_test.go.
package store
