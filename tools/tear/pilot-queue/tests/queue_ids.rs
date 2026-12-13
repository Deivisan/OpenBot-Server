//! Tear property tests for the queue receipt ids.
//!
//! The app's optimistic conversation row keys off the **delivery id**
//! (`conversationMessageId(receipt)`), so two things must always hold:
//!
//! 1. `build_queued_entry` uses one id for both the delivery and the persisted
//!    user message, and injects both into the body the worker replays.
//! 2. A delivery reloaded from `projection_queue_deliveries` after a host
//!    restart keeps those ids instead of minting a new user message id.
//!
//! Run from this directory with `cargo test`. A failure shrinks to the smallest
//! body and prints a `PBT_REPLAY=tpbt2_…` command.

use std::path::{Path, PathBuf};
use std::sync::Arc;

use openbot_core::acp::Acp;
use openbot_core::files::Store;
use openbot_core::{new_uuid, Ctx};
use openbot_queue::entry::build_queued_entry;
use openbot_queue::queue_store;
use serde_json::{json, Value};
use tear_pbt::prelude::*;

/// Text plus the two optional identifiers the app may send.
type Body = (String, Option<String>, Option<String>);

fn ctx_for(dir: &Path) -> Ctx {
    Ctx {
        acp: Arc::new(Acp::new("/nonexistent-acp-agent".to_string())),
        workdir: dir.to_path_buf(),
        user_data: dir.to_path_buf(),
        turn: Arc::new(tokio::sync::Mutex::new(())),
        events: None,
        files: Arc::new(Store::new(dir)),
    }
}

fn pilot_dir() -> PathBuf {
    let dir = std::env::temp_dir().join(format!("openbot-tear-pilot-{}", new_uuid()));
    std::fs::create_dir_all(&dir).expect("create the pilot directory");
    dir
}

/// Generated bodies stay inside what the route accepts: the only invalid
/// input here is empty text, and the generator normalizes that instead of
/// filtering cases away.
fn body_gen() -> Gen<Body> {
    gens::tuple((
        gens::string()
            // The route rejects NUL text (SQLite's SQL text is
            // NUL-terminated); everything else is valid generated input.
            .map(|text| text.replace('\0', ""))
            .map(|text| {
                if text.trim().is_empty() {
                    "hello".to_string()
                } else {
                    text
                }
            }),
        gens::option(gens::alphanumeric()),
        gens::option(gens::alphanumeric()),
    ))
}

fn body_for((text, client, reply): Body) -> Value {
    let mut body = json!({ "text": text });
    let map = body.as_object_mut().expect("object body");
    if let Some(client) = client {
        map.insert("clientMessageId".to_string(), json!(client));
    }
    if let Some(reply) = reply {
        map.insert("replyToMessageId".to_string(), json!(reply));
    }
    body
}

/// The 202 receipt and the persisted user row must share one id, and the
/// replay body must carry both ids. A regression here is exactly the
/// "Não confirmada" bubble that started the 2026-12-12 fix.
#[tear_pbt::test(runs = 200)]
fn queued_entry_and_receipt_share_one_id() {
    let dir = pilot_dir();
    let ctx = ctx_for(&dir);
    property(body_gen(), move |_cx, body| {
        let entry = build_queued_entry(&ctx, "pilot-agent", &body_for(body))
            .expect("generated text is accepted");
        prop_assert_eq!(&entry.id, &entry.message_id);
        prop_assert_eq!(
            entry
                .body
                .get("__openbotQueueMessageId")
                .and_then(Value::as_str),
            Some(entry.message_id.as_str())
        );
        prop_assert_eq!(
            entry
                .body
                .get("__openbotQueueDeliveryId")
                .and_then(Value::as_str),
            Some(entry.id.as_str())
        );
    })
    .check();
}

/// Persist a generated delivery, reload it through the real mirror and assert
/// the ids survive. This exercises `queued_from_row`, the path a host restart
/// takes, with a unique agent id per case so cases never share rows.
#[test]
fn hydrated_delivery_keeps_the_receipt_ids() {
    let dir = pilot_dir();
    // Point the public store wrappers at this test's directory. Without the
    // override a `cargo test` binary that cargo places outside `deps/` would
    // resolve the real profile; the pilot must never touch it.
    std::env::set_var("OPENBOT_HEADLESS_USER_DATA", &dir);
    let ctx = ctx_for(&dir);
    let rt = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .enable_all()
        .build()
        .expect("build the tokio runtime");
    property(body_gen(), move |_cx, body| {
        let entry = build_queued_entry(&ctx, "pilot-agent", &body_for(body))
            .expect("generated text is accepted");
        let agent = format!("tear-pilot-{}", new_uuid());
        let expected = (entry.id.clone(), entry.message_id.clone());
        rt.block_on(async {
            queue_store::insert(&agent, &entry)
                .await
                .expect("insert the queued delivery");
            let mut loaded = queue_store::load(&agent)
                .await
                .expect("reload the queued delivery");
            assert_eq!(loaded.len(), 1, "one row for a unique agent");
            let got = loaded.pop().expect("one row");
            assert_eq!(got.id, expected.0, "delivery id survives the reload");
            assert_eq!(got.message_id, expected.1, "message id survives the reload");
            assert_eq!(
                got.body
                    .get("__openbotQueueMessageId")
                    .and_then(Value::as_str),
                Some(expected.1.as_str()),
                "replay body carries the message id"
            );
            assert_eq!(
                got.body
                    .get("__openbotQueueDeliveryId")
                    .and_then(Value::as_str),
                Some(expected.0.as_str()),
                "replay body carries the delivery id"
            );
            queue_store::delete(&agent, &expected.0)
                .await
                .expect("delete the pilot row");
        });
    })
    .check();
}

/// The first Tear run generated `"\0"` and found that the SQL mirror's
/// literals are NUL-terminated. The route now rejects that body as a 400
/// instead of failing the INSERT with a 500.
#[test]
fn nul_text_is_rejected_before_the_mirror() {
    let dir = pilot_dir();
    let ctx = ctx_for(&dir);
    let error = build_queued_entry(&ctx, "pilot-agent", &json!({"text": "a\u{0}b"}))
        .err()
        .expect("NUL text is invalid");
    assert_eq!(error.code, "invalid_request");
    assert_eq!(error.status, 400);
}
