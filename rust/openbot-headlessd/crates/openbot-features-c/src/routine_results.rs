//! Routine results (`routine-results-v1`): where a routine's answer is posted.
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/routine-results-v1.ts`
//! and the app decoder in `packages/contracts/src/ipc-routine-results.ts`. The
//! three routes are admin `POST`s (the codec builds `fields(...)` requests and
//! `packages/team-client` sends every one of them with `POST`; the two reads
//! also answer to `GET` with the routine refs in the query string, per the
//! dispatch in `rpc.rs`):
//!
//! * `POST /v1/admin/routine-results/options` — `{connections, platforms}`
//! * `POST /v1/admin/routine-results/destination` — `{destination}`
//! * `POST /v1/admin/routine-results/destination/update` — `{destination}`
//!
//! **No connection is invented.** Routine results are posted through a
//! messaging connection (Slack/Discord/Telegram) and those connectors live in
//! the Bun host; this headless host ships none (`ROADMAP.md` P3 keeps
//! channels/connectors as a separate project, and nothing populates
//! `projection_channels`). `options.connections` is therefore honestly empty —
//! the app renders no destination picker for an empty list
//! (`routine-result-destination.tsx`), which is the truthful screen for this
//! host — and a non-null destination cannot be resolved to a platform, so the
//! update rejects it with `invalid_request` (400), the same answer the Bun
//! route gives for a connection that is off (`routineResultConnectionOff`).
//! `options.platforms` is additive information: the destination platform set
//! the codec declares (`ROUTINE_RESULTS_PLATFORMS`), i.e. what a connector
//! would have to speak, never a claim that one exists.
//!
//! The preference is persisted per routine in its own settings section,
//! `<userData>/settings/routine-results.json`, through `settings.rs`
//! (`settings::load` for the read, `settings::mutate` for the write — no
//! hand-rolled read-modify-write): a saved destination survives a restart and
//! a missing/corrupt section reads as the honest default `null`, never an
//! error. The stored record is re-validated against the codec on read, so a
//! damaged field degrades to "no destination" instead of a guessed one.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, ...).

use openbot_core::settings;
use openbot_core::*;
use serde_json::{json, Value};

const SECTION: &str = "routine-results";
/// Codec `name = string(256)` (connection and place names), in
/// UTF-16 units (JS `.length`).
const MAX_NAME_UTF16: usize = 256;
/// `ROUTINE_RESULTS_PLATFORMS` in the codec.
const PLATFORMS: [&str; 3] = ["slack", "discord", "telegram"];

// ---------------------------------------------------------------------------
// Supported connections (the honest list)
// ---------------------------------------------------------------------------

/// Messaging connections this host can post into: none, because no connector
/// ships with the headless host (see the module docs). Kept as one function so
/// the day a connector exists, `options` and the update validation both see
/// it without touching the wire shapes.
fn connections() -> Vec<Value> {
    Vec::new()
}

/// `{connections, platforms}` (`routine-results-v1` `options`). `platforms`
/// is additive on the wire: the codec's `fields({connections})` decoder
/// ignores unknown keys.
pub fn options() -> Value {
    json!({"connections": connections(), "platforms": PLATFORMS})
}

// ---------------------------------------------------------------------------
// Destination validation
// ---------------------------------------------------------------------------

fn bounded(value: Option<&Value>, maximum: usize) -> Option<String> {
    value
        .and_then(Value::as_str)
        .filter(|text| !text.is_empty() && utf16_len_ok(text, maximum))
        .map(str::to_string)
}

fn required_id(value: Option<&Value>) -> Option<String> {
    value
        .and_then(Value::as_str)
        .filter(|text| is_identifier(text))
        .map(str::to_string)
}

/// `{agentId, routineId}` of a request (or of a stored destination key).
fn routine_ref(body: &Value) -> Result<(String, String), RpcError> {
    let agent_id =
        required_id(body.get("agentId")).ok_or_else(|| invalid_request("agentId is required"))?;
    let routine_id = required_id(body.get("routineId"))
        .ok_or_else(|| invalid_request("routineId is required"))?;
    Ok((agent_id, routine_id))
}

/// One connection entry as the update sees it (`options` shape).
fn connection_by_id(connection_id: &str) -> Option<Value> {
    connections()
        .into_iter()
        .find(|entry| entry.get("connectionId").and_then(Value::as_str) == Some(connection_id))
}

/// A stored destination, validated field by field against the codec.
/// `None` for anything the codec would refuse (unknown platform, empty id,
/// over-long name, wrong type) — a damaged record reads as "no destination".
fn stored_destination(value: &Value) -> Option<Value> {
    let platform = value.get("platform").and_then(Value::as_str)?;
    if !PLATFORMS.contains(&platform) {
        return None;
    }
    Some(json!({
        "connectionId": required_id(value.get("connectionId"))?,
        "platform": platform,
        "connectionName": bounded(value.get("connectionName"), MAX_NAME_UTF16)?,
        "placeId": required_id(value.get("placeId"))?,
        "placeName": bounded(value.get("placeName"), MAX_NAME_UTF16)?,
    }))
}

/// `routines.<agentId>.<routineId>` of the section document.
fn saved_destination(doc: &Value, agent_id: &str, routine_id: &str) -> Option<Value> {
    doc.get("routines")?
        .get(agent_id)?
        .get(routine_id)
        .and_then(stored_destination)
}

fn clear_destination(doc: &mut Value, agent_id: &str, routine_id: &str) {
    let Some(root) = doc.as_object_mut() else {
        return;
    };
    let empty = {
        let Some(routines) = root.get_mut("routines").and_then(Value::as_object_mut) else {
            return;
        };
        if let Some(routine_map) = routines.get_mut(agent_id).and_then(Value::as_object_mut) {
            routine_map.remove(routine_id);
            if routine_map.is_empty() {
                routines.remove(agent_id);
            }
        }
        routines.is_empty()
    };
    if empty {
        root.remove("routines");
    }
}

fn store_destination(doc: &mut Value, agent_id: &str, routine_id: &str, destination: &Value) {
    if !doc.is_object() {
        *doc = json!({});
    }
    // Every level is ensured an object before descending; a level that
    // still is not one (impossible after the ensure) stops the write
    // instead of panicking the daemon.
    let Some(root) = doc.as_object_mut() else {
        return;
    };
    let routines = root
        .entry("routines".to_string())
        .or_insert_with(|| json!({}));
    if !routines.is_object() {
        *routines = json!({});
    }
    let Some(routines) = routines.as_object_mut() else {
        return;
    };
    let agent = routines
        .entry(agent_id.to_string())
        .or_insert_with(|| json!({}));
    if !agent.is_object() {
        *agent = json!({});
    }
    if let Some(agent) = agent.as_object_mut() {
        agent.insert(routine_id.to_string(), destination.clone());
    }
}

// ---------------------------------------------------------------------------
// Routes
// ---------------------------------------------------------------------------

/// `{destination}` for one routine: the saved preference, or `null` when
/// nothing (valid) is stored — the codec's only default.
pub fn destination(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let (agent_id, routine_id) = routine_ref(body)?;
    let doc = settings::load(ctx, SECTION);
    Ok(json!({"destination": saved_destination(&doc, &agent_id, &routine_id)}))
}

/// Validates and stores `{agentId, routineId, destination}`; returns
/// `{destination}` as stored. `null` clears the preference; a destination for
/// a connection this host does not have is a 400 (`invalid_request`).
pub async fn update_destination(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let (agent_id, routine_id) = routine_ref(body)?;
    let destination = match body.get("destination") {
        None => return Err(invalid_request("destination is required")),
        Some(Value::Null) => None,
        Some(value) if value.is_object() => {
            let connection_id = required_id(value.get("connectionId"))
                .ok_or_else(|| invalid_request("connectionId is required"))?;
            let place_id = required_id(value.get("placeId"))
                .ok_or_else(|| invalid_request("placeId is required"))?;
            let place_name = bounded(value.get("placeName"), MAX_NAME_UTF16)
                .ok_or_else(|| invalid_request("placeName is required"))?;
            let connection = connection_by_id(&connection_id).ok_or_else(|| {
                invalid_request("connectionId is not an available messaging connection")
            })?;
            let platform = connection
                .get("platform")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string();
            let connection_name = connection
                .get("connectionName")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string();
            Some(json!({
                "connectionId": connection_id,
                "platform": platform,
                "connectionName": connection_name,
                "placeId": place_id,
                "placeName": place_name,
            }))
        }
        Some(_) => return Err(invalid_request("destination is invalid")),
    };
    let saved = match destination {
        None => {
            settings::mutate(ctx, SECTION, |doc| {
                clear_destination(doc, &agent_id, &routine_id);
                Ok(())
            })
            .await?;
            None
        }
        Some(destination) => {
            settings::mutate(ctx, SECTION, |doc| {
                store_destination(doc, &agent_id, &routine_id, &destination);
                Ok(())
            })
            .await?;
            Some(destination)
        }
    };
    Ok(json!({"destination": saved}))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::path::PathBuf;
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn ctx_for(dir: &std::path::Path) -> Ctx {
        Ctx {
            acp: Arc::new(Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    fn ok(result: Result<Value, RpcError>) -> Value {
        match result {
            Ok(value) => value,
            Err(error) => panic!(
                "expected Ok, got {} ({}): {}",
                error.status, error.code, error.message
            ),
        }
    }

    fn err(result: Result<Value, RpcError>) -> (String, u16) {
        match result {
            Ok(value) => panic!("expected Err, got {value}"),
            Err(error) => (error.code, error.status),
        }
    }

    fn routine_body() -> Value {
        json!({"agentId": "agent-1", "routineId": "routine-1"})
    }

    #[test]
    fn options_advertise_no_invented_connection() {
        let snapshot = options();
        // This host ships no Slack/Discord/Telegram connector: nothing to post to.
        let connections = snapshot["connections"]
            .as_array()
            .expect("connections is an array");
        assert!(
            connections.is_empty(),
            "no connection can be advertised: {snapshot}"
        );
        // The declared platform set is present, unique and knows only the codec's values.
        let platforms: Vec<&str> = snapshot["platforms"]
            .as_array()
            .expect("platforms is an array")
            .iter()
            .map(|value| value.as_str().expect("platform is a string"))
            .collect();
        assert!(!platforms.is_empty(), "the platform set is not empty");
        let mut unique = platforms.clone();
        unique.sort_unstable();
        unique.dedup();
        assert_eq!(unique.len(), platforms.len(), "platforms must not repeat");
        assert!(platforms
            .iter()
            .all(|platform| PLATFORMS.contains(platform)));
    }

    #[test]
    fn destination_defaults_to_null_without_a_saved_preference() {
        let dir = scratch("routine-results-default");
        let ctx = ctx_for(&dir);
        assert_eq!(
            ok(destination(&ctx, &routine_body())),
            json!({"destination": null})
        );
        // A corrupt section still reads as the default, never a 500.
        let section = dir.join("settings").join("routine-results.json");
        std::fs::create_dir_all(section.parent().expect("settings dir")).unwrap();
        std::fs::write(&section, "{ not json").unwrap();
        assert_eq!(
            ok(destination(&ctx, &routine_body())),
            json!({"destination": null})
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn update_rejects_an_unknown_destination() {
        let dir = scratch("routine-results-invalid");
        let ctx = ctx_for(&dir);
        let cases = [
            // A connection that does not exist on this host.
            json!({"agentId": "agent-1", "routineId": "routine-1",
                   "destination": {"connectionId": "slack-work", "placeId": "C1", "placeName": "general"}}),
            // Missing destination key entirely (the codec requires it).
            json!({"agentId": "agent-1", "routineId": "routine-1"}),
            // Bad routine refs.
            json!({"routineId": "routine-1", "destination": null}),
            json!({"agentId": "", "routineId": "routine-1", "destination": null}),
            // Bad place fields.
            json!({"agentId": "agent-1", "routineId": "routine-2",
                   "destination": {"connectionId": "slack-work", "placeName": "general"}}),
            json!({"agentId": "agent-1", "routineId": "routine-3",
                   "destination": {"connectionId": "slack-work", "placeId": "C1", "placeName": ""}}),
        ];
        for body in cases {
            assert_eq!(
                err(update_destination(&ctx, &body).await),
                ("invalid_request".to_string(), 400),
                "{body}"
            );
        }
        // Nothing was written and the read still reports the default.
        assert!(!dir.join("settings").join("routine-results.json").exists());
        assert_eq!(
            ok(destination(&ctx, &routine_body())),
            json!({"destination": null})
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn update_round_trips_the_persisted_preference() {
        let dir = scratch("routine-results-roundtrip");
        let ctx = ctx_for(&dir);
        // A destination that a connector-capable build saved (or one left by
        // an earlier host) is read back through the settings section.
        settings::save(
            &ctx,
            SECTION,
            &json!({"routines": {"agent-1": {"routine-1": {
                "connectionId": "slack-work",
                "platform": "slack",
                "connectionName": "Acme",
                "placeId": "C1",
                "placeName": "general"
            }}}}),
        )
        .map_err(|error| error.code)
        .expect("seed the section");
        assert_eq!(
            ok(destination(&ctx, &routine_body())),
            json!({"destination": {
                "connectionId": "slack-work",
                "platform": "slack",
                "connectionName": "Acme",
                "placeId": "C1",
                "placeName": "general"
            }})
        );
        // Another routine is untouched by that preference.
        let other = json!({"agentId": "agent-1", "routineId": "routine-2"});
        assert_eq!(ok(destination(&ctx, &other)), json!({"destination": null}));

        // Clearing the preference is the valid update on this host, and the
        // clear is what the next read reports.
        let cleared = json!({"agentId": "agent-1", "routineId": "routine-1", "destination": null});
        assert_eq!(
            ok(update_destination(&ctx, &cleared).await),
            json!({"destination": null})
        );
        assert_eq!(
            ok(destination(&ctx, &routine_body())),
            json!({"destination": null})
        );
        assert_eq!(settings::load(&ctx, SECTION), json!({}));

        // A record the codec would refuse reads as "no destination" too.
        settings::save(
            &ctx,
            SECTION,
            &json!({"routines": {"agent-1": {"routine-1": {
                "connectionId": "teams-work",
                "platform": "teams",
                "connectionName": "Acme",
                "placeId": "C1",
                "placeName": "general"
            }}}}),
        )
        .map_err(|error| error.code)
        .expect("seed a damaged section");
        assert_eq!(
            ok(destination(&ctx, &routine_body())),
            json!({"destination": null})
        );

        let _ = std::fs::remove_dir_all(&dir);
    }
}
