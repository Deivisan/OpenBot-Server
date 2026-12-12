//! CRM, email, email drafts and email templates (`crm-v1`, `email-v1`,
//! `email-drafts-v1`, `email-templates-v1`).
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` in the fork
//! (`crm-v1.ts`, `email-v1.ts`, `email-drafts-v1.ts`) and the IPC codecs
//! (`src/ipc-email.ts`: `isEmailSettings`, `isEmailOverview`,
//! `isEmailListPage`, `isEmailDraftInput`, `isEmailTemplateLibrary`).
//!
//! * CRM — the app's customer/plan/payment book. This host has no CRM
//!   source (no connected provider to sync from), so the reads answer the
//!   codec's empty shapes (`overview` all empty lists, `customers` /
//!   `payments` / `activity` empty pages) and `apply` / `source-connect` /
//!   `source-disconnect` / `source-sync` answer an honest 400: there is
//!   nothing to apply to and no source to connect. `settings` /
//!   `set-settings` are a real section (`crm`: `{enabled}`), default
//!   disabled. `crm-v1` is **not** announced: the source operations cannot
//!   function on this host.
//! * Email — the app's mail client. This host has no mail account (no
//!   provider, no IMAP/SMTP), so `overview` is the empty library
//!   (`{accounts: [], folders: [], tags: [], rules: []}`), `list` is the
//!   empty page (`{threads: [], next: null}`), and `detect` /
//!   `add-account` / `update-account` / `remove-account` / `thread` /
//!   `apply` / `send` / `enhance` answer an honest 400: there is no account
//!   to read from or send through. `settings` / `set-settings` are a real
//!   section (`email`: `{enabled}`), default disabled. `email-v1` is
//!   **not** announced.
//! * Drafts — a real local store (`email-drafts` section): `save-draft`
//!   validates the draft (account, addresses, subject/text UTF-16 budgets)
//!   and stores it, answering `{ok: true, ref}`; `delete-draft` removes it
//!   (idempotent) and answers `{ok: true}`. Drafts never leave the host —
//!   there is no account to send them through — but the store itself is
//!   real, so `email-drafts-v1` **is** announced.
//! * Templates — a real local store (`email-templates` section):
//!   `templates` returns the library (`{templates, signatures,
//!   defaults}`), `save-template` / `remove-template` and
//!   `save-signature` / `remove-signature` write it. Template text fields
//!   are validated (name/subject/text UTF-16 budgets); style keys
//!   (`design`, `color`, `logo`, `picture`) are stored verbatim. `defaults`
//!   is always `[]`: with no account there is nothing to default a
//!   signature to. `email-templates-v1` **is** announced.
//! * Signature cards — a real local store in the same section:
//!   `signature-cards` lists the stored cards (`{cards: []}`) and
//!   `save-signature-card` creates or updates a signature from a card
//!   (the card's rendered text becomes the signature text, capped at
//!   2_000 UTF-16 units) and stores the card keyed by the signature id;
//!   an unknown id answers `{ok: false, error: "missing"}`.
//!   `email-signature-cards-v1` **is** announced. Saving or removing a
//!   plain signature drops its card, as in the Bun store.
//! * Pictures — a real local store: `add-picture` validates the upload
//!   (png/jpeg/gif, at most 700_000 bytes, dimensions read from the image
//!   headers) and writes the bytes to
//!   `<userData>/email-template-pictures/<id>.<ext>`; `picture` reads
//!   them back. An undecodable or oversize image answers
//!   `{ok: false, error: "picture"}` and an unknown id
//!   `{ok: false, error: "missing"}`. Part of `email-templates-v1`,
//!   already announced.
//! * `set-default-signature` answers `{ok: false, error: "missing"}`:
//!   the Bun service requires an existing account before it touches the
//!   store, and this host has none. `suggest` and `attachment` answer an
//!   honest 400 (they need an account and a provider). `add-account` /
//!   `update-account` / `remove-account` answer an honest 400 (no mail
//!   service); the contract paths are dispatched alongside the older
//!   `add` / `update` / `remove` arms. `email-v1` is **not** announced.
//!
//! The 400s check the missing service before parsing the body (precedent:
//! `custom_agents::unavailable`, `host_update::remote_updates_disabled`).
//! All string limits are UTF-16 units (JS `.length`), never chars.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `utf16_len_ok`).

use base64::{engine::general_purpose::STANDARD as B64, Engine as _};
use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::collections::HashSet;
use std::path::PathBuf;

const SECTION_CRM: &str = "crm";
const SECTION_EMAIL: &str = "email";
const SECTION_DRAFTS: &str = "email-drafts";
const SECTION_TEMPLATES: &str = "email-templates";

/// `EMAIL_LIMITS.address` (320), `subject` (1_000), `text` (200_000).
const MAX_ADDRESS_UTF16: usize = 320;
const MAX_SUBJECT_UTF16: usize = 1_000;
const MAX_TEXT_UTF16: usize = 200_000;
/// `EMAIL_LIMITS.recipients` — the per-field recipient cap.
const MAX_RECIPIENTS: usize = 100;
/// `EMAIL_TEMPLATE_LIMITS`: templates 100, signatures 50, name 100,
/// signature text 2_000.
const MAX_TEMPLATES: usize = 100;
const MAX_SIGNATURES: usize = 50;
const MAX_TEMPLATE_NAME_UTF16: usize = 100;
const MAX_SIGNATURE_UTF16: usize = 2_000;
/// `EMAIL_TEMPLATE_LIMITS.pictureBytes` (700_000) and its base64 form
/// (`ceil(700_000 / 3) * 4`); `pictureSide` 10_000; `unusedPictures` 20.
const MAX_PICTURE_BYTES: usize = 700_000;
const MAX_PICTURE_DATA_LEN: usize = 933_336;
const MAX_PICTURE_SIDE: u32 = 10_000;
const MAX_UNUSED_PICTURES: usize = 20;

/// Serializes the picture sweep in `email_add_picture` against the
/// saves that can newly reference a picture (`email_save_template`,
/// `email_save_signature_card`): the sweep decides from a loaded
/// document which stale pictures are unreferenced, so a reference
/// committed between that load and the deletions would lose its
/// file. Holding this lock across load -> sweep -> write (and across
/// the referencing saves' mutate) makes the two linearizable: a
/// reference committed first is seen and kept; a picture swept first
/// was unreferenced and stale when collected, exactly as in the
/// sequential order. Lock order is always this lock, then the
/// settings section lock inside `settings::mutate`.
static PICTURE_LOCK: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());
/// Unused pictures older than a day are dropped on upload (Bun
/// `UNUSED_PICTURE_AGE_MS`, 24 h).
const UNUSED_PICTURE_AGE_SECS: u64 = 86_400;
/// `EMAIL_SIGNATURE_CARD_LIMITS`: field 200, lines 6, links 4, url 2_000.
const MAX_CARD_FIELD_UTF16: usize = 200;
const MAX_CARD_LINES: usize = 6;
const MAX_CARD_LINKS: usize = 4;
const MAX_CARD_URL_UTF16: usize = 2_000;
const PICTURE_TYPES: [(&str, &str); 3] = [
    ("image/png", "png"),
    ("image/jpeg", "jpg"),
    ("image/gif", "gif"),
];

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

fn is_email_address(value: &str) -> bool {
    if !utf16_len_ok(value, MAX_ADDRESS_UTF16) || value.is_empty() {
        return false;
    }
    if value.chars().any(char::is_whitespace) {
        return false;
    }
    let mut parts = value.split('@');
    let (Some(local), Some(domain), None) = (parts.next(), parts.next(), parts.next()) else {
        return false;
    };
    !local.is_empty() && !domain.is_empty() && domain.contains('.')
}

fn opt_bool(body: &Value, key: &str) -> Option<bool> {
    body.get(key).and_then(Value::as_bool)
}

// ---------------------------------------------------------------------------
// CRM (`crm-v1.ts`)
// ---------------------------------------------------------------------------

/// Codec-shaped answer: the CRM overview, all empty — no customers, tags,
/// proposals or sources on this host.
pub async fn crm_overview(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "crm overview")?;
    Ok(json!({
        "statuses": [],
        "tags": [],
        "privateFields": [],
        "agentIds": [],
        "proposals": [],
        "sources": [],
    }))
}

/// Codec-shaped answer: the customer page, empty. `after` (optional) is a
/// positive ordinal cursor.
pub async fn crm_customers(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "crm customers")?;
    if let Some(after) = body.get("after") {
        let ok = after.as_u64().map(|n| n >= 1).unwrap_or(false);
        if !ok {
            return Err(invalid_request(
                "crm customers after must be a positive integer",
            ));
        }
    }
    Ok(json!({"customers": [], "next": null}))
}

/// Codec-shaped answer: the payment page, empty. `state` is required
/// (`open` | `paid`); `customerId` and `after` are optional.
pub async fn crm_payments(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "crm payments")?;
    match body.get("state").and_then(Value::as_str) {
        Some("open") | Some("paid") => {}
        _ => return Err(invalid_request("crm payments state must be open or paid")),
    }
    if let Some(customer_id) = body.get("customerId") {
        if !customer_id.as_str().map(is_identifier).unwrap_or(false) {
            return Err(invalid_request(
                "crm payments customerId must be an identifier",
            ));
        }
    }
    Ok(json!({"payments": [], "next": null}))
}

/// Codec-shaped answer: the activity page, empty. `customerId` is required.
pub async fn crm_activity(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "crm activity")?;
    match body.get("customerId").and_then(Value::as_str) {
        Some(id) if is_identifier(id) => {}
        _ => {
            return Err(invalid_request(
                "crm activity customerId must be an identifier",
            ))
        }
    }
    Ok(json!({"activity": [], "next": null}))
}

/// Honest 400: applying a CRM change needs a connected CRM source, which
/// this host has none of. Checked before parsing the body.
pub async fn crm_apply(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("crm is unavailable on this host"))
}

/// Honest 400: no CRM source can be connected on this host.
pub async fn crm_source_connect(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("crm is unavailable on this host"))
}

/// Honest 400: no CRM source is connected on this host.
pub async fn crm_source_disconnect(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("crm is unavailable on this host"))
}

/// Honest 400: no CRM source is connected on this host.
pub async fn crm_source_sync(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("crm is unavailable on this host"))
}

/// The CRM settings snapshot (`{enabled}`), default disabled.
pub async fn crm_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "crm settings")?;
    let doc = settings::load(ctx, SECTION_CRM);
    Ok(json!({"enabled": doc.get("enabled").and_then(Value::as_bool).unwrap_or(false)}))
}

/// Write the CRM settings snapshot. Unknown keys are discarded.
pub async fn crm_set_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "crm settings")?;
    let Some(enabled) = opt_bool(body, "enabled") else {
        return Err(invalid_request("crm settings enabled must be a boolean"));
    };
    let saved = settings::mutate(ctx, SECTION_CRM, |doc| {
        doc["enabled"] = json!(enabled);
        Ok(())
    })
    .await?;
    Ok(json!({"enabled": saved.get("enabled").and_then(Value::as_bool).unwrap_or(false)}))
}

// ---------------------------------------------------------------------------
// Email (`email-v1.ts`, codecs in `src/ipc-email.ts`)
// ---------------------------------------------------------------------------

/// The email settings snapshot (`{enabled}`), default disabled.
pub async fn email_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "email settings")?;
    let doc = settings::load(ctx, SECTION_EMAIL);
    Ok(json!({"enabled": doc.get("enabled").and_then(Value::as_bool).unwrap_or(false)}))
}

/// Write the email settings snapshot. Unknown keys are discarded.
pub async fn email_set_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "email settings")?;
    let Some(enabled) = opt_bool(body, "enabled") else {
        return Err(invalid_request("email settings enabled must be a boolean"));
    };
    let saved = settings::mutate(ctx, SECTION_EMAIL, |doc| {
        doc["enabled"] = json!(enabled);
        Ok(())
    })
    .await?;
    Ok(json!({"enabled": saved.get("enabled").and_then(Value::as_bool).unwrap_or(false)}))
}

/// Codec-shaped answer: the email overview, empty — no accounts, folders,
/// tags or rules on this host.
pub async fn email_overview(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "email overview")?;
    Ok(json!({
        "accounts": [],
        "folders": [],
        "tags": [],
        "rules": [],
    }))
}

/// Honest 400: detecting a mail provider needs a provider to detect.
pub async fn email_detect(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: no mail account can be added on this host.
pub async fn email_add_account(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: no mail account exists on this host.
pub async fn email_update_account(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: no mail account exists on this host.
pub async fn email_remove_account(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Codec-shaped answer: the thread list page, empty. `accountId` and
/// `folderPath` are required; the optional filters are validated lightly
/// (a present `before` must be a positive integer).
pub async fn email_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "email list")?;
    match body.get("accountId").and_then(Value::as_str) {
        Some(id) if is_identifier(id) => {}
        _ => {
            return Err(invalid_request(
                "email list accountId must be an identifier",
            ))
        }
    }
    match body.get("folderPath").and_then(Value::as_str) {
        Some(path) if !path.is_empty() && utf16_len_ok(path, 1_000) => {}
        _ => {
            return Err(invalid_request(
                "email list folderPath must be a non-empty path",
            ))
        }
    }
    if let Some(before) = body.get("before") {
        if !before.as_u64().map(|n| n >= 1).unwrap_or(false) {
            return Err(invalid_request(
                "email list before must be a positive integer",
            ));
        }
    }
    Ok(json!({"threads": [], "next": null}))
}

/// Honest 400: no mail account exists to read a thread from.
pub async fn email_thread(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: applying an email change needs a mail account.
pub async fn email_apply(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: sending needs a mail account.
pub async fn email_send(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: enhancing dictation needs a mail account (and a provider).
pub async fn email_enhance(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

// ---------------------------------------------------------------------------
// Email drafts (`email-drafts-v1.ts`) — real local store
// ---------------------------------------------------------------------------

fn draft_ref(uid: u64) -> Value {
    json!({"folderPath": "Drafts", "uid": uid})
}

type DraftFields = (String, String, Vec<String>, Vec<String>, String, String);

fn validate_draft(body: &Value) -> Result<DraftFields, RpcError> {
    let account_id = body
        .get("accountId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request("draft accountId must be an identifier"))?;
    let from = body
        .get("from")
        .and_then(Value::as_str)
        .filter(|addr| is_email_address(addr))
        .ok_or_else(|| invalid_request("draft from must be an email address"))?;
    let read_addresses = |key: &str| -> Result<Vec<String>, RpcError> {
        let Some(list) = body.get(key).and_then(Value::as_array) else {
            return Err(invalid_request(&format!("draft {key} must be an array")));
        };
        if list.len() > MAX_RECIPIENTS {
            return Err(invalid_request(&format!(
                "draft {key} has too many recipients"
            )));
        }
        let mut out = Vec::with_capacity(list.len());
        for addr in list {
            match addr.as_str().filter(|a| is_email_address(a)) {
                Some(a) => out.push(a.to_string()),
                None => {
                    return Err(invalid_request(&format!(
                        "draft {key} must hold email addresses"
                    )))
                }
            }
        }
        Ok(out)
    };
    let to = read_addresses("to")?;
    let cc = read_addresses("cc")?;
    let subject = body
        .get("subject")
        .and_then(Value::as_str)
        .filter(|s| utf16_len_ok(s, MAX_SUBJECT_UTF16))
        .ok_or_else(|| invalid_request("draft subject is too long"))?;
    let text = body
        .get("text")
        .and_then(Value::as_str)
        .filter(|t| utf16_len_ok(t, MAX_TEXT_UTF16))
        .ok_or_else(|| invalid_request("draft text is too long"))?;
    Ok((
        account_id.to_string(),
        from.to_string(),
        to,
        cc,
        subject.to_string(),
        text.to_string(),
    ))
}

/// Store a draft and answer `{ok: true, ref}`. With `replaces` set, the
/// referenced draft is replaced in place (same uid); otherwise a new uid is
/// minted. Drafts never leave the host — there is no account to send them
/// through — but the store itself is real.
pub async fn email_save_draft(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "save draft")?;
    let (account_id, from, to, cc, subject, text) = validate_draft(body)?;
    let replaces_uid = body
        .get("replaces")
        .and_then(|r| r.get("uid"))
        .and_then(Value::as_u64);
    let reply_to = body.get("replyTo").cloned().unwrap_or(Value::Null);
    let saved = settings::mutate(ctx, SECTION_DRAFTS, |doc| {
        let next_uid = doc.get("nextUid").and_then(Value::as_u64).unwrap_or(1);
        let uid = match replaces_uid {
            Some(uid)
                if doc
                    .get("drafts")
                    .and_then(|d| d.get(uid.to_string()))
                    .is_some() =>
            {
                uid
            }
            _ => next_uid,
        };
        let draft = json!({
            "id": new_uuid(),
            "accountId": account_id,
            "from": from,
            "to": to,
            "cc": cc,
            "subject": subject,
            "text": text,
            "replyTo": reply_to,
            "folderPath": "Drafts",
            "uid": uid,
        });
        if doc.get("drafts").is_none() {
            doc["drafts"] = json!({});
        }
        doc["drafts"][uid.to_string()] = draft;
        if uid == next_uid {
            doc["nextUid"] = json!(next_uid + 1);
        }
        Ok(())
    })
    .await?;
    let uid = replaces_uid
        .filter(|uid| {
            saved
                .get("drafts")
                .and_then(|d| d.get(uid.to_string()))
                .is_some()
        })
        .unwrap_or_else(|| saved.get("nextUid").and_then(Value::as_u64).unwrap_or(2) - 1);
    Ok(json!({"ok": true, "ref": draft_ref(uid)}))
}

/// Delete a draft (idempotent) and answer `{ok: true}`.
pub async fn email_delete_draft(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "delete draft")?;
    let Some(uid) = body
        .get("ref")
        .and_then(|r| r.get("uid"))
        .and_then(Value::as_u64)
    else {
        return Err(invalid_request(
            "delete draft ref uid must be a positive integer",
        ));
    };
    settings::mutate(ctx, SECTION_DRAFTS, |doc| {
        if let Some(drafts) = doc.get_mut("drafts").and_then(Value::as_object_mut) {
            drafts.remove(&uid.to_string());
        }
        Ok(())
    })
    .await?;
    Ok(json!({"ok": true}))
}

// ---------------------------------------------------------------------------
// Email templates (`email-templates-v1`, codecs in `src/ipc-email.ts`)
// ---------------------------------------------------------------------------

fn template_library(ctx: &Ctx) -> Value {
    let doc = settings::load(ctx, SECTION_TEMPLATES);
    json!({
        "templates": doc.get("templates").cloned().unwrap_or_else(|| json!([])),
        "signatures": doc.get("signatures").cloned().unwrap_or_else(|| json!([])),
        "defaults": [],
    })
}

/// The template library (`{templates, signatures, defaults}`).
pub async fn email_templates(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "email templates")?;
    Ok(template_library(ctx))
}

fn validate_template_text(body: &Value) -> Result<(String, String, String), RpcError> {
    let name = body
        .get("name")
        .and_then(Value::as_str)
        .filter(|n| !n.trim().is_empty() && utf16_len_ok(n, MAX_TEMPLATE_NAME_UTF16))
        .ok_or_else(|| invalid_request("template name must be 1..100 UTF-16 units"))?;
    let subject = body
        .get("subject")
        .and_then(Value::as_str)
        .filter(|s| utf16_len_ok(s, MAX_SUBJECT_UTF16))
        .ok_or_else(|| invalid_request("template subject is too long"))?;
    let text = body
        .get("text")
        .and_then(Value::as_str)
        .filter(|t| utf16_len_ok(t, MAX_TEXT_UTF16))
        .ok_or_else(|| invalid_request("template text is too long"))?;
    Ok((name.to_string(), subject.to_string(), text.to_string()))
}

/// Save a template (create with a new id, or update by `id`) and answer
/// `{ok: true, template}`. Style keys are stored verbatim.
pub async fn email_save_template(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "save template")?;
    let (name, subject, text) = validate_template_text(body)?;
    let id = body
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .unwrap_or_else(new_uuid);
    let style = json!({
        "design": body.get("design").cloned().unwrap_or(Value::Null),
        "color": body.get("color").cloned().unwrap_or(Value::Null),
        "logo": body.get("logo").cloned().unwrap_or(Value::Null),
        "picture": body.get("picture").cloned().unwrap_or(Value::Null),
    });
    // A template can reference a picture; see `PICTURE_LOCK`.
    let _picture_guard = PICTURE_LOCK.lock().await;
    let saved = settings::mutate(ctx, SECTION_TEMPLATES, |doc| {
        if doc.get("templates").is_none() {
            doc["templates"] = json!([]);
        }
        let templates = doc["templates"]
            .as_array_mut()
            .ok_or_else(|| RpcError::host_error("email templates unavailable"))?;
        if templates.len() >= MAX_TEMPLATES
            && !templates
                .iter()
                .any(|t| t.get("id").and_then(Value::as_str) == Some(id.as_str()))
        {
            return Err(invalid_request("too many email templates"));
        }
        let template = json!({
            "id": id,
            "name": name,
            "subject": subject,
            "text": text,
            "design": style["design"],
            "color": style["color"],
            "logo": style["logo"],
            "picture": style["picture"],
            "updatedAt": chrono::Utc::now().timestamp_millis(),
        });
        match templates
            .iter_mut()
            .find(|t| t.get("id").and_then(Value::as_str) == Some(id.as_str()))
        {
            Some(slot) => *slot = template.clone(),
            None => templates.push(template.clone()),
        }
        Ok(())
    })
    .await?;
    let template = saved["templates"]
        .as_array()
        .and_then(|list| {
            list.iter()
                .find(|t| t.get("id").and_then(Value::as_str) == Some(id.as_str()))
        })
        .cloned()
        .unwrap_or_else(|| json!({"id": id}));
    Ok(json!({"ok": true, "template": template}))
}

/// Remove a template (idempotent) and answer `{ok: true}`.
pub async fn email_remove_template(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "remove template")?;
    let Some(id) = body
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
    else {
        return Err(invalid_request("remove template id must be an identifier"));
    };
    settings::mutate(ctx, SECTION_TEMPLATES, |doc| {
        if let Some(list) = doc.get_mut("templates").and_then(Value::as_array_mut) {
            list.retain(|t| t.get("id").and_then(Value::as_str) != Some(id));
        }
        Ok(())
    })
    .await?;
    Ok(json!({"ok": true}))
}

/// Save a signature (create or update by `id`) and answer
/// `{ok: true, signature}`.
pub async fn email_save_signature(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "save signature")?;
    let name = body
        .get("name")
        .and_then(Value::as_str)
        .filter(|n| !n.trim().is_empty() && utf16_len_ok(n, MAX_TEMPLATE_NAME_UTF16))
        .ok_or_else(|| invalid_request("signature name must be 1..100 UTF-16 units"))?;
    let text = body
        .get("text")
        .and_then(Value::as_str)
        .filter(|t| utf16_len_ok(t, MAX_SIGNATURE_UTF16))
        .ok_or_else(|| invalid_request("signature text is too long"))?;
    let id = body
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .unwrap_or_else(new_uuid);
    let saved = settings::mutate(ctx, SECTION_TEMPLATES, |doc| {
        if doc.get("signatures").is_none() {
            doc["signatures"] = json!([]);
        }
        let signatures = doc["signatures"]
            .as_array_mut()
            .ok_or_else(|| RpcError::host_error("email signatures unavailable"))?;
        if signatures.len() >= MAX_SIGNATURES
            && !signatures
                .iter()
                .any(|s| s.get("id").and_then(Value::as_str) == Some(id.as_str()))
        {
            return Err(invalid_request("too many email signatures"));
        }
        let signature = json!({
            "id": id,
            "name": name,
            "text": text,
            "updatedAt": chrono::Utc::now().timestamp_millis(),
        });
        match signatures
            .iter_mut()
            .find(|s| s.get("id").and_then(Value::as_str) == Some(id.as_str()))
        {
            Some(slot) => *slot = signature.clone(),
            None => signatures.push(signature.clone()),
        }
        // Saving a signature drops its card (Bun `saveSignature`).
        drop_card(doc, &id);
        Ok(())
    })
    .await?;
    let signature = saved["signatures"]
        .as_array()
        .and_then(|list| {
            list.iter()
                .find(|s| s.get("id").and_then(Value::as_str) == Some(id.as_str()))
        })
        .cloned()
        .unwrap_or_else(|| json!({"id": id}));
    Ok(json!({"ok": true, "signature": signature}))
}

/// Remove a signature (idempotent) and answer `{ok: true}`.
pub async fn email_remove_signature(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "remove signature")?;
    let Some(id) = body
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
    else {
        return Err(invalid_request("remove signature id must be an identifier"));
    };
    settings::mutate(ctx, SECTION_TEMPLATES, |doc| {
        if let Some(list) = doc.get_mut("signatures").and_then(Value::as_array_mut) {
            list.retain(|s| s.get("id").and_then(Value::as_str) != Some(id));
        }
        // Removing a signature drops its card (Bun `removeSignature`).
        drop_card(doc, id);
        Ok(())
    })
    .await?;
    Ok(json!({"ok": true}))
}

// ---------------------------------------------------------------------------
// Email signature cards, pictures, defaults (`email-v1.ts` template
// routes and `email-signature-cards-v1.ts`)
// ---------------------------------------------------------------------------

fn is_picture_id(value: &str) -> bool {
    (8..=64).contains(&value.len())
        && value
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
}

fn is_template_color(value: &str) -> bool {
    value.len() == 7
        && value.as_bytes()[0] == b'#'
        && value.as_bytes()[1..]
            .iter()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(b))
}

fn is_template_picture(value: &Value) -> bool {
    let Some(picture) = value.as_object() else {
        return false;
    };
    let id_ok = picture
        .get("id")
        .and_then(Value::as_str)
        .map(is_picture_id)
        .unwrap_or(false);
    let side_ok = |key: &str| {
        picture
            .get(key)
            .and_then(Value::as_u64)
            .map(|n| (1..=u64::from(MAX_PICTURE_SIDE)).contains(&n))
            .unwrap_or(false)
    };
    id_ok && side_ok("width") && side_ok("height")
}

fn is_card_url(value: &str) -> bool {
    if !utf16_len_ok(value, MAX_CARD_URL_UTF16) || value.is_empty() {
        return false;
    }
    let lower = value.to_ascii_lowercase();
    for prefix in ["http://", "https://", "mailto:"] {
        if let Some(rest) = lower.strip_prefix(prefix) {
            return !rest.is_empty()
                && !rest
                    .chars()
                    .any(|c| c.is_whitespace() || "<>\"'".contains(c));
        }
    }
    if let Some(rest) = lower.strip_prefix("tel:") {
        let rest = rest.strip_prefix('+').unwrap_or(rest);
        return !rest.is_empty()
            && rest
                .chars()
                .all(|c| c.is_ascii_digit() || " ().-".contains(c));
    }
    false
}

fn drop_card(doc: &mut Value, signature_id: &str) {
    if let Some(cards) = doc.get_mut("cards").and_then(Value::as_array_mut) {
        cards.retain(|c| c.get("signatureId").and_then(Value::as_str) != Some(signature_id));
    }
}

fn cards_of(doc: &Value) -> Vec<Value> {
    doc.get("cards")
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default()
}

/// The card's plain-text rendering (Bun `signatureCardText`): the
/// non-empty trimmed lines joined with newlines; a link renders as
/// `label: target` with the `mailto:`/`tel:` scheme stripped.
fn signature_card_text(card: &Value) -> String {
    let mut lines: Vec<String> = vec![
        card.get("fullName").and_then(Value::as_str).unwrap_or(""),
        card.get("jobTitle").and_then(Value::as_str).unwrap_or(""),
    ]
    .into_iter()
    .map(str::to_string)
    .collect();
    if let Some(extra) = card.get("lines").and_then(Value::as_array) {
        for line in extra {
            if let Some(line) = line.as_str() {
                lines.push(line.to_string());
            }
        }
    }
    if let Some(links) = card.get("links").and_then(Value::as_array) {
        for link in links {
            let label = link.get("label").and_then(Value::as_str).unwrap_or("");
            let url = link.get("url").and_then(Value::as_str).unwrap_or("");
            let target = url
                .strip_prefix("mailto:")
                .or_else(|| url.strip_prefix("MAILTO:"))
                .or_else(|| url.strip_prefix("tel:"))
                .or_else(|| url.strip_prefix("TEL:"))
                .unwrap_or(url);
            lines.push(format!("{}: {target}", label.trim()));
        }
    }
    lines
        .into_iter()
        .map(|line| line.trim().to_string())
        .filter(|line| !line.is_empty())
        .collect::<Vec<_>>()
        .join("\n")
}

fn validate_signature_card(body: &Value) -> Result<(Option<String>, String, Value), RpcError> {
    let id = match body.get("id") {
        Some(Value::Null) | None => None,
        Some(Value::String(id)) if is_identifier(id) => Some(id.clone()),
        _ => {
            return Err(invalid_request(
                "signature card id must be null or an identifier",
            ))
        }
    };
    let name = body
        .get("name")
        .and_then(Value::as_str)
        .filter(|n| !n.trim().is_empty() && utf16_len_ok(n, MAX_TEMPLATE_NAME_UTF16))
        .ok_or_else(|| invalid_request("signature card name must be 1..100 UTF-16 units"))?;
    let Some(card) = body.get("card").and_then(Value::as_object) else {
        return Err(invalid_request("signature card card must be an object"));
    };
    let color_ok = card
        .get("color")
        .and_then(Value::as_str)
        .map(is_template_color)
        .unwrap_or(false);
    if !color_ok {
        return Err(invalid_request("signature card color must be #rrggbb"));
    }
    match card.get("logo") {
        Some(Value::Null) | None => {}
        Some(logo) if is_template_picture(logo) => {}
        _ => {
            return Err(invalid_request(
                "signature card logo must be null or a picture",
            ))
        }
    }
    for key in ["fullName", "jobTitle"] {
        let ok = card
            .get(key)
            .and_then(Value::as_str)
            .map(|s| utf16_len_ok(s, MAX_CARD_FIELD_UTF16))
            .unwrap_or(false);
        if !ok {
            return Err(invalid_request(&format!(
                "signature card {key} must be at most 200 UTF-16 units"
            )));
        }
    }
    match card.get("lines").and_then(Value::as_array) {
        Some(lines)
            if lines.len() <= MAX_CARD_LINES
                && lines.iter().all(|l| {
                    l.as_str()
                        .map(|s| utf16_len_ok(s, MAX_CARD_FIELD_UTF16))
                        .unwrap_or(false)
                }) => {}
        _ => {
            return Err(invalid_request(
                "signature card lines must hold at most 6 fields of 200 UTF-16 units",
            ))
        }
    }
    match card.get("links").and_then(Value::as_array) {
        Some(links)
            if links.len() <= MAX_CARD_LINKS
                && links.iter().all(|l| {
                    let label_ok = l
                        .get("label")
                        .and_then(Value::as_str)
                        .map(|s| !s.trim().is_empty() && utf16_len_ok(s, MAX_CARD_FIELD_UTF16))
                        .unwrap_or(false);
                    let url_ok = l
                        .get("url")
                        .and_then(Value::as_str)
                        .map(is_card_url)
                        .unwrap_or(false);
                    label_ok && url_ok
                }) => {}
        _ => {
            return Err(invalid_request(
                "signature card links must hold at most 4 label/url pairs",
            ))
        }
    }
    Ok((id, name.to_string(), Value::Object(card.clone())))
}

/// The stored signature cards (`{cards: [{signatureId, card}]}`).
pub async fn email_signature_cards(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "email signature cards")?;
    let doc = settings::load(ctx, SECTION_TEMPLATES);
    Ok(json!({"cards": cards_of(&doc)}))
}

/// Save a signature card: creates or updates the signature (its text is
/// the card's rendering) and stores the card keyed by the signature id.
/// An unknown id answers `{ok: false, error: "missing"}`; a card logo
/// that names no stored picture does the same.
pub async fn email_save_signature_card(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "save signature card")?;
    let (id, name, card) = validate_signature_card(body)?;
    let doc = settings::load(ctx, SECTION_TEMPLATES);
    let signatures = doc
        .get("signatures")
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default();
    if let Some(id) = &id {
        if !signatures
            .iter()
            .any(|s| s.get("id").and_then(Value::as_str) == Some(id.as_str()))
        {
            return Ok(json!({"ok": false, "error": "missing"}));
        }
    } else if signatures.len() >= MAX_SIGNATURES {
        return Err(invalid_request("too many email signatures"));
    }
    if let Some(logo) = card.get("logo").and_then(|l| l.as_object()) {
        let logo_id = logo["id"].as_str().unwrap_or("");
        if read_picture(ctx, logo_id).is_none() {
            return Ok(json!({"ok": false, "error": "missing"}));
        }
    }
    let text = signature_card_text(&card);
    if !utf16_len_ok(&text, MAX_SIGNATURE_UTF16) {
        return Err(invalid_request("signature card text is too long"));
    }
    let id = id.unwrap_or_else(new_uuid);
    // A card can reference a picture (logo); see `PICTURE_LOCK`.
    let _picture_guard = PICTURE_LOCK.lock().await;
    let saved = settings::mutate(ctx, SECTION_TEMPLATES, |doc| {
        if doc.get("signatures").is_none() {
            doc["signatures"] = json!([]);
        }
        let signature = json!({
            "id": id,
            "name": name,
            "text": text,
            "updatedAt": chrono::Utc::now().timestamp_millis(),
        });
        let signatures = doc["signatures"]
            .as_array_mut()
            .ok_or_else(|| RpcError::host_error("email signatures unavailable"))?;
        match signatures
            .iter_mut()
            .find(|s| s.get("id").and_then(Value::as_str) == Some(id.as_str()))
        {
            Some(slot) => *slot = signature,
            None => signatures.push(signature),
        }
        drop_card(doc, &id);
        if doc.get("cards").is_none() {
            doc["cards"] = json!([]);
        }
        doc["cards"]
            .as_array_mut()
            .ok_or_else(|| RpcError::host_error("email signature cards unavailable"))?
            .push(json!({"signatureId": id, "card": card}));
        Ok(())
    })
    .await?;
    let signature = saved["signatures"]
        .as_array()
        .and_then(|list| {
            list.iter()
                .find(|s| s.get("id").and_then(Value::as_str) == Some(id.as_str()))
        })
        .cloned()
        .unwrap_or_else(|| json!({"id": id}));
    Ok(json!({"ok": true, "signature": signature}))
}

/// Set the default signature for an account. The Bun service requires
/// an existing account before it touches the store, and this host has
/// no accounts, so the answer is always `{ok: false, error:
/// "missing"}` (after validating the shape).
pub async fn email_set_default_signature(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "set default signature")?;
    match body.get("accountId").and_then(Value::as_str) {
        Some(id) if is_identifier(id) => {}
        _ => {
            return Err(invalid_request(
                "default signature accountId must be an identifier",
            ))
        }
    }
    match body.get("signatureId") {
        Some(Value::Null) | None => {}
        Some(id) if id.as_str().map(is_identifier).unwrap_or(false) => {}
        _ => {
            return Err(invalid_request(
                "default signature signatureId must be null or an identifier",
            ))
        }
    }
    Ok(json!({"ok": false, "error": "missing"}))
}

// --- Pictures ------------------------------------------------------------

fn picture_dir(ctx: &Ctx) -> PathBuf {
    ctx.user_data.join("email-template-pictures")
}

fn picture_path(dir: &std::path::Path, id: &str, mime: &str) -> Option<PathBuf> {
    let ext = PICTURE_TYPES
        .iter()
        .find(|(t, _)| *t == mime)
        .map(|(_, ext)| *ext)?;
    Some(dir.join(format!("{id}.{ext}")))
}

fn read_picture(ctx: &Ctx, id: &str) -> Option<(String, Vec<u8>)> {
    if !is_picture_id(id) {
        return None;
    }
    let dir = picture_dir(ctx);
    for (mime, ext) in PICTURE_TYPES {
        let path = dir.join(format!("{id}.{ext}"));
        if let Ok(bytes) = std::fs::read(&path) {
            return Some((mime.to_string(), bytes));
        }
    }
    None
}

fn png_size(bytes: &[u8]) -> Option<(u32, u32)> {
    if bytes.len() < 24 || bytes[0..8] != [0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A] {
        return None;
    }
    let width = u32::from_be_bytes(bytes[16..20].try_into().ok()?);
    let height = u32::from_be_bytes(bytes[20..24].try_into().ok()?);
    Some((width, height))
}

fn gif_size(bytes: &[u8]) -> Option<(u32, u32)> {
    if bytes.len() < 10 || (&bytes[0..6] != b"GIF87a" && &bytes[0..6] != b"GIF89a") {
        return None;
    }
    let width = u16::from_le_bytes(bytes[6..8].try_into().ok()?) as u32;
    let height = u16::from_le_bytes(bytes[8..10].try_into().ok()?) as u32;
    Some((width, height))
}

fn is_frame_marker(marker: u8) -> bool {
    (0xC0..=0xCF).contains(&marker) && marker != 0xC4 && marker != 0xC8 && marker != 0xCC
}

fn jpeg_size(bytes: &[u8]) -> Option<(u32, u32)> {
    if bytes.len() < 4 || bytes[0] != 0xFF || bytes[1] != 0xD8 {
        return None;
    }
    let mut offset = 2usize;
    while offset + 9 < bytes.len() {
        if bytes[offset] != 0xFF {
            return None;
        }
        let marker = bytes[offset + 1];
        if marker == 0xFF {
            offset += 1;
            continue;
        }
        if is_frame_marker(marker) {
            let height = u16::from_be_bytes(bytes[offset + 5..offset + 7].try_into().ok()?) as u32;
            let width = u16::from_be_bytes(bytes[offset + 7..offset + 9].try_into().ok()?) as u32;
            return Some((width, height));
        }
        offset += 2 + u16::from_be_bytes(bytes[offset + 2..offset + 4].try_into().ok()?) as usize;
    }
    None
}

fn picture_size(mime: &str, bytes: &[u8]) -> Option<(u32, u32)> {
    let (width, height) = match mime {
        "image/png" => png_size(bytes)?,
        "image/jpeg" => jpeg_size(bytes)?,
        "image/gif" => gif_size(bytes)?,
        _ => return None,
    };
    if (1..=MAX_PICTURE_SIDE).contains(&width) && (1..=MAX_PICTURE_SIDE).contains(&height) {
        Some((width, height))
    } else {
        None
    }
}

fn referenced_picture_ids(doc: &Value) -> HashSet<String> {
    let mut ids = HashSet::new();
    if let Some(templates) = doc.get("templates").and_then(Value::as_array) {
        for template in templates {
            for key in ["logo", "picture"] {
                if let Some(id) = template
                    .get(key)
                    .and_then(|p| p.get("id"))
                    .and_then(Value::as_str)
                {
                    ids.insert(id.to_string());
                }
            }
        }
    }
    for card in cards_of(doc) {
        if let Some(id) = card
            .get("card")
            .and_then(|c| c.get("logo"))
            .and_then(|p| p.get("id"))
            .and_then(Value::as_str)
        {
            ids.insert(id.to_string());
        }
    }
    ids
}

/// Store a template picture and answer `{ok: true, picture}`. An
/// undecodable, oversize or dimension-less image answers
/// `{ok: false, error: "picture"}`; unreferenced pictures older than a
/// day are dropped first, and the upload is refused once 20 unreferenced
/// pictures remain (Bun `addPicture`).
pub async fn email_add_picture(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "add picture")?;
    let mime = body
        .get("type")
        .and_then(Value::as_str)
        .filter(|t| PICTURE_TYPES.iter().any(|(mime, _)| mime == t))
        .ok_or_else(|| {
            invalid_request("picture type must be image/png, image/jpeg or image/gif")
        })?;
    let data = body
        .get("data")
        .and_then(Value::as_str)
        .filter(|d| {
            !d.is_empty()
                && d.len() <= MAX_PICTURE_DATA_LEN
                && d.bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b == b'+' || b == b'/' || b == b'=')
        })
        .ok_or_else(|| {
            invalid_request("picture data must be base64 of at most 933336 characters")
        })?;
    let picture_error = || json!({"ok": false, "error": "picture"});
    let Ok(bytes) = B64.decode(data) else {
        return Ok(picture_error());
    };
    if bytes.len() > MAX_PICTURE_BYTES {
        return Ok(picture_error());
    }
    let Some((width, height)) = picture_size(mime, &bytes) else {
        return Ok(picture_error());
    };
    let dir = picture_dir(ctx);
    if settings::ensure_private_dir(&dir).is_err() {
        return Ok(picture_error());
    }
    // Drop stale unreferenced pictures, then refuse when the cap holds.
    // The lock keeps a concurrent template/card save from referencing
    // a picture this sweep is about to delete (see `PICTURE_LOCK`).
    let _picture_guard = PICTURE_LOCK.lock().await;
    let doc = settings::load(ctx, SECTION_TEMPLATES);
    let referenced = referenced_picture_ids(&doc);
    let mut unused = 0usize;
    if let Ok(entries) = std::fs::read_dir(&dir) {
        let now = std::time::SystemTime::now();
        for entry in entries.flatten() {
            let name = entry.file_name().to_string_lossy().into_owned();
            let id = name.split('.').next().unwrap_or("");
            if referenced.contains(id) {
                continue;
            }
            let stale = entry
                .metadata()
                .and_then(|m| m.modified())
                .ok()
                .and_then(|t| now.duration_since(t).ok())
                .map(|age| age.as_secs() > UNUSED_PICTURE_AGE_SECS)
                .unwrap_or(false);
            if stale {
                let _ = std::fs::remove_file(entry.path());
            } else {
                unused += 1;
            }
        }
    }
    if unused >= MAX_UNUSED_PICTURES {
        return Ok(picture_error());
    }
    // Picture ids are 32 lowercase hex chars (Bun `randomBytes(16)`).
    let id = new_uuid().replace('-', "");
    let Some(path) = picture_path(&dir, &id, mime) else {
        return Ok(picture_error());
    };
    // Atomic 0600 write (unpredictable `O_EXCL|O_NOFOLLOW` temp +
    // rename): a plain `fs::write` followed a pre-planted symlink at
    // the picture path and left the file world-readable.
    if settings::atomic_write(&path, &bytes, 0o600).is_err() {
        return Ok(picture_error());
    }
    Ok(json!({"ok": true, "picture": {"id": id, "width": width, "height": height}}))
}

/// Read a stored template picture (`{ok, type, data}`); unknown id is
/// `{ok: false, error: "missing"}`.
pub async fn email_picture(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "email picture")?;
    let Some(id) = body
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| is_picture_id(id))
    else {
        return Err(invalid_request(
            "picture id must be 8..64 lowercase letters or digits",
        ));
    };
    match read_picture(ctx, id) {
        Some((mime, bytes)) => Ok(json!({
            "ok": true,
            "type": mime,
            "data": B64.encode(bytes),
        })),
        None => Ok(json!({"ok": false, "error": "missing"})),
    }
}

/// Honest 400: suggesting replies needs a mail account and a provider.
pub async fn email_suggest(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: downloading an attachment needs a mail account.
pub async fn email_attachment(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::{path::Path, sync::Arc};

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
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

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("crm-email-{}", new_uuid()),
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

    fn result_body(frame: &Value) -> &Value {
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        &frame["result"]["body"]
    }

    fn error_code(frame: &Value) -> (&Value, &Value) {
        (&frame["error"]["code"], &frame["error"]["status"])
    }

    #[tokio::test]
    async fn crm_empty_shapes_and_settings_round_trip() {
        let dir = scratch("crm-empty");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/crm/overview", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({
                "statuses": [], "tags": [], "privateFields": [],
                "agentIds": [], "proposals": [], "sources": [],
            })
        );
        let frame = rpc(&ctx, "/v1/crm/customers", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"customers": [], "next": null})
        );
        let frame = rpc(&ctx, "/v1/crm/payments", json!({"state": "open"})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"payments": [], "next": null})
        );
        let frame = rpc(&ctx, "/v1/crm/payments", json!({"state": "weird"})).await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
        let frame = rpc(&ctx, "/v1/crm/activity", json!({"customerId": "cust-1"})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"activity": [], "next": null})
        );
        let frame = rpc(&ctx, "/v1/crm/apply", json!({"kind": "customer-create"})).await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));

        let frame = rpc(&ctx, "/v1/crm/settings", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"enabled": false}));
        let frame = rpc(&ctx, "/v1/crm/set-settings", json!({"enabled": true})).await;
        assert_eq!(result_body(&frame).clone(), json!({"enabled": true}));
        let frame = rpc(&ctx, "/v1/crm/settings", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"enabled": true}));
    }

    #[tokio::test]
    async fn email_empty_shapes_and_400s() {
        let dir = scratch("email-empty");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/email/overview", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"accounts": [], "folders": [], "tags": [], "rules": []})
        );
        let frame = rpc(
            &ctx,
            "/v1/email/list",
            json!({"accountId": "acc-1", "folderPath": "INBOX"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"threads": [], "next": null})
        );
        let frame = rpc(&ctx, "/v1/email/list", json!({"accountId": "acc-1"})).await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
        for path in [
            "/v1/email/send",
            "/v1/email/detect",
            "/v1/email/add-account",
        ] {
            let frame = rpc(&ctx, path, json!({})).await;
            assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
        }
        let frame = rpc(&ctx, "/v1/email/set-settings", json!({"enabled": true})).await;
        assert_eq!(result_body(&frame).clone(), json!({"enabled": true}));
    }

    #[tokio::test]
    async fn email_draft_save_replace_delete_round_trip() {
        let dir = scratch("email-draft");
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "/v1/email/save-draft",
            json!({
                "accountId": "acc-1",
                "from": "deivi@example.com",
                "to": ["a@example.com"],
                "cc": [],
                "subject": "oi",
                "text": "corpo",
            }),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["ok"], json!(true));
        assert_eq!(body["ref"]["folderPath"], json!("Drafts"));
        assert_eq!(body["ref"]["uid"], json!(1));

        // Replaces the same uid.
        let frame = rpc(
            &ctx,
            "/v1/email/save-draft",
            json!({
                "accountId": "acc-1",
                "from": "deivi@example.com",
                "to": ["b@example.com"],
                "cc": [],
                "subject": "oi 2",
                "text": "corpo 2",
                "replaces": {"folderPath": "Drafts", "uid": 1},
            }),
        )
        .await;
        assert_eq!(result_body(&frame)["ref"]["uid"], json!(1));

        // Bad address is a 400.
        let frame = rpc(
            &ctx,
            "/v1/email/save-draft",
            json!({
                "accountId": "acc-1",
                "from": "not-an-email",
                "to": [],
                "cc": [],
                "subject": "oi",
                "text": "corpo",
            }),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));

        let frame = rpc(
            &ctx,
            "/v1/email/delete-draft",
            json!({"ref": {"folderPath": "Drafts", "uid": 1}}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({"ok": true}));
    }

    #[tokio::test]
    async fn email_template_save_remove_round_trip() {
        let dir = scratch("email-template");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/email/templates", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"templates": [], "signatures": [], "defaults": []})
        );
        let frame = rpc(
            &ctx,
            "/v1/email/save-template",
            json!({
                "name": "Boas-vindas",
                "subject": "Bem-vindo",
                "text": "Olá!",
                "design": "plain",
                "color": "#00ff88",
                "logo": null,
                "picture": null,
            }),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["ok"], json!(true));
        assert_eq!(body["template"]["name"], json!("Boas-vindas"));
        let id = body["template"]["id"]
            .as_str()
            .expect("template id")
            .to_string();

        let frame = rpc(&ctx, "/v1/email/templates", json!({})).await;
        assert_eq!(
            result_body(&frame)["templates"].as_array().unwrap().len(),
            1
        );

        let frame = rpc(&ctx, "/v1/email/remove-template", json!({"id": id})).await;
        assert_eq!(result_body(&frame).clone(), json!({"ok": true}));
        let frame = rpc(&ctx, "/v1/email/templates", json!({})).await;
        assert_eq!(
            result_body(&frame)["templates"].as_array().unwrap().len(),
            0
        );

        // Empty name is a 400.
        let frame = rpc(
            &ctx,
            "/v1/email/save-template",
            json!({"name": " ", "subject": "s", "text": "t"}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
    }

    fn signature_card() -> Value {
        json!({
            "color": "#00ff88",
            "logo": null,
            "fullName": "Deivi Santana",
            "jobTitle": "Analista de Sistemas",
            "lines": ["Feira de Santana"],
            "links": [{"label": "Site", "url": "https://deivi.tech"}],
        })
    }

    #[tokio::test]
    async fn email_signature_card_save_list_round_trip() {
        let dir = scratch("email-sig-card");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/email/signature-cards", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"cards": []}));

        let frame = rpc(
            &ctx,
            "/v1/email/save-signature-card",
            json!({"id": null, "name": "Cartão", "card": signature_card()}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["ok"], json!(true));
        assert_eq!(
            body["signature"]["text"],
            json!(
                "Deivi Santana\nAnalista de Sistemas\nFeira de Santana\nSite: https://deivi.tech"
            )
        );
        let id = body["signature"]["id"]
            .as_str()
            .expect("signature id")
            .to_string();

        let frame = rpc(&ctx, "/v1/email/signature-cards", json!({})).await;
        let cards = result_body(&frame)["cards"].as_array().unwrap();
        assert_eq!(cards.len(), 1);
        assert_eq!(cards[0]["signatureId"], json!(id));

        // Update by id keeps one card and one signature.
        let mut card = signature_card();
        card["jobTitle"] = json!("Fundador da DeiviTech");
        let frame = rpc(
            &ctx,
            "/v1/email/save-signature-card",
            json!({"id": id, "name": "Cartão", "card": card}),
        )
        .await;
        assert_eq!(result_body(&frame)["ok"], json!(true));
        let frame = rpc(&ctx, "/v1/email/signature-cards", json!({})).await;
        assert_eq!(result_body(&frame)["cards"].as_array().unwrap().len(), 1);

        // Unknown id is a codec missing, not a 400.
        let frame = rpc(
            &ctx,
            "/v1/email/save-signature-card",
            json!({"id": "nope", "name": "Cartão", "card": signature_card()}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"ok": false, "error": "missing"})
        );

        // Bad color is a 400.
        let mut bad = signature_card();
        bad["color"] = json!("red");
        let frame = rpc(
            &ctx,
            "/v1/email/save-signature-card",
            json!({"id": null, "name": "Cartão", "card": bad}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));

        // Removing the signature drops its card.
        let frame = rpc(&ctx, "/v1/email/remove-signature", json!({"id": id})).await;
        assert_eq!(result_body(&frame).clone(), json!({"ok": true}));
        let frame = rpc(&ctx, "/v1/email/signature-cards", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"cards": []}));
    }

    #[tokio::test]
    async fn email_set_default_signature_is_missing_without_account() {
        let dir = scratch("email-default-sig");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/email/set-default-signature",
            json!({"accountId": "acc-1", "signatureId": null}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"ok": false, "error": "missing"})
        );
        let frame = rpc(
            &ctx,
            "/v1/email/set-default-signature",
            json!({"accountId": "bad id!", "signatureId": null}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
    }

    /// A 1x1 transparent PNG.
    const TINY_PNG: &str =
        "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==";

    #[tokio::test]
    async fn email_picture_add_read_round_trip() {
        let dir = scratch("email-picture");
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "/v1/email/add-picture",
            json!({"type": "image/png", "data": TINY_PNG}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["ok"], json!(true));
        assert_eq!(body["picture"]["width"], json!(1));
        assert_eq!(body["picture"]["height"], json!(1));
        let id = body["picture"]["id"].as_str().expect("picture id");
        assert_eq!(id.len(), 32);
        assert!(id
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b)));
        let id = id.to_string();

        let frame = rpc(&ctx, "/v1/email/picture", json!({"id": id})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["ok"], json!(true));
        assert_eq!(body["type"], json!("image/png"));
        assert_eq!(body["data"], json!(TINY_PNG));

        // Unknown id is a codec missing.
        let frame = rpc(
            &ctx,
            "/v1/email/picture",
            json!({"id": "0123456789abcdef0123456789abcdef"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"ok": false, "error": "missing"})
        );

        // Valid base64 that is not an image is a picture error, not a 400.
        let frame = rpc(
            &ctx,
            "/v1/email/add-picture",
            json!({"type": "image/png", "data": "aGVsbG8="}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"ok": false, "error": "picture"})
        );

        // A type outside png/jpeg/gif is a 400.
        let frame = rpc(
            &ctx,
            "/v1/email/add-picture",
            json!({"type": "image/webp", "data": TINY_PNG}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
    }

    #[tokio::test]
    async fn email_account_suggest_attachment_400s() {
        let dir = scratch("email-400s");
        let ctx = ctx_for(&dir);
        for path in [
            "/v1/email/add-account",
            "/v1/email/update-account",
            "/v1/email/remove-account",
            "/v1/email/suggest",
            "/v1/email/attachment",
        ] {
            let frame = rpc(&ctx, path, json!({})).await;
            assert_eq!(
                error_code(&frame),
                (&json!("invalid_request"), &json!(400)),
                "{path}"
            );
        }
    }
}
