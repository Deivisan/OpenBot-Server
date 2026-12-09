// Re-audit of the pinned extras table (baseline_extras_caps.go,
// lane baseline_extras, 68 rows frozen over a 195-capability dump)
// against the current dump (lane baseline_reaudit; full evidence in
// docs/lanes/baseline_reaudit.md). This file pins the ruling as
// data, exactly like its predecessor: it announces nothing,
// attaches nothing, and changes no behavior. It exists so the
// extras that entered after the first audit are not mistaken for
// undocumented drift and "fixed" by unannouncing real producers.
//
// Method (fork Deivisan/openbot @ 5221b9a222; fresh dump by this
// lane with the gate's own build+dump commands, 249 capabilities,
// byte-identical to /tmp/opencode/caps.txt at measurement time):
//
//   - extras = dump minus the Bun-proposed p10 set (194) = 82
//     names (194 ruler: docs/bun-proposed-capabilities.md).
//   - The pinned table covers 68 of them; every one is still in
//     the dump and still outside p9/p10. The remaining 14 entered
//     after the first audit: the three named in the lane brief
//     (acp-registry-v1, email-domain-rules-v1,
//     email-multi-account-v1), six more already present by the
//     243-capability dump (email-files-v1, email-suggest-v1,
//     email-sync-v1, mcp-access-v1, mcp-servers-v1,
//     routine-results-v1, workflows-chats-v1, workflows-github-v1,
//     workflows-portable-v1 — nine counting the brief's email
//     pair) and the last two, mcp-sign-in-v1 and
//     mcp-sign-in-app-v1, between the 243 and 249 dumps.
//   - 14/14 are registry strings in TEAM_CAPABILITY_REGISTRY
//     (packages/contracts/src/team-protocol/current.ts; placements
//     ALL/ALL_BOOTSTRAP count as since 1): none is fabricated by
//     Go and none is a baseline literal. mcp-servers-v1 is a const
//     from ipc-mcp-servers.ts, not a bare literal.
//   - 14/14 have an explicit case in #servedCapabilities
//     (src/main/team-api-server.ts) gated on an option the Bun
//     headless host never passes to the TeamApiServer
//     (packages/server-headless/src/main.ts:1088; the headless
//     "mcpServers: () => []" at :662 feeds the AgentService, not
//     the team API) and the desktop host always passes
//     (src/main/application-services.ts). So every new extra is
//     legitimately "ahead" of the headless set
//     (docs/go-parity-inventory.md §1.1), provided the Go producer
//     behind it is real — which the per-capability audit in the
//     lane report verified (attach gates announce only with a
//     non-nil producer; the 249 dump announces all 14).
//   - Bun-proposed-at-another-protocol: none (p9 ⊂ p10).
//
// Classes (same taxonomy as baseline_extras_caps.go):
//
//   - BaselineExtraAhead: served routes with a real producer; Bun
//     gates the capability on the BunGate option.
//   - BaselineExtraMarker: intentional zero-route marker whose
//     producer rides an already-served surface. The one here is
//     workflows-chats-v1 (its contract module exports only the
//     constant; it announces iff workflows && routineResults are
//     served, workflow_producers_caps.go).
//
// Documented divergences that do NOT change a verdict:
//
//   - email-domain-rules-v1 / email-multi-account-v1: real only
//     through the IMAP seams (Dial/Access/SMTP) the daemon wires
//     (email_attach_wiring.go); the dump log confirms them
//     announced through that chain.
//   - mcp-sign-in-v1 / mcp-sign-in-app-v1: the OAuth machine is
//     real (mcp_signin_oauth.go) but needs a browser opener at
//     flow time; without one the flow fails honestly per call,
//     never a fabricated success (mcp_signin_attach.go). Older
//     headers claiming they "stay unannounced" are stale.
//
// BaselineReauditIndevidos is the flip point, mirroring
// BaselineExtraIndevidos: empty today because no new extra is
// announced without a producer. Re-audit trigger: the dump or the
// Bun-proposed p10 set changes.
package teamapi

// baselineReauditExtras is the pinned re-audit addendum, sorted by
// name: the 14 capabilities the current dump announces outside the
// Bun-proposed protocol-10 set that the original 68-row table does
// not cover (see the file header for method and evidence).
var baselineReauditExtras = []BaselineExtra{
	{Name: "acp-registry-v1", Class: BaselineExtraAhead, BunGate: "admin.acpRegistry", Since: 7},
	{Name: "email-domain-rules-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
	{Name: "email-files-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
	{Name: "email-multi-account-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
	{Name: "email-suggest-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
	{Name: "email-sync-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
	{Name: "mcp-access-v1", Class: BaselineExtraAhead, BunGate: "mcpServers+mcpAccess", Since: 9},
	{Name: "mcp-servers-v1", Class: BaselineExtraAhead, BunGate: "mcpServers", Since: 1},
	{Name: "mcp-sign-in-app-v1", Class: BaselineExtraAhead, BunGate: "mcpServers+mcpSignIns", Since: 7},
	{Name: "mcp-sign-in-v1", Class: BaselineExtraAhead, BunGate: "mcpServers+mcpSignIns", Since: 1},
	{Name: "routine-results-v1", Class: BaselineExtraAhead, BunGate: "admin.routineResults", Since: 7},
	{Name: "workflows-chats-v1", Class: BaselineExtraMarker, BunGate: "workflows+admin.routineResults", Since: 9},
	{Name: "workflows-github-v1", Class: BaselineExtraAhead, BunGate: "workflows.github", Since: 9},
	{Name: "workflows-portable-v1", Class: BaselineExtraAhead, BunGate: "workflows.files", Since: 10},
}

// BaselineReauditExtras returns the re-audited addendum table (a
// copy; the caller may sort or filter it freely).
func BaselineReauditExtras() []BaselineExtra {
	out := make([]BaselineExtra, len(baselineReauditExtras))
	copy(out, baselineReauditExtras)
	return out
}

// BaselineReauditExtraNames returns the 14 re-audited extra names,
// sorted.
func BaselineReauditExtraNames() []string {
	names := make([]string, len(baselineReauditExtras))
	for i, extra := range baselineReauditExtras {
		names[i] = extra.Name
	}
	return names
}

// BaselineReauditUnionNames returns the full audited extras set —
// the original pinned 68 (BaselineExtraNames) plus this addendum's
// 14, merged and sorted: the 82 extras of the 249-capability dump
// frozen by this audit. The two tables are disjoint by
// construction; the integrity test fails if they ever overlap.
func BaselineReauditUnionNames() []string {
	// Both inputs are sorted, so a two-pointer merge keeps this
	// allocation-light and stable (no sort import needed).
	left, right := BaselineExtraNames(), BaselineReauditExtraNames()
	merged := make([]string, 0, len(left)+len(right))
	i, j := 0, 0
	for i < len(left) && j < len(right) {
		if left[i] < right[j] {
			merged = append(merged, left[i])
			i++
		} else {
			merged = append(merged, right[j])
			j++
		}
	}
	merged = append(merged, left[i:]...)
	merged = append(merged, right[j:]...)
	return merged
}

// BaselineReauditIndevidos lists the re-audited extras found
// announced without a producer. The 2026-12-09 re-audit found
// none (see the file header): every new extra is served with a
// real producer or, for workflows-chats-v1, an intentional marker
// riding the routine-results surface. The coordinator flips an
// entry here only together with the unannounce in the owning
// attach, in the same batch as a re-audit — and merges it into
// baseline_extras_caps.go in that same batch.
func BaselineReauditIndevidos() []string {
	return nil
}
