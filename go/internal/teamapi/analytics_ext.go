// Analytics extensions (lane analytics2): the Bun-proposed
// baseline literals agent-analytics and host-analytics with a real
// producer, plus the explicit deferral of agent-activity,
// agent-runtime-snapshots, agent-duplication and
// agent-profile-generation (defs ensured, never announced — see the
// activation conditions at the bottom of this header). Entry point:
// WithAnalyticsExt (the With* pattern: append routes, ensure the
// manifest entry idempotently, announce only with a complete
// producer). The daemon wiring is a coordinator line.
//
// Pin evidence (fork Deivisan/openbot @ 5221b9a222):
//
//   - Literals: packages/contracts/src/team-protocol/current.ts:685-686
//     (agent-analytics, host-analytics) and :358 (agent-activity =
//     TEAM_AGENT_ACTIVITY_CAPABILITY), :659 (agent-runtime-snapshots),
//     :668 (agent-duplication), :684 (agent-profile-generation).
//     The baseline lane (baseline_caps_ext.go) already ensured their
//     manifest entries unannounced; this file announces the two
//     analytics literals once their producer is real.
//   - Routes: src/main/team-api/route-agents.ts:139-160 (host: GET
//     /v1/analytics, capability gate, agentId filter with 404 for an
//     unknown agent except the workflows pseudo-agent for
//     workflows-capable peers, skills stripped from the answer,
//     openbot:workflows rows filtered for peers without
//     workflows-v1) and :267-285 (agent: GET /v1/agents/{id}/analytics,
//     capability gate, 404 before the range parse, no agent-level
//     requirement on GET). Neither route is admin-only in the Bun.
//   - Shapes: ipc-agent-analytics.ts (AnalyticsTotals/Day/Model/
//     Agent/ProviderDay, parseAnalyticsRange :134-147 with its exact
//     error texts, 367-day cap, decodeUsageTokens strictness),
//     ipc-host-analytics.ts (HostAnalyticsInput/HostAnalytics),
//     team-protocol/analytics-v1.ts and host-analytics-v1.ts (the v1
//     wire decoders — providerDaily carries no cachedInput there).
//   - Producer: src/backend/database/usage-report.ts (readUsageReport
//     aggregation) over agent_usage_records / agent_usage_activity /
//     agent_usage_skill_loads (migrations 0015/0058) with
//     collectionStartedAt from schema_migrations v15; writers in
//     src/backend/database/agent-usage.ts (record/startTurn/
//     recordUsageMessage/recordSkillLoad).
//
// Go mapping:
//
//   - The SQLStore is the seam (AnalyticsExtStore, implemented by
//     *SQLStore below): it reads the SAME agent_usage_* tables the
//     Bun host writes in the shared userData SQLite file and ports
//     readUsageReport bucket-for-bucket (day buckets seeded for the
//     whole range, model/agent/provider-day buckets created by every
//     in-range record or activity row, missingUsageTurns =
//     activity turns without a token-reporting record, updatedAt =
//     max recorded_at/occurred_at over in-scope rows).
//   - Announce policy (the repo invariant: route + producer +
//     hermetic test): WithAnalyticsExt announces agent-analytics and
//     host-analytics only when the store implements the seam AND the
//     database carries the v15 analytics schema at attach time (the
//     same row Bun's collectionStartedAt needs; without it the Bun
//     report throws "Analytics schema is unavailable." and the Go
//     handlers answer the equivalent 500 instead of a fabricated
//     timestamp). The routes attach either way and answer the Bun
//     gates honestly.
//   - Cost: only the stored estimated_cost_usd is summed; a NULL
//     stored cost counts as unpriced. The Bun fallback pricing table
//     (usage-pricing.ts estimateUsageCost) is NOT ported: it holds no
//     opencode: prices (this host's only provider), so for
//     opencode rows the fallback is null anyway; the divergence
//     only touches legacy claude/codex/grok/antigravity rows whose
//     Bun record-time estimate was null but whose read-time estimate
//     would price (counted unpriced here).
//   - Go-era turns: the Go turn driver does not yet write
//     agent_usage_* rows (no usage recording in internal/turns or
//     internal/acp — the deferred producer of lane usage2), so the
//     report aggregates exactly what the Bun host recorded in the
//     shared DB. Writing usage samples from the turn driver
//     (AgentUsage.record/startTurn/recordUsageMessage parity) is the
//     activation trigger for live Go-era numbers; it belongs to a
//     turns-lane change, not to this read-side lane.
//
// Deferred (defs ensured by ensureCapabilityDefLocked below, NEVER
// announced here; coordinator flips the announce in the same batch
// that lands the producer):
//
//   - agent-activity: event marker for turn-progress events
//     (team-api-server.ts:4242 maps the event type to the
//     capability). The Bun emitter is
//     turn-lifecycle.ts:4902-4923 (#emitTurnProgress: detail text,
//     running = any open tool call, activity/error/retry).
//     AnalyticsExtTurnProgressEvent below is the pure wire shape +
//     builder seam; this host's turn driver emits
//     turn-started/agent_message_chunk/turn-completed and no
//     turn-progress, so there is no emitter to announce. Trigger:
//     the turns driver emits turn-progress (from ACP tool-call
//     updates) through the bridge event sink.
//   - agent-runtime-snapshots: event marker for runtime-snapshot
//     events and runtime-snapshot-request control frames
//     (team-api-server.ts:4243,2836). The Go host emits no runtime
//     snapshots and the sync transport answers false to the control
//     request (remote/sync_transport.go DecodeSyncControlFrame).
//     Trigger: a snapshot producer (daemon/turns) plus the
//     transport answering the request (same lane as
//     context-usage-v1, usage_ext.go).
//   - agent-duplication: POST /v1/agents/{id}/duplicate
//     (route-agents.ts:298-300) whose Bun producer copies the
//     workspace and avatar, uniquifies the name, records an
//     operation receipt and mutates the sidebar layout
//     (agent-store.ts:402-574, duplication-gate.ts). This host has
//     no agent-creation producer (no POST /v1/agents route, no
//     store writer for projection_agents; extras.AgentCreator is a
//     seam with no daemon implementation), so a DB-only clone would
//     fabricate the surface. Trigger: the agent-creation lane.
//   - agent-profile-generation: POST /v1/agents/profile/generate
//     (an LLM draft call, profile-generation.ts:46) and /save
//     (create/update the agent from the draft,
//     agent-service.ts:3978; shapes ipc-agent-profile.ts). The
//     save half needs the same missing creation producer; the
//     generate half needs a turn-driver-backed draft generator.
//     Trigger: creation producer + generator seam.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Analytics capability and route names (the baseline literals).
const (
	// AnalyticsExtWorkflowsUsageID is the pseudo-agent the Bun host
	// reports workflow token usage under (WORKFLOWS_USAGE_ID,
	// ipc-agent-analytics.ts:37).
	AnalyticsExtWorkflowsUsageID = "openbot:workflows"
)

// AnalyticsExtAgentRoute and AnalyticsExtHostRoute are the two
// analytics HTTP routes (TEAM_API_ROUTES.analytics and the agent
// analytics action, route-agents.ts:139,273).
const (
	AnalyticsExtAgentRoute = "/v1/agents/{id}/analytics"
	AnalyticsExtHostRoute  = "/v1/analytics"
)

// Fixed unsupported texts (Bun source texts,
// error.team.agentAnalyticsUnsupported / hostAnalyticsUnsupported in
// packages/i18n/src/messages/en/error/team.ts).
const (
	analyticsExtAgentUnsupportedText = "Agent analytics is not supported by this client."
	analyticsExtHostUnsupportedText  = "Host analytics is not supported by this client."
)

// ErrAnalyticsSchemaUnavailable marks a database without the Bun
// v15 analytics schema (no schema_migrations row for version 15, or
// missing agent_usage tables): the Bun report throws "Analytics
// schema is unavailable." (usage-report.ts:21-25) and the Go
// handlers surface the equivalent 500 instead of inventing a
// collectionStartedAt.
var ErrAnalyticsSchemaUnavailable = errors.New("analytics schema is unavailable")

// --- wire shapes (ipc-agent-analytics.ts / ipc-host-analytics.ts) --------

// AnalyticsExtUsageTokens is UsageTokens: each bucket nullable; a
// field stays null until some record reports it (the Bun
// emptyAnalyticsTotals semantics).
type AnalyticsExtUsageTokens struct {
	UncachedInput *int64 `json:"uncachedInput"`
	CachedInput   *int64 `json:"cachedInput"`
	CacheCreation *int64 `json:"cacheCreation"`
	Output        *int64 `json:"output"`
}

// AnalyticsExtTotals is AnalyticsTotals.
type AnalyticsExtTotals struct {
	AnalyticsExtUsageTokens
	ProcessedTokens   int64    `json:"processedTokens"`
	EstimatedCostUsd  *float64 `json:"estimatedCostUsd"`
	Sessions          int64    `json:"sessions"`
	UserMessages      int64    `json:"userMessages"`
	AssistantMessages int64    `json:"assistantMessages"`
	Turns             int64    `json:"turns"`
	MissingUsageTurns int64    `json:"missingUsageTurns"`
	UnpricedRecords   int64    `json:"unpricedRecords"`
	IncompleteRecords int64    `json:"incompleteRecords"`
}

// AnalyticsExtDay is AnalyticsDay (totals + date).
type AnalyticsExtDay struct {
	AnalyticsExtTotals
	Date string `json:"date"`
}

// AnalyticsExtModel is AnalyticsModel (totals + provider/model/share).
type AnalyticsExtModel struct {
	AnalyticsExtTotals
	Provider string  `json:"provider"`
	Model    string  `json:"model"`
	Share    float64 `json:"share"`
}

// AnalyticsExtAgentRow is AnalyticsAgent (totals + agentId/share).
type AnalyticsExtAgentRow struct {
	AnalyticsExtTotals
	AgentID string  `json:"agentId"`
	Share   float64 `json:"share"`
}

// AnalyticsExtProviderDay is the v1 wire cell (host-analytics-v1.ts
// drops the ipc cachedInput field on the wire).
type AnalyticsExtProviderDay struct {
	Date             string   `json:"date"`
	Provider         string   `json:"provider"`
	ProcessedTokens  int64    `json:"processedTokens"`
	EstimatedCostUsd *float64 `json:"estimatedCostUsd"`
}

// AnalyticsExtSkill is AnalyticsSkill (host report only; the Bun
// team route strips it — route-agents.ts:155).
type AnalyticsExtSkill struct {
	Skill            string   `json:"skill"`
	Loads            int64    `json:"loads"`
	Tokens           int64    `json:"tokens"`
	EstimatedCostUsd *float64 `json:"estimatedCostUsd"`
	Agents           int64    `json:"agents"`
	Share            float64  `json:"share"`
}

// AnalyticsExtInput is the parsed analytics request (range plus the
// optional agent filter; nil AgentID aggregates the whole host).
type AnalyticsExtInput struct {
	AgentID   *string
	StartDate string
	EndDate   string
	TimeZone  string
}

// AnalyticsExtReport is the store-level host report (HostAnalytics
// minus the wire projections): the handlers strip skills/agents for
// the agent route and skills for the host route exactly like the Bun.
type AnalyticsExtReport struct {
	AgentID             *string
	StartDate           string
	EndDate             string
	TimeZone            string
	CollectionStartedAt string
	UpdatedAt           *string
	Totals              AnalyticsExtTotals
	Daily               []AnalyticsExtDay
	Models              []AnalyticsExtModel
	Agents              []AnalyticsExtAgentRow
	ProviderDaily       []AnalyticsExtProviderDay
	Skills              []AnalyticsExtSkill
}

// AnalyticsExtAgentReport is the AgentAnalytics wire body
// (analytics-v1.ts decoder output).
type AnalyticsExtAgentReport struct {
	AgentID             string              `json:"agentId"`
	StartDate           string              `json:"startDate"`
	EndDate             string              `json:"endDate"`
	TimeZone            string              `json:"timeZone"`
	CollectionStartedAt string              `json:"collectionStartedAt"`
	UpdatedAt           *string             `json:"updatedAt"`
	Totals              AnalyticsExtTotals  `json:"totals"`
	Daily               []AnalyticsExtDay   `json:"daily"`
	Models              []AnalyticsExtModel `json:"models"`
}

// AnalyticsExtHostReport is the HostAnalytics wire body
// (host-analytics-v1.ts decoder output, sans skills the Bun route
// strips). agentId is present only when the request filtered by
// agent.
type AnalyticsExtHostReport struct {
	AgentID             *string                   `json:"agentId,omitempty"`
	StartDate           string                    `json:"startDate"`
	EndDate             string                    `json:"endDate"`
	TimeZone            string                    `json:"timeZone"`
	CollectionStartedAt string                    `json:"collectionStartedAt"`
	UpdatedAt           *string                   `json:"updatedAt"`
	Totals              AnalyticsExtTotals        `json:"totals"`
	Daily               []AnalyticsExtDay         `json:"daily"`
	Models              []AnalyticsExtModel       `json:"models"`
	Agents              []AnalyticsExtAgentRow    `json:"agents"`
	ProviderDaily       []AnalyticsExtProviderDay `json:"providerDaily"`
}

// AnalyticsExtStore is the analytics producer seam (*SQLStore
// implements it). AnalyticsExtSchemaPresent reports whether the
// database carries the Bun v15 analytics schema (the attach-time
// announcement gate); AnalyticsExtReport aggregates the agent_usage_*
// tables (ErrAnalyticsSchemaUnavailable when the schema is absent).
type AnalyticsExtStore interface {
	AnalyticsExtSchemaPresent(ctx context.Context) (bool, error)
	AnalyticsExtReport(ctx context.Context, in AnalyticsExtInput) (AnalyticsExtReport, error)
}

// --- range parsing (ipc-agent-analytics.ts parseAnalyticsRange) ----------

// analyticsExtDateValid mirrors dateValue: the YYYY-MM-DD shape and
// a real calendar date (2026-02-30 is rejected by the round-trip
// check in the Bun; time.Parse rejects it here).
func analyticsExtDateValid(value string) bool {
	if len(value) != 10 || value[4] != '-' || value[7] != '-' {
		return false
	}
	for i, r := range value {
		switch i {
		case 4, 7:
			if r != '-' {
				return false
			}
		default:
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	_, err := time.Parse("2006-01-02", value)
	return err == nil
}

// analyticsExtValidateRange applies parseAnalyticsRange's checks in
// the pin's order (dates, 367-day span, time zone validity) with its
// exact error texts. The timeZone type/length check happens in the
// query parser (the "Invalid analytics request." branch).
func analyticsExtValidateRange(startDate, endDate, timeZone string) error {
	if !analyticsExtDateValid(startDate) || !analyticsExtDateValid(endDate) {
		return errInvalid("Invalid analytics date.")
	}
	start, _ := time.Parse("2006-01-02", startDate)
	end, _ := time.Parse("2006-01-02", endDate)
	if start.After(end) || end.Sub(start) > 366*24*time.Hour {
		return errInvalid("Choose an analytics range of at most 367 days.")
	}
	if timeZone == "" || timeZone == "Local" {
		return errInvalid("Invalid analytics time zone.")
	}
	if _, err := time.LoadLocation(timeZone); err != nil {
		return errInvalid("Invalid analytics time zone.")
	}
	return nil
}

// analyticsExtParseQueryRange reads startDate/endDate/timeZone from
// the query (the Bun route builds the input object from
// searchParams.get, null when absent).
func analyticsExtParseQueryRange(q url.Values) (AnalyticsExtInput, error) {
	var in AnalyticsExtInput
	if !q.Has("timeZone") || utf16Len(q.Get("timeZone")) > 100 {
		return in, errInvalid("Invalid analytics request.")
	}
	in.TimeZone = q.Get("timeZone")
	in.StartDate = q.Get("startDate")
	in.EndDate = q.Get("endDate")
	if err := analyticsExtValidateRange(in.StartDate, in.EndDate, in.TimeZone); err != nil {
		return in, err
	}
	return in, nil
}

// --- handlers ---------------------------------------------------------------

// analyticsExtPeerClaims reports whether the peer claimed the
// capability. A nil claim list (local socket / in-process dispatch)
// passes, the Go-frame adaptation of browserEmptyCapGate.
func analyticsExtPeerClaims(req Request, capability string) bool {
	if req.Peer.Capabilities == nil {
		return true
	}
	for _, claimed := range req.Peer.Capabilities {
		if claimed == capability {
			return true
		}
	}
	return false
}

// analyticsExtAgentHandler serves GET /v1/agents/{id}/analytics.
// Gate order mirrors route-agents.ts:273-284: capability claim,
// agent existence (404 agent_not_found), the range parse. Without
// the seam the route answers the honest 400 unsupported and the
// capability stays unannounced.
func analyticsExtAgentHandler(store Store, seam AnalyticsExtStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := browserEmptyCapGate(req, AgentAnalyticsCapability, analyticsExtAgentUnsupportedText); err != nil {
			return Result{}, err
		}
		if store == nil || seam == nil {
			return Result{}, errUnsupported(analyticsExtAgentUnsupportedText)
		}
		agentID := req.Params["id"]
		if _, found, err := store.Agent(ctx, agentID); err != nil {
			return Result{}, err
		} else if !found {
			return Result{}, errAgentNotFound()
		}
		in, err := analyticsExtParseQueryRange(req.Query)
		if err != nil {
			return Result{}, err
		}
		in.AgentID = &agentID
		report, err := seam.AnalyticsExtReport(ctx, in)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: AnalyticsExtAgentReport{
			AgentID:             agentID,
			StartDate:           report.StartDate,
			EndDate:             report.EndDate,
			TimeZone:            report.TimeZone,
			CollectionStartedAt: report.CollectionStartedAt,
			UpdatedAt:           report.UpdatedAt,
			Totals:              report.Totals,
			Daily:               report.Daily,
			Models:              report.Models,
		}}, nil
	}
}

// analyticsExtHostHandler serves GET /v1/analytics. Gate order
// mirrors route-agents.ts:139-160: capability claim, range parse,
// optional agentId filter validation, agent existence (404, with
// the workflows pseudo-agent exception for workflows-capable
// peers), then the report with skills stripped and the workflows
// row filtered for peers without workflows-v1.
func analyticsExtHostHandler(store Store, seam AnalyticsExtStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := browserEmptyCapGate(req, HostAnalyticsCapability, analyticsExtHostUnsupportedText); err != nil {
			return Result{}, err
		}
		if store == nil || seam == nil {
			return Result{}, errUnsupported(analyticsExtHostUnsupportedText)
		}
		in, err := analyticsExtParseQueryRange(req.Query)
		if err != nil {
			return Result{}, err
		}
		if req.Query.Has("agentId") {
			filter := req.Query.Get("agentId")
			if filter == "" || utf16Len(filter) > 256 {
				return Result{}, errInvalid("Invalid analytics agent filter.")
			}
			in.AgentID = &filter
		}
		workflowsClaimed := analyticsExtPeerClaims(req, WorkflowsCapability)
		if in.AgentID != nil && !(*in.AgentID == AnalyticsExtWorkflowsUsageID && workflowsClaimed) {
			if _, found, err := store.Agent(ctx, *in.AgentID); err != nil {
				return Result{}, err
			} else if !found {
				return Result{}, errAgentNotFound()
			}
		}
		report, err := seam.AnalyticsExtReport(ctx, in)
		if err != nil {
			return Result{}, err
		}
		agents := report.Agents
		if !workflowsClaimed {
			filtered := make([]AnalyticsExtAgentRow, 0, len(agents))
			for _, row := range agents {
				if row.AgentID != AnalyticsExtWorkflowsUsageID {
					filtered = append(filtered, row)
				}
			}
			agents = filtered
		}
		return Result{Status: http.StatusOK, Body: AnalyticsExtHostReport{
			AgentID:             in.AgentID,
			StartDate:           report.StartDate,
			EndDate:             report.EndDate,
			TimeZone:            report.TimeZone,
			CollectionStartedAt: report.CollectionStartedAt,
			UpdatedAt:           report.UpdatedAt,
			Totals:              report.Totals,
			Daily:               report.Daily,
			Models:              report.Models,
			Agents:              agents,
			ProviderDaily:       report.ProviderDaily,
		}}, nil
	}
}

// WithAnalyticsExt attaches the two analytics routes, ensures the
// manifest entries of agent-analytics, host-analytics and the four
// deferred literals (agent-activity, agent-runtime-snapshots,
// agent-duplication, agent-profile-generation — see the file
// header), and announces the analytics pair only when the store
// implements AnalyticsExtStore and the database carries the v15
// analytics schema at attach time. Call it once at startup. It
// returns the capability names it announced, for the daemon to log.
func (r *Router) WithAnalyticsExt(store Store) []string {
	var seam AnalyticsExtStore
	if store != nil {
		seam, _ = store.(AnalyticsExtStore)
	}
	schemaPresent := false
	if seam != nil {
		if present, err := seam.AnalyticsExtSchemaPresent(context.Background()); err == nil && present {
			schemaPresent = true
		}
	}
	routes := []Route{
		{Method: "GET", Pattern: AnalyticsExtAgentRoute, Capability: AgentAnalyticsCapability,
			Handler: analyticsExtAgentHandler(store, seam)},
		{Method: "GET", Pattern: AnalyticsExtHostRoute, Capability: HostAnalyticsCapability,
			Handler: analyticsExtHostHandler(store, seam)},
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, route := range routes {
		found := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				found = true
			}
		}
		if !found {
			r.routes = append(r.routes, route)
		}
	}
	r.ensureCapabilityDefLocked(AgentAnalyticsCapability,
		[]RouteRef{{Method: "GET", Path: AnalyticsExtAgentRoute}})
	r.ensureCapabilityDefLocked(HostAnalyticsCapability,
		[]RouteRef{{Method: "GET", Path: AnalyticsExtHostRoute}})
	// Deferred literals: defs ensured (the baseline lane may have
	// ensured them already — idempotent), never announced here.
	r.ensureCapabilityDefLocked(AgentActivityCapability, nil)
	r.ensureCapabilityDefLocked(AgentRuntimeSnapshotsCapability, nil)
	r.ensureCapabilityDefLocked(AgentDuplicationCapability,
		[]RouteRef{{Method: "POST", Path: "/v1/agents/{id}/duplicate"}})
	r.ensureCapabilityDefLocked(AgentProfileGenerationCapability,
		[]RouteRef{
			{Method: "POST", Path: "/v1/agents/profile/generate"},
			{Method: "POST", Path: "/v1/agents/profile/save"},
		})

	announced := []string{}
	if schemaPresent {
		r.setAnnouncedLocked(AgentAnalyticsCapability)
		r.setAnnouncedLocked(HostAnalyticsCapability)
		announced = append(announced, AgentAnalyticsCapability, HostAnalyticsCapability)
	}
	return announced
}

// --- turn-progress seam (agent-activity, deferred) --------------------------

// AnalyticsExtTurnProgressEvent is the wire shape of the Bun
// turn-progress event (turn-lifecycle.ts #emitTurnProgress): the
// event the agent-activity capability gates (team-api-server.ts:
// 4242). Running is present only while a tool call is open;
// activity/error/retry ride along when set. The Go turn driver does
// not emit this event yet, so the capability stays unannounced; the
// builder is the seam for the turns lane.
type AnalyticsExtTurnProgressEvent struct {
	Type     string  `json:"type"`
	AgentID  string  `json:"agentId"`
	ThreadID string  `json:"threadId"`
	TurnID   string  `json:"turnId"`
	Detail   string  `json:"detail"`
	Running  *bool   `json:"running,omitempty"`
	Activity any     `json:"activity,omitempty"`
	Error    *string `json:"error,omitempty"`
	Retry    any     `json:"retry,omitempty"`
}

// AnalyticsExtNewTurnProgress builds one turn-progress event with
// the Bun emit rules (running only when true, error only when
// non-empty, activity/retry only when non-nil).
func AnalyticsExtNewTurnProgress(agentID, threadID, turnID, detail string, running bool, activity any, errText string, retry any) AnalyticsExtTurnProgressEvent {
	event := AnalyticsExtTurnProgressEvent{
		Type:     "turn-progress",
		AgentID:  agentID,
		ThreadID: threadID,
		TurnID:   turnID,
		Detail:   detail,
		Activity: activity,
		Retry:    retry,
	}
	if running {
		event.Running = &running
	}
	if errText != "" {
		event.Error = &errText
	}
	return event
}

// --- SQLStore producer (usage-report.ts port) -------------------------------

// analyticsExtCollectionStartedAt reads schema_migrations v15
// (usageCollectionStartedAt). found is false when the table or the
// row is absent, or applied_at is empty.
func (s *SQLStore) analyticsExtCollectionStartedAt(ctx context.Context) (string, bool, error) {
	if !s.tableExists(ctx, "schema_migrations") {
		return "", false, nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT applied_at FROM schema_migrations WHERE version = 15 LIMIT 1")
	if err != nil {
		if isNoSuchTable(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if len(rows) == 0 {
		return "", false, nil
	}
	applied := rowString(rows[0], "applied_at")
	return applied, applied != "", nil
}

// AnalyticsExtSchemaPresent implements AnalyticsExtStore.
func (s *SQLStore) AnalyticsExtSchemaPresent(ctx context.Context) (bool, error) {
	_, present, err := s.analyticsExtCollectionStartedAt(ctx)
	return present, err
}

// analyticsExtBucket accumulates one AnalyticsTotals (the Bun
// Bucket): token sums stay nullable until a record reports them.
type analyticsExtBucket struct {
	tokens            AnalyticsExtUsageTokens
	processedTokens   int64
	estimatedCostUsd  *float64
	userMessages      int64
	assistantMessages int64
	unpricedRecords   int64
	incompleteRecords int64
	sessions          map[string]struct{}
	turns             map[string]struct{}
	usageTurns        map[string]struct{}
}

func newAnalyticsExtBucket() *analyticsExtBucket {
	return &analyticsExtBucket{
		sessions:   make(map[string]struct{}),
		turns:      make(map[string]struct{}),
		usageTurns: make(map[string]struct{}),
	}
}

func analyticsExtAddIntPtr(p *int64, v int64) *int64 {
	if p == nil {
		return &v
	}
	*p += v
	return p
}

func analyticsExtAddFloatPtr(p *float64, v float64) *float64 {
	if p == nil {
		return &v
	}
	*p += v
	return p
}

func (b *analyticsExtBucket) addToken(index int, v int64) {
	switch index {
	case 0:
		b.tokens.UncachedInput = analyticsExtAddIntPtr(b.tokens.UncachedInput, v)
	case 1:
		b.tokens.CachedInput = analyticsExtAddIntPtr(b.tokens.CachedInput, v)
	case 2:
		b.tokens.CacheCreation = analyticsExtAddIntPtr(b.tokens.CacheCreation, v)
	default:
		b.tokens.Output = analyticsExtAddIntPtr(b.tokens.Output, v)
	}
	b.processedTokens += v
}

func (b *analyticsExtBucket) finish() AnalyticsExtTotals {
	missing := int64(0)
	for turn := range b.turns {
		if _, ok := b.usageTurns[turn]; !ok {
			missing++
		}
	}
	return AnalyticsExtTotals{
		AnalyticsExtUsageTokens: b.tokens,
		ProcessedTokens:         b.processedTokens,
		EstimatedCostUsd:        b.estimatedCostUsd,
		Sessions:                int64(len(b.sessions)),
		UserMessages:            b.userMessages,
		AssistantMessages:       b.assistantMessages,
		Turns:                   int64(len(b.turns)),
		MissingUsageTurns:       missing,
		UnpricedRecords:         b.unpricedRecords,
		IncompleteRecords:       b.incompleteRecords,
	}
}

type analyticsExtProviderCell struct {
	date            string
	provider        string
	processedTokens int64
	cachedInput     *int64
	estimatedCost   *float64
}

type analyticsExtModelBucket struct {
	provider string
	model    string
	bucket   *analyticsExtBucket
}

// analyticsExtDecodeTokens mirrors decodeUsageTokens: strict —
// every key present, null or a safe non-negative integer.
func analyticsExtDecodeTokens(raw string) (AnalyticsExtUsageTokens, error) {
	var out AnalyticsExtUsageTokens
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var record map[string]any
	if err := dec.Decode(&record); err != nil {
		return out, fmt.Errorf("analytics: invalid usage tokens: %w", err)
	}
	if record == nil {
		return out, errors.New("analytics: invalid usage tokens: not an object")
	}
	decode := func(key string) (*int64, error) {
		value, ok := record[key]
		if !ok {
			return nil, fmt.Errorf("analytics: invalid usage tokens: missing %s", key)
		}
		if value == nil {
			return nil, nil
		}
		number, ok := value.(json.Number)
		if !ok {
			return nil, fmt.Errorf("analytics: invalid usage tokens: %s", key)
		}
		n, err := number.Int64()
		if err != nil || n < 0 || n > 9_007_199_254_740_991 {
			return nil, fmt.Errorf("analytics: invalid usage tokens: %s", key)
		}
		return &n, nil
	}
	var err error
	if out.UncachedInput, err = decode("uncachedInput"); err != nil {
		return out, err
	}
	if out.CachedInput, err = decode("cachedInput"); err != nil {
		return out, err
	}
	if out.CacheCreation, err = decode("cacheCreation"); err != nil {
		return out, err
	}
	if out.Output, err = decode("output"); err != nil {
		return out, err
	}
	return out, nil
}

func analyticsExtTokenValues(tokens AnalyticsExtUsageTokens) [4]*int64 {
	return [4]*int64{tokens.UncachedInput, tokens.CachedInput, tokens.CacheCreation, tokens.Output}
}

func analyticsExtFloatPtr(row map[string]any, col string) *float64 {
	switch v := row[col].(type) {
	case nil:
		return nil
	case float64:
		return &v
	case int64:
		f := float64(v)
		return &f
	case int:
		f := float64(v)
		return &f
	case string:
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return &f
		}
		return nil
	default:
		return nil
	}
}

func analyticsExtIntPtr(row map[string]any, col string) *int64 {
	switch v := row[col].(type) {
	case nil:
		return nil
	case int64:
		return &v
	case int:
		n := int64(v)
		return &n
	case float64:
		n := int64(v)
		return &n
	case string:
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return &n
		}
		return nil
	default:
		return nil
	}
}

// analyticsExtDateOf buckets an occurred_at timestamp into its
// calendar date in the report time zone (analyticsDate).
func analyticsExtDateOf(occurred string, loc *time.Location) (string, error) {
	t, err := time.Parse(time.RFC3339Nano, occurred)
	if err != nil {
		return "", fmt.Errorf("analytics: parse occurred_at %q: %w", occurred, err)
	}
	return t.In(loc).Format("2006-01-02"), nil
}

// AnalyticsExtReport implements AnalyticsExtStore: the
// readUsageReport aggregation over agent_usage_records,
// agent_usage_activity and agent_usage_skill_loads. Rows are read
// over the Bun window [start-1d, end+2d) and bucketed by their
// time-zone date; rows whose date falls outside the seeded days
// contribute nothing (not even updatedAt), exactly like the Bun
// targets(). A missing records/activity table or v15 row answers
// ErrAnalyticsSchemaUnavailable; a missing skill-loads table reads
// as no skill loads (that table arrived in a later migration than
// the analytics schema itself).
func (s *SQLStore) AnalyticsExtReport(ctx context.Context, in AnalyticsExtInput) (AnalyticsExtReport, error) {
	var report AnalyticsExtReport
	if err := analyticsExtValidateRange(in.StartDate, in.EndDate, in.TimeZone); err != nil {
		return report, err
	}
	collectionStartedAt, present, err := s.analyticsExtCollectionStartedAt(ctx)
	if err != nil {
		return report, err
	}
	if !present || !s.tableExists(ctx, "agent_usage_records") || !s.tableExists(ctx, "agent_usage_activity") {
		return report, ErrAnalyticsSchemaUnavailable
	}
	loc, err := time.LoadLocation(in.TimeZone)
	if err != nil {
		// Unreachable after ValidateRange; kept defensive.
		return report, errInvalid("Invalid analytics time zone.")
	}
	start, _ := time.Parse("2006-01-02", in.StartDate)
	end, _ := time.Parse("2006-01-02", in.EndDate)
	const dayFormat = "2006-01-02"
	rangeStart := start.AddDate(0, 0, -1).Format("2006-01-02T15:04:05.000Z")
	rangeEnd := end.AddDate(0, 0, 2).Format("2006-01-02T15:04:05.000Z")

	// Seed one bucket per day in the range (Bun behaviour: empty
	// days are present with zero totals).
	dates := make([]string, 0, 8)
	days := make(map[string]*analyticsExtBucket)
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		key := d.Format(dayFormat)
		dates = append(dates, key)
		days[key] = newAnalyticsExtBucket()
	}
	total := newAnalyticsExtBucket()
	modelsByKey := make(map[string]*analyticsExtModelBucket)
	modelOrder := make([]*analyticsExtModelBucket, 0)
	agentsByID := make(map[string]*analyticsExtBucket)
	cellsByKey := make(map[string]*analyticsExtProviderCell)
	var updatedAt *string

	targets := func(row map[string]any) ([]*analyticsExtBucket, *analyticsExtProviderCell, bool, error) {
		occurred := rowString(row, "occurred_at")
		date, err := analyticsExtDateOf(occurred, loc)
		if err != nil {
			return nil, nil, false, err
		}
		day, ok := days[date]
		if !ok {
			return nil, nil, false, nil
		}
		updated := occurred
		if recorded, isString := row["recorded_at"].(string); isString && recorded != "" {
			updated = recorded
		}
		if updatedAt == nil || updated > *updatedAt {
			value := updated
			updatedAt = &value
		}
		provider := rowString(row, "provider")
		model := rowString(row, "model")
		modelKey := provider + "\x00" + model
		entry, ok := modelsByKey[modelKey]
		if !ok {
			entry = &analyticsExtModelBucket{provider: provider, model: model, bucket: newAnalyticsExtBucket()}
			modelsByKey[modelKey] = entry
			modelOrder = append(modelOrder, entry)
		}
		agentID := rowString(row, "agent_id")
		agentBucket, ok := agentsByID[agentID]
		if !ok {
			agentBucket = newAnalyticsExtBucket()
			agentsByID[agentID] = agentBucket
		}
		cellKey := date + "\x00" + provider
		cell, ok := cellsByKey[cellKey]
		if !ok {
			cell = &analyticsExtProviderCell{date: date, provider: provider}
			cellsByKey[cellKey] = cell
		}
		return []*analyticsExtBucket{total, day, entry.bucket, agentBucket}, cell, true, nil
	}

	readRange := func(query string) ([]map[string]any, error) {
		if in.AgentID != nil {
			return s.db.Query(ctx, query+" WHERE agent_id = ? AND occurred_at >= ? AND occurred_at < ? ORDER BY occurred_at ASC, rowid ASC", *in.AgentID, rangeStart, rangeEnd)
		}
		return s.db.Query(ctx, query+" WHERE occurred_at >= ? AND occurred_at < ? ORDER BY occurred_at ASC, rowid ASC", rangeStart, rangeEnd)
	}

	recordRows, err := readRange("SELECT agent_id, session_id, turn_id, provider, model, occurred_at, tokens_json, estimated_cost_usd, recorded_at FROM agent_usage_records")
	if err != nil {
		return report, fmt.Errorf("analytics: read usage records: %w", err)
	}
	for _, row := range recordRows {
		tokens, err := analyticsExtDecodeTokens(rowString(row, "tokens_json"))
		if err != nil {
			return report, err
		}
		buckets, cell, inDay, err := targets(row)
		if err != nil {
			return report, err
		}
		if !inDay {
			continue
		}
		values := analyticsExtTokenValues(tokens)
		reported := false
		incomplete := false
		for _, v := range values {
			if v != nil {
				reported = true
			} else {
				incomplete = true
			}
		}
		cost := analyticsExtFloatPtr(row, "estimated_cost_usd")
		turnKey := strings.Join([]string{rowString(row, "agent_id"), rowString(row, "provider"), rowString(row, "session_id"), rowString(row, "turn_id")}, "\x00")
		sessionKey := strings.Join([]string{rowString(row, "agent_id"), rowString(row, "provider"), rowString(row, "session_id")}, "\x00")
		for _, bucket := range buckets {
			if reported {
				bucket.usageTurns[turnKey] = struct{}{}
			}
			bucket.sessions[sessionKey] = struct{}{}
			for i, v := range values {
				if v != nil {
					bucket.addToken(i, *v)
				}
			}
			if incomplete {
				bucket.incompleteRecords++
			}
			if cost != nil {
				bucket.estimatedCostUsd = analyticsExtAddFloatPtr(bucket.estimatedCostUsd, *cost)
			} else {
				bucket.unpricedRecords++
			}
		}
		for _, v := range values {
			if v != nil {
				cell.processedTokens += *v
			}
		}
		if tokens.CachedInput != nil {
			cell.cachedInput = analyticsExtAddIntPtr(cell.cachedInput, *tokens.CachedInput)
		}
		if cost != nil {
			cell.estimatedCost = analyticsExtAddFloatPtr(cell.estimatedCost, *cost)
		}
	}

	activityRows, err := readRange("SELECT agent_id, session_id, turn_id, provider, model, kind, occurred_at FROM agent_usage_activity")
	if err != nil {
		return report, fmt.Errorf("analytics: read usage activity: %w", err)
	}
	for _, row := range activityRows {
		buckets, _, inDay, err := targets(row)
		if err != nil {
			return report, err
		}
		if !inDay {
			continue
		}
		switch rowString(row, "kind") {
		case "turn":
			turnKey := strings.Join([]string{rowString(row, "agent_id"), rowString(row, "provider"), rowString(row, "session_id"), rowString(row, "turn_id")}, "\x00")
			sessionKey := strings.Join([]string{rowString(row, "agent_id"), rowString(row, "provider"), rowString(row, "session_id")}, "\x00")
			for _, bucket := range buckets {
				bucket.turns[turnKey] = struct{}{}
				bucket.sessions[sessionKey] = struct{}{}
			}
		case "user":
			for _, bucket := range buckets {
				bucket.userMessages++
			}
		default:
			for _, bucket := range buckets {
				bucket.assistantMessages++
			}
		}
	}

	// Skill loads (host report only; tolerated absent — see above).
	type skillAcc struct {
		row    AnalyticsExtSkill
		agents map[string]struct{}
	}
	skillsByName := make(map[string]*skillAcc)
	skillOrder := make([]*skillAcc, 0)
	var skillTokensTotal int64
	if s.tableExists(ctx, "agent_usage_skill_loads") {
		skillRows, err := readRange("SELECT agent_id, skill, tokens, estimated_cost_usd, occurred_at FROM agent_usage_skill_loads")
		if err != nil {
			return report, fmt.Errorf("analytics: read skill loads: %w", err)
		}
		for _, row := range skillRows {
			date, err := analyticsExtDateOf(rowString(row, "occurred_at"), loc)
			if err != nil {
				return report, err
			}
			if _, ok := days[date]; !ok {
				continue
			}
			name := rowString(row, "skill")
			entry, ok := skillsByName[name]
			if !ok {
				entry = &skillAcc{agents: make(map[string]struct{})}
				entry.row.Skill = name
				skillsByName[name] = entry
				skillOrder = append(skillOrder, entry)
			}
			entry.row.Loads++
			loadTokens := analyticsExtIntPtr(row, "tokens")
			var tokens int64
			if loadTokens != nil {
				tokens = *loadTokens
				if cost := analyticsExtFloatPtr(row, "estimated_cost_usd"); cost != nil {
					entry.row.EstimatedCostUsd = analyticsExtAddFloatPtr(entry.row.EstimatedCostUsd, *cost)
				}
			}
			entry.row.Tokens += tokens
			skillTokensTotal += tokens
			entry.agents[rowString(row, "agent_id")] = struct{}{}
		}
	}

	summary := total.finish()

	daily := make([]AnalyticsExtDay, 0, len(dates))
	for _, date := range dates {
		daily = append(daily, AnalyticsExtDay{AnalyticsExtTotals: days[date].finish(), Date: date})
	}

	modelRows := make([]AnalyticsExtModel, 0, len(modelOrder))
	for _, entry := range modelOrder {
		finished := entry.bucket.finish()
		share := 0.0
		if summary.ProcessedTokens > 0 {
			share = float64(finished.ProcessedTokens) / float64(summary.ProcessedTokens)
		}
		modelRows = append(modelRows, AnalyticsExtModel{
			AnalyticsExtTotals: finished,
			Provider:           entry.provider,
			Model:              entry.model,
			Share:              share,
		})
	}
	sort.SliceStable(modelRows, func(i, j int) bool {
		return modelRows[i].ProcessedTokens > modelRows[j].ProcessedTokens
	})

	agentRows := make([]AnalyticsExtAgentRow, 0, len(agentsByID))
	for agentID, bucket := range agentsByID {
		finished := bucket.finish()
		share := 0.0
		if summary.ProcessedTokens > 0 {
			share = float64(finished.ProcessedTokens) / float64(summary.ProcessedTokens)
		}
		agentRows = append(agentRows, AnalyticsExtAgentRow{
			AnalyticsExtTotals: finished,
			AgentID:            agentID,
			Share:              share,
		})
	}
	sort.Slice(agentRows, func(i, j int) bool {
		if agentRows[i].ProcessedTokens != agentRows[j].ProcessedTokens {
			return agentRows[i].ProcessedTokens > agentRows[j].ProcessedTokens
		}
		return agentRows[i].AgentID < agentRows[j].AgentID
	})

	providerDaily := make([]AnalyticsExtProviderDay, 0, len(cellsByKey))
	for _, cell := range cellsByKey {
		providerDaily = append(providerDaily, AnalyticsExtProviderDay{
			Date:             cell.date,
			Provider:         cell.provider,
			ProcessedTokens:  cell.processedTokens,
			EstimatedCostUsd: cell.estimatedCost,
		})
	}
	sort.Slice(providerDaily, func(i, j int) bool {
		if providerDaily[i].Date != providerDaily[j].Date {
			return providerDaily[i].Date < providerDaily[j].Date
		}
		return providerDaily[i].Provider < providerDaily[j].Provider
	})

	skillRows := make([]AnalyticsExtSkill, 0, len(skillOrder))
	for _, entry := range skillOrder {
		row := entry.row
		row.Agents = int64(len(entry.agents))
		if skillTokensTotal > 0 {
			row.Share = float64(row.Tokens) / float64(skillTokensTotal)
		}
		skillRows = append(skillRows, row)
	}
	sort.Slice(skillRows, func(i, j int) bool {
		if skillRows[i].Tokens != skillRows[j].Tokens {
			return skillRows[i].Tokens > skillRows[j].Tokens
		}
		if skillRows[i].Loads != skillRows[j].Loads {
			return skillRows[i].Loads > skillRows[j].Loads
		}
		return skillRows[i].Skill < skillRows[j].Skill
	})

	return AnalyticsExtReport{
		AgentID:             in.AgentID,
		StartDate:           in.StartDate,
		EndDate:             in.EndDate,
		TimeZone:            in.TimeZone,
		CollectionStartedAt: collectionStartedAt,
		UpdatedAt:           updatedAt,
		Totals:              summary,
		Daily:               daily,
		Models:              modelRows,
		Agents:              agentRows,
		ProviderDaily:       providerDaily,
		Skills:              skillRows,
	}, nil
}

// Compile-time check: SQLStore implements the analytics seam.
var _ AnalyticsExtStore = (*SQLStore)(nil)
