//! Host analytics (`GET /v1/analytics`, `host-analytics-v1.ts`): a real
//! activity report aggregated over the projections this host already
//! writes — turns, provider sessions, thread messages and threads —
//! instead of the minimal empty shape that used to live in
//! `host_surface.rs`.
//!
//! Wire contract: `packages/contracts/src/team-protocol/host-analytics-v1.ts`
//! (`decodeHostAnalyticsV1Response`) and
//! `packages/contracts/src/ipc-host-analytics.ts` (input: `startDate`,
//! `endDate`, `timeZone`, optional `agentId`). The Bun aggregates the
//! same shape from `agent_usage_records` / `agent_usage_activity`
//! (`src/backend/database/usage-report.ts`); this host has neither table
//! and records no token usage at all (no ACP usage capture), so the token
//! and cost fields stay null/0 and `missingUsageTurns` equals `turns` —
//! the honest signal that every turn lacks a usage record. The counters
//! that ARE real: `sessions`, `turns`, `userMessages`,
//! `assistantMessages`, the daily buckets, the per-model and per-agent
//! breakdowns (by activity, not tokens) and `providerDaily`.
//!
//! Capability name correction: the registry (`current.ts`) and the Bun
//! route gate both name it `host-analytics`, not `host-analytics-v1`
//! (`host-analytics-v1.ts` is only the codec filename and declares no
//! `_CAPABILITY`). The capability is deliberately NOT announced: the
//! token/cost core — the point of an analytics screen — has no producer
//! on this host, and announcing would show zero tokens for real usage.
//! A usage producer (ACP frame capture of opencode usage, Class A) is
//! the follow-up that makes this announceable; announcing is then a
//! one-line change (add `"host-analytics"` to the array in `rpc.rs`).
//!
//! Input: query params `startDate`, `endDate`, `timeZone` (all three)
//! and optional `agentId`. When all three are absent the report covers
//! the last 30 days ending today in the system timezone, so the app's
//! burst probe (no query) still gets a 200 with real dates. When any is
//! present all three are required and validated like the Bun
//! (`parseAnalyticsRange`): `YYYY-MM-DD`, start <= end, at most 367
//! days, a real IANA zone. Invalid input is 400; an unknown `agentId`
//! is 404 `agent_not_found` (Bun parity). Missing tables or a missing
//! database degrade to the empty report instead of a 500: no activity
//! yet means zero counters, and the burst probe must never fail on a
//! fresh host.
//!
//! Dashboard (`dashboard-v1`) lives here too, as an honest 400: the Bun
//! host serves `POST /v1/dashboard` and `/v1/dashboard/actions` from a
//! dashboard store (`src/main/team-api/route-dashboard.ts`, cards with
//! revision, move/resize/remove actions). This host has no dashboard
//! store — nothing creates dashboard cards (no agent dashboard
//! producer, no workflow dashboard) — so there is no snapshot to read
//! and no card to act on. Both routes answer 400 before the body is
//! read (the same refusal the Bun makes when its dashboard service is
//! absent), and the capability is **not** announced.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod host_analytics` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `sqlite_json_rows`, `query_get`,
//! `load_agents`).

use chrono::{DateTime, Duration, NaiveDate, Utc};
use chrono_tz::Tz;
use openbot_core::*;
use serde_json::{json, Value};
use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};

/// Longest range the contract accepts (Bun `parseAnalyticsRange`).
const MAX_RANGE_DAYS: i64 = 366;
/// Default window when the query carries no range: 30 days ending today.
const DEFAULT_RANGE_DAYS: i64 = 29;

/// One activity bucket: distinct sessions plus the counters this host can
/// really measure. Token fields are always null/0 — there is no usage
/// producer on this host, so `missingUsageTurns` equals `turns`.
#[derive(Default)]
struct Bucket {
    sessions: HashSet<String>,
    turns: u64,
    user_messages: u64,
    assistant_messages: u64,
}

impl Bucket {
    /// The 13-field totals object the codec requires, as a JSON map so
    /// row builders can add `date`, `provider`/`model`, `agentId`/`share`.
    fn totals_map(&self) -> serde_json::Map<String, Value> {
        let value = json!({
            "uncachedInput": null,
            "cachedInput": null,
            "cacheCreation": null,
            "output": null,
            "estimatedCostUsd": null,
            "processedTokens": 0,
            "sessions": self.sessions.len(),
            "userMessages": self.user_messages,
            "assistantMessages": self.assistant_messages,
            "turns": self.turns,
            "missingUsageTurns": self.turns,
            "unpricedRecords": 0,
            "incompleteRecords": 0,
        });
        value.as_object().expect("totals is an object").clone()
    }

    fn totals_json(&self) -> Value {
        Value::Object(self.totals_map())
    }
}

/// A turn row from `projection_turns`.
struct TurnRow {
    turn_id: String,
    thread_id: String,
    session_id: Option<String>,
    started_at: DateTime<Utc>,
}

/// A message row from `projection_thread_messages`.
struct MessageRow {
    thread_id: String,
    turn_id: Option<String>,
    is_user: bool,
    created_at: DateTime<Utc>,
}

/// Strict `YYYY-MM-DD` with a real calendar date (Bun `dateValue`).
fn parse_date(value: &str) -> Option<NaiveDate> {
    if value.len() != 10 {
        return None;
    }
    NaiveDate::parse_from_str(value, "%Y-%m-%d")
        .ok()
        .filter(|date| date.format("%Y-%m-%d").to_string() == value)
}

fn parse_tz(name: &str) -> Option<Tz> {
    if name.is_empty() || name.len() > 100 {
        return None;
    }
    name.parse::<Tz>().ok()
}

/// The system zone for the default window (`host-timezone-v1` snapshot).
fn system_time_zone() -> (Tz, String) {
    let name = openbot_core::hostinfo::host_timezone()
        .get("systemTimezone")
        .and_then(Value::as_str)
        .unwrap_or("UTC")
        .to_string();
    match parse_tz(&name) {
        Some(tz) => (tz, name),
        None => (chrono_tz::UTC, "UTC".to_string()),
    }
}

fn parse_dates(query: &[(String, String)]) -> Result<(NaiveDate, NaiveDate, Tz, String), RpcError> {
    let start = query_get(query, "startDate");
    let end = query_get(query, "endDate");
    let zone = query_get(query, "timeZone");
    if start.is_none() && end.is_none() && zone.is_none() {
        // No range: the last 30 days ending today, system timezone.
        let (tz, name) = system_time_zone();
        let today = Utc::now().with_timezone(&tz).date_naive();
        let start = today - Duration::days(DEFAULT_RANGE_DAYS);
        return Ok((start, today, tz, name));
    }
    let (Some(start), Some(end), Some(zone)) = (start, end, zone) else {
        return Err(invalid_request(
            "analytics requires startDate, endDate and timeZone",
        ));
    };
    let start = parse_date(&start).ok_or_else(|| invalid_request("invalid analytics startDate"))?;
    let end = parse_date(&end).ok_or_else(|| invalid_request("invalid analytics endDate"))?;
    if end < start {
        return Err(invalid_request("analytics startDate is after endDate"));
    }
    if (end - start).num_days() > MAX_RANGE_DAYS {
        return Err(invalid_request("analytics range is longer than 367 days"));
    }
    let tz = parse_tz(&zone).ok_or_else(|| invalid_request("invalid analytics timeZone"))?;
    Ok((start, end, tz, zone))
}

async fn parse_agent_id(ctx: &Ctx, query: &[(String, String)]) -> Result<Option<String>, RpcError> {
    let Some(agent_id) = query_get(query, "agentId") else {
        return Ok(None);
    };
    if agent_id.len() > 256 {
        return Err(invalid_request("invalid analytics agentId"));
    }
    // Unknown agent is 404 (Bun parity); an unreadable agent list means
    // the filter just matches nothing instead of failing the probe.
    if let Ok(agents) = load_agents(ctx).await {
        if !agents.iter().any(|agent| agent.id == agent_id) {
            return Err(RpcError::new("agent_not_found", "agent not found", 404));
        }
    }
    Ok(Some(agent_id))
}

/// A row query that degrades to "no rows" on any failure: a missing table
/// or database means no activity yet, and the burst probe must never get
/// a 500 for that. `sqlite_json_rows` already logs the failure.
async fn rows_or_empty(ctx: &Ctx, query: &str) -> Vec<Value> {
    sqlite_json_rows(ctx, query).await.unwrap_or_default()
}

fn parse_ts(value: &Value) -> Option<DateTime<Utc>> {
    value
        .as_str()
        .and_then(|text| DateTime::parse_from_rfc3339(text).ok())
        .map(|dt| dt.with_timezone(&Utc))
}

async fn load_turns(ctx: &Ctx, from: &str, to: &str) -> Vec<TurnRow> {
    let query = format!(
        "SELECT turn_id, thread_id, provider_session_id, started_at FROM projection_turns \
         WHERE started_at >= '{from}' AND started_at < '{to}'"
    );
    let mut turns = Vec::new();
    for row in rows_or_empty(ctx, &query).await {
        let Some(started_at) = row.get("started_at").and_then(parse_ts) else {
            continue;
        };
        turns.push(TurnRow {
            turn_id: row
                .get("turn_id")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string(),
            thread_id: row
                .get("thread_id")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string(),
            session_id: row
                .get("provider_session_id")
                .and_then(Value::as_str)
                .map(str::to_string),
            started_at,
        });
    }
    turns
}

async fn load_sessions(ctx: &Ctx) -> HashMap<String, (String, String)> {
    let mut map = HashMap::new();
    for row in rows_or_empty(
        ctx,
        "SELECT id, provider, model FROM projection_provider_sessions",
    )
    .await
    {
        if let (Some(id), Some(provider), Some(model)) = (
            row.get("id").and_then(Value::as_str),
            row.get("provider").and_then(Value::as_str),
            row.get("model").and_then(Value::as_str),
        ) {
            map.insert(id.to_string(), (provider.to_string(), model.to_string()));
        }
    }
    map
}

async fn load_thread_agents(ctx: &Ctx) -> HashMap<String, String> {
    let mut map = HashMap::new();
    for row in rows_or_empty(ctx, "SELECT thread_id, agent_id FROM projection_threads").await {
        if let (Some(thread), Some(agent)) = (
            row.get("thread_id").and_then(Value::as_str),
            row.get("agent_id").and_then(Value::as_str),
        ) {
            map.insert(thread.to_string(), agent.to_string());
        }
    }
    map
}

async fn load_messages(ctx: &Ctx, from: &str, to: &str) -> Vec<MessageRow> {
    let query = format!(
        "SELECT thread_id, turn_id, author, created_at FROM projection_thread_messages \
         WHERE created_at >= '{from}' AND created_at < '{to}'"
    );
    let mut messages = Vec::new();
    for row in rows_or_empty(ctx, &query).await {
        let Some(created_at) = row.get("created_at").and_then(parse_ts) else {
            continue;
        };
        messages.push(MessageRow {
            thread_id: row
                .get("thread_id")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string(),
            turn_id: row
                .get("turn_id")
                .and_then(Value::as_str)
                .map(str::to_string),
            is_user: row.get("author").and_then(Value::as_str) == Some("user"),
            created_at,
        });
    }
    messages
}

/// When collection started: the earliest turn ever recorded. Empty when
/// no turn exists yet (the minimal report used `""` too).
async fn load_collection_started_at(ctx: &Ctx) -> String {
    rows_or_empty(ctx, "SELECT MIN(started_at) AS v FROM projection_turns")
        .await
        .first()
        .and_then(|row| row.get("v"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string()
}

/// `GET /v1/analytics`: the activity report over the requested range.
pub async fn analytics(
    ctx: &Ctx,
    _body: &Value,
    query: &[(String, String)],
) -> Result<Value, RpcError> {
    let (start, end, tz, time_zone) = parse_dates(query)?;
    let agent_id = parse_agent_id(ctx, query).await?;
    // SQL window with the Bun's padding: one day before the range and two
    // days after, so a timestamp near a timezone edge is never cut off
    // before the Rust-side local-date filter runs.
    let window_start = start - Duration::days(1);
    let window_end = end + Duration::days(2);
    let from = format!("{}T00:00:00.000Z", window_start.format("%Y-%m-%d"));
    let to = format!("{}T00:00:00.000Z", window_end.format("%Y-%m-%d"));

    let threads = load_thread_agents(ctx).await;
    let agent_threads: Option<HashSet<String>> = agent_id.as_ref().map(|id| {
        threads
            .iter()
            .filter(|(_, agent)| *agent == id)
            .map(|(thread, _)| thread.clone())
            .collect()
    });
    let sessions = load_sessions(ctx).await;
    let turns = load_turns(ctx, &from, &to).await;
    let messages = load_messages(ctx, &from, &to).await;
    let collection_started_at = load_collection_started_at(ctx).await;

    let in_range = |date: NaiveDate| date >= start && date <= end;
    let in_agent = |thread: &str| {
        agent_threads
            .as_ref()
            .map_or(true, |set| set.contains(thread))
    };

    let mut totals = Bucket::default();
    let mut daily: BTreeMap<NaiveDate, Bucket> = BTreeMap::new();
    let mut models: BTreeMap<(String, String), Bucket> = BTreeMap::new();
    let mut agents: BTreeMap<String, Bucket> = BTreeMap::new();
    let mut provider_days: BTreeSet<(NaiveDate, String)> = BTreeSet::new();
    let mut updated_at: Option<DateTime<Utc>> = None;
    // turn_id -> session_id, for attributing messages to a model.
    let mut turn_session: HashMap<String, Option<String>> = HashMap::new();

    for turn in &turns {
        if !in_agent(&turn.thread_id) {
            continue;
        }
        let date = turn.started_at.with_timezone(&tz).date_naive();
        if !in_range(date) {
            continue;
        }
        turn_session.insert(turn.turn_id.clone(), turn.session_id.clone());
        totals.turns += 1;
        if let Some(session) = &turn.session_id {
            totals.sessions.insert(session.clone());
        }
        let day = daily.entry(date).or_default();
        day.turns += 1;
        if let Some(session) = &turn.session_id {
            day.sessions.insert(session.clone());
        }
        if let Some(session) = &turn.session_id {
            if let Some((provider, model)) = sessions.get(session) {
                let bucket = models.entry((provider.clone(), model.clone())).or_default();
                bucket.turns += 1;
                bucket.sessions.insert(session.clone());
                provider_days.insert((date, provider.clone()));
            }
        }
        if let Some(agent) = threads.get(&turn.thread_id) {
            let bucket = agents.entry(agent.clone()).or_default();
            bucket.turns += 1;
            if let Some(session) = &turn.session_id {
                bucket.sessions.insert(session.clone());
            }
        }
        updated_at = Some(match updated_at {
            Some(seen) => seen.max(turn.started_at),
            None => turn.started_at,
        });
    }

    for msg in &messages {
        if !in_agent(&msg.thread_id) {
            continue;
        }
        let date = msg.created_at.with_timezone(&tz).date_naive();
        if !in_range(date) {
            continue;
        }
        let day = daily.entry(date).or_default();
        if msg.is_user {
            totals.user_messages += 1;
            day.user_messages += 1;
        } else {
            totals.assistant_messages += 1;
            day.assistant_messages += 1;
        }
        if let Some(agent) = threads.get(&msg.thread_id) {
            let bucket = agents.entry(agent.clone()).or_default();
            if msg.is_user {
                bucket.user_messages += 1;
            } else {
                bucket.assistant_messages += 1;
            }
        }
        // Model attribution needs the message's turn and its session; a
        // message whose turn started outside the window (or has none) still
        // counts in totals/daily/agents, just not in any model row.
        if let Some(turn_id) = &msg.turn_id {
            if let Some(Some(session)) = turn_session.get(turn_id) {
                if let Some((provider, model)) = sessions.get(session) {
                    let bucket = models.entry((provider.clone(), model.clone())).or_default();
                    if msg.is_user {
                        bucket.user_messages += 1;
                    } else {
                        bucket.assistant_messages += 1;
                    }
                }
            }
        }
        updated_at = Some(match updated_at {
            Some(seen) => seen.max(msg.created_at),
            None => msg.created_at,
        });
    }

    // One daily row per date in range, even when empty (Bun parity).
    let mut daily_rows = Vec::new();
    let mut date = start;
    while date <= end {
        let mut row = daily
            .get(&date)
            .map(|bucket| bucket.totals_map())
            .unwrap_or_else(|| Bucket::default().totals_map());
        row.insert(
            "date".to_string(),
            json!(date.format("%Y-%m-%d").to_string()),
        );
        daily_rows.push(Value::Object(row));
        date += Duration::days(1);
    }
    let mut model_rows = Vec::new();
    for ((provider, model), bucket) in &models {
        let mut row = bucket.totals_map();
        row.insert("provider".to_string(), json!(provider));
        row.insert("model".to_string(), json!(model));
        row.insert("share".to_string(), json!(0.0));
        model_rows.push(Value::Object(row));
    }
    let mut agent_rows = Vec::new();
    for (agent, bucket) in &agents {
        let mut row = bucket.totals_map();
        row.insert("agentId".to_string(), json!(agent));
        row.insert("share".to_string(), json!(0.0));
        agent_rows.push(Value::Object(row));
    }
    let provider_daily_rows: Vec<Value> = provider_days
        .iter()
        .map(|(date, provider)| {
            json!({
                "date": date.format("%Y-%m-%d").to_string(),
                "provider": provider,
                "processedTokens": 0,
                "estimatedCostUsd": null,
            })
        })
        .collect();

    let mut report = json!({
        "startDate": start.format("%Y-%m-%d").to_string(),
        "endDate": end.format("%Y-%m-%d").to_string(),
        "timeZone": time_zone,
        "collectionStartedAt": collection_started_at,
        "updatedAt": updated_at.map(|dt| dt.to_rfc3339_opts(chrono::SecondsFormat::Millis, true)),
        "totals": totals.totals_json(),
        "daily": daily_rows,
        "models": model_rows,
        "agents": agent_rows,
        "providerDaily": provider_daily_rows,
    });
    if let Some(agent_id) = &agent_id {
        report
            .as_object_mut()
            .expect("report is an object")
            .insert("agentId".to_string(), json!(agent_id));
    }
    Ok(report)
}

// ---------------------------------------------------------------------------
// Dashboard (`dashboard-v1`): honest 400, no dashboard store
// ---------------------------------------------------------------------------

/// The single answer of `POST /v1/dashboard` and
/// `POST /v1/dashboard/actions` (`dashboard-v1`): 400
/// `invalid_request`, with the Bun `error.team.dashboardUnsupported`
/// message. The body is never inspected, matching `routeDashboard`
/// (the service check comes before `readJson`). See the module header:
/// this host has no dashboard store, so there is no snapshot to read
/// and no card to move, resize or remove. The capability is **not**
/// announced.
pub fn dashboard_unavailable() -> RpcError {
    invalid_request("dashboard is unavailable on this host")
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use openbot_rpc::rpc::handle_text;

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("host-analytics-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    fn scratch(prefix: &str) -> PathBuf {
        let dir =
            std::env::temp_dir().join(format!("openbot-analytics-{prefix}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn ctx_for(dir: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    fn sqlite(dir: &Path, sql: &str) {
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(sql)
            .status()
            .expect("sqlite3");
        assert!(status.success(), "sqlite3 failed: {sql}");
    }

    fn query(pairs: &[(&str, &str)]) -> Vec<(String, String)> {
        pairs
            .iter()
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .collect()
    }

    /// Two agents, two sessions, three turns and five messages over
    /// 2026-01-05..2026-01-06 (UTC), so every bucket is pinned.
    fn analytics_fixture(dir: &Path) {
        sqlite(
            dir,
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT, updated_at TEXT, agent_json TEXT, sort_order INTEGER); \
             CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL); \
             CREATE TABLE projection_provider_sessions (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, \
             provider TEXT NOT NULL, external_session_id TEXT NOT NULL, model TEXT NOT NULL, \
             effort TEXT NOT NULL, state TEXT NOT NULL, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, resume_cursor TEXT, last_event_sequence INTEGER NOT NULL); \
             CREATE TABLE projection_turns (turn_id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, \
             provider_session_id TEXT, status TEXT NOT NULL, started_at TEXT NOT NULL, \
             completed_at TEXT, last_event_sequence INTEGER NOT NULL); \
             CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, message_id TEXT NOT NULL, \
             turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL, item_type TEXT, \
             created_at TEXT NOT NULL, ordinal INTEGER NOT NULL, message_json TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, group_start TEXT, group_first INTEGER, \
             group_id TEXT, turn_rank INTEGER, PRIMARY KEY(thread_id, message_id));",
        );
        sqlite(
            dir,
            "INSERT INTO projection_agents VALUES \
             ('agent-1','t-1','claude-sonnet-4','2026-01-05T10:00:00.000Z','{}',1), \
             ('agent-2','t-2','gpt-5','2026-01-05T12:00:00.000Z','{}',2); \
             INSERT INTO projection_threads VALUES \
             ('t-1','agent-1','one',NULL,'2026-01-05T10:00:00.000Z','2026-01-06T10:00:00.000Z',1), \
             ('t-2','agent-2','two',NULL,'2026-01-05T12:00:00.000Z','2026-01-05T12:00:00.000Z',1); \
             INSERT INTO projection_provider_sessions VALUES \
             ('ps-1','t-1','anthropic','ext-1','claude-sonnet-4','low','active','2026-01-05T10:00:00.000Z','2026-01-05T10:00:00.000Z',NULL,1), \
             ('ps-2','t-2','openai','ext-2','gpt-5','low','active','2026-01-05T12:00:00.000Z','2026-01-05T12:00:00.000Z',NULL,1); \
             INSERT INTO projection_turns VALUES \
             ('turn-1','t-1','ps-1','completed','2026-01-05T10:00:00.000Z','2026-01-05T10:01:00.000Z',1), \
             ('turn-2','t-1','ps-1','completed','2026-01-06T10:00:00.000Z','2026-01-06T10:01:00.000Z',1), \
             ('turn-3','t-2','ps-2','completed','2026-01-05T12:00:00.000Z','2026-01-05T12:01:00.000Z',1); \
             INSERT INTO projection_thread_messages VALUES \
             ('t-1','m-1','turn-1','user','sent',NULL,'2026-01-05T10:01:00.000Z',1,'{}',1,NULL,NULL,NULL,NULL), \
             ('t-1','m-2','turn-1','agent-1','sent',NULL,'2026-01-05T10:02:00.000Z',2,'{}',1,NULL,NULL,NULL,NULL), \
             ('t-1','m-3','turn-2','user','sent',NULL,'2026-01-06T10:01:00.000Z',3,'{}',1,NULL,NULL,NULL,NULL), \
             ('t-2','m-4','turn-3','user','sent',NULL,'2026-01-05T12:01:00.000Z',1,'{}',1,NULL,NULL,NULL,NULL), \
             ('t-2','m-5','turn-3','agent-2','sent',NULL,'2026-01-05T12:02:00.000Z',2,'{}',1,NULL,NULL,NULL,NULL);",
        );
    }

    fn range_query() -> Vec<(String, String)> {
        query(&[
            ("startDate", "2026-01-05"),
            ("endDate", "2026-01-06"),
            ("timeZone", "UTC"),
        ])
    }

    #[tokio::test]
    async fn analytics_empty_on_fresh_dir() {
        let dir = scratch("empty");
        let ctx = ctx_for(&dir);
        let report = analytics(&ctx, &json!(null), &range_query())
            .await
            .expect("analytics on a fresh dir");
        assert_eq!(report["startDate"], "2026-01-05");
        assert_eq!(report["endDate"], "2026-01-06");
        assert_eq!(report["timeZone"], "UTC");
        assert_eq!(report["collectionStartedAt"], "");
        assert!(report["updatedAt"].is_null());
        assert_eq!(report["totals"]["sessions"], 0);
        assert_eq!(report["totals"]["turns"], 0);
        assert_eq!(report["totals"]["userMessages"], 0);
        assert_eq!(report["totals"]["assistantMessages"], 0);
        assert_eq!(report["totals"]["missingUsageTurns"], 0);
        assert!(report["totals"]["uncachedInput"].is_null());
        assert_eq!(report["totals"]["processedTokens"], 0);
        assert_eq!(report["daily"].as_array().unwrap().len(), 2);
        assert_eq!(report["daily"][0]["date"], "2026-01-05");
        assert_eq!(report["daily"][1]["date"], "2026-01-06");
        assert_eq!(report["daily"][0]["turns"], 0);
        assert!(report["models"].as_array().unwrap().is_empty());
        assert!(report["agents"].as_array().unwrap().is_empty());
        assert!(report["providerDaily"].as_array().unwrap().is_empty());
        assert!(report.get("agentId").is_none());
    }

    #[tokio::test]
    async fn analytics_aggregates_real_rows() {
        let dir = scratch("rows");
        analytics_fixture(&dir);
        let ctx = ctx_for(&dir);
        let report = analytics(&ctx, &json!(null), &range_query())
            .await
            .expect("analytics over the fixture");
        assert_eq!(report["collectionStartedAt"], "2026-01-05T10:00:00.000Z");
        assert_eq!(report["updatedAt"], "2026-01-06T10:01:00.000Z");
        let totals = &report["totals"];
        assert_eq!(totals["sessions"], 2);
        assert_eq!(totals["turns"], 3);
        assert_eq!(totals["userMessages"], 3);
        assert_eq!(totals["assistantMessages"], 2);
        assert_eq!(totals["missingUsageTurns"], 3);
        assert!(totals["uncachedInput"].is_null());
        assert!(totals["estimatedCostUsd"].is_null());
        assert_eq!(totals["processedTokens"], 0);
        let daily = report["daily"].as_array().unwrap();
        assert_eq!(daily.len(), 2);
        assert_eq!(daily[0]["sessions"], 2);
        assert_eq!(daily[0]["turns"], 2);
        assert_eq!(daily[0]["userMessages"], 2);
        assert_eq!(daily[0]["assistantMessages"], 2);
        assert_eq!(daily[1]["sessions"], 1);
        assert_eq!(daily[1]["turns"], 1);
        assert_eq!(daily[1]["userMessages"], 1);
        assert_eq!(daily[1]["assistantMessages"], 0);
        let models = report["models"].as_array().unwrap();
        assert_eq!(models.len(), 2);
        let anthropic = models
            .iter()
            .find(|m| m["model"] == "claude-sonnet-4")
            .unwrap();
        assert_eq!(anthropic["provider"], "anthropic");
        assert_eq!(anthropic["sessions"], 1);
        assert_eq!(anthropic["turns"], 2);
        assert_eq!(anthropic["userMessages"], 2);
        assert_eq!(anthropic["assistantMessages"], 1);
        assert_eq!(anthropic["share"].as_f64(), Some(0.0));
        let openai = models.iter().find(|m| m["model"] == "gpt-5").unwrap();
        assert_eq!(openai["sessions"], 1);
        assert_eq!(openai["turns"], 1);
        assert_eq!(openai["userMessages"], 1);
        assert_eq!(openai["assistantMessages"], 1);
        let agents = report["agents"].as_array().unwrap();
        assert_eq!(agents.len(), 2);
        let agent1 = agents.iter().find(|a| a["agentId"] == "agent-1").unwrap();
        assert_eq!(agent1["sessions"], 1);
        assert_eq!(agent1["turns"], 2);
        assert_eq!(agent1["userMessages"], 2);
        assert_eq!(agent1["assistantMessages"], 1);
        let provider_daily = report["providerDaily"].as_array().unwrap();
        assert_eq!(provider_daily.len(), 3);
        assert!(provider_daily.iter().any(|c| c["date"] == "2026-01-05"
            && c["provider"] == "anthropic"
            && c["processedTokens"] == 0
            && c["estimatedCostUsd"].is_null()));
        assert!(provider_daily
            .iter()
            .any(|c| c["date"] == "2026-01-05" && c["provider"] == "openai"));
        assert!(provider_daily
            .iter()
            .any(|c| c["date"] == "2026-01-06" && c["provider"] == "anthropic"));
    }

    #[tokio::test]
    async fn analytics_agent_filter() {
        let dir = scratch("filter");
        analytics_fixture(&dir);
        let ctx = ctx_for(&dir);
        let mut q = range_query();
        q.push(("agentId".to_string(), "agent-1".to_string()));
        let report = analytics(&ctx, &json!(null), &q)
            .await
            .expect("analytics for agent-1");
        assert_eq!(report["agentId"], "agent-1");
        assert_eq!(report["totals"]["sessions"], 1);
        assert_eq!(report["totals"]["turns"], 2);
        assert_eq!(report["totals"]["userMessages"], 2);
        assert_eq!(report["totals"]["assistantMessages"], 1);
        assert_eq!(report["agents"].as_array().unwrap().len(), 1);
        assert_eq!(report["models"].as_array().unwrap().len(), 1);
        assert_eq!(report["models"][0]["model"], "claude-sonnet-4");
    }

    #[tokio::test]
    async fn analytics_rejects_bad_input() {
        let dir = scratch("bad");
        analytics_fixture(&dir);
        let ctx = ctx_for(&dir);
        let cases: Vec<Vec<(String, String)>> = vec![
            query(&[
                ("startDate", "2026-13-01"),
                ("endDate", "2026-01-06"),
                ("timeZone", "UTC"),
            ]),
            query(&[
                ("startDate", "2026-01-06"),
                ("endDate", "2026-01-05"),
                ("timeZone", "UTC"),
            ]),
            query(&[
                ("startDate", "2026-01-01"),
                ("endDate", "2027-01-03"),
                ("timeZone", "UTC"),
            ]),
            query(&[
                ("startDate", "2026-01-05"),
                ("endDate", "2026-01-06"),
                ("timeZone", "Not/AZone"),
            ]),
            query(&[("startDate", "2026-01-05")]),
            query(&[
                ("startDate", "2026-01-05"),
                ("endDate", "2026-01-06"),
                ("timeZone", "UTC"),
                ("agentId", "agent-nope"),
            ]),
        ];
        for (index, q) in cases.iter().enumerate() {
            let err = analytics(&ctx, &json!(null), q)
                .await
                .expect_err("bad input must fail");
            if index == 5 {
                assert_eq!(err.code, "agent_not_found", "case {index}");
                assert_eq!(err.status, 404, "case {index}");
            } else {
                assert_eq!(err.code, "invalid_request", "case {index}");
                assert_eq!(err.status, 400, "case {index}");
            }
        }
    }

    #[tokio::test]
    async fn dashboard_read_is_an_honest_400() {
        let dir = scratch("dashboard-read");
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "/v1/dashboard", json!({})).await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(
            frame["error"]["message"], "dashboard is unavailable on this host",
            "{frame}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn dashboard_actions_is_an_honest_400() {
        let dir = scratch("dashboard-actions");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/dashboard/actions",
            json!({"type": "remove", "cardId": "card-1"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }
}
