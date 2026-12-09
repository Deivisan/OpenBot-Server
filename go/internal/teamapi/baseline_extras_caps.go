// Audit of the Go host's announced capabilities that the Bun
// headless host does NOT propose at protocol 10 (lane
// baseline_extras; full evidence in docs/lanes/baseline_extras.md).
// This file pins the ruling as data: it announces nothing, attaches
// nothing, and changes no behavior. Its job is to stop the next
// reader from "fixing" the extras by unannouncing real producers,
// and to force a re-audit the day the proposed set moves.
//
// Method (fork Deivisan/openbot @ 5221b9a222; dump
// /tmp/opencode/caps.txt, 195 capabilities, over HEAD 7cb226d):
//
//   - extras = dump minus the Bun-proposed p10 set (194) =
//     68 names (the inventory's 66 at the 193 dump, plus
//     routine-flows-v1 and routine-recovery-v1, whose daemon
//     attach landed between the two measurements).
//   - 68/68 are strings in TEAM_CAPABILITY_REGISTRY
//     (packages/contracts/src/team-protocol/current.ts): none is
//     fabricated by Go. 0/68 are baseline literals (every one is a
//     *-vN const from its codec module). Since distribution:
//     1→4, 7→20, 9→22, 10→22.
//   - 68/68 have an explicit case in #servedCapabilities
//     (src/main/team-api-server.ts:3595) gated on an option the
//     Bun headless host never passes (packages/server-headless/
//     src/main.ts:1088 and its admin object) and the desktop host
//     always passes (src/main/application-services.ts). So the
//     desktop Bun announces all 68 and the headless Bun announces
//     none of them: every extra is legitimately "ahead" of the
//     headless set (docs/go-parity-inventory.md §1.1), provided
//     the Go producer behind it is real — which the per-capability
//     audit in the lane report verified (inventory §6 DONE rows,
//     plus the email trio and the two routines attaches).
//   - Bun-proposed-at-another-protocol: none. The p9 set is a
//     strict subset of the p10 set (135 ⊂ 194), and no extra is in
//     either.
//
// Classes:
//
//   - BaselineExtraAhead: served routes with a real producer; Bun
//     gates the capability on the BunGate option.
//   - BaselineExtraMarker: intentional zero-route marker (event /
//     side-projection) whose producer rides a surface this host
//     already serves. The six are agent-task-ui-blocks-v1,
//     host-turn-limits-events-v1, attachment-thumbhash-v1 and
//     workflows-{channels,answers,agent-files}-v1.
//
// Documented divergences that do NOT change a verdict (the routes
// are real; the producer is partial next to Bun's):
//
//   - routine-flows-v1: the flow-step handoff sweep that executes
//     steps onward is deferred (routines_rest_caps.go); canvas,
//     positions and links answer over the routines store.
//   - email-order-v1: folder-order accepts every sent path
//     because this host has no IMAP folder cache to filter
//     against (crm_email_wire_caps.go).
//
// BaselineExtraIndevidos is the coordinator's flip point: today it
// is empty because no extra is announced without a producer. If a
// future audit finds one, list it there, unannounce it in its
// owning attach (coordinator line — the defs live in teamapi.go
// capabilityDefs and the With* attaches), and move this table in
// the same batch. Re-audit trigger: the dump or the Bun-proposed
// p10 set changes (docs/bun-proposed-capabilities.md).
package teamapi

// BaselineExtraClass is the audit verdict of one extra.
type BaselineExtraClass string

const (
	// BaselineExtraAhead: legitimate ahead-of-headless capability
	// with served routes and a real producer (Bun desktop
	// announces it behind the BunGate option).
	BaselineExtraAhead BaselineExtraClass = "ahead"
	// BaselineExtraMarker: intentional zero-route marker whose
	// producer rides an already-served surface.
	BaselineExtraMarker BaselineExtraClass = "marker"
)

// BaselineExtra is one audited extra: its name, its verdict class,
// the #servedCapabilities option that gates it off in the Bun
// headless host (short form, without the this.#options. prefix;
// "+" joins a compound gate), and its registry since-protocol.
type BaselineExtra struct {
	Name    string
	Class   BaselineExtraClass
	BunGate string
	Since   int
}

// baselineExtras is the pinned audit table, sorted by name: the
// 68 capabilities the Go dump announces outside the Bun-proposed
// protocol-10 set (see the file header for method and evidence).
var baselineExtras = []BaselineExtra{
	{Name: "agent-access-v1", Class: BaselineExtraAhead, BunGate: "agentAccess", Since: 7},
	{Name: "agent-admin-v1", Class: BaselineExtraAhead, BunGate: "admin.agents", Since: 1},
	{Name: "agent-archived-threads-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 10},
	{Name: "agent-backup-model-effort-v1", Class: BaselineExtraAhead, BunGate: "admin.agentHost", Since: 10},
	{Name: "agent-backup-models-v1", Class: BaselineExtraAhead, BunGate: "admin.agentHost", Since: 7},
	{Name: "agent-builtin-memory-v1", Class: BaselineExtraAhead, BunGate: "admin.agentHost", Since: 10},
	{Name: "agent-defaults-v1", Class: BaselineExtraAhead, BunGate: "admin.agentDefaults", Since: 9},
	{Name: "agent-fast-mode-v1", Class: BaselineExtraAhead, BunGate: "admin.agentHost", Since: 9},
	{Name: "agent-hidden-v1", Class: BaselineExtraAhead, BunGate: "hiddenAgents", Since: 7},
	{Name: "agent-host-settings-v1", Class: BaselineExtraAhead, BunGate: "admin.agentHost", Since: 1},
	{Name: "agent-instructions-v1", Class: BaselineExtraAhead, BunGate: "admin.instructions", Since: 9},
	{Name: "agent-memory-limit-v1", Class: BaselineExtraAhead, BunGate: "admin.memoryLimit", Since: 7},
	{Name: "agent-new-chat-v1", Class: BaselineExtraAhead, BunGate: "admin.agentHost", Since: 9},
	{Name: "agent-notification-levels-v1", Class: BaselineExtraAhead, BunGate: "agentNotificationLevels", Since: 9},
	{Name: "agent-plan-card-v1", Class: BaselineExtraAhead, BunGate: "admin.agentHost", Since: 9},
	{Name: "agent-queue-task-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 9},
	{Name: "agent-session-settings-v1", Class: BaselineExtraAhead, BunGate: "admin.sessionSettings", Since: 7},
	{Name: "agent-speed-v1", Class: BaselineExtraAhead, BunGate: "admin.agentHost", Since: 9},
	{Name: "agent-task-limit-v1", Class: BaselineExtraAhead, BunGate: "admin.agentHost", Since: 7},
	{Name: "agent-task-ui-blocks-v1", Class: BaselineExtraMarker, BunGate: "agentTasks", Since: 7},
	{Name: "agent-tasks-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 7},
	{Name: "agent-thread-branches-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 9},
	{Name: "agent-thread-files-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 7},
	{Name: "agent-thread-pages-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 9},
	{Name: "agent-thread-queue-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 9},
	{Name: "agent-thread-reads-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 7},
	{Name: "agent-thread-replies-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 9},
	{Name: "agent-threads-v1", Class: BaselineExtraAhead, BunGate: "agentTasks", Since: 7},
	{Name: "attachment-preview-v1", Class: BaselineExtraAhead, BunGate: "attachmentPreviews", Since: 10},
	{Name: "attachment-thumbhash-v1", Class: BaselineExtraMarker, BunGate: "attachmentPreviews.thumbhash", Since: 10},
	{Name: "background-processes-v1", Class: BaselineExtraAhead, BunGate: "backgroundProcesses", Since: 9},
	{Name: "browsing-memory-v1", Class: BaselineExtraAhead, BunGate: "admin.browsingMemory", Since: 9},
	{Name: "cache-expiry-compaction-v1", Class: BaselineExtraAhead, BunGate: "admin.cacheExpiryCompaction", Since: 10},
	{Name: "context-compaction-sizes-v1", Class: BaselineExtraAhead, BunGate: "admin.contextCompactionSizes", Since: 10},
	{Name: "email-order-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
	{Name: "email-signature-cards-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
	{Name: "email-templates-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
	{Name: "events-v1", Class: BaselineExtraAhead, BunGate: "events", Since: 1},
	{Name: "host-agent-limit-v1", Class: BaselineExtraAhead, BunGate: "admin.agentLimit", Since: 10},
	{Name: "host-personality-v1", Class: BaselineExtraAhead, BunGate: "admin.personality", Since: 9},
	{Name: "host-timezone-v1", Class: BaselineExtraAhead, BunGate: "admin.timezone", Since: 7},
	{Name: "host-turn-limits-events-v1", Class: BaselineExtraMarker, BunGate: "admin.turnLimits", Since: 10},
	{Name: "host-turn-limits-v1", Class: BaselineExtraAhead, BunGate: "admin.turnLimits", Since: 9},
	{Name: "local-servers-v1", Class: BaselineExtraAhead, BunGate: "admin.localServers", Since: 9},
	{Name: "machine-resources-v1", Class: BaselineExtraAhead, BunGate: "machine", Since: 7},
	{Name: "media-approval-credits-v1", Class: BaselineExtraAhead, BunGate: "admin.mediaApprovalCredits", Since: 10},
	{Name: "memory-review-v1", Class: BaselineExtraAhead, BunGate: "admin.memoryReview", Since: 7},
	{Name: "notification-rules-v1", Class: BaselineExtraAhead, BunGate: "notificationRules", Since: 10},
	{Name: "prompt-cache-ttl-pi-v1", Class: BaselineExtraAhead, BunGate: "admin.promptCacheTtl", Since: 10},
	{Name: "prompt-cache-ttl-v1", Class: BaselineExtraAhead, BunGate: "admin.promptCacheTtl", Since: 7},
	{Name: "remote-chat-content-v1", Class: BaselineExtraAhead, BunGate: "admin.remoteChatContent", Since: 10},
	{Name: "routine-flows-v1", Class: BaselineExtraAhead, BunGate: "routineFlows", Since: 7},
	{Name: "routine-recovery-v1", Class: BaselineExtraAhead, BunGate: "events", Since: 7},
	{Name: "shared-tables-v1", Class: BaselineExtraAhead, BunGate: "admin.sharedTables", Since: 1},
	{Name: "storage-channel-v1", Class: BaselineExtraAhead, BunGate: "storage+channels", Since: 9},
	{Name: "storage-disk-v1", Class: BaselineExtraAhead, BunGate: "storage", Since: 7},
	{Name: "storage-user-files-v1", Class: BaselineExtraAhead, BunGate: "storage", Since: 9},
	{Name: "webhook-domain-v1", Class: BaselineExtraAhead, BunGate: "events", Since: 10},
	{Name: "webhook-sender-secret-v1", Class: BaselineExtraAhead, BunGate: "events", Since: 9},
	{Name: "webhook-tests-v1", Class: BaselineExtraAhead, BunGate: "events", Since: 7},
	{Name: "workflow-folders-v1", Class: BaselineExtraAhead, BunGate: "workflows+workflowFolders", Since: 10},
	{Name: "workflows-agent-files-v1", Class: BaselineExtraMarker, BunGate: "workflows", Since: 10},
	{Name: "workflows-answers-v1", Class: BaselineExtraMarker, BunGate: "workflows", Since: 10},
	{Name: "workflows-channels-v1", Class: BaselineExtraMarker, BunGate: "workflows", Since: 9},
	{Name: "workflows-media-v1", Class: BaselineExtraAhead, BunGate: "workflows", Since: 9},
	{Name: "workflows-pause-v1", Class: BaselineExtraAhead, BunGate: "workflows", Since: 10},
	{Name: "workflows-step-settings-v1", Class: BaselineExtraAhead, BunGate: "workflows", Since: 10},
	{Name: "workflows-v1", Class: BaselineExtraAhead, BunGate: "workflows", Since: 7},
}

// BaselineExtras returns the audited extras table (a copy; the
// caller may sort or filter it freely).
func BaselineExtras() []BaselineExtra {
	out := make([]BaselineExtra, len(baselineExtras))
	copy(out, baselineExtras)
	return out
}

// BaselineExtraNames returns the 68 audited extra names, sorted.
func BaselineExtraNames() []string {
	names := make([]string, len(baselineExtras))
	for i, extra := range baselineExtras {
		names[i] = extra.Name
	}
	return names
}

// BaselineExtraIndevidos lists the extras the audit found
// announced without a producer. The 2026-12-09 audit found none
// (see the file header): every extra is either served with a real
// producer or an intentional marker riding one. The coordinator
// flips an entry here only together with the unannounce in the
// owning attach, in the same batch as a re-audit.
func BaselineExtraIndevidos() []string {
	return nil
}
