package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// AnalyticsExt hermetic tests: the SQLStore producer runs against a
// real SQLite database in t.TempDir() carrying the Bun usage tables
// (agent_usage_records / agent_usage_activity /
// agent_usage_skill_loads + schema_migrations v15), seeded by hand.
// No network, no real userData, no keys.

func analyticsExtSeedSchema(t *testing.T, db *store.DB, withV15 bool) {
	t.Helper()
	ctx := context.Background()
	stmts := []string{
		`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`,
		`CREATE TABLE agent_usage_records (
			agent_id TEXT NOT NULL, record_id TEXT NOT NULL,
			session_id TEXT NOT NULL, turn_id TEXT NOT NULL,
			provider TEXT NOT NULL, model TEXT NOT NULL,
			occurred_at TEXT NOT NULL, tokens_json TEXT NOT NULL,
			estimated_cost_usd REAL, rate_basis TEXT,
			recorded_at TEXT NOT NULL,
			PRIMARY KEY (agent_id, record_id))`,
		`CREATE TABLE agent_usage_activity (
			agent_id TEXT NOT NULL, activity_id TEXT NOT NULL,
			session_id TEXT NOT NULL, turn_id TEXT NOT NULL,
			provider TEXT NOT NULL, model TEXT NOT NULL,
			kind TEXT NOT NULL, occurred_at TEXT NOT NULL,
			PRIMARY KEY (agent_id, activity_id))`,
		`CREATE TABLE agent_usage_skill_loads (
			agent_id TEXT NOT NULL, load_id TEXT NOT NULL,
			session_id TEXT NOT NULL, turn_id TEXT NOT NULL,
			provider TEXT NOT NULL, model TEXT NOT NULL,
			skill TEXT NOT NULL, tokens INTEGER,
			estimated_cost_usd REAL, occurred_at TEXT NOT NULL,
			PRIMARY KEY (agent_id, load_id))`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("analyticsExtSeedSchema: %v", err)
		}
	}
	if withV15 {
		if _, err := db.Exec(ctx,
			`INSERT INTO schema_migrations (version, applied_at) VALUES (15, '2026-12-01T00:00:00.000Z')`); err != nil {
			t.Fatalf("analyticsExtSeedSchema v15: %v", err)
		}
	}
}

func analyticsExtExec(t *testing.T, db *store.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("analyticsExtExec %q: %v", query, err)
	}
}

// analyticsExtSeedRows seeds the shared aggregation scenario:
// three in-range records (one incomplete+unpriced, one priced
// zero-base), one out-of-window record, one in-window-but-out-of-
// range-day record, four activity rows (two turns — one without a
// usage record — one user, one assistant) and two skill loads.
func analyticsExtSeedRows(t *testing.T, db *store.DB) {
	t.Helper()
	record := func(id, session, turn, provider, model, occurred, tokens string, cost any, recorded string) {
		t.Helper()
		analyticsExtExec(t, db,
			`INSERT INTO agent_usage_records
			 (agent_id, record_id, session_id, turn_id, provider, model, occurred_at, tokens_json, estimated_cost_usd, rate_basis, recorded_at)
			 VALUES ('a1', ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)`,
			id, session, turn, provider, model, occurred, tokens, cost, recorded)
	}
	record("rec1", "s1", "t1", "opencode", "model-x", "2026-12-08T10:00:00.000Z",
		`{"uncachedInput":100,"cachedInput":20,"cacheCreation":0,"output":50}`, 0.5, "2026-12-08T10:00:05.000Z")
	record("rec2", "s1", "t1", "opencode", "model-x", "2026-12-08T11:00:00.000Z",
		`{"uncachedInput":10,"cachedInput":null,"cacheCreation":null,"output":5}`, nil, "2026-12-08T11:00:05.000Z")
	record("rec3", "s2", "t2", "claude", "claude-x", "2026-12-09T01:00:00.000Z",
		`{"uncachedInput":10,"cachedInput":0,"cacheCreation":0,"output":10}`, 0.25, "2026-12-09T01:00:05.000Z")
	// Outside the read window [start-1d, end+2d) for 12-07..12-09.
	record("rec-out", "s3", "t3", "opencode", "model-x", "2026-12-20T10:00:00.000Z",
		`{"uncachedInput":999,"cachedInput":0,"cacheCreation":0,"output":999}`, 9.0, "2026-12-20T10:00:05.000Z")
	// Inside the read window but its UTC date (12-06) is outside the
	// seeded days: contributes nothing, not even updatedAt.
	record("rec-edge", "s1", "t1", "opencode", "model-x", "2026-12-06T12:00:00.000Z",
		`{"uncachedInput":7,"cachedInput":0,"cacheCreation":0,"output":7}`, 1.0, "2026-12-06T12:00:05.000Z")

	activity := func(id, session, turn, provider, model, kind, occurred string) {
		t.Helper()
		analyticsExtExec(t, db,
			`INSERT INTO agent_usage_activity
			 (agent_id, activity_id, session_id, turn_id, provider, model, kind, occurred_at)
			 VALUES ('a1', ?, ?, ?, ?, ?, ?, ?)`,
			id, session, turn, provider, model, kind, occurred)
	}
	activity("turn:s1:t1", "s1", "t1", "opencode", "model-x", "turn", "2026-12-08T09:00:00.000Z")
	activity("turn:s9:t9", "s9", "t9", "opencode", "model-y", "turn", "2026-12-08T12:00:00.000Z")
	activity("message:m1", "s1", "t1", "opencode", "model-x", "user", "2026-12-08T09:01:00.000Z")
	activity("message:m2", "s1", "t1", "opencode", "model-x", "assistant", "2026-12-08T10:01:00.000Z")

	analyticsExtExec(t, db,
		`INSERT INTO agent_usage_skill_loads
		 (agent_id, load_id, session_id, turn_id, provider, model, skill, tokens, estimated_cost_usd, occurred_at)
		 VALUES ('a1', 'load1', 's1', 't1', 'opencode', 'model-x', 'pdf', 30, 0.03, '2026-12-08T10:30:00.000Z')`)
	analyticsExtExec(t, db,
		`INSERT INTO agent_usage_skill_loads
		 (agent_id, load_id, session_id, turn_id, provider, model, skill, tokens, estimated_cost_usd, occurred_at)
		 VALUES ('a1', 'load2', 's1', 't1', 'opencode', 'model-x', 'pdf', NULL, NULL, '2026-12-08T10:31:00.000Z')`)
}

func analyticsExtClose(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func analyticsExtFixture(t *testing.T) (*SQLStore, *store.DB) {
	t.Helper()
	sqlStore, db := sqlStoreFixture(t)
	analyticsExtSeedSchema(t, db, true)
	return sqlStore, db
}

func TestAnalyticsExtReportAggregation(t *testing.T) {
	sqlStore, db := analyticsExtFixture(t)
	analyticsExtSeedRows(t, db)
	ctx := context.Background()

	agentID := "a1"
	report, err := sqlStore.AnalyticsExtReport(ctx, AnalyticsExtInput{
		AgentID: &agentID, StartDate: "2026-12-07", EndDate: "2026-12-09", TimeZone: "UTC",
	})
	if err != nil {
		t.Fatalf("AnalyticsExtReport: %v", err)
	}
	if report.CollectionStartedAt != "2026-12-01T00:00:00.000Z" {
		t.Fatalf("collectionStartedAt = %q, want the v15 applied_at", report.CollectionStartedAt)
	}
	if report.UpdatedAt == nil || *report.UpdatedAt != "2026-12-09T01:00:05.000Z" {
		t.Fatalf("updatedAt = %v, want rec3 recorded_at", report.UpdatedAt)
	}
	totals := report.Totals
	if totals.ProcessedTokens != 205 {
		t.Fatalf("processedTokens = %d, want 205 (170+15+20)", totals.ProcessedTokens)
	}
	if totals.UncachedInput == nil || *totals.UncachedInput != 120 {
		t.Fatalf("uncachedInput = %v, want 120", totals.UncachedInput)
	}
	if totals.CachedInput == nil || *totals.CachedInput != 20 {
		t.Fatalf("cachedInput = %v, want 20", totals.CachedInput)
	}
	if totals.CacheCreation == nil || *totals.CacheCreation != 0 {
		t.Fatalf("cacheCreation = %v, want non-null 0", totals.CacheCreation)
	}
	if totals.Output == nil || *totals.Output != 65 {
		t.Fatalf("output = %v, want 65", totals.Output)
	}
	if totals.EstimatedCostUsd == nil || !analyticsExtClose(*totals.EstimatedCostUsd, 0.75) {
		t.Fatalf("estimatedCostUsd = %v, want 0.75", totals.EstimatedCostUsd)
	}
	if totals.UnpricedRecords != 1 || totals.IncompleteRecords != 1 {
		t.Fatalf("unpriced=%d incomplete=%d, want 1/1", totals.UnpricedRecords, totals.IncompleteRecords)
	}
	if totals.Sessions != 3 || totals.Turns != 2 || totals.MissingUsageTurns != 1 {
		t.Fatalf("sessions=%d turns=%d missing=%d, want 3/2/1", totals.Sessions, totals.Turns, totals.MissingUsageTurns)
	}
	if totals.UserMessages != 1 || totals.AssistantMessages != 1 {
		t.Fatalf("user=%d assistant=%d, want 1/1", totals.UserMessages, totals.AssistantMessages)
	}

	if len(report.Daily) != 3 {
		t.Fatalf("daily len = %d, want 3 seeded days", len(report.Daily))
	}
	empty := report.Daily[0]
	if empty.Date != "2026-12-07" || empty.ProcessedTokens != 0 || empty.UncachedInput != nil {
		t.Fatalf("daily[0] = %+v, want empty 2026-12-07 with null tokens", empty)
	}
	day8 := report.Daily[1]
	if day8.Date != "2026-12-08" || day8.ProcessedTokens != 185 || day8.Turns != 2 || day8.MissingUsageTurns != 1 || day8.Sessions != 2 {
		t.Fatalf("daily[1] = processed %d turns %d missing %d sessions %d, want 185/2/1/2",
			day8.ProcessedTokens, day8.Turns, day8.MissingUsageTurns, day8.Sessions)
	}
	if report.Daily[2].ProcessedTokens != 20 || report.Daily[2].Sessions != 1 {
		t.Fatalf("daily[2] processed=%d sessions=%d, want 20/1", report.Daily[2].ProcessedTokens, report.Daily[2].Sessions)
	}

	if len(report.Models) != 3 {
		t.Fatalf("models len = %d, want 3 (incl. activity-only model-y)", len(report.Models))
	}
	if report.Models[0].Provider != "opencode" || report.Models[0].Model != "model-x" || report.Models[0].ProcessedTokens != 185 {
		t.Fatalf("models[0] = %s/%s %d, want opencode/model-x 185", report.Models[0].Provider, report.Models[0].Model, report.Models[0].ProcessedTokens)
	}
	if !analyticsExtClose(report.Models[0].Share, 185.0/205.0) {
		t.Fatalf("models[0].share = %v, want %v", report.Models[0].Share, 185.0/205.0)
	}
	if report.Models[1].Provider != "claude" || report.Models[2].Model != "model-y" || report.Models[2].ProcessedTokens != 0 {
		t.Fatalf("models tail = %+v / %+v, want claude-x then activity-only model-y", report.Models[1], report.Models[2])
	}

	if len(report.Agents) != 1 || report.Agents[0].AgentID != "a1" || report.Agents[0].ProcessedTokens != 205 || !analyticsExtClose(report.Agents[0].Share, 1) {
		t.Fatalf("agents = %+v, want sole a1 row at share 1", report.Agents)
	}

	if len(report.ProviderDaily) != 2 {
		t.Fatalf("providerDaily len = %d, want 2", len(report.ProviderDaily))
	}
	cell := report.ProviderDaily[0]
	if cell.Date != "2026-12-08" || cell.Provider != "opencode" || cell.ProcessedTokens != 185 || cell.EstimatedCostUsd == nil || !analyticsExtClose(*cell.EstimatedCostUsd, 0.5) {
		t.Fatalf("providerDaily[0] = %+v, want 2026-12-08 opencode 185 @0.5", cell)
	}
	if report.ProviderDaily[1].Date != "2026-12-09" || report.ProviderDaily[1].Provider != "claude" {
		t.Fatalf("providerDaily[1] = %+v, want 2026-12-09 claude", report.ProviderDaily[1])
	}

	if len(report.Skills) != 1 {
		t.Fatalf("skills len = %d, want 1", len(report.Skills))
	}
	skill := report.Skills[0]
	if skill.Skill != "pdf" || skill.Loads != 2 || skill.Tokens != 30 || skill.Agents != 1 || !analyticsExtClose(skill.Share, 1) {
		t.Fatalf("skill = %+v, want pdf loads2 tokens30 agents1 share1", skill)
	}
	if skill.EstimatedCostUsd == nil || !analyticsExtClose(*skill.EstimatedCostUsd, 0.03) {
		t.Fatalf("skill cost = %v, want 0.03", skill.EstimatedCostUsd)
	}
}

func TestAnalyticsExtTimezoneBucket(t *testing.T) {
	sqlStore, db := analyticsExtFixture(t)
	ctx := context.Background()
	// 2026-12-08T02:00Z is 2026-12-07 23:00 at Etc/GMT+3 (UTC-3).
	analyticsExtExec(t, db,
		`INSERT INTO agent_usage_records
		 (agent_id, record_id, session_id, turn_id, provider, model, occurred_at, tokens_json, estimated_cost_usd, rate_basis, recorded_at)
		 VALUES ('a1', 'rec-tz', 's1', 't1', 'opencode', 'model-x', '2026-12-08T02:00:00.000Z',
		   '{"uncachedInput":7,"cachedInput":0,"cacheCreation":0,"output":7}', NULL, NULL, '2026-12-08T02:00:05.000Z')`)
	analyticsExtExec(t, db,
		`INSERT INTO agent_usage_activity
		 (agent_id, activity_id, session_id, turn_id, provider, model, kind, occurred_at)
		 VALUES ('a1', 'message:m1', 's1', 't1', 'opencode', 'model-x', 'user', '2026-12-08T02:30:00.000Z')`)

	report, err := sqlStore.AnalyticsExtReport(ctx, AnalyticsExtInput{
		StartDate: "2026-12-07", EndDate: "2026-12-08", TimeZone: "Etc/GMT+3",
	})
	if err != nil {
		t.Fatalf("AnalyticsExtReport: %v", err)
	}
	if len(report.Daily) != 2 || report.Daily[0].ProcessedTokens != 14 || report.Daily[0].UserMessages != 1 {
		t.Fatalf("daily[0] = %+v, want the record bucketed into 12-07 local", report.Daily)
	}
	if report.Daily[1].ProcessedTokens != 0 || report.Daily[1].UserMessages != 0 {
		t.Fatalf("daily[1] = %+v, want empty 12-08 local", report.Daily[1])
	}
}

func analyticsExtError(t *testing.T, result Result) (string, string) {
	t.Helper()
	body, ok := result.Body.(map[string]any)
	if !ok {
		t.Fatalf("error body type %T, want the error frame map", result.Body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error body = %v, want error object", body)
	}
	code, _ := errObj["code"].(string)
	message, _ := errObj["message"].(string)
	return code, message
}

func TestAnalyticsExtRoutes(t *testing.T) {
	sqlStore, db := analyticsExtFixture(t)
	analyticsExtSeedRows(t, db)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")
	announced := router.WithAnalyticsExt(sqlStore)
	if len(announced) != 2 || announced[0] != AgentAnalyticsCapability || announced[1] != HostAnalyticsCapability {
		t.Fatalf("announced = %v, want agent+host analytics (schema present)", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, name := range router.Capabilities() {
		if name == AgentActivityCapability || name == AgentRuntimeSnapshotsCapability ||
			name == AgentDuplicationCapability || name == AgentProfileGenerationCapability {
			t.Fatalf("capability %s announced without a producer", name)
		}
	}

	rangeQuery := url.Values{
		"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"},
	}
	res := router.DispatchQuery(ctx, "GET", "/v1/agents/a1/analytics", PeerContext{}, rangeQuery, nil)
	if res.Status != http.StatusOK {
		t.Fatalf("agent analytics: status %d body %v, want 200", res.Status, res.Body)
	}
	agentBody, ok := res.Body.(AnalyticsExtAgentReport)
	if !ok {
		t.Fatalf("agent analytics body type %T, want AnalyticsExtAgentReport", res.Body)
	}
	if agentBody.AgentID != "a1" || agentBody.Totals.ProcessedTokens != 205 || len(agentBody.Daily) != 3 || len(agentBody.Models) != 3 {
		t.Fatalf("agent body = %+v totals %d, want a1/205/3 days/3 models", agentBody, agentBody.Totals.ProcessedTokens)
	}

	host := router.DispatchQuery(ctx, "GET", "/v1/analytics", PeerContext{}, rangeQuery, nil)
	if host.Status != http.StatusOK {
		t.Fatalf("host analytics: status %d body %v, want 200", host.Status, host.Body)
	}
	hostBody, ok := host.Body.(AnalyticsExtHostReport)
	if !ok {
		t.Fatalf("host analytics body type %T, want AnalyticsExtHostReport", host.Body)
	}
	if hostBody.AgentID != nil || len(hostBody.Agents) != 1 || len(hostBody.ProviderDaily) != 2 {
		t.Fatalf("host body agents=%d providerDaily=%d agentID=%v, want 1/2/nil", len(hostBody.Agents), len(hostBody.ProviderDaily), hostBody.AgentID)
	}
	// Wire shape: no skills key anywhere, providerDaily cells carry
	// exactly the v1 keys (no cachedInput).
	encoded, err := json.Marshal(hostBody)
	if err != nil {
		t.Fatalf("marshal host body: %v", err)
	}
	if strings.Contains(string(encoded), `"skills"`) {
		t.Fatalf("host body carries skills (Bun route strips it): %s", encoded)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode host body: %v", err)
	}
	cells, _ := decoded["providerDaily"].([]any)
	if len(cells) != 1 && len(cells) != 2 {
		t.Fatalf("providerDaily cells = %v", cells)
	}
	firstCell, _ := cells[0].(map[string]any)
	if len(firstCell) != 4 {
		t.Fatalf("providerDaily cell keys = %v, want exactly date/provider/processedTokens/estimatedCostUsd", firstCell)
	}
	if _, present := decoded["agentId"]; present {
		t.Fatalf("host body without filter must omit agentId: %v", decoded["agentId"])
	}

	filtered := router.DispatchQuery(ctx, "GET", "/v1/analytics", PeerContext{},
		url.Values{"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"}, "agentId": {"a1"}}, nil)
	if filtered.Status != http.StatusOK {
		t.Fatalf("host analytics filtered: status %d body %v, want 200", filtered.Status, filtered.Body)
	}
	if fb, ok := filtered.Body.(AnalyticsExtHostReport); !ok || fb.AgentID == nil || *fb.AgentID != "a1" {
		t.Fatalf("filtered host body = %+v, want agentId a1", filtered.Body)
	}

	cases := []struct {
		name       string
		path       string
		peer       PeerContext
		query      url.Values
		wantStatus int
		wantCode   string
		wantText   string
	}{
		{"agent unknown", "/v1/agents/nope/analytics", PeerContext{}, rangeQuery, 404, "agent_not_found", "Agent not found."},
		{"agent missing tz", "/v1/agents/a1/analytics", PeerContext{},
			url.Values{"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}}, 400, "invalid_request", "Invalid analytics request."},
		{"agent bad date", "/v1/agents/a1/analytics", PeerContext{},
			url.Values{"startDate": {"2026-02-30"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"}}, 400, "invalid_request", "Invalid analytics date."},
		{"agent span too long", "/v1/agents/a1/analytics", PeerContext{},
			url.Values{"startDate": {"2026-01-01"}, "endDate": {"2027-02-01"}, "timeZone": {"UTC"}}, 400, "invalid_request", "Choose an analytics range of at most 367 days."},
		{"agent bad tz", "/v1/agents/a1/analytics", PeerContext{},
			url.Values{"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"Nowhere/Special"}}, 400, "invalid_request", "Invalid analytics time zone."},
		{"agent peer without cap", "/v1/agents/a1/analytics",
			PeerContext{Capabilities: []string{"other"}}, rangeQuery, 400, "unsupported", analyticsExtAgentUnsupportedText},
		{"host unknown agent", "/v1/analytics", PeerContext{},
			url.Values{"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"}, "agentId": {"nope"}}, 404, "agent_not_found", "Agent not found."},
		{"host empty agent filter", "/v1/analytics", PeerContext{},
			url.Values{"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"}, "agentId": {""}}, 400, "invalid_request", "Invalid analytics agent filter."},
		{"host peer without cap", "/v1/analytics",
			PeerContext{Capabilities: []string{"other"}}, rangeQuery, 400, "unsupported", analyticsExtHostUnsupportedText},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := router.DispatchQuery(ctx, "GET", tc.path, tc.peer, tc.query, nil)
			if res.Status != tc.wantStatus {
				t.Fatalf("status %d body %v, want %d", res.Status, res.Body, tc.wantStatus)
			}
			code, message := analyticsExtError(t, res)
			if code != tc.wantCode || message != tc.wantText {
				t.Fatalf("error = %s %q, want %s %q", code, message, tc.wantCode, tc.wantText)
			}
		})
	}
}

func TestAnalyticsExtWorkflowsFilter(t *testing.T) {
	sqlStore, db := analyticsExtFixture(t)
	ctx := context.Background()
	record := func(agentID, recordID, tokens string) {
		t.Helper()
		analyticsExtExec(t, db,
			`INSERT INTO agent_usage_records
			 (agent_id, record_id, session_id, turn_id, provider, model, occurred_at, tokens_json, estimated_cost_usd, rate_basis, recorded_at)
			 VALUES (?, ?, 's1', 't1', 'opencode', 'model-x', '2026-12-08T10:00:00.000Z', ?, NULL, NULL, '2026-12-08T10:00:05.000Z')`,
			agentID, recordID, tokens)
	}
	record(AnalyticsExtWorkflowsUsageID, "wf1", `{"uncachedInput":5,"cachedInput":0,"cacheCreation":0,"output":5}`)
	record("a1", "a1rec", `{"uncachedInput":3,"cachedInput":0,"cacheCreation":0,"output":3}`)

	router := NewRouter(sqlStore, "test")
	router.WithAnalyticsExt(sqlStore)
	query := url.Values{"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"}}

	// Local socket (nil claims): workflows-claimed adaptation — the
	// pseudo-agent row is visible.
	res := router.DispatchQuery(ctx, "GET", "/v1/analytics", PeerContext{}, query, nil)
	if res.Status != http.StatusOK {
		t.Fatalf("host local: status %d body %v, want 200", res.Status, res.Body)
	}
	body, _ := res.Body.(AnalyticsExtHostReport)
	found := false
	for _, row := range body.Agents {
		if row.AgentID == AnalyticsExtWorkflowsUsageID {
			found = true
		}
	}
	if !found {
		t.Fatalf("local host agents = %+v, want the workflows row present", body.Agents)
	}

	// Peer claiming host-analytics but not workflows-v1: filtered.
	peer := PeerContext{Capabilities: []string{HostAnalyticsCapability}}
	res = router.DispatchQuery(ctx, "GET", "/v1/analytics", peer, query, nil)
	body, _ = res.Body.(AnalyticsExtHostReport)
	for _, row := range body.Agents {
		if row.AgentID == AnalyticsExtWorkflowsUsageID {
			t.Fatalf("peer without workflows-v1 sees the workflows row: %+v", body.Agents)
		}
	}

	// Filtering by the pseudo-agent without workflows-v1: 404 (it is
	// not a real agent). With workflows-v1 claimed: served.
	wfQuery := url.Values{
		"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"},
		"agentId": {AnalyticsExtWorkflowsUsageID},
	}
	res = router.DispatchQuery(ctx, "GET", "/v1/analytics", peer, wfQuery, nil)
	if res.Status != http.StatusNotFound {
		t.Fatalf("workflows filter without cap: status %d body %v, want 404", res.Status, res.Body)
	}
	peerWF := PeerContext{Capabilities: []string{HostAnalyticsCapability, WorkflowsCapability}}
	res = router.DispatchQuery(ctx, "GET", "/v1/analytics", peerWF, wfQuery, nil)
	if res.Status != http.StatusOK {
		t.Fatalf("workflows filter with cap: status %d body %v, want 200", res.Status, res.Body)
	}
	if fb, ok := res.Body.(AnalyticsExtHostReport); !ok || fb.Totals.ProcessedTokens != 10 {
		t.Fatalf("workflows-filtered body = %+v, want processedTokens 10", res.Body)
	}
}

func TestAnalyticsExtUnannouncedWithoutSchema(t *testing.T) {
	// sqlStoreFixture carries only the projection tables — no
	// schema_migrations row, no agent_usage_* tables.
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	if present, err := sqlStore.AnalyticsExtSchemaPresent(ctx); err != nil || present {
		t.Fatalf("schema present = %v err %v, want false/nil", present, err)
	}
	agentID := "a1"
	if _, err := sqlStore.AnalyticsExtReport(ctx, AnalyticsExtInput{
		AgentID: &agentID, StartDate: "2026-12-07", EndDate: "2026-12-09", TimeZone: "UTC",
	}); !errors.Is(err, ErrAnalyticsSchemaUnavailable) {
		t.Fatalf("report err = %v, want ErrAnalyticsSchemaUnavailable", err)
	}

	router := NewRouter(sqlStore, "test")
	announced := router.WithAnalyticsExt(sqlStore)
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without the v15 schema", announced)
	}
	// Deferred defs are ensured but unannounced; the guard stays green.
	for _, name := range []string{AgentActivityCapability, AgentRuntimeSnapshotsCapability,
		AgentDuplicationCapability, AgentProfileGenerationCapability,
		AgentAnalyticsCapability, HostAnalyticsCapability} {
		found := false
		for _, def := range router.defs {
			if def.Name == name {
				found = true
				if def.Announced {
					t.Fatalf("def %s announced without its producer", name)
				}
			}
		}
		if !found {
			t.Fatalf("def %s missing after WithAnalyticsExt", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// Routes attach but answer the honest schema failure (500), the
	// parity of the Bun throw.
	res := router.DispatchQuery(ctx, "GET", "/v1/agents/a1/analytics", PeerContext{},
		url.Values{"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"}}, nil)
	if res.Status != http.StatusInternalServerError {
		t.Fatalf("agent analytics without schema: status %d body %v, want 500", res.Status, res.Body)
	}
}

func TestAnalyticsExtTurnProgressBuilder(t *testing.T) {
	idle := AnalyticsExtNewTurnProgress("a1", "th1", "t1", "Thinking", false, nil, "", nil)
	encoded, err := json.Marshal(idle)
	if err != nil {
		t.Fatalf("marshal idle: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode idle: %v", err)
	}
	if decoded["type"] != "turn-progress" || decoded["agentId"] != "a1" || decoded["detail"] != "Thinking" {
		t.Fatalf("idle event = %v, want turn-progress shape", decoded)
	}
	for _, absent := range []string{"running", "activity", "error", "retry"} {
		if _, present := decoded[absent]; present {
			t.Fatalf("idle event carries %q (Bun omits it): %v", absent, decoded)
		}
	}

	busy := AnalyticsExtNewTurnProgress("a1", "th1", "t1", "Running tool", true,
		map[string]any{"kind": "tool"}, "boom", map[string]any{"afterMs": 1000})
	encoded, err = json.Marshal(busy)
	if err != nil {
		t.Fatalf("marshal busy: %v", err)
	}
	decoded = nil
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode busy: %v", err)
	}
	if decoded["running"] != true || decoded["error"] != "boom" {
		t.Fatalf("busy event = %v, want running=true error=boom", decoded)
	}
	if _, ok := decoded["activity"].(map[string]any); !ok {
		t.Fatalf("busy event activity = %v, want the activity object", decoded["activity"])
	}
	if _, ok := decoded["retry"].(map[string]any); !ok {
		t.Fatalf("busy event retry = %v, want the retry object", decoded["retry"])
	}
}
