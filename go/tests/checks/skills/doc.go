// Package skillscheck is the hermetic check for the skills surface (P3
// item 1, Skills #12), the Go equivalent of
// packages/server-headless/scripts/skills-check.ts (fork pin
// e65d5921e7).
//
// The Bun check boots the real host and drives HTTP routes. The Go host
// daemon does not wire the Team API yet, so this check exercises the
// real service layer in-process on scratch userData, with a fake HTTP
// client standing in for the GitHub API: no network, no real accounts,
// no credentials.
//
// What it proves:
//  1. The library: folder skills (workspace + home) list sorted with
//     agent ids, local bundles resolve with their revision, delete
//     records ids (and removes local dirs), slug-taken detection, and
//     bundle parsing (file inventory skips .git, node_modules,
//     symlinks and .DS_Store).
//  2. Frontmatter: skill validation bounds, markdown parse (name,
//     description, allowed-tools, instructions), slugify (accents,
//     fallback), markdown round-trip and frontmatter value edits.
//  3. The marketplace: install of workspace/home/local skills (with
//     copy, lock and OnChanged), honest refusals (unknown id,
//     versioned install, missing agent), install conflict and
//     replace, enable/disable as a lock flag (chat-tags exclusion),
//     uninstall keeps the folder skill, and chat-tags problem
//     filtering.
//  4. Managed skills: the three bundled slugs, sync into both
//     folders with ownership markers, idempotent re-sync, and
//     collision preservation.
//  5. The learner: create publishes + installs, duplicate slug
//     conflicts, revise advances the revision (stale/ahead conflict),
//     read, managed-slug refusal, missing installer refusal.
//  6. Learning preference + suggestions: default mode, set/round-trip,
//     invalid mode refusal, corrupt file falls back to default,
//     suggestion save idempotence and identifier validation.
//  7. Events: skills-changed build/parse round-trip and validation.
//  8. GitHub: tree and blob reads through a fake API (contents +
//     commits), 404 and malformed-link refusals, best-effort commit
//     info, dirs without SKILL.md skipped.
//  9. Capabilities and routes: the six capabilities and the ten
//     route paths this package serves.
//
// Route-level behaviour (400 without capability, login, control
// socket) belongs to the wiring step: the routes are not in the Go
// daemon yet. `modified` is not detected by the host (no bundle-hash
// verification) and enable/disable is a lock flag, not a folder move
// (see the skills package doc.go); this check proves the wire shape
// is the same either way.
package skillscheck
