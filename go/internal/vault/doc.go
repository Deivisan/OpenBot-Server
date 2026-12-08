// Package vault is the Go host's local vault: CRUD over obk1-sealed JSON
// items plus honest disconnected status for the external password managers
// (Bitwarden, 1Password, ProtonPass).
//
// Wire shapes follow the fork contracts (pin e65d5921e7):
//   - packages/contracts/src/ipc-vault.ts (item summaries, save input,
//     limits, card brand rules)
//   - packages/contracts/src/team-protocol/vault-v1.ts .. vault-v4.ts
//     (routes list/save/delete/reveal/reset/codes; v2 adds apiKey, v3 adds
//     two-step codes, v4 adds per-item agent scope)
//   - packages/contracts/src/ipc-password-managers.ts (manager statuses)
//
// Storage: one JSON file, <userData>/vault.json (0600), written atomically
// via store.WriteJSONAtomic. Secrets are sealed individually with the
// shared obk1 file key (store.Cipher.Seal, base64 of the envelope) — the
// same pattern as provider-credential-store.ts in the Bun host.
//
// Open reconciliation: the exact Bun vault store file name and its on-disk
// JSON layout are not visible in the available fork sources (packages/main
// is not in this clone), so vault.json is the assumed name. Before the
// data-compat proof (prompt decision 7), reconcile the file name and layout
// against the real Bun vault store (packages/main vault-store) — the crypto
// format (obk1 envelopes) already matches, so only the file name and layout
// need confirming.
//
// Key management: the obk1 key file is shared with the credentials and
// connectors stores, so this package never rotates the key on its own —
// rotation would invalidate the other stores' sealed values and must be
// coordinated at the store level. New reports the key path and whether the
// key file was just created (MadeKeyFile) for the host to report.
package vault
