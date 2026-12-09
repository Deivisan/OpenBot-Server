package teamapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// Analytics writer (lane agent_events_final): the producer half
// behind agent-analytics/host-analytics. The reader
// (analytics_ext.go) aggregates the Bun `agent_usage_*` tables but
// no Go code ever wrote them — turns run by this host were
// invisible to the reports. This file ports the Bun writer
// (src/backend/database/agent-usage.ts @5221b9a222: AgentUsage
// .record/startTurn/reroute/turnModel/recordSkillLoad +
// recordUsageMessage) onto *SQLStore, in the same tables, with the
// same digest dedupe and checkpoint-delta semantics. The turns
// glue that feeds it is turns/agent_events_final_producer.go.
//
// Deliberate divergences (documented, bounded):
//
//   - No aggregate-event dispatch/supersede: Bun's record runs
//     inside DatabaseCore.dispatch (analytics:<agent>:<digest>
//     event). The Go store has no equivalent event log for these
//     tables and the reader never reads one; dedupe is the
//     record_id primary-key check, kept.
//   - No pricing fallback: Bun record falls back to
//     estimateUsageCost (usage-pricing.ts) when no cost was
//     reported. For the opencode provider (the only one this host
//     runs) that fallback is null (analytics2 verified: no price
//     rows for opencode:), so the writer stores null cost/basis
//     exactly like the reader expects. A future non-opencode
//     provider would need the pricing table ported.
//   - Schema: the tables arrive with Bun migration v15 (+58). On a
//     Go-created database without them every writer method is a
//     no-op (the reader/announce gate already refuses honestly);
//     creating Bun tables + a schema_migrations row from Go would
//     fabricate collectionStartedAt provenance, so it stays with
//     the store-migration lane.

// AgentEventsFinalUsageSample is one AgentUsage.record sample
// (UsageSample in agent-usage.ts), tokens in the wire shape.
type AgentEventsFinalUsageSample struct {
	AgentID          string
	SessionID        string
	TurnID           string
	Provider         string
	Model            string
	CounterID        string
	CostCounterID    string
	Tokens           AnalyticsExtUsageTokens
	Baseline         bool
	PreviousTokens   *AnalyticsExtUsageTokens
	ReportedCost     *float64
	ZeroCostUnpriced bool
	// OccurredAt overrides the activity-row timestamp when set
	// (Bun sample.occurredAt); "" uses the turn activity row, then now.
	OccurredAt string
}

// AgentEventsFinalMessageSample is one recordUsageMessage input:
// a persisted user/assistant conversation message.
type AgentEventsFinalMessageSample struct {
	AgentID   string
	MessageID string
	TurnID    string
	Provider  string
	Model     string
	// Author is "user" or "assistant" (anything else is dropped,
	// the Bun guard).
	Author string
	// ItemType is the message item type (assistant rows only pass
	// with "", "agentMessage" or "final_answer").
	ItemType  string
	CreatedAt string
}

// AgentEventsFinalSkillLoadSample is one recordSkillLoad input.
type AgentEventsFinalSkillLoadSample struct {
	AgentID    string
	SessionID  string
	TurnID     string
	ItemID     string
	Provider   string
	Model      string
	Skill      string
	Tokens     *int64
	OccurredAt string
}

// AgentEventsFinalUsageRecorder is the writer seam the turns
// driver feeds (turns/agent_events_final_producer.go). *SQLStore
// implements it; tests use fakes or a TempDir store.
type AgentEventsFinalUsageRecorder interface {
	AnalyticsFinalStartTurn(ctx context.Context, agentID, sessionID, turnID, provider, model string) error
	AnalyticsFinalRecordUsage(ctx context.Context, sample AgentEventsFinalUsageSample) error
	AnalyticsFinalRecordMessage(ctx context.Context, sample AgentEventsFinalMessageSample) error
	AnalyticsFinalReroute(ctx context.Context, agentID, sessionID, turnID, model string) error
}

var errAgentEventsFinalIncomplete = errors.New("analytics final: incomplete sample")

func (s *SQLStore) analyticsFinalTablesPresent(ctx context.Context) bool {
	return s.tableExists(ctx, "agent_usage_records") &&
		s.tableExists(ctx, "agent_usage_activity") &&
		s.tableExists(ctx, "agent_usage_checkpoints")
}

// AnalyticsFinalStartTurn mirrors AgentUsage.startTurn: one
// INSERT OR IGNORE activity row kind=turn keyed
// `turn:{sessionId}:{turnId}` (idempotent per turn).
func (s *SQLStore) AnalyticsFinalStartTurn(ctx context.Context, agentID, sessionID, turnID, provider, model string) error {
	if agentID == "" || sessionID == "" || turnID == "" || provider == "" || model == "" {
		return errAgentEventsFinalIncomplete
	}
	if !s.tableExists(ctx, "agent_usage_activity") {
		return nil
	}
	activityID := "turn:" + sessionID + ":" + turnID
	_, err := s.db.Exec(ctx,
		"INSERT OR IGNORE INTO agent_usage_activity VALUES (?, ?, ?, ?, ?, ?, 'turn', ?)",
		agentID, activityID, sessionID, turnID, provider, model, nowRFC3339Millis())
	return err
}

// AnalyticsFinalReroute mirrors AgentUsage.reroute: a model switch
// rewrites the turn activity row's model.
func (s *SQLStore) AnalyticsFinalReroute(ctx context.Context, agentID, sessionID, turnID, model string) error {
	if agentID == "" || sessionID == "" || turnID == "" || model == "" {
		return errAgentEventsFinalIncomplete
	}
	if !s.tableExists(ctx, "agent_usage_activity") {
		return nil
	}
	activityID := "turn:" + sessionID + ":" + turnID
	_, err := s.db.Exec(ctx,
		"UPDATE agent_usage_activity SET model = ? WHERE agent_id = ? AND activity_id = ?",
		model, agentID, activityID)
	return err
}

// AnalyticsFinalTurnModel mirrors AgentUsage.turnModel (the model
// recorded at turn start, after any reroute).
func (s *SQLStore) AnalyticsFinalTurnModel(ctx context.Context, agentID, sessionID, turnID string) (string, error) {
	if !s.tableExists(ctx, "agent_usage_activity") {
		return "", nil
	}
	activityID := "turn:" + sessionID + ":" + turnID
	rows, err := s.db.Query(ctx,
		"SELECT model FROM agent_usage_activity WHERE agent_id = ? AND activity_id = ? LIMIT 1",
		agentID, activityID)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return rowString(rows[0], "model"), nil
}

// AnalyticsFinalRecordMessage mirrors recordUsageMessage: user
// rows always; assistant rows only when the item type is the final
// answer shape (status completed is the caller's fact — the Go
// glue only calls this for the persisted completed answer). The
// SQL-side v15 guard (createdAt >= applied_at) is kept verbatim:
// messages predating the analytics schema never backfill.
func (s *SQLStore) AnalyticsFinalRecordMessage(ctx context.Context, sample AgentEventsFinalMessageSample) error {
	if sample.AgentID == "" || sample.MessageID == "" || sample.Provider == "" || sample.Model == "" || sample.CreatedAt == "" {
		return errAgentEventsFinalIncomplete
	}
	if sample.Author != "user" && sample.Author != "assistant" {
		return nil
	}
	if sample.Author == "assistant" && sample.ItemType != "" && sample.ItemType != "agentMessage" && sample.ItemType != "final_answer" {
		return nil
	}
	if !s.tableExists(ctx, "agent_usage_activity") {
		return nil
	}
	activityID := "message:" + sample.MessageID
	_, err := s.db.Exec(ctx, `INSERT OR IGNORE INTO agent_usage_activity
		SELECT ?, ?, '', ?, ?, ?, ?, ? WHERE ? >= (SELECT applied_at FROM schema_migrations WHERE version = 15)`,
		sample.AgentID, activityID, sample.TurnID, sample.Provider, sample.Model,
		sample.Author, sample.CreatedAt, sample.CreatedAt)
	return err
}

// AnalyticsFinalRecordSkillLoad mirrors AgentUsage.recordSkillLoad.
// Cost stays null without the pricing table (see the file doc);
// the Bun skill-load rows this host reads tolerate null cost.
func (s *SQLStore) AnalyticsFinalRecordSkillLoad(ctx context.Context, sample AgentEventsFinalSkillLoadSample) error {
	if sample.AgentID == "" || sample.SessionID == "" || sample.TurnID == "" || sample.ItemID == "" ||
		sample.Provider == "" || sample.Model == "" || sample.Skill == "" || sample.OccurredAt == "" {
		return errAgentEventsFinalIncomplete
	}
	if !s.tableExists(ctx, "agent_usage_skill_loads") {
		return nil
	}
	loadIDBytes, err := json.Marshal([]string{sample.SessionID, sample.ItemID, sample.Skill})
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx,
		"INSERT OR IGNORE INTO agent_usage_skill_loads VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		sample.AgentID, string(loadIDBytes), sample.SessionID, sample.TurnID,
		sample.Provider, sample.Model, sample.Skill, sample.Tokens, nil, sample.OccurredAt)
	return err
}

// agentEventsFinalTokenKeys is TOKEN_KEYS order (usage-report.ts).
var agentEventsFinalTokenKeys = []string{"uncachedInput", "cachedInput", "cacheCreation", "output"}

func agentEventsFinalTokensSlice(t AnalyticsExtUsageTokens) [4]*int64 {
	return [4]*int64{t.UncachedInput, t.CachedInput, t.CacheCreation, t.Output}
}

func agentEventsFinalTokensFromSlice(values [4]*int64) AnalyticsExtUsageTokens {
	return AnalyticsExtUsageTokens{
		UncachedInput: values[0], CachedInput: values[1],
		CacheCreation: values[2], Output: values[3],
	}
}

type agentEventsFinalCheckpoint struct {
	Tokens       AnalyticsExtUsageTokens
	ReportedCost *float64
}

// agentEventsFinalDecodeCheckpoint reads a checkpoint tokens_json:
// token fields via the strict reader decoder, plus the optional
// reportedCost the writer stamps alongside (the cost-checkpoint
// row carries ONLY reportedCost; token fields then decode nulls,
// exactly like Bun's previousValue?.reportedCost read).
func agentEventsFinalDecodeCheckpoint(raw string) (agentEventsFinalCheckpoint, error) {
	var out agentEventsFinalCheckpoint
	if raw == "" {
		return out, nil
	}
	// Token fields: tolerate a cost-only checkpoint (missing keys
	// decode as all-null, matching decodeUsageTokens on the
	// {reportedCost} object the Bun cost counter writes). A strict
	// decode failure leaves the zero (all-null) tokens.
	if tokens, derr := analyticsExtDecodeTokens(raw); derr == nil {
		out.Tokens = tokens
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return out, fmt.Errorf("analytics final: checkpoint: %w", err)
	}
	if value, ok := record["reportedCost"].(float64); ok {
		out.ReportedCost = &value
	}
	return out, nil
}

func agentEventsFinalMarshalTokens(tokens AnalyticsExtUsageTokens, reportedCost *float64, withCost bool) (string, error) {
	type checkpointJSON struct {
		UncachedInput *int64   `json:"uncachedInput"`
		CachedInput   *int64   `json:"cachedInput"`
		CacheCreation *int64   `json:"cacheCreation"`
		Output        *int64   `json:"output"`
		ReportedCost  *float64 `json:"reportedCost,omitempty"`
	}
	payload := checkpointJSON{
		UncachedInput: tokens.UncachedInput, CachedInput: tokens.CachedInput,
		CacheCreation: tokens.CacheCreation, Output: tokens.Output,
	}
	if withCost {
		payload.ReportedCost = reportedCost
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func agentEventsFinalDigest(sample AgentEventsFinalUsageSample) (string, error) {
	raw, err := json.Marshal([]any{sample.CounterID, sample.TurnID, sample.Tokens, sample.ReportedCost})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func agentEventsFinalReportedCostBasis(provider string) string {
	switch provider {
	case "opencode":
		return "OpenCode session cost report; API-equivalent rates, not subscription charges"
	case "grok":
		return "Grok CLI prompt cost report"
	case "pi":
		return "Pi session cost report; rates of Pi's model list, not subscription charges"
	case "acp":
		return "Custom agent session cost report"
	default:
		return "Claude SDK list-price estimate; https://platform.claude.com/docs/en/about-claude/pricing; verified 2026-09-07"
	}
}

// AnalyticsFinalRecordUsage mirrors AgentUsage.record: digest
// dedupe, checkpoint upsert, counter-delta computation and the
// records insert, in one transaction. See the file doc for the
// bounded divergences (no aggregate dispatch, no pricing
// fallback).
func (s *SQLStore) AnalyticsFinalRecordUsage(ctx context.Context, sample AgentEventsFinalUsageSample) error {
	if sample.AgentID == "" || sample.SessionID == "" || sample.TurnID == "" ||
		sample.Provider == "" || sample.Model == "" || sample.CounterID == "" {
		return errAgentEventsFinalIncomplete
	}
	if !s.analyticsFinalTablesPresent(ctx) {
		return nil
	}
	digest, err := agentEventsFinalDigest(sample)
	if err != nil {
		return err
	}

	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	queryOne := func(query string, args ...any) (map[string]any, bool, error) {
		rows, qerr := tx.QueryContext(ctx, query, args...)
		if qerr != nil {
			return nil, false, qerr
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			return nil, false, rows.Err()
		}
		cols, cerr := rows.Columns()
		if cerr != nil {
			return nil, false, cerr
		}
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if serr := rows.Scan(ptrs...); serr != nil {
			return nil, false, serr
		}
		record := make(map[string]any, len(cols))
		for i, col := range cols {
			record[col] = values[i]
		}
		return record, true, nil
	}
	textOf := func(record map[string]any, col string) string {
		if record == nil {
			return ""
		}
		switch v := record[col].(type) {
		case string:
			return v
		case []byte:
			return string(v)
		case nil:
			return ""
		default:
			return fmt.Sprint(v)
		}
	}

	if _, exists, qerr := queryOne(
		"SELECT 1 FROM agent_usage_records WHERE agent_id = ? AND record_id = ? LIMIT 1",
		sample.AgentID, digest); qerr != nil {
		return qerr
	} else if exists {
		return nil
	}

	checkpointOf := func(counterID string) (agentEventsFinalCheckpoint, bool, error) {
		if counterID == "" {
			return agentEventsFinalCheckpoint{}, false, nil
		}
		record, found, qerr := queryOne(
			"SELECT tokens_json FROM agent_usage_checkpoints WHERE agent_id = ? AND counter_id = ? LIMIT 1",
			sample.AgentID, counterID)
		if qerr != nil || !found {
			return agentEventsFinalCheckpoint{}, found, qerr
		}
		parsed, derr := agentEventsFinalDecodeCheckpoint(textOf(record, "tokens_json"))
		return parsed, true, derr
	}

	previous, hasPrevious, err := checkpointOf(sample.CounterID)
	if err != nil {
		return err
	}
	costCheckpoint := previous
	if sample.CostCounterID != "" {
		parsed, found, cerr := checkpointOf(sample.CostCounterID)
		if cerr != nil {
			return cerr
		}
		if found {
			costCheckpoint = parsed
		}
	}
	var previousCost *float64
	if hasPrevious || sample.CostCounterID != "" {
		previousCost = costCheckpoint.ReportedCost
	}
	var reportedCost *float64
	if sample.ReportedCost == nil {
		reportedCost = previousCost
	} else {
		value := *sample.ReportedCost
		if previousCost != nil && *previousCost > value {
			value = *previousCost
		}
		reportedCost = &value
	}

	var before *AnalyticsExtUsageTokens
	if hasPrevious {
		before = &previous.Tokens
	} else if !sample.Baseline {
		before = sample.PreviousTokens
	}

	tokens := agentEventsFinalTokensSlice(sample.Tokens)
	beforeValues := [4]*int64{}
	if before != nil {
		beforeValues = agentEventsFinalTokensSlice(*before)
	}
	deltaValues := [4]*int64{}
	for i := range tokens {
		current := tokens[i]
		var prior *int64
		if before != nil {
			prior = beforeValues[i]
		}
		switch {
		case current == nil || (before != nil && prior == nil):
			deltaValues[i] = nil
		case before == nil:
			deltaValues[i] = current
		default:
			d := *current - *prior
			if d < 0 {
				d = 0
			}
			deltaValues[i] = &d
		}
		if before != nil && prior != nil {
			if current == nil {
				tokens[i] = prior
			} else if *current < *prior {
				tokens[i] = prior
			}
		}
	}
	normalized := agentEventsFinalTokensFromSlice(tokens)

	withCost := sample.CostCounterID == ""
	checkpointJSON, err := agentEventsFinalMarshalTokens(normalized, reportedCost, withCost)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO agent_usage_checkpoints VALUES (?, ?, ?) ON CONFLICT(agent_id, counter_id) DO UPDATE SET tokens_json = excluded.tokens_json",
		sample.AgentID, sample.CounterID, checkpointJSON); err != nil {
		return err
	}

	costStartUnknown := false
	if sample.CostCounterID != "" && sample.ReportedCost != nil && previousCost == nil {
		_, found, qerr := queryOne(
			"SELECT 1 FROM agent_usage_records WHERE agent_id = ? AND session_id = ? LIMIT 1",
			sample.AgentID, sample.SessionID)
		if qerr != nil {
			return qerr
		}
		costStartUnknown = found
	}
	if sample.CostCounterID != "" && sample.ReportedCost != nil {
		costJSON, merr := json.Marshal(map[string]any{"reportedCost": reportedCost})
		if merr != nil {
			return merr
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO agent_usage_checkpoints VALUES (?, ?, ?) ON CONFLICT(agent_id, counter_id) DO UPDATE SET tokens_json = excluded.tokens_json",
			sample.AgentID, sample.CostCounterID, string(costJSON)); err != nil {
			return err
		}
	}

	if (before == nil && sample.Baseline) || sample.TurnID == "baseline" {
		return tx.Commit()
	}

	var reportedDelta *float64
	if sample.ReportedCost != nil && !costStartUnknown &&
		!(sample.CostCounterID == "" && before != nil && previousCost == nil) {
		base := 0.0
		if previousCost != nil {
			base = *previousCost
		}
		delta := *sample.ReportedCost - base
		if delta < 0 {
			delta = 0
		}
		reportedDelta = &delta
	}
	var estimatedCost *float64
	var rateBasis *string
	if reportedDelta != nil && !(sample.ZeroCostUnpriced && *reportedDelta == 0) {
		estimatedCost = reportedDelta
		basis := agentEventsFinalReportedCostBasis(sample.Provider)
		rateBasis = &basis
	}

	occurredAt := sample.OccurredAt
	if occurredAt == "" {
		activityID := "turn:" + sample.SessionID + ":" + sample.TurnID
		record, found, qerr := queryOne(
			"SELECT occurred_at FROM agent_usage_activity WHERE agent_id = ? AND activity_id = ? LIMIT 1",
			sample.AgentID, activityID)
		if qerr != nil {
			return qerr
		}
		if found {
			occurredAt = textOf(record, "occurred_at")
		}
	}
	if occurredAt == "" {
		occurredAt = nowRFC3339Millis()
	}

	deltaJSON, err := agentEventsFinalMarshalTokens(agentEventsFinalTokensFromSlice(deltaValues), nil, false)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO agent_usage_records
		   (agent_id, record_id, session_id, turn_id, provider, model, occurred_at, tokens_json, estimated_cost_usd, rate_basis, recorded_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sample.AgentID, digest, sample.SessionID, sample.TurnID, sample.Provider, sample.Model,
		occurredAt, deltaJSON, estimatedCost, rateBasis, nowRFC3339Millis()); err != nil {
		return err
	}
	return tx.Commit()
}
