//! Custom providers (`custom-provider-harness-choice-v1`,
//! `custom-provider-edit-v1`, `custom-provider-harness-v1` and the plain
//! `custom` routes of `providers-v1`): real CRUD over the opencode config.
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` —
//! `custom-provider-harness-choice-v1.ts` (list/save/delete/update,
//! summary + `harness` + `headerNames`), `custom-provider-edit-v1.ts`
//! (same four routes; the summary has `harness` + `headerNames` but
//! save/update take no `harness`), `custom-provider-harness-v1.ts`
//! (list/save/delete; summary has `harness` but no `headerNames`) and
//! `providers-v1.ts` (plain `custom` list/save/delete; summary has
//! neither `harness` nor `headerNames`).
//!
//! Storage: one entry per provider in the opencode config
//! (`provider.<id>`, via `opencode_config`), in the shape the opencode
//! agent reads — `{npm, name, options: {baseURL, apiKey?, headers?},
//! models: {<id>: {name}}, harness}`. The `npm` package is derived from
//! the base URL the same way the fork does (`@ai-sdk/anthropic` for
//! api.anthropic.com, `@ai-sdk/openai` for the OpenAI/Azure responses
//! API, `@ai-sdk/openai-compatible` otherwise); `harness` is an
//! OpenBot-only key the agent ignores (zod strips unknown keys) and
//! defaults to `"opencode"` when absent, matching the fork's
//! `DEFAULT_CUSTOM_PROVIDER_HARNESS`.
//!
//! An entry counts as a custom provider when it has a string `name` and
//! an object `models`: plain API-key entries (written by the api-key
//! routes) have neither, so they never leak into the custom list. The
//! app must never see a secret: summaries carry only `hasApiKey` and
//! `headerNames`; `apiKey` and header values are write-only.
//!
//! A save/delete/update persists the entry and then restarts the agent
//! session so the change takes effect: `restart` is `"restarted"` when
//! the session was reset, `"skipped-busy"` when a turn is running, and
//! `"not-running"` when no session exists. Save rejects a duplicate id
//! and update/delete reject an unknown id (the fork throws the same way).
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `utf16_len_ok`) and the opencode
//! config module.

use openbot_core::*;
use openbot_features_b::opencode_config;
use openbot_features_b::opencode_config::{ConfigError, OpencodeConfig};
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// Contract bounds (`custom-provider-harness-choice-v1.ts` and siblings):
/// provider/name ids and headers are `identifier` / `string` decoders.
const ID_LIMIT: usize = 128;
const NAME_LIMIT: usize = 80;
const BASE_URL_LIMIT: usize = 2048;
const API_KEY_LIMIT: usize = 4096;
const MODEL_NAME_LIMIT: usize = 160;
const HEADER_NAME_LIMIT: usize = 128;
const HEADER_VALUE_LIMIT: usize = 4096;
const MAX_PROVIDERS: usize = 256;
const MAX_MODELS: usize = 64;
const MAX_HEADERS: usize = 32;

/// The npm packages the fork's merge (`providerEntry` in
/// `src/backend/opencode-config.ts`) assigns to a custom provider.
const NPM_COMPATIBLE: &str = "@ai-sdk/openai-compatible";
const NPM_ANTHROPIC: &str = "@ai-sdk/anthropic";
const NPM_OPENAI: &str = "@ai-sdk/openai";

/// Which custom-provider contract a route belongs to. The four variants
/// share one store; only the summary shape and the accepted request
/// fields differ.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Variant {
    /// `custom-provider-harness-choice-v1`: summary + harness +
    /// headerNames; save/update take `harness`.
    HarnessChoice,
    /// `custom-provider-edit-v1`: same summary; save/update take no
    /// `harness` (the stored one is preserved).
    Edit,
    /// `custom-provider-harness-v1`: summary has `harness` but no
    /// `headerNames`; no update route.
    Harness,
    /// Plain `custom` routes of `providers-v1`: summary has neither
    /// `harness` nor `headerNames`; no update route.
    Plain,
}

impl Variant {
    /// Whether this variant's summary carries `harness`.
    fn has_harness(self) -> bool {
        !matches!(self, Variant::Plain)
    }

    /// Whether this variant's summary carries `headerNames`.
    fn has_header_names(self) -> bool {
        matches!(self, Variant::HarnessChoice | Variant::Edit)
    }

    /// Whether save/update for this variant accept a `harness` field.
    fn takes_harness(self) -> bool {
        matches!(self, Variant::HarnessChoice)
    }
}

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

/// The contract's `identifier` decoder: a non-empty string of at most
/// 128 UTF-16 units. (This is length-only, unlike the repo's
/// `is_identifier`, which is the `[A-Za-z0-9:_-]` pattern for
/// request/transfer ids.)
fn contract_identifier(value: &str) -> bool {
    !value.is_empty() && utf16_len_ok(value, ID_LIMIT)
}

/// The contract's `string(maximum)` decoder: a string of at most
/// `maximum` UTF-16 units (empty is allowed).
fn contract_string(value: &str, maximum: usize) -> bool {
    utf16_len_ok(value, maximum)
}

fn require_identifier(value: &Value, what: &str) -> Result<String, RpcError> {
    let text = value
        .as_str()
        .filter(|text| contract_identifier(text))
        .ok_or_else(|| {
            invalid_request(&format!(
                "{what} must be a non-empty identifier of at most 128 characters"
            ))
        })?;
    Ok(text.to_string())
}

fn require_string(value: &Value, maximum: usize, what: &str) -> Result<String, RpcError> {
    let text = value
        .as_str()
        .filter(|text| contract_string(text, maximum))
        .ok_or_else(|| {
            invalid_request(&format!(
                "{what} must be a string of at most {maximum} characters"
            ))
        })?;
    Ok(text.to_string())
}

/// A base URL is only usable as http(s): the fork validates the same
/// way before a provider is stored. A minimal structural check (no URL
/// crate in this binary): scheme + non-empty host, no spaces.
fn valid_base_url(url: &str) -> bool {
    let rest = if let Some(rest) = url.strip_prefix("https://") {
        rest
    } else if let Some(rest) = url.strip_prefix("http://") {
        rest
    } else {
        return false;
    };
    let host = rest.split(['/', '?', '#']).next().unwrap_or("");
    !host.is_empty() && !host.chars().any(|c| c.is_whitespace() || c.is_control())
}

/// The fork's `anthropicBaseUrl`: api.anthropic.com normalises to
/// `https://api.anthropic.com/v1` and takes the Anthropic package.
fn anthropic_base_url(base_url: &str) -> Option<&str> {
    let rest = base_url.strip_prefix("https://")?;
    let host = rest.split(['/', '?', '#']).next().unwrap_or("");
    if host == "api.anthropic.com" {
        Some("https://api.anthropic.com/v1")
    } else {
        None
    }
}

/// The fork's `usesResponsesApi`: the OpenAI/Azure responses API, which
/// takes the OpenAI package. Only with an API key (without one the
/// provider cannot call the responses endpoint).
fn uses_responses_api(base_url: &str, has_api_key: bool) -> bool {
    if !has_api_key {
        return false;
    }
    let Some(rest) = base_url.strip_prefix("https://") else {
        return false;
    };
    let (host, path) = match rest.split_once('/') {
        Some((host, path)) => (host, format!("/{path}")),
        None => (rest, "/".to_string()),
    };
    if host == "api.openai.com" {
        return path == "/v1" || path == "/v1/";
    }
    (host.ends_with(".openai.azure.com") || host.ends_with(".services.ai.azure.com"))
        && (path == "/openai/v1" || path == "/openai/v1/")
}

/// The npm package for a custom provider, mirroring the fork's
/// `providerEntry`. Returns the package and the base URL to store
/// (the Anthropic URL is normalised; anything else is stored verbatim).
fn npm_for(base_url: &str, has_api_key: bool) -> (&'static str, String) {
    if let Some(normalised) = anthropic_base_url(base_url) {
        return (NPM_ANTHROPIC, normalised.to_string());
    }
    if uses_responses_api(base_url, has_api_key) {
        return (NPM_OPENAI, base_url.to_string());
    }
    (NPM_COMPATIBLE, base_url.to_string())
}

/// A custom provider as the app sees it, for one variant. `harness`
/// defaults to `"opencode"` when the stored entry has none (the fork's
/// `harnessOf`); `headerNames` are the stored header names, sorted.
fn summary_for(variant: Variant, id: &str, entry: &Value) -> Value {
    let name = entry.get("name").and_then(Value::as_str).unwrap_or("");
    let base_url = entry
        .get("options")
        .and_then(|options| options.get("baseURL"))
        .and_then(Value::as_str)
        .unwrap_or("");
    let has_api_key = entry
        .get("options")
        .and_then(|options| options.get("apiKey"))
        .and_then(Value::as_str)
        .map(|key| !key.trim().is_empty())
        .unwrap_or(false);
    let mut models: Vec<Value> = entry
        .get("models")
        .and_then(Value::as_object)
        .map(|models| {
            models
                .iter()
                .map(|(model_id, model)| {
                    let model_name = model.get("name").and_then(Value::as_str).unwrap_or("");
                    json!({"id": model_id, "name": model_name})
                })
                .collect()
        })
        .unwrap_or_default();
    models.sort_by(|a, b| a["id"].as_str().cmp(&b["id"].as_str()));
    let harness = entry
        .get("harness")
        .and_then(Value::as_str)
        .filter(|harness| *harness == "opencode" || *harness == "pi")
        .unwrap_or("opencode");
    let mut summary = json!({
        "id": id,
        "name": name,
        "baseUrl": base_url,
        "hasApiKey": has_api_key,
        "models": models,
    });
    if variant.has_harness() {
        summary["harness"] = json!(harness);
    }
    if variant.has_header_names() {
        let mut header_names: Vec<&str> = entry
            .get("options")
            .and_then(|options| options.get("headers"))
            .and_then(Value::as_object)
            .map(|headers| headers.keys().map(|key| key.as_str()).collect())
            .unwrap_or_default();
        header_names.sort_unstable();
        summary["headerNames"] = json!(header_names);
    }
    summary
}

/// Whether a stored provider entry is a custom provider: it has a
/// string `name` and an object `models`. Plain API-key entries (written
/// by the api-key routes) have neither, so they never leak into the
/// custom list.
fn is_custom_entry(entry: &Value) -> bool {
    entry.get("name").is_some_and(Value::is_string)
        && entry.get("models").is_some_and(Value::is_object)
}

/// The custom providers in the config, as summaries for one variant,
/// sorted by id (the config's key order is not significant).
fn list_summaries(variant: Variant, config: &OpencodeConfig) -> Vec<Value> {
    let mut ids: Vec<&str> = config
        .provider_ids()
        .into_iter()
        .filter(|id| config.provider_entry(id).is_some_and(is_custom_entry))
        .collect();
    ids.sort_unstable();
    ids.into_iter()
        .filter_map(|id| {
            config
                .provider_entry(id)
                .map(|entry| summary_for(variant, id, entry))
        })
        .collect()
}

/// A validated model `{id, name}` from a request body.
fn parse_model(value: &Value) -> Result<(String, String), RpcError> {
    let object = value
        .as_object()
        .ok_or_else(|| invalid_request("each model must be an object"))?;
    let id = object
        .get("id")
        .map(|id| require_identifier(id, "model id"))
        .transpose()?
        .ok_or_else(|| invalid_request("each model requires an id"))?;
    let name = object
        .get("name")
        .map(|name| require_string(name, MODEL_NAME_LIMIT, "model name"))
        .transpose()?
        .ok_or_else(|| invalid_request("each model requires a name"))?;
    Ok((id, name))
}

/// A validated header `{name, value}` from a save body (values are
/// always strings there; update allows null, handled by the caller).
fn parse_header(value: &Value) -> Result<(String, String), RpcError> {
    let object = value
        .as_object()
        .ok_or_else(|| invalid_request("each header must be an object"))?;
    let name = object
        .get("name")
        .map(|name| require_string(name, HEADER_NAME_LIMIT, "header name"))
        .transpose()?
        .ok_or_else(|| invalid_request("each header requires a name"))?;
    let header_value = object
        .get("value")
        .map(|header_value| require_string(header_value, HEADER_VALUE_LIMIT, "header value"))
        .transpose()?
        .ok_or_else(|| invalid_request("each header requires a value"))?;
    Ok((name, header_value))
}

/// The validated save body: id, name, baseUrl, models, headers and the
/// optional apiKey (null or a string; an empty key counts as absent,
/// like the fork's `input.apiKey || null`). The harness comes from the
/// body for the harness-choice variant and defaults to `"opencode"`
/// otherwise.
struct SaveInput {
    id: String,
    name: String,
    base_url: String,
    api_key: Option<String>,
    models: Vec<(String, String)>,
    headers: Vec<(String, String)>,
    harness: String,
}

fn parse_save(body: &Value, variant: Variant) -> Result<SaveInput, RpcError> {
    require_object(body, "custom provider save")?;
    let id = body
        .get("id")
        .map(|id| require_identifier(id, "provider id"))
        .transpose()?
        .ok_or_else(|| invalid_request("custom provider save requires an id"))?;
    let name = body
        .get("name")
        .map(|name| require_string(name, NAME_LIMIT, "provider name"))
        .transpose()?
        .ok_or_else(|| invalid_request("custom provider save requires a name"))?;
    let base_url = body
        .get("baseUrl")
        .map(|base_url| require_string(base_url, BASE_URL_LIMIT, "baseUrl"))
        .transpose()?
        .ok_or_else(|| invalid_request("custom provider save requires a baseUrl"))?;
    if !valid_base_url(&base_url) {
        return Err(invalid_request("baseUrl must be an http(s) URL"));
    }
    let api_key = match body.get("apiKey") {
        None => None,
        Some(Value::Null) => None,
        Some(value) => Some(require_string(value, API_KEY_LIMIT, "apiKey")?),
    };
    let api_key = api_key.filter(|key| !key.trim().is_empty());
    let models = body
        .get("models")
        .and_then(Value::as_array)
        .ok_or_else(|| invalid_request("custom provider save requires a models list"))?;
    if models.len() > MAX_MODELS {
        return Err(invalid_request("at most 64 models per provider"));
    }
    let mut parsed_models = Vec::with_capacity(models.len());
    for model in models {
        parsed_models.push(parse_model(model)?);
    }
    let mut seen: Vec<&str> = parsed_models.iter().map(|(id, _)| id.as_str()).collect();
    seen.sort_unstable();
    if seen.windows(2).any(|pair| pair[0] == pair[1]) {
        return Err(invalid_request("model ids must be unique"));
    }
    let headers = body
        .get("headers")
        .and_then(Value::as_array)
        .ok_or_else(|| invalid_request("custom provider save requires a headers list"))?;
    if headers.len() > MAX_HEADERS {
        return Err(invalid_request("at most 32 headers per provider"));
    }
    let mut parsed_headers = Vec::with_capacity(headers.len());
    for header in headers {
        parsed_headers.push(parse_header(header)?);
    }
    let mut seen: Vec<&str> = parsed_headers
        .iter()
        .map(|(name, _)| name.as_str())
        .collect();
    seen.sort_unstable();
    if seen.windows(2).any(|pair| pair[0] == pair[1]) {
        return Err(invalid_request("header names must be unique"));
    }
    let harness = if variant.takes_harness() {
        body.get("harness")
            .and_then(Value::as_str)
            .filter(|harness| *harness == "opencode" || *harness == "pi")
            .ok_or_else(|| invalid_request("harness must be \"opencode\" or \"pi\""))?
            .to_string()
    } else {
        "opencode".to_string()
    };
    Ok(SaveInput {
        id,
        name,
        base_url,
        api_key,
        models: parsed_models,
        headers: parsed_headers,
        harness,
    })
}

/// The stored provider entry for a validated save: the opencode shape
/// (`npm`, `name`, `options`, `models`) plus the OpenBot-only
/// `harness` key the agent ignores.
fn entry_for(input: &SaveInput) -> Value {
    let (npm, base_url) = npm_for(&input.base_url, input.api_key.is_some());
    let mut options = serde_json::Map::new();
    options.insert("baseURL".to_string(), json!(base_url));
    if let Some(api_key) = &input.api_key {
        options.insert("apiKey".to_string(), json!(api_key));
    }
    if !input.headers.is_empty() {
        let headers: serde_json::Map<String, Value> = input
            .headers
            .iter()
            .map(|(name, value)| (name.clone(), json!(value)))
            .collect();
        options.insert("headers".to_string(), Value::Object(headers));
    }
    let models: serde_json::Map<String, Value> = input
        .models
        .iter()
        .map(|(id, name)| (id.clone(), json!({"name": name})))
        .collect();
    json!({
        "npm": npm,
        "name": input.name,
        "options": options,
        "models": models,
        "harness": input.harness,
    })
}

/// Run a config mutation that can fail with a domain error (a 400):
/// the closure records the domain error and the write is aborted by
/// returning a content-free `ConfigError`; the recorded error is
/// returned instead of it. `mutate_default` returns the saved document
/// on success, so the caller never needs to capture it.
async fn mutate_or_400<F>(f: F) -> Result<OpencodeConfig, RpcError>
where
    F: FnOnce(&mut OpencodeConfig, &mut Option<RpcError>),
{
    let mut failure: Option<RpcError> = None;
    let result = opencode_config::mutate_default(|config| {
        f(config, &mut failure);
        if failure.is_some() {
            Err(ConfigError::Io)
        } else {
            Ok(())
        }
    })
    .await;
    match result {
        Ok(config) => Ok(config),
        Err(error) => match failure {
            Some(domain) => Err(domain),
            None => Err(error.into()),
        },
    }
}

/// The result of a mutating custom route: the full provider list for
/// the variant plus the restart outcome.
fn custom_result(variant: Variant, config: &OpencodeConfig, restart: &str) -> Value {
    json!({
        "providers": list_summaries(variant, config),
        "restart": restart,
    })
}

/// Restart the agent session so a config change takes effect:
/// `"restarted"` when the session was reset, `"skipped-busy"` when a
/// turn is running, `"not-running"` when no session exists. The turn
/// lock is held across the reset so no turn can start mid-reset.
async fn restart_after_save(ctx: &Ctx) -> &'static str {
    if !ctx.acp.session_ready() {
        return "not-running";
    }
    if ctx.acp.has_active_turns() {
        return "skipped-busy";
    }
    // A provider config change affects every session: reset each
    // scoped session (plus the legacy default scope) so the next
    // turn on any agent/thread picks the new config up.
    for scope in ctx.acp.active_scopes() {
        ctx.acp
            .reset_scope(&scope.agent_id, Some(&scope.thread_id))
            .await;
    }
    ctx.acp.reset_session().await;
    "restarted"
}

/// Codec-shaped answer: the custom providers for one variant, as a bare
/// list of summaries.
pub async fn list(ctx: &Ctx, body: &Value, variant: Variant) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "custom provider list")?;
    let config = OpencodeConfig::load_default()?;
    Ok(Value::Array(list_summaries(variant, &config)))
}

/// Codec-shaped answer: save a new custom provider (a duplicate id is
/// a 400, like the fork). Returns the full list plus the restart.
pub async fn save(ctx: &Ctx, body: &Value, variant: Variant) -> Result<Value, RpcError> {
    let input = parse_save(body, variant)?;
    let saved = mutate_or_400(|config, failure| {
        if config
            .provider_entry(&input.id)
            .is_some_and(is_custom_entry)
        {
            *failure = Some(invalid_request("custom provider already exists"));
            return;
        }
        if list_summaries(variant, config).len() >= MAX_PROVIDERS {
            *failure = Some(invalid_request("at most 256 custom providers"));
            return;
        }
        config.set_provider_entry(&input.id, entry_for(&input));
    })
    .await?;
    let restart = restart_after_save(ctx).await;
    Ok(custom_result(variant, &saved, restart))
}

/// Codec-shaped answer: delete a custom provider (an unknown id is a
/// 400, like the fork). Returns the full list plus the restart.
pub async fn delete(ctx: &Ctx, body: &Value, variant: Variant) -> Result<Value, RpcError> {
    require_object(body, "custom provider delete")?;
    let id = body
        .get("id")
        .map(|id| require_identifier(id, "provider id"))
        .transpose()?
        .ok_or_else(|| invalid_request("custom provider delete requires an id"))?;
    let saved = mutate_or_400(|config, failure| {
        let is_custom = config.provider_entry(&id).is_some_and(is_custom_entry);
        if !is_custom {
            *failure = Some(invalid_request("custom provider not found"));
            return;
        }
        config.remove_provider_entry(&id);
    })
    .await?;
    let restart = restart_after_save(ctx).await;
    Ok(custom_result(variant, &saved, restart))
}

/// Codec-shaped answer: update a custom provider (an unknown id is a
/// 400, like the fork). Required fields replace the stored values;
/// `apiKey`, when present, replaces the key (an empty key clears it)
/// and, when absent, keeps it; `headers`, when present, replace the
/// list with null values resolved from the saved headers (a null for a
/// name with no saved value is a 400) and, when absent, keep it. The
/// harness-choice variant takes a `harness`; the edit variant keeps
/// the stored one.
pub async fn update(ctx: &Ctx, body: &Value, variant: Variant) -> Result<Value, RpcError> {
    require_object(body, "custom provider update")?;
    let id = body
        .get("id")
        .map(|id| require_identifier(id, "provider id"))
        .transpose()?
        .ok_or_else(|| invalid_request("custom provider update requires an id"))?;
    let name = body
        .get("name")
        .map(|name| require_string(name, NAME_LIMIT, "provider name"))
        .transpose()?
        .ok_or_else(|| invalid_request("custom provider update requires a name"))?;
    let base_url = body
        .get("baseUrl")
        .map(|base_url| require_string(base_url, BASE_URL_LIMIT, "baseUrl"))
        .transpose()?
        .ok_or_else(|| invalid_request("custom provider update requires a baseUrl"))?;
    if !valid_base_url(&base_url) {
        return Err(invalid_request("baseUrl must be an http(s) URL"));
    }
    let models = body
        .get("models")
        .and_then(Value::as_array)
        .ok_or_else(|| invalid_request("custom provider update requires a models list"))?;
    if models.len() > MAX_MODELS {
        return Err(invalid_request("at most 64 models per provider"));
    }
    let mut parsed_models = Vec::with_capacity(models.len());
    for model in models {
        parsed_models.push(parse_model(model)?);
    }
    let mut seen: Vec<&str> = parsed_models.iter().map(|(id, _)| id.as_str()).collect();
    seen.sort_unstable();
    if seen.windows(2).any(|pair| pair[0] == pair[1]) {
        return Err(invalid_request("model ids must be unique"));
    }
    let harness = if variant.takes_harness() {
        Some(
            body.get("harness")
                .and_then(Value::as_str)
                .filter(|harness| *harness == "opencode" || *harness == "pi")
                .ok_or_else(|| invalid_request("harness must be \"opencode\" or \"pi\""))?
                .to_string(),
        )
    } else {
        None
    };
    // Optional apiKey: a string replaces (empty clears), absent keeps.
    // The contract allows it to be absent but not null.
    let api_key: Option<String> = match body.get("apiKey") {
        None => None,
        Some(value) => Some(require_string(value, API_KEY_LIMIT, "apiKey")?),
    };
    // Optional headers: each entry's null value resolves from the saved
    // headers; a name with no saved value is a 400.
    let headers: Option<Vec<(String, Option<String>)>> = match body.get("headers") {
        None => None,
        Some(value) => {
            let list = value
                .as_array()
                .ok_or_else(|| invalid_request("headers must be a list"))?;
            if list.len() > MAX_HEADERS {
                return Err(invalid_request("at most 32 headers per provider"));
            }
            let mut parsed = Vec::with_capacity(list.len());
            for header in list {
                let object = header
                    .as_object()
                    .ok_or_else(|| invalid_request("each header must be an object"))?;
                let name = object
                    .get("name")
                    .map(|name| require_string(name, HEADER_NAME_LIMIT, "header name"))
                    .transpose()?
                    .ok_or_else(|| invalid_request("each header requires a name"))?;
                let header_value = match object.get("value") {
                    None => {
                        return Err(invalid_request("each header requires a value"));
                    }
                    Some(Value::Null) => None,
                    Some(value) => Some(require_string(value, HEADER_VALUE_LIMIT, "header value")?),
                };
                parsed.push((name, header_value));
            }
            let mut seen: Vec<&str> = parsed.iter().map(|(name, _)| name.as_str()).collect();
            seen.sort_unstable();
            if seen.windows(2).any(|pair| pair[0] == pair[1]) {
                return Err(invalid_request("header names must be unique"));
            }
            Some(parsed)
        }
    };
    let saved = mutate_or_400(|config, failure| {
        let Some(entry) = config
            .provider_entry(&id)
            .filter(|entry| is_custom_entry(entry))
            .cloned()
        else {
            *failure = Some(invalid_request("custom provider not found"));
            return;
        };
        let stored_harness = entry
            .get("harness")
            .and_then(Value::as_str)
            .filter(|harness| *harness == "opencode" || *harness == "pi")
            .unwrap_or("opencode")
            .to_string();
        let stored_api_key = entry
            .get("options")
            .and_then(|options| options.get("apiKey"))
            .and_then(Value::as_str)
            .filter(|key| !key.trim().is_empty())
            .map(|key| key.to_string());
        let stored_headers: Vec<(String, String)> = entry
            .get("options")
            .and_then(|options| options.get("headers"))
            .and_then(Value::as_object)
            .map(|headers| {
                headers
                    .iter()
                    .filter_map(|(name, value)| {
                        value
                            .as_str()
                            .map(|value| (name.clone(), value.to_string()))
                    })
                    .collect()
            })
            .unwrap_or_default();
        let next_api_key = match &api_key {
            None => stored_api_key,
            Some(key) if key.trim().is_empty() => None,
            Some(key) => Some(key.clone()),
        };
        let next_headers = match &headers {
            None => stored_headers,
            Some(input) => {
                let mut resolved = Vec::with_capacity(input.len());
                for (name, value) in input {
                    match value {
                        Some(value) => resolved.push((name.clone(), value.clone())),
                        None => match stored_headers
                            .iter()
                            .find(|(saved_name, _)| saved_name == name)
                        {
                            Some((_, saved_value)) => {
                                resolved.push((name.clone(), saved_value.clone()));
                            }
                            None => {
                                *failure = Some(invalid_request(
                                    "header value missing for a new header name",
                                ));
                                return;
                            }
                        },
                    }
                }
                resolved
            }
        };
        let next = SaveInput {
            id: id.clone(),
            name,
            base_url,
            api_key: next_api_key,
            models: parsed_models,
            headers: next_headers,
            harness: harness.unwrap_or(stored_harness),
        };
        config.set_provider_entry(&id, entry_for(&next));
    })
    .await?;
    let restart = restart_after_save(ctx).await;
    Ok(custom_result(variant, &saved, restart))
}

// ---------------------------------------------------------------------------
// Tests (no agent spawned; the config lives in a scratch dir)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;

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

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("custom-provider-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        only_rpc_frame(&handle_text(ctx, "rpc", &request.to_string()).await)
    }

    fn result_body(frame: &Value) -> &Value {
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        &frame["result"]["body"]
    }

    fn save_body(id: &str) -> Value {
        json!({
            "id": id,
            "name": "Example",
            "baseUrl": "https://api.example.com/v1",
            "apiKey": "sk-test",
            "models": [{"id": "model-a", "name": "Model A"}],
            "headers": [{"name": "X-Tenant", "value": "acme"}],
            "harness": "opencode",
        })
    }

    /// A config dir is resolved from the environment, so the tests point
    /// it at a scratch dir and restore the previous value afterwards.
    struct EnvGuard {
        key: &'static str,
        previous: Option<String>,
    }

    impl EnvGuard {
        fn set(key: &'static str, value: &str) -> Self {
            let previous = std::env::var(key).ok();
            std::env::set_var(key, value);
            Self { key, previous }
        }
    }

    impl Drop for EnvGuard {
        fn drop(&mut self) {
            match &self.previous {
                Some(previous) => std::env::set_var(self.key, previous),
                None => std::env::remove_var(self.key),
            }
        }
    }

    #[tokio::test]
    async fn custom_crud_round_trips_and_hides_secrets() {
        let dir = scratch("custom-providers-crud");
        let _guard = EnvGuard::set(
            "OPENCODE_CONFIG_DIR",
            dir.join(".config").join("opencode").to_str().unwrap(),
        );
        let ctx = ctx_for(&dir);
        let list_path = "/v1/admin/providers/custom-harness-choice/list";
        let save_path = "/v1/admin/providers/custom-harness-choice/save";

        // Empty at first.
        let frame = rpc(&ctx, "POST", list_path, json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!([]), "{frame}");

        // Save: the summary hides the key and the header values.
        let frame = rpc(&ctx, "POST", save_path, save_body("custom-1")).await;
        let body = result_body(&frame);
        assert_eq!(body["restart"], "not-running", "{frame}");
        assert_eq!(
            body["providers"],
            json!([{
                "id": "custom-1",
                "name": "Example",
                "baseUrl": "https://api.example.com/v1",
                "hasApiKey": true,
                "models": [{"id": "model-a", "name": "Model A"}],
                "harness": "opencode",
                "headerNames": ["X-Tenant"],
            }]),
            "{frame}"
        );
        let raw = body.to_string();
        assert!(!raw.contains("sk-test"), "the key must never travel: {raw}");
        assert!(
            !raw.contains("acme"),
            "a header value must never travel: {raw}"
        );

        // The list now shows the provider; a plain api-key entry does not
        // leak into it.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/api-key/set",
            json!({"provider": "openai", "key": "sk-other"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let frame = rpc(&ctx, "POST", list_path, json!({})).await;
        let providers = result_body(&frame).as_array().expect("list is an array");
        assert_eq!(providers.len(), 1, "only the custom provider: {frame}");
        assert_eq!(providers[0]["id"], "custom-1");

        // A duplicate save is a 400.
        let frame = rpc(&ctx, "POST", save_path, save_body("custom-1")).await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");

        // Update keeps the key and the header when the fields are absent,
        // and resolves a null header value from the saved one.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/custom-harness-choice/update",
            json!({
                "id": "custom-1",
                "name": "Renamed",
                "baseUrl": "https://api.example.com/v2",
                "models": [{"id": "model-b", "name": "Model B"}],
                "harness": "pi",
                "headers": [{"name": "X-Tenant", "value": null}],
            }),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["providers"][0]["name"], "Renamed", "{frame}");
        assert_eq!(body["providers"][0]["hasApiKey"], true, "key kept: {frame}");
        assert_eq!(body["providers"][0]["harness"], "pi", "{frame}");
        assert_eq!(
            body["providers"][0]["headerNames"],
            json!(["X-Tenant"]),
            "header kept via null: {frame}"
        );

        // Update with an empty apiKey clears it; the stored file keeps the
        // entry but the summary reports no key.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/custom-harness-choice/update",
            json!({
                "id": "custom-1",
                "name": "Renamed",
                "baseUrl": "https://api.example.com/v2",
                "models": [{"id": "model-b", "name": "Model B"}],
                "harness": "pi",
                "apiKey": "",
            }),
        )
        .await;
        assert_eq!(
            result_body(&frame)["providers"][0]["hasApiKey"],
            false,
            "{frame}"
        );

        // Delete removes it; a second delete is a 400.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/custom-harness-choice/delete",
            json!({"id": "custom-1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["providers"], json!([]), "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/custom-harness-choice/delete",
            json!({"id": "custom-1"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn custom_variants_shape_the_summary() {
        let dir = scratch("custom-providers-variants");
        let _guard = EnvGuard::set(
            "OPENCODE_CONFIG_DIR",
            dir.join(".config").join("opencode").to_str().unwrap(),
        );
        let ctx = ctx_for(&dir);

        // Save through the harness-choice variant (the only one that
        // takes a harness in the request).
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/custom-harness-choice/save",
            save_body("custom-1"),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");

        // The edit variant keeps the stored harness and shows headerNames.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/custom-edit/list",
            json!({}),
        )
        .await;
        let providers = result_body(&frame).as_array().expect("list");
        assert_eq!(providers[0]["harness"], "opencode", "{frame}");
        assert_eq!(providers[0]["headerNames"], json!(["X-Tenant"]), "{frame}");

        // The harness variant shows the harness but no headerNames.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/custom-harness/list",
            json!({}),
        )
        .await;
        let providers = result_body(&frame).as_array().expect("list");
        assert_eq!(providers[0]["harness"], "opencode", "{frame}");
        assert!(providers[0].get("headerNames").is_none(), "{frame}");

        // The plain v1 variant shows neither.
        let frame = rpc(&ctx, "POST", "/v1/admin/providers/custom/list", json!({})).await;
        let providers = result_body(&frame).as_array().expect("list");
        assert!(providers[0].get("harness").is_none(), "{frame}");
        assert!(providers[0].get("headerNames").is_none(), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn custom_save_rejects_bad_input() {
        let dir = scratch("custom-providers-400");
        let _guard = EnvGuard::set(
            "OPENCODE_CONFIG_DIR",
            dir.join(".config").join("opencode").to_str().unwrap(),
        );
        let ctx = ctx_for(&dir);
        let save_path = "/v1/admin/providers/custom-harness-choice/save";

        // Non-object bodies are rejected by every route.
        for body in [json!(null), json!([]), json!("x"), json!(7)] {
            let frame = rpc(&ctx, "POST", save_path, body.clone()).await;
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
        }
        // A non-http(s) baseUrl, an empty id and a bad harness are 400s.
        for body in [
            save_body("x"),
            json!({
                "id": "x", "name": "N", "baseUrl": "ftp://example.com",
                "apiKey": null, "models": [], "headers": [], "harness": "opencode",
            }),
            json!({
                "id": "", "name": "N", "baseUrl": "https://example.com",
                "apiKey": null, "models": [], "headers": [], "harness": "opencode",
            }),
            json!({
                "id": "x", "name": "N", "baseUrl": "https://example.com",
                "apiKey": null, "models": [], "headers": [], "harness": "other",
            }),
        ] {
            // The first body is valid (id "x" is fine) — it must succeed.
            let frame = rpc(&ctx, "POST", save_path, body.clone()).await;
            if body["id"] == "x" && body["baseUrl"] == "https://api.example.com/v1" {
                assert_eq!(frame["result"]["status"], 200, "{body}: {frame}");
            } else {
                assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
                assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            }
        }
        // Duplicate model ids and duplicate header names are 400s.
        let mut body = save_body("dup-models");
        body["models"] = json!([{"id": "m", "name": "A"}, {"id": "m", "name": "B"}]);
        let frame = rpc(&ctx, "POST", save_path, body).await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let mut body = save_body("dup-headers");
        body["headers"] = json!([
            {"name": "X-A", "value": "1"},
            {"name": "X-A", "value": "2"},
        ]);
        let frame = rpc(&ctx, "POST", save_path, body).await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn compatibility_announces_only_the_custom_capabilities() {
        let dir = scratch("custom-providers-compat");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        for cap in [
            "custom-provider-harness-choice-v1",
            "custom-provider-edit-v1",
            "custom-provider-harness-v1",
        ] {
            assert!(
                capabilities.iter().any(|c| c == cap),
                "must announce {cap}: {frame}"
            );
        }
        for cap in [
            "providers-v1",
            "providers-v2",
            "providers-v3",
            "providers-v4",
            "providers-v5",
            "providers-v8",
        ] {
            assert!(
                !capabilities.iter().any(|c| c == cap),
                "must not announce {cap}: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
