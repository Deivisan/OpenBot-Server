//! Build a `QueuedMessage` from a chat-send body.
//!
//! Extracted from `rpc.rs` in the 2026-12-08 crate split. It returns a
//! `crate::queue::QueuedMessage`, so it lives in `openbot-queue` (putting
//! it in `openbot-core` would make core depend on queue while queue
//! depends on core — a cycle).

use openbot_core::{
    invalid_request, is_identifier, new_uuid, now_rfc3339_millis, Ctx, RpcError, MAX_TEXT_CHARS,
};
use serde_json::json;
use serde_json::Value;

pub fn build_queued_entry(
    ctx: &Ctx,
    _agent_id: &str,
    body: &Value,
) -> Result<crate::queue::QueuedMessage, RpcError> {
    let text = body
        .get("text")
        .or_else(|| body.get("message"))
        .or_else(|| body.get("content"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim()
        .to_string();
    if text.is_empty() {
        return Err(RpcError::new("invalid_request", "text is required", 400));
    }
    if text.chars().count() > MAX_TEXT_CHARS {
        return Err(RpcError::new("invalid_request", "text is too long", 400));
    }
    let mut draft_ids = Vec::new();
    let mut summaries = Vec::new();
    if let Some(ids) = body.get("attachmentDraftIds").and_then(Value::as_array) {
        for id in ids.iter().filter_map(Value::as_str) {
            if ctx.files.attachment(id).is_none() {
                return Err(invalid_request("attachment draft not found"));
            }
            match ctx.files.summary(id) {
                Some(summary) => {
                    summaries.push(summary);
                    draft_ids.push(id.to_string());
                }
                None => return Err(invalid_request("attachment draft is unreadable")),
            }
        }
    }
    let id = new_uuid();
    // The app's optimistic conversation row uses the DELIVERY id
    // (`conversationMessageId(receipt)`), not the receipt's `messageId`.
    // Both ids are therefore the same value: the persisted user row and
    // the queue row must match for the app to dedupe its bubble (and for
    // the queued projection filter to hide the right row).
    let message_id = id.clone();
    // Carry both through the replayed body so the persisted row keeps
    // the ids the 202 receipt answered with.
    let mut stored_body = body.clone();
    if let Some(map) = stored_body.as_object_mut() {
        map.insert("__openbotQueueMessageId".to_string(), json!(message_id));
        map.insert("__openbotQueueDeliveryId".to_string(), json!(id));
    }
    Ok(crate::queue::QueuedMessage {
        id,
        message_id,
        client_message_id: body
            .get("clientMessageId")
            .and_then(Value::as_str)
            .filter(|id| is_identifier(id))
            .map(str::to_string),
        text,
        attachments: summaries,
        attachment_draft_ids: draft_ids,
        reply_to_message_id: body
            .get("replyToMessageId")
            .and_then(Value::as_str)
            .filter(|value| is_identifier(value))
            .map(str::to_string),
        status: "queued".to_string(),
        editing: false,
        edit_id: None,
        turn_id: None,
        created_at: now_rfc3339_millis(),
        body: stored_body,
    })
}
