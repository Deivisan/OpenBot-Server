// Package vaultcheck is the hermetic check for the vault surface (P3
// item 3, Vault #13), the Go equivalent of
// packages/server-headless/scripts/vault-check.ts (fork pin
// e65d5921e7).
//
// The Bun check boots the real host and drives HTTP routes. The Go host
// daemon does not wire the Team API yet, so this check exercises the
// real Vault in-process on scratch userData: no network, no external
// password-manager CLI, no real secrets (every value is a test fixture).
//
// What it proves:
//  1. CRUD over obk1: login/card/contact/apiKey saves, summaries
//     that never carry secrets, reveal round-trips, update keeps a
//     secret when the pointer is nil and clears it on an empty
//     string, kind-mismatch and unknown-id refusals, delete, and
//     persistence across a reload (the same key file opens the
//     sealed values).
//  2. Validation: unknown kind, text/notes/password/key limits,
//     card month and number rules, apiKey name pattern, agent-scope
//     limits.
//  3. Card derivation: brand detection (visa/mastercard/amex/
//     discover/unknown) and last4 from the number.
//  4. TOTP (RFC 6238): the codes route returns the Appendix B vector
//     (t=59 -> 94287082, period 30, 1000 ms remaining), advances
//     across a period boundary, and skips items with a bad two-step
//     key instead of failing the list.
//  5. Unreadable store: corrupt JSON and wrong version both report
//     unreadable, block saves/reveals, and Reset recovers to ready.
//  6. Password managers: all three external managers report honest
//     disconnected, in contract order, with empty methods and vault
//     names and no sign-in URL, counts or errors.
//
// Route-level behaviour (vault routes, login, control socket) belongs
// to the wiring step: the vault is not in the Go daemon yet. The exact
// Bun vault store file name is unconfirmed (see the vault package
// doc.go); this check proves the Go store's own round-trip, not byte
// compatibility with a Bun-written vault.json.
package vaultcheck
