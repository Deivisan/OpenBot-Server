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
//!
//! The 400s check the missing service before parsing the body (precedent:
//! `custom_agents::unavailable`, `host_update::remote_updates_disabled`).
//! All string limits are UTF-16 units (JS `.length`), never chars.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod crm_email` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `utf16_len_ok`).

use super::settings;
use super::*;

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
pub(super) async fn crm_overview(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn crm_customers(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn crm_payments(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn crm_activity(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn crm_apply(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("crm is unavailable on this host"))
}

/// Honest 400: no CRM source can be connected on this host.
pub(super) async fn crm_source_connect(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("crm is unavailable on this host"))
}

/// Honest 400: no CRM source is connected on this host.
pub(super) async fn crm_source_disconnect(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("crm is unavailable on this host"))
}

/// Honest 400: no CRM source is connected on this host.
pub(super) async fn crm_source_sync(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("crm is unavailable on this host"))
}

/// The CRM settings snapshot (`{enabled}`), default disabled.
pub(super) async fn crm_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "crm settings")?;
    let doc = settings::load(ctx, SECTION_CRM);
    Ok(json!({"enabled": doc.get("enabled").and_then(Value::as_bool).unwrap_or(false)}))
}

/// Write the CRM settings snapshot. Unknown keys are discarded.
pub(super) async fn crm_set_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn email_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "email settings")?;
    let doc = settings::load(ctx, SECTION_EMAIL);
    Ok(json!({"enabled": doc.get("enabled").and_then(Value::as_bool).unwrap_or(false)}))
}

/// Write the email settings snapshot. Unknown keys are discarded.
pub(super) async fn email_set_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn email_overview(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn email_detect(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: no mail account can be added on this host.
pub(super) async fn email_add_account(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: no mail account exists on this host.
pub(super) async fn email_update_account(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: no mail account exists on this host.
pub(super) async fn email_remove_account(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Codec-shaped answer: the thread list page, empty. `accountId` and
/// `folderPath` are required; the optional filters are validated lightly
/// (a present `before` must be a positive integer).
pub(super) async fn email_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn email_thread(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: applying an email change needs a mail account.
pub(super) async fn email_apply(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: sending needs a mail account.
pub(super) async fn email_send(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

/// Honest 400: enhancing dictation needs a mail account (and a provider).
pub(super) async fn email_enhance(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request("email is unavailable on this host"))
}

// ---------------------------------------------------------------------------
// Email drafts (`email-drafts-v1.ts`) — real local store
// ---------------------------------------------------------------------------

fn draft_ref(uid: u64) -> Value {
    json!({"folderPath": "Drafts", "uid": uid})
}

fn validate_draft(
    body: &Value,
) -> Result<(String, String, Vec<String>, Vec<String>, String, String), RpcError> {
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
pub(super) async fn email_save_draft(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn email_delete_draft(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn email_templates(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn email_save_template(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
    let saved = settings::mutate(ctx, SECTION_TEMPLATES, |doc| {
        if doc.get("templates").is_none() {
            doc["templates"] = json!([]);
        }
        let templates = doc["templates"].as_array_mut().expect("templates array");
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
pub(super) async fn email_remove_template(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub(super) async fn email_save_signature(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
        let signatures = doc["signatures"].as_array_mut().expect("signatures array");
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
pub(super) async fn email_remove_signature(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
        Ok(())
    })
    .await?;
    Ok(json!({"ok": true}))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use crate::acp::Acp;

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
            files: Arc::new(crate::files::Store::new(dir)),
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
}
