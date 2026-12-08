// Package connectors is the Go host's connector surface (P3 item 4,
// Conectores #14): GitHub via device flow, messaging drivers
// (Slack/Discord/Telegram/WhatsApp), and channels pass-through.
//
// Sources of truth (see docs/go-migration-prompt.md):
//   - Contracts: packages/contracts/src/team-protocol/connectors-v1.ts
//     (capability `connectors-v1`, 12 routes) and
//     whatsapp-connector-v1.ts (capability `whatsapp-connector-v1`,
//     13 routes), fork pin e65d5921e7. WhatsApp has no `status` route;
//     the app probes `link/state` instead.
//   - Reference behavior: the Bun host (src/main/github-device-flow.ts,
//     github-connector-service.ts, github-connector-config.ts,
//     team-api/route-connectors.ts in the fork, same pin).
//   - Blueprint: the Rust host's honest-disconnected shapes
//     (branch `rust`, crates/openbot-features-c/src/connectors.rs).
//
// Honesty rules, same as the rest of the host:
//   - A route is served only when it can answer in contract shape. A
//     connector with no credentials answers its honest disconnected
//     shape (GitHub `disconnected`, WhatsApp link `idle`, messaging
//     overview with an empty connection list); an action that needs a
//     credential the host does not have answers an honest 400
//     `unsupported`, never a fabricated success.
//   - Neither capability is announced: `connectors-v1` and
//     `whatsapp-connector-v1` stay out of the compatibility list until a
//     real producer exists (a stored GitHub token, a configured relay
//     for messaging connect, a WhatsApp runtime for link). The
//     coordinator adds both capability definitions to the teamapi
//     manifest with Announced=false at merge time; Routes returns the
//     route table with the Capability field set so the guard can check
//     them once they are announced.
//   - The GitHub verification URI is returned to the app so the user can
//     open it; the host never opens a browser and never logs the device
//     code (only the user code and the verification URI are loggable).
//   - No real credential appears in tests: the GitHub flow is tested
//     against an httptest server and the token store is in-memory or a
//     temp-dir file.
package connectors
