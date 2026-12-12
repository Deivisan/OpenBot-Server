//! Model inputs and per-provider model visibility — `agent-model-inputs-v1`
//! and `model-visibility-v1`.
//!
//! Wire shapes follow the codecs in
//! `packages/contracts/src/team-protocol/agent-model-inputs-v1.ts` and
//! `model-visibility-v1.ts` (response decoders in
//! `packages/contracts/src/ipc-model-visibility.ts`):
//!
//! * `POST /v1/agent-model-inputs/list` -> `{models:[{provider,id,inputs}]}`.
//!   Built from the same ACP catalog snapshot as `GET /v1/agents/models`:
//!   `inputs` is derived only from modality fields the catalog entries
//!   actually carry (`inputs` / `modalities` / `input` / `supportsImage` /
//!   `supportsPdf` / `vision` / capability flags); when the catalog says
//!   nothing about a modality, the model reports `inputs: []` — no capability
//!   is invented.
//! * `POST /v1/admin/host/model-visibility` (`{provider}`) and
//!   `POST /v1/admin/host/model-visibility/update` (`{provider, shown}`) ->
//!   `ProviderModelVisibility` snapshot `{provider, models, shown, changed}`.
//!   `shown: null` on update clears the provider preference (all catalog
//!   models shown); a list keeps exactly those ids shown and hides the rest
//!   of the catalog. The preference is stored as hidden ids, mirroring the
//!   Bun host (`model-visibility.ts` `encodeHidden`/`decodeHidden`), in
//!   `<userData>/settings/model-visibility.json` (atomic tmp+rename write,
//!   mode 0600; a corrupt file loads as the empty preference).
//! * `POST /v1/model-visibility/listing` -> `{models:[{provider,id,listing}]}`
//!   for the models the user chose to hide (`listing: "older"`); models that
//!   are shown carry no listing entry at all (the client treats absence as
//!   normally listed).
//! * `POST /v1/model-visibility/kept` -> `{models:[{provider,id}]}` for
//!   the models the user kept visible (the catalog minus the hidden ids);
//!   the host-side reading of `model-visibility-kept-v1`.
//!
//! Module of the `openbot-features-b` crate; it reuses the catalog helpers
//! (`acp_model_entries`, `models_provider`, `agent_models`) and the dispatch
//! helpers (`invalid_request`, `is_identifier`, `truncate_chars`). All
//! functions below that touch the catalog are pure transforms over a supplied
//! catalog `Value`, so the routes and the tests share exactly one
//! shape-deriving path.

use openbot_core::*;
use serde_json::{json, Value};
use std::path::{Path, PathBuf};

/// Preference file name (under `<userData>/settings/`; see permission notes in
/// the module doc).
const VISIBILITY_FILE: &str = "model-visibility.json";
/// Wire caps from the codecs (`list(..., 10_000)`).
const VISIBILITY_MAX: usize = 10_000;
/// Model id wire cap (`string(160)`).
const MODEL_ID_MAX_CHARS: usize = 160;
/// Provider identifier wire cap (`identifier` is 128 chars in admin-wire).
const PROVIDER_MAX_CHARS: usize = 128;

// ---------------------------------------------------------------------------
// Catalog -> model inputs (agent-model-inputs-v1)
// ---------------------------------------------------------------------------

/// Derives the `inputs` list (`"image"` / `"pdf"`, in canonical order) for one
/// catalog entry. Only modality data the entry itself carries counts:
/// array fields (`inputs`, `modalities`, `supportedInputs`, `inputModalities`)
/// are filtered to the two wire values, and boolean flags
/// (`supportsImage`, `supportsPdf`, `vision`, `supportsVision`,
/// `supportsPdfInput`, ...) add their modality. Unknown fields and unknown
/// values are ignored, so an entry with no modality metadata yields `[]`.
fn derived_inputs(entry: &Value) -> Vec<&'static str> {
    let mut image = false;
    let mut pdf = false;
    for key in ["inputs", "modalities", "supportedInputs", "inputModalities"] {
        if let Some(list) = entry.get(key).and_then(Value::as_array) {
            for item in list {
                match item.as_str() {
                    // Normalise common spellings to the wire values.
                    Some("image") | Some("vision") | Some("image-input") => image = true,
                    Some("pdf") | Some("document") => pdf = true,
                    _ => {}
                }
            }
        }
    }
    // Singular string field, e.g. `input: "text,image"`.
    if let Some(text) = entry.get("input").and_then(Value::as_str) {
        for part in text.split([',', '/', '+', ' ']) {
            match part.trim().to_ascii_lowercase().as_str() {
                "image" | "vision" => image = true,
                "pdf" | "document" => pdf = true,
                _ => {}
            }
        }
    }
    for key in ["supportsImage", "supportsVision", "vision", "imageInput"] {
        if entry.get(key).and_then(Value::as_bool) == Some(true) {
            image = true;
        }
    }
    for key in [
        "supportsPdf",
        "supportsPdfInput",
        "pdfInput",
        "documentInput",
    ] {
        if entry.get(key).and_then(Value::as_bool) == Some(true) {
            pdf = true;
        }
    }
    // Capability-flag objects sometimes nest the same hints one level down.
    if let Some(caps) = entry
        .get("capabilities")
        .or_else(|| entry.get("capability"))
    {
        let nested_image = derived_inputs(caps).contains(&"image");
        let nested_pdf = derived_inputs(caps).contains(&"pdf");
        image |= nested_image;
        pdf |= nested_pdf;
    }
    let mut out = Vec::new();
    if image {
        out.push("image");
    }
    if pdf {
        out.push("pdf");
    }
    out
}

/// Filters one catalog entry to the wire model shape used by every route here
/// (`{provider, id, name, inputs}`). `provider`/`name` come from the catalog
/// when present and valid, otherwise from the fallbacks (the first agent's
/// provider / the model id itself), matching `agent_models`.
fn normalize_catalog_entry(entry: &Value, fallback_provider: &str) -> Option<Value> {
    let raw_id = entry
        .get("modelId")
        .and_then(Value::as_str)
        .or_else(|| entry.get("id").and_then(Value::as_str))
        .or_else(|| entry.get("model").and_then(Value::as_str))
        .filter(|s| !s.is_empty())?;
    let id = truncate_utf16(raw_id, MODEL_ID_MAX_CHARS);
    let name = entry
        .get("name")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .map(|s| truncate_utf16(s, 160))
        .unwrap_or_else(|| id.clone());
    let inputs = derived_inputs(entry);
    let provider = entry
        .get("provider")
        .and_then(Value::as_str)
        .filter(|s| valid_provider(s))
        .map(|s| truncate_utf16(s, PROVIDER_MAX_CHARS))
        .unwrap_or_else(|| fallback_provider.to_string());
    Some(json!({
        "provider": provider,
        "id": id,
        "name": name,
        "inputs": inputs,
    }))
}

/// Pure transform: normalized catalog entries from any catalog shape
/// (`GET /v1/agents/models` array, or the ACP `availableModels` object).
/// Dedupes by `(provider, id)`, first entry wins, capped at the wire limit.
fn catalog_entries(catalog: &Value, fallback_provider: &str) -> Vec<Value> {
    let list: Vec<Value> = match catalog {
        Value::Array(items) => items.clone(),
        Value::Object(map) => map
            .get("availableModels")
            .and_then(Value::as_array)
            .or_else(|| map.get("models").and_then(Value::as_array))
            .cloned()
            .unwrap_or_default(),
        _ => Vec::new(),
    };
    let mut out: Vec<Value> = Vec::new();
    for entry in &list {
        let Some(normalized) = normalize_catalog_entry(entry, fallback_provider) else {
            continue;
        };
        let key = (
            normalized["provider"].as_str().unwrap_or("").to_string(),
            normalized["id"].as_str().unwrap_or("").to_string(),
        );
        if out.iter().any(|existing| {
            existing["provider"].as_str() == Some(key.0.as_str())
                && existing["id"].as_str() == Some(key.1.as_str())
        }) {
            continue;
        }
        out.push(normalized);
        if out.len() >= VISIBILITY_MAX {
            break;
        }
    }
    out
}

/// `POST /v1/agent-model-inputs/list`: `{models:[{provider,id,inputs}]}` from
/// the catalog snapshot, dropping the display-only `name` key.
fn model_inputs_from(catalog: &Value, fallback_provider: &str) -> Value {
    json!({
        "models": catalog_entries(catalog, fallback_provider)
            .iter()
            .map(|entry| json!({
                "provider": entry["provider"],
                "id": entry["id"],
                "inputs": entry["inputs"],
            }))
            .collect::<Vec<Value>>(),
    })
}

// ---------------------------------------------------------------------------
// Visibility preference store (`<userData>/settings/model-visibility.json`)
// ---------------------------------------------------------------------------

/// `<userData>` directory itself (the DB-path helper tolerates `user_data`
/// being the DB file; visibility keeps settings next to the DB dir).
fn settings_dir(ctx: &Ctx) -> PathBuf {
    let base = if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    };
    base.join("settings")
}

fn visibility_path(ctx: &Ctx) -> PathBuf {
    settings_dir(ctx).join(VISIBILITY_FILE)
}

/// Wire `identifier` for providers: non-empty, <= 128 chars. Mirrors the
/// `identifier` decoder in admin-wire (any string within the cap), not the
/// stricter `is_identifier` character pattern used for request ids.
fn valid_provider(value: &str) -> bool {
    !value.is_empty() && utf16_len_ok(value, PROVIDER_MAX_CHARS)
}

/// Model id wire shape (`<= 160` chars, non-empty).
fn valid_model_id(value: &str) -> bool {
    !value.is_empty() && utf16_len_ok(value, MODEL_ID_MAX_CHARS)
}

/// Decodes the on-disk preference (`{version:1, providers:{<p>:{hidden:[ids]}}}`).
/// Anything malformed (wrong version, non-object, non-array hidden lists,
/// oversized/invalid ids) degrades per-entry to "nothing hidden" instead of
/// failing the routes — the same lazy-defaults posture as `load_ui_state`.
fn decode_visibility(value: &Value) -> Vec<(String, Vec<String>)> {
    let empty: Vec<(String, Vec<String>)> = Vec::new();
    if value.get("version").and_then(Value::as_u64) != Some(1) {
        return empty;
    }
    let Some(providers) = value.get("providers").and_then(Value::as_object) else {
        return empty;
    };
    let mut out = Vec::new();
    for (provider, entry) in providers {
        if !valid_provider(provider) {
            continue;
        }
        let Some(hidden) = entry.get("hidden").and_then(Value::as_array) else {
            continue;
        };
        let mut ids: Vec<String> = Vec::new();
        for item in hidden {
            if let Some(id) = item.as_str().filter(|s| valid_model_id(s)) {
                if !ids.iter().any(|seen| seen == id) {
                    ids.push(id.to_string());
                }
            }
            if ids.len() >= VISIBILITY_MAX {
                break;
            }
        }
        if !ids.is_empty() {
            out.push((provider.clone(), ids));
        }
    }
    out
}

fn encode_visibility(prefs: &[(String, Vec<String>)]) -> Value {
    let mut providers = serde_json::Map::new();
    for (provider, hidden) in prefs {
        if hidden.is_empty() {
            continue;
        }
        providers.insert(provider.clone(), json!({"hidden": hidden}));
    }
    json!({"version": 1, "providers": Value::Object(providers)})
}

/// Lazy load: missing/corrupt file yields the empty preference (no provider
/// hides anything), never an error.
fn load_visibility(ctx: &Ctx) -> Vec<(String, Vec<String>)> {
    let path = visibility_path(ctx);
    let text = match std::fs::read_to_string(&path) {
        Ok(text) => text,
        Err(_) => return Vec::new(),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(value) => decode_visibility(&value),
        Err(_) => {
            eprintln!("rpc: model visibility unreadable; using defaults");
            Vec::new()
        }
    }
}

/// Atomic save via the shared `settings::atomic_write`
/// (unpredictable `O_EXCL|O_NOFOLLOW` temp, 0600, fsync, rename) into
/// the 0700 settings directory.
fn save_visibility(ctx: &Ctx, prefs: &[(String, Vec<String>)]) -> Result<(), RpcError> {
    let dir = settings_dir(ctx);
    let path = visibility_path(ctx);
    let text = serde_json::to_string(&encode_visibility(prefs))
        .map_err(|_| RpcError::host_error("model visibility unavailable"))?;
    settings::ensure_private_dir(&dir)
        .and_then(|()| settings::atomic_write(&path, text.as_bytes(), 0o600))
        .map_err(|_| {
            eprintln!("rpc: model visibility save failed");
            RpcError::host_error("model visibility unavailable")
        })
}

// ---------------------------------------------------------------------------
// Snapshot / listing builders (pure transforms over catalog + preference)
// ---------------------------------------------------------------------------

/// Builds the `ProviderModelVisibility` snapshot for one provider:
/// `models` is the provider's catalog slice (`{id, name}`), `shown` the ids
/// that survive the preference (all of them when nothing is hidden), and
/// `changed` is true when any preference for the provider hides a model.
/// A hidden id that is no longer in the catalog does not count as changed.
fn visibility_snapshot(
    catalog: &[Value],
    prefs: &[(String, Vec<String>)],
    provider: &str,
) -> Value {
    let hidden: Vec<&str> = prefs
        .iter()
        .find(|(name, _)| name == provider)
        .map(|(_, ids)| ids.iter().map(String::as_str).collect())
        .unwrap_or_default();
    let models: Vec<Value> = catalog
        .iter()
        .filter(|entry| entry["provider"].as_str() == Some(provider))
        .map(|entry| json!({"id": entry["id"], "name": entry["name"]}))
        .collect();
    let shown: Vec<Value> = models
        .iter()
        .filter(|entry| {
            let id = entry["id"].as_str().unwrap_or("");
            !hidden.contains(&id)
        })
        .map(|entry| entry["id"].clone())
        .collect();
    let changed = models.len() != shown.len();
    json!({
        "provider": provider,
        "models": models,
        "shown": shown,
        "changed": changed,
    })
}

/// `POST /v1/model-visibility/listing`: one `{provider, id, listing:"older"}`
/// entry per catalog model the user hid (shown models get no entry).
pub fn visibility_listing_from(ctx: &Ctx, catalog: &[Value]) -> Value {
    let prefs = load_visibility(ctx);
    visibility_listing(catalog, &prefs)
}

fn visibility_listing(catalog: &[Value], prefs: &[(String, Vec<String>)]) -> Value {
    let mut models = Vec::new();
    for entry in catalog {
        let provider = entry["provider"].as_str().unwrap_or("");
        let id = entry["id"].as_str().unwrap_or("");
        let hidden = prefs
            .iter()
            .find(|(name, _)| name == provider)
            .map(|(_, ids)| ids.iter().any(|seen| seen == id))
            .unwrap_or(false);
        if hidden {
            models.push(json!({
                "provider": provider,
                "id": id,
                "listing": "older",
            }));
        }
        if models.len() >= VISIBILITY_MAX {
            break;
        }
    }
    json!({"models": models})
}

/// `POST /v1/model-visibility/kept`: one `{provider, id}` entry per catalog
/// model the user kept visible (the catalog minus the hidden ids). This is
/// the host-side reading of `model-visibility-kept-v1` (contract
/// `model-visibility-kept-v1.ts`): `kept` = catalog - hidden, from the
/// preference store that already exists. Entries with an empty provider or
/// id are skipped (the normalized catalog never produces them).
pub fn visibility_kept_from(ctx: &Ctx, catalog: &[Value]) -> Value {
    let prefs = load_visibility(ctx);
    visibility_kept(catalog, &prefs)
}

fn visibility_kept(catalog: &[Value], prefs: &[(String, Vec<String>)]) -> Value {
    let mut models = Vec::new();
    for entry in catalog {
        let provider = entry["provider"].as_str().unwrap_or("");
        let id = entry["id"].as_str().unwrap_or("");
        if provider.is_empty() || id.is_empty() {
            continue;
        }
        let hidden = prefs
            .iter()
            .find(|(name, _)| name == provider)
            .map(|(_, ids)| ids.iter().any(|seen| seen == id))
            .unwrap_or(false);
        if !hidden {
            models.push(json!({
                "provider": provider,
                "id": id,
            }));
        }
        if models.len() >= VISIBILITY_MAX {
            break;
        }
    }
    json!({"models": models})
}

/// Applies one update to the preference, returning the new preference.
/// `shown: None` (wire `null`) clears the provider entirely; `Some(ids)`
/// hides every catalog id of the provider that is not listed (ids in `shown`
/// that are not in the catalog are ignored — the Bun host intersects with
/// the catalog the same way). A provider left hiding nothing is dropped.
fn apply_visibility_update(
    prefs: &[(String, Vec<String>)],
    catalog: &[Value],
    provider: &str,
    shown: Option<&[String]>,
) -> Vec<(String, Vec<String>)> {
    // An empty catalog slice for this provider (agent offline, catalog not
    // loaded yet) must not wipe the stored preference: intersecting with
    // nothing would save "hide nothing" and the hidden models would come
    // back shown. Preserve the preference until a real catalog arrives.
    let catalog_has_provider = catalog
        .iter()
        .any(|entry| entry["provider"].as_str() == Some(provider));
    if shown.is_some() && !catalog_has_provider {
        return prefs.to_vec();
    }
    let mut next: Vec<(String, Vec<String>)> = prefs
        .iter()
        .filter(|(name, _)| name != provider)
        .cloned()
        .collect();
    if let Some(shown_ids) = shown {
        let listed: Vec<&str> = catalog
            .iter()
            .filter(|entry| entry["provider"].as_str() == Some(provider))
            .filter_map(|entry| entry["id"].as_str())
            .collect();
        let mut hidden: Vec<String> = Vec::new();
        for id in &listed {
            if !shown_ids.iter().any(|seen| seen == id) && !hidden.iter().any(|seen| seen == id) {
                hidden.push((*id).to_string());
            }
        }
        if !hidden.is_empty() {
            next.push((provider.to_string(), hidden));
        }
    }
    next
}

// ---------------------------------------------------------------------------
// Route handlers (thin wrappers: catalog snapshot -> pure transforms)
// ---------------------------------------------------------------------------

/// Catalog snapshot for these routes: `agent_models` (the same source as
/// `GET /v1/agents/models`), normalized once. The async DB-backed provider
/// label is resolved by `agent_models` itself.
pub async fn route_catalog(ctx: &Ctx) -> Vec<Value> {
    let fallback = models_provider(ctx).await;
    catalog_entries(&agent_models(ctx).await, &fallback)
}

pub async fn route_model_inputs_list(ctx: &Ctx) -> Value {
    let fallback = models_provider(ctx).await;
    model_inputs_from(&agent_models(ctx).await, &fallback)
}

fn route_provider(body: &Value) -> Result<String, RpcError> {
    body.get("provider")
        .and_then(Value::as_str)
        .filter(|s| valid_provider(s))
        .map(|s| truncate_utf16(s, PROVIDER_MAX_CHARS))
        .ok_or_else(|| invalid_request("provider is required"))
}

pub fn route_visibility_settings(
    ctx: &Ctx,
    catalog: &[Value],
    body: &Value,
) -> Result<Value, RpcError> {
    let provider = route_provider(body)?;
    let prefs = load_visibility(ctx);
    Ok(visibility_snapshot(catalog, &prefs, &provider))
}

pub fn route_visibility_update(
    ctx: &Ctx,
    catalog: &[Value],
    body: &Value,
) -> Result<Value, RpcError> {
    let provider = route_provider(body)?;
    // `shown` is required and nullable: null clears, a list replaces.
    let shown_field = body
        .get("shown")
        .ok_or_else(|| invalid_request("shown is required"))?;
    let shown: Option<Vec<String>> = match shown_field {
        Value::Null => None,
        Value::Array(items) => {
            if items.len() > VISIBILITY_MAX {
                return Err(invalid_request("shown is invalid"));
            }
            let mut ids: Vec<String> = Vec::new();
            for item in items {
                let Some(id) = item.as_str().filter(|s| valid_model_id(s)) else {
                    return Err(invalid_request("shown is invalid"));
                };
                if !ids.iter().any(|seen| seen == id) {
                    ids.push(id.to_string());
                }
            }
            Some(ids)
        }
        _ => return Err(invalid_request("shown is invalid")),
    };
    let prefs = load_visibility(ctx);
    let next = apply_visibility_update(&prefs, catalog, &provider, shown.as_deref());
    save_visibility(ctx, &next)?;
    Ok(visibility_snapshot(catalog, &next, &provider))
}

// ---------------------------------------------------------------------------
// Turn context (lane B4): effective model visibility for the primary model
// ---------------------------------------------------------------------------

/// Whether `model_id` of `provider` is hidden by the stored preference.
/// Pure over the preference list shape the store loads.
pub fn model_hidden_in(prefs: &[(String, Vec<String>)], provider: &str, model_id: &str) -> bool {
    prefs
        .iter()
        .find(|(name, _)| name == provider)
        .is_some_and(|(_, ids)| ids.iter().any(|id| id == model_id))
}

/// Effective model context for the turn lane: the provider's kept (shown)
/// and hidden catalog ids, plus whether the caller's primary model is in
/// the catalog, kept visible, and which inputs it reports. The primary
/// choice itself is not stored in this lane (it lives on the agent
/// record), so it is caller-supplied and `primaryStoreSupported` is
/// explicitly `false`; a primary absent from the catalog reports
/// `inCatalog: false` instead of invented modalities.
pub fn effective_model_context(
    ctx: &Ctx,
    catalog: &[Value],
    provider: &str,
    primary_model: Option<&str>,
) -> Value {
    let prefs = load_visibility(ctx);
    effective_model_context_from(catalog, &prefs, provider, primary_model)
}

/// Pure core of [`effective_model_context`] over an explicit preference.
pub fn effective_model_context_from(
    catalog: &[Value],
    prefs: &[(String, Vec<String>)],
    provider: &str,
    primary_model: Option<&str>,
) -> Value {
    let snapshot = visibility_snapshot(catalog, prefs, provider);
    let hidden: Vec<Value> = catalog
        .iter()
        .filter(|entry| entry["provider"].as_str() == Some(provider))
        .filter(|entry| {
            entry["id"]
                .as_str()
                .is_some_and(|id| model_hidden_in(prefs, provider, id))
        })
        .map(|entry| entry["id"].clone())
        .collect();
    let primary = match primary_model {
        Some(model_id) => {
            let entry = catalog.iter().find(|entry| {
                entry["provider"].as_str() == Some(provider)
                    && entry["id"].as_str() == Some(model_id)
            });
            json!({
                "provider": provider,
                "id": model_id,
                "inCatalog": entry.is_some(),
                "kept": entry.is_some() && !model_hidden_in(prefs, provider, model_id),
                "inputs": entry.map(|entry| entry["inputs"].clone()).unwrap_or_else(|| json!([])),
            })
        }
        None => Value::Null,
    };
    json!({
        "supported": true,
        "provider": provider,
        "shown": snapshot["shown"],
        "hidden": hidden,
        "changed": snapshot["changed"],
        "primary": primary,
        "primaryStoreSupported": false,
        "unsupported": ["primaryModelChoiceStore"],
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::sync::Arc;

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

    fn catalog_fixture() -> Vec<Value> {
        catalog_entries(
            &json!([
                {"provider": "opencode", "id": "vision-pro", "name": "Vision Pro", "inputs": ["image", "pdf"]},
                {"provider": "opencode", "id": "text-only", "name": "Text Only"},
                {"provider": "opencode", "id": "doc-model", "name": "Doc", "modalities": ["pdf", "audio"]},
                {"provider": "other", "id": "x1", "name": "X1", "supportsImage": true},
            ]),
            "opencode",
        )
    }

    #[test]
    fn model_inputs_derive_only_reported_modalities() {
        let body = model_inputs_from(
            &json!([
                {"provider": "opencode", "id": "vision-pro", "name": "Vision Pro", "inputs": ["image", "pdf"]},
                {"provider": "opencode", "id": "plain", "name": "Plain"},
                {"provider": "opencode", "id": "doc", "name": "Doc", "modalities": ["document", "text"]},
                {"id": "bare", "supportsPdf": true},
            ]),
            "opencode",
        );
        assert_eq!(
            body,
            json!({
                "models": [
                    {"provider": "opencode", "id": "vision-pro", "inputs": ["image", "pdf"]},
                    {"provider": "opencode", "id": "plain", "inputs": []},
                    {"provider": "opencode", "id": "doc", "inputs": ["pdf"]},
                    {"provider": "opencode", "id": "bare", "inputs": ["pdf"]},
                ]
            })
        );
    }

    #[test]
    fn visibility_snapshot_and_listing_filter_by_shown() {
        let catalog = catalog_fixture();
        let empty: Vec<(String, Vec<String>)> = Vec::new();
        let snap = visibility_snapshot(&catalog, &empty, "opencode");
        assert_eq!(
            snap["shown"],
            json!(["vision-pro", "text-only", "doc-model"])
        );
        assert_eq!(snap["changed"], false);

        let prefs = vec![("opencode".to_string(), vec!["text-only".to_string()])];
        let snap = visibility_snapshot(&catalog, &prefs, "opencode");
        assert_eq!(snap["shown"], json!(["vision-pro", "doc-model"]));
        assert_eq!(snap["changed"], true);
        assert_eq!(snap["models"].as_array().unwrap().len(), 3);

        let listing = visibility_listing(&catalog, &prefs);
        assert_eq!(
            listing,
            json!({"models": [{"provider": "opencode", "id": "text-only", "listing": "older"}]})
        );
    }

    #[test]
    fn visibility_kept_is_the_catalog_minus_hidden() {
        let catalog = catalog_fixture();
        let empty: Vec<(String, Vec<String>)> = Vec::new();
        assert_eq!(
            visibility_kept(&catalog, &empty),
            json!({"models": [
                {"provider": "opencode", "id": "vision-pro"},
                {"provider": "opencode", "id": "text-only"},
                {"provider": "opencode", "id": "doc-model"},
                {"provider": "other", "id": "x1"},
            ]})
        );

        // Hiding one id removes exactly that entry; a hidden id that is
        // not in the catalog is ignored.
        let prefs = vec![(
            "opencode".to_string(),
            vec!["text-only".to_string(), "not-in-catalog".to_string()],
        )];
        assert_eq!(
            visibility_kept(&catalog, &prefs),
            json!({"models": [
                {"provider": "opencode", "id": "vision-pro"},
                {"provider": "opencode", "id": "doc-model"},
                {"provider": "other", "id": "x1"},
            ]})
        );
    }

    #[test]
    fn visibility_update_round_trip_through_disk() {
        let dir = scratch("models-visibility");
        let ctx = ctx_for(&dir);
        let catalog = catalog_fixture();

        // Set {provider, shown:[a,b]} -> read back the same two.
        let updated = route_visibility_update(
            &ctx,
            &catalog,
            &json!({"provider": "opencode", "shown": ["vision-pro", "doc-model"]}),
        )
        .ok()
        .expect("update");
        assert_eq!(updated["shown"], json!(["vision-pro", "doc-model"]));
        assert_eq!(updated["changed"], true);

        let settings = route_visibility_settings(&ctx, &catalog, &json!({"provider": "opencode"}))
            .ok()
            .expect("settings");
        assert_eq!(settings["shown"], json!(["vision-pro", "doc-model"]));

        // shown:null clears the preference -> read shows everything again.
        let cleared = route_visibility_update(
            &ctx,
            &catalog,
            &json!({"provider": "opencode", "shown": Value::Null}),
        )
        .ok()
        .expect("clear");
        assert_eq!(
            cleared["shown"],
            json!(["vision-pro", "text-only", "doc-model"])
        );
        assert_eq!(cleared["changed"], false);

        // The file on disk must be the hidden-ids encoding, mode 0600.
        let path = visibility_path(&ctx);
        let text = std::fs::read_to_string(&path).expect("preference file");
        let decoded: Value = serde_json::from_str(&text).expect("preference JSON");
        assert_eq!(decoded, json!({"version": 1, "providers": {}}));
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path)
                .expect("metadata")
                .permissions()
                .mode();
            assert_eq!(mode & 0o777, 0o600);
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn corrupt_visibility_file_falls_back_to_defaults() {
        let dir = scratch("models-corrupt");
        let ctx = ctx_for(&dir);
        let catalog = catalog_fixture();
        std::fs::create_dir_all(settings_dir(&ctx)).expect("settings dir");
        std::fs::write(visibility_path(&ctx), "{not json").expect("corrupt file");

        let settings = route_visibility_settings(&ctx, &catalog, &json!({"provider": "opencode"}))
            .ok()
            .expect("settings reads defaults on corrupt file");
        assert_eq!(
            settings["shown"],
            json!(["vision-pro", "text-only", "doc-model"])
        );
        assert_eq!(settings["changed"], false);

        // A structurally wrong (but valid JSON) file also degrades.
        std::fs::write(
            visibility_path(&ctx),
            json!({"version": 99, "providers": []}).to_string(),
        )
        .expect("wrong-shape file");
        let settings = route_visibility_settings(&ctx, &catalog, &json!({"provider": "opencode"}))
            .ok()
            .expect("settings reads defaults on wrong shape");
        assert_eq!(
            settings["shown"],
            json!(["vision-pro", "text-only", "doc-model"])
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn visibility_update_with_empty_catalog_preserves_preference() {
        let prefs = vec![("codex".to_string(), vec!["old-model".to_string()])];
        // Catalog has no codex slice: the update must not wipe the hiding.
        let next = apply_visibility_update(&prefs, &[], "codex", Some(&[]));
        assert_eq!(next, prefs);
        // Clearing (shown: null) still clears even without a catalog.
        let cleared = apply_visibility_update(&prefs, &[], "codex", None);
        assert!(cleared.is_empty());
    }

    #[test]
    fn effective_model_context_reports_primary_and_hidden() {
        let catalog = catalog_fixture();
        let provider = catalog[0]["provider"].as_str().unwrap().to_string();
        let first = catalog[0]["id"].as_str().unwrap().to_string();
        let second = catalog[1]["id"].as_str().unwrap().to_string();
        let prefs = vec![(provider.clone(), vec![second.clone()])];
        let value = effective_model_context_from(&catalog, &prefs, &provider, Some(&first));
        assert_eq!(value["primary"]["inCatalog"], true);
        assert_eq!(value["primary"]["kept"], true);
        assert_eq!(value["hidden"], json!([second]));
        assert_eq!(value["primaryStoreSupported"], false);
        let missing = effective_model_context_from(&catalog, &prefs, &provider, Some("nope"));
        assert_eq!(missing["primary"]["inCatalog"], false);
        assert_eq!(missing["primary"]["inputs"], json!([]));
        let none = effective_model_context_from(&catalog, &prefs, &provider, None);
        assert!(none["primary"].is_null());
    }
}
