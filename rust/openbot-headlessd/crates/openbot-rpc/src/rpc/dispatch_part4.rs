//! Dispatch slice 4 of 4 (moved verbatim from `rpc.rs`; CR-004 module split).

use super::*;

/// Dispatch slice 4 of 4 (with the original fallback arm).
pub(super) async fn dispatch_part4(
    ctx: &Ctx,
    method: &str,
    seg: &[&str],
    body: &Value,
    query: &Vec<(String, String)>,
    request_id: &str,
    normalized: &str,
    body_transfer: &Option<String>,
    object: &serde_json::Map<String, Value>,
    caps: &[&str],
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    let _ = (request_id, normalized, body_transfer, object, caps);
    match (method, seg) {
        ("POST", ["v1", "admin", "host", "skill-learning"]) => Ok((
            http_result(200, skills::learning_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "skill-learning", "update"]) => Ok((
            http_result(200, skills::learning_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "skill-suggestions", "save"]) => Ok((
            http_result(200, skills::learning_save(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "github", "read"]) => Ok((
            http_result(200, skills::github_read(ctx, &body).await?),
            Vec::new(),
        )),
        // Library folders (`POST /v1/library-folders`, `/actions`): the
        // snapshot lives in the `library-folders` settings section; one
        // action mutates it. See src/library_folders.rs.
        ("POST", ["v1", "library-folders"]) => Ok((
            http_result(200, library_folders::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "library-folders", "actions"]) => Ok((
            http_result(200, library_folders::actions(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow folders (`POST /v1/workflow-folders`, `/actions`):
        // the snapshot lives in the `workflow-folders` settings section;
        // one action mutates it. Announced (`workflow-folders-v1`).
        // See src/workflow_folders.rs.
        ("POST", ["v1", "workflow-folders"]) => Ok((
            http_result(200, workflow_folders::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflow-folders", "actions"]) => Ok((
            http_result(200, workflow_folders::actions(ctx, &body).await?),
            Vec::new(),
        )),
        // MCP access (`POST /v1/mcp-access`, `/set`): who may use each
        // MCP server, stored in the `mcp-access` settings section. See
        // src/mcp_access.rs.
        ("POST", ["v1", "mcp-access"]) => Ok((
            http_result(200, mcp_access::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-access", "set"]) => Ok((
            http_result(200, mcp_access::set(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "usage-credits", "list"]) => Ok((
            http_result(200, admin_lists::usage_credits(ctx, &body).await?),
            Vec::new(),
        )),
        // CRM (`crm-v1`): overview/customers/payments/activity are honest
        // empty shapes (no CRM service on this host); apply/source-connect/
        // disconnect/sync are honest 400s; settings/set-settings are real
        // (the `crm` section, `{enabled}`). Not announced — the reads
        // would show an empty CRM the user cannot act on. See
        // src/crm_email.rs.
        ("POST", ["v1", "crm", "overview"]) => Ok((
            http_result(200, crm_email::crm_overview(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "customers"]) => Ok((
            http_result(200, crm_email::crm_customers(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "payments"]) => Ok((
            http_result(200, crm_email::crm_payments(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "activity"]) => Ok((
            http_result(200, crm_email::crm_activity(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "apply"]) => Ok((
            http_result(200, crm_email::crm_apply(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "source-connect"]) => Ok((
            http_result(200, crm_email::crm_source_connect(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "source-disconnect"]) => Ok((
            http_result(200, crm_email::crm_source_disconnect(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "source-sync"]) => Ok((
            http_result(200, crm_email::crm_source_sync(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "sync"]) => Ok((
            http_result(200, crm_email::crm_source_sync(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "settings"]) => Ok((
            http_result(200, crm_email::crm_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "set-settings"]) => Ok((
            http_result(200, crm_email::crm_set_settings(ctx, &body).await?),
            Vec::new(),
        )),
        // Email (`email-v1`, `email-drafts-v1`, `email-templates-v1`):
        // settings are real (the `email` section, `{enabled}`);
        // overview/list are honest empty shapes; detect/add/update/
        // remove/thread/apply/send/enhance are honest 400s (no email
        // service on this host). Drafts and templates are real stores in
        // the `email-drafts` and `email-templates` sections. Only the
        // drafts/templates capabilities are announced. See src/crm_email.rs.
        ("POST", ["v1", "email", "settings"]) => Ok((
            http_result(200, crm_email::email_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "set-settings"]) => Ok((
            http_result(200, crm_email::email_set_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "overview"]) => Ok((
            http_result(200, crm_email::email_overview(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "list"]) => Ok((
            http_result(200, crm_email::email_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "detect"]) => Ok((
            http_result(200, crm_email::email_detect(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "add"]) => Ok((
            http_result(200, crm_email::email_add_account(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "update"]) => Ok((
            http_result(200, crm_email::email_update_account(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "remove"]) => Ok((
            http_result(200, crm_email::email_remove_account(ctx, &body).await?),
            Vec::new(),
        )),
        // Contract paths for the account routes (`email-v1.ts`): same
        // honest 400s as the shorter arms above.
        ("POST", ["v1", "email", "add-account"]) => Ok((
            http_result(200, crm_email::email_add_account(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "update-account"]) => Ok((
            http_result(200, crm_email::email_update_account(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "remove-account"]) => Ok((
            http_result(200, crm_email::email_remove_account(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "thread"]) => Ok((
            http_result(200, crm_email::email_thread(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "apply"]) => Ok((
            http_result(200, crm_email::email_apply(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "send"]) => Ok((
            http_result(200, crm_email::email_send(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "enhance"]) => Ok((
            http_result(200, crm_email::email_enhance(ctx, &body).await?),
            Vec::new(),
        )),
        // Suggest and attachment (`email-v1` / `email-suggest-v1` /
        // `email-files-v1`): honest 400s, they need an account (and a
        // provider for suggest). Not announced. See src/crm_email.rs.
        ("POST", ["v1", "email", "suggest"]) => Ok((
            http_result(200, crm_email::email_suggest(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "attachment"]) => Ok((
            http_result(200, crm_email::email_attachment(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "save-draft"]) => Ok((
            http_result(200, crm_email::email_save_draft(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "delete-draft"]) => Ok((
            http_result(200, crm_email::email_delete_draft(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "templates"]) => Ok((
            http_result(200, crm_email::email_templates(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "save-template"]) => Ok((
            http_result(200, crm_email::email_save_template(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "remove-template"]) => Ok((
            http_result(200, crm_email::email_remove_template(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "save-signature"]) => Ok((
            http_result(200, crm_email::email_save_signature(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "remove-signature"]) => Ok((
            http_result(200, crm_email::email_remove_signature(ctx, &body).await?),
            Vec::new(),
        )),
        // Default signature (`email-templates-v1`): always `{ok: false,
        // error: "missing"}` — no account exists to default for. The
        // signature cards (`email-signature-cards-v1`) are a real local
        // store and the capability is announced; pictures are real too
        // (part of `email-templates-v1`). See src/crm_email.rs.
        ("POST", ["v1", "email", "set-default-signature"]) => Ok((
            http_result(
                200,
                crm_email::email_set_default_signature(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "signature-cards"]) => Ok((
            http_result(200, crm_email::email_signature_cards(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "save-signature-card"]) => Ok((
            http_result(200, crm_email::email_save_signature_card(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "add-picture"]) => Ok((
            http_result(200, crm_email::email_add_picture(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "picture"]) => Ok((
            http_result(200, crm_email::email_picture(ctx, &body).await?),
            Vec::new(),
        )),
        // Media approval credits (`media-approval-credits-v1`):
        // settings/update over the `media-approval-credits` section.
        // Announced. See src/media_approval_credits.rs.
        ("POST", ["v1", "admin", "host", "media-approval-credits"]) => Ok((
            http_result(200, media_approval_credits::settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "media-approval-credits", "update"]) => Ok((
            http_result(200, media_approval_credits::update(ctx, &body).await?),
            Vec::new(),
        )),
        // Media approval choice (`media-approval-choice-v1`): `read`
        // answers the true empty (`{media: null, hold: null}` — no media
        // offer can be pending without a media engine), `respond`/`hold`
        // always answer 409, and `muted`/`muted/read` are the negation
        // of the credits section's `askWhenBlocked` (one source of
        // truth, no separate section). Deliberately not announced — the
        // offer flow at the core of the capability can never fire on
        // this host. See src/agent_settings.rs.
        ("POST", ["v1", "agent-approvals", "media", "read"]) => Ok((
            http_result(200, agent_settings::media_approval_read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-approvals", "media", "respond"]) => Ok((
            http_result(
                200,
                agent_settings::media_approval_respond(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-approvals", "media", "hold"]) => Ok((
            http_result(200, agent_settings::media_approval_hold(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-approvals", "media", "muted"]) => Ok((
            http_result(204, agent_settings::media_muted(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-approvals", "media", "muted", "read"]) => Ok((
            http_result(200, agent_settings::media_muted_read(ctx, &body).await?),
            Vec::new(),
        )),
        // Routine check scripts (`routine-check-scripts-v1`): the list is
        // the true empty over the real routine store (no routine can
        // carry a check script here) and remove answers `{routineId}`
        // for a routine that exists. Deliberately not announced — the
        // check-script feature itself does not exist on this host.
        // See src/agent_settings.rs.
        ("POST", ["v1", "routine-check-scripts"]) => Ok((
            http_result(
                200,
                agent_settings::routine_check_scripts(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-check-scripts", "remove"]) => Ok((
            http_result(
                200,
                agent_settings::routine_check_script_remove(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        // Channel picture (`channel-picture-v1`, `ANY /v1/channels/image`):
        // a known channel has no picture on this host (no image store),
        // so GET is a 404 and PUT/DELETE are honest 400s. Deliberately
        // not announced. See src/agent_settings.rs.
        ("GET" | "PUT" | "DELETE", ["v1", "channels", "image"]) => Ok((
            http_result(
                200,
                agent_settings::channel_picture(ctx, method, query).await?,
            ),
            Vec::new(),
        )),
        // History extent (`history-extent-v1`): the direct-conversation
        // page is an honest 400 — direct messages have no store on this
        // host. Deliberately not announced. See src/agent_settings.rs.
        ("GET", ["v1", "direct", "conversations", _member_id, "page"]) => {
            Err(agent_settings::direct_page_unavailable())
        }
        ("POST", ["v1", "admin", "providers", "accounts", "list"]) => Ok((
            http_result(200, admin_lists::provider_accounts(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "usage"]) => Ok((
            http_result(200, admin_lists::provider_usage(ctx, &body).await?),
            Vec::new(),
        )),
        // Provider accounts (rest of the family): the reads answer the
        // codec's empty shape — this host has no accounts — and the flows
        // that need an account are an honest 400. None is an announced
        // capability. See src/provider_accounts.rs.
        ("POST", ["v1", "admin", "providers", "accounts", "models"]) => Ok((
            http_result(200, provider_accounts::models(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "pool"]) => Ok((
            http_result(200, provider_accounts::pool_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "pool", "strategy"]) => Ok((
            http_result(
                200,
                provider_accounts::pool_strategy_list(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "usage-reset", "list"]) => Ok((
            http_result(200, provider_accounts::usage_reset_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "sign-in", "start"])
        | ("POST", ["v1", "admin", "providers", "accounts", "sign-in", "status"])
        | ("POST", ["v1", "admin", "providers", "accounts", "sign-in", "cancel"])
        | ("POST", ["v1", "admin", "providers", "accounts", "rename"])
        | ("POST", ["v1", "admin", "providers", "accounts", "remove"])
        | ("POST", ["v1", "admin", "providers", "accounts", "agent"])
        | ("POST", ["v1", "admin", "providers", "accounts", "code", "start"])
        | ("POST", ["v1", "admin", "providers", "accounts", "code", "submit"])
        | ("POST", ["v1", "admin", "providers", "accounts", "code", "status"])
        | ("POST", ["v1", "admin", "providers", "accounts", "code", "cancel"])
        | ("POST", ["v1", "admin", "providers", "accounts", "key", "connect"])
        | ("POST", ["v1", "admin", "providers", "accounts", "pool", "update"])
        | ("POST", ["v1", "admin", "providers", "accounts", "pool", "strategy", "update"])
        | ("POST", ["v1", "admin", "sign-in-relay", "provider-account", "start"])
        | ("POST", ["v1", "admin", "sign-in-relay", "provider-account", "v2", "start"])
        | ("POST", ["v1", "admin", "providers", "usage-reset", "consume"]) => {
            Err(provider_accounts::unavailable())
        }
        // Sign-in relay (`sign-in-relay-v1`, `sign-in-relay-deep-link-v1`,
        // `provider-sign-in-relay-v2`): starting a relay flow needs a
        // relay engine — a callback listener, a browser for the authorize
        // URL and a flow store — that a headless host has none of. Honest
        // 400, no `flowId`/`authorizeUrl` invented. The deep-link start
        // is ANY in the contract inventory (a deep link arrives as a GET
        // from the OS, the app would POST like the sibling start), so
        // both methods answer the same 400. None is an announced
        // capability. See src/provider_accounts.rs.
        ("POST", ["v1", "admin", "sign-in-relay", "mcp", "start"])
        | ("POST", ["v1", "admin", "sign-in-relay", "provider", "start"])
        | ("POST", ["v1", "admin", "sign-in-relay", "link", "start"])
        | ("POST", ["v1", "admin", "sign-in-relay", "status"])
        | ("POST", ["v1", "admin", "sign-in-relay", "complete"])
        | ("POST", ["v1", "admin", "sign-in-relay", "cancel"])
        | ("GET" | "POST", ["v1", "admin", "sign-in-relay", "mcp", "start-deep-link"])
        | ("POST", ["v1", "admin", "sign-in-relay", "provider", "v2", "start"]) => {
            Err(provider_accounts::sign_in_relay_unavailable())
        }
        // Provider host sign-in (`provider-host-sign-in-v1`): the flow
        // opens a browser tab on the host machine for the provider login;
        // a headless host has no browser tab to open. Honest 400, not an
        // announced capability. See src/provider_accounts.rs.
        ("POST", ["v1", "admin", "providers", "host-sign-in", "start"])
        | ("POST", ["v1", "admin", "providers", "host-sign-in", "status"])
        | ("POST", ["v1", "admin", "providers", "host-sign-in", "cancel"]) => {
            Err(provider_accounts::host_sign_in_unavailable())
        }
        // Provider sign-out (`provider-sign-out-v1`): signing out needs a
        // provider session to end, and this host holds none — the only
        // provider runtime is opencode with an API key. Honest 400, not
        // an announced capability. See src/provider_accounts.rs.
        ("POST", ["v1", "admin", "providers", "sign-out"]) => {
            Err(provider_accounts::sign_out_unavailable())
        }
        // ACP registry (`acp-registry-v1`): no registry engine on this
        // host — no index to search, no downloader, no installer — so
        // every route, reads included, is an honest 400. Not an
        // announced capability. See src/acp_registry.rs.
        ("POST", ["v1", "admin", "acp-registry", "search"])
        | ("POST", ["v1", "admin", "acp-registry", "installed"])
        | ("POST", ["v1", "admin", "acp-registry", "status"])
        | ("POST", ["v1", "admin", "acp-registry", "install"])
        | ("POST", ["v1", "admin", "acp-registry", "cancel"])
        | ("POST", ["v1", "admin", "acp-registry", "remove"]) => Err(acp_registry::unavailable()),
        // Custom providers: real CRUD over the opencode config; a
        // save/delete/update restarts the agent session. The three
        // harness/edit capabilities are announced; the plain v1 routes
        // share the store. See src/custom_providers.rs.
        ("POST", ["v1", "admin", "providers", "custom-harness-choice", "list"]) => Ok((
            http_result(
                200,
                custom_providers::list(ctx, &body, custom_providers::Variant::HarnessChoice)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness-choice", "save"]) => Ok((
            http_result(
                200,
                custom_providers::save(ctx, &body, custom_providers::Variant::HarnessChoice)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness-choice", "delete"]) => Ok((
            http_result(
                200,
                custom_providers::delete(ctx, &body, custom_providers::Variant::HarnessChoice)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness-choice", "update"]) => Ok((
            http_result(
                200,
                custom_providers::update(ctx, &body, custom_providers::Variant::HarnessChoice)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-edit", "list"]) => Ok((
            http_result(
                200,
                custom_providers::list(ctx, &body, custom_providers::Variant::Edit).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-edit", "save"]) => Ok((
            http_result(
                200,
                custom_providers::save(ctx, &body, custom_providers::Variant::Edit).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-edit", "delete"]) => Ok((
            http_result(
                200,
                custom_providers::delete(ctx, &body, custom_providers::Variant::Edit).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-edit", "update"]) => Ok((
            http_result(
                200,
                custom_providers::update(ctx, &body, custom_providers::Variant::Edit).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness", "list"]) => Ok((
            http_result(
                200,
                custom_providers::list(ctx, &body, custom_providers::Variant::Harness).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness", "save"]) => Ok((
            http_result(
                200,
                custom_providers::save(ctx, &body, custom_providers::Variant::Harness).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness", "delete"]) => Ok((
            http_result(
                200,
                custom_providers::delete(ctx, &body, custom_providers::Variant::Harness).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom", "list"]) => Ok((
            http_result(
                200,
                custom_providers::list(ctx, &body, custom_providers::Variant::Plain).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom", "save"]) => Ok((
            http_result(
                200,
                custom_providers::save(ctx, &body, custom_providers::Variant::Plain).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom", "delete"]) => Ok((
            http_result(
                200,
                custom_providers::delete(ctx, &body, custom_providers::Variant::Plain).await?,
            ),
            Vec::new(),
        )),
        // Provider admin (`providers-v1/v2/v4/v5/v8` minus code-login):
        // API-key state/set/clear and runtime snapshots; downloads and
        // code-login are honest 400s. None of `providers-v1..v8` is
        // announced — they all carry code-login. See
        // src/provider_admin.rs.
        ("POST", ["v1", "admin", "providers", "api-key", "state"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_state(ctx, &body, provider_admin::ApiKeyVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "api-key", "set"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_set(ctx, &body, provider_admin::ApiKeyVersion::V1).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "api-key", "clear"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_clear(ctx, &body, provider_admin::ApiKeyVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "api-key", "state"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_state(ctx, &body, provider_admin::ApiKeyVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "api-key", "set"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_set(ctx, &body, provider_admin::ApiKeyVersion::V5).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "api-key", "clear"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_clear(ctx, &body, provider_admin::ApiKeyVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "api-key", "state"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_state(ctx, &body, provider_admin::ApiKeyVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "api-key", "set"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_set(ctx, &body, provider_admin::ApiKeyVersion::V8).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "api-key", "clear"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_clear(ctx, &body, provider_admin::ApiKeyVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v2", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V2)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v2", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V2)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v2", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V2)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v4", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V4)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v4", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V4)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v4", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V4)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        // Runtime downloads: this host never downloads a provider
        // runtime, so every version answers the same honest 400.
        ("POST", ["v1", "admin", "providers", "runtimes", "download"])
        | ("POST", ["v1", "admin", "providers", "v2", "runtimes", "download"])
        | ("POST", ["v1", "admin", "providers", "v4", "runtimes", "download"])
        | ("POST", ["v1", "admin", "providers", "v5", "runtimes", "download"])
        | ("POST", ["v1", "admin", "providers", "v8", "runtimes", "download"]) => {
            Err(provider_admin::download_unavailable())
        }
        // Code-login: a browser sign-in flow does not work headless, so
        // every version and step answers the same honest 400.
        ("POST", ["v1", "admin", "providers", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "code-login", "cancel"])
        | ("POST", ["v1", "admin", "providers", "v3", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "v3", "code-login", "submit"])
        | ("POST", ["v1", "admin", "providers", "v3", "code-login", "cancel"])
        | ("POST", ["v1", "admin", "providers", "v4", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "v4", "code-login", "submit"])
        | ("POST", ["v1", "admin", "providers", "v4", "code-login", "cancel"])
        | ("POST", ["v1", "admin", "providers", "v5", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "v5", "code-login", "submit"])
        | ("POST", ["v1", "admin", "providers", "v5", "code-login", "cancel"])
        | ("POST", ["v1", "admin", "providers", "v8", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "v8", "code-login", "submit"])
        | ("POST", ["v1", "admin", "providers", "v8", "code-login", "cancel"]) => {
            Err(provider_admin::code_login_unavailable())
        }
        ("POST", ["v1", "admin", "connectors", "messaging", "overview"]) => Ok((
            http_result(200, admin_lists::messaging_overview(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "password-managers", "list"]) => Ok((
            http_result(200, admin_lists::password_managers(ctx, &body).await?),
            Vec::new(),
        )),
        // Password-manager flows (`password-managers-v1` connect/cancel/
        // disconnect): no password-manager integration on this host, so
        // every flow is an honest 400. Deliberately not announced.
        // See src/secrets.rs.
        ("POST", ["v1", "admin", "password-managers", "connect"])
        | ("POST", ["v1", "admin", "password-managers", "cancel"])
        | ("POST", ["v1", "admin", "password-managers", "disconnect"]) => {
            Err(secrets::password_managers_unavailable())
        }
        // Vault (`vault-v1`..`vault-v4`, `vault-import-v1`): the list
        // answers the honest unavailable state and every mutation an
        // honest 400 — no encrypted vault store on this host.
        // Deliberately not announced. See src/vault.rs.
        ("POST", ["v1", "admin", "vault", "list"])
        | ("POST", ["v1", "admin", "vault", "v2", "list"])
        | ("POST", ["v1", "admin", "vault", "v3", "list"])
        | ("POST", ["v1", "admin", "vault", "v4", "list"]) => {
            Ok((http_result(200, vault::list()), Vec::new()))
        }
        ("POST", ["v1", "admin", "vault", "save"])
        | ("POST", ["v1", "admin", "vault", "delete"])
        | ("POST", ["v1", "admin", "vault", "reveal"])
        | ("POST", ["v1", "admin", "vault", "reset"])
        | ("POST", ["v1", "admin", "vault", "v2", "save"])
        | ("POST", ["v1", "admin", "vault", "v2", "delete"])
        | ("POST", ["v1", "admin", "vault", "v2", "reveal"])
        | ("POST", ["v1", "admin", "vault", "v2", "reset"])
        | ("POST", ["v1", "admin", "vault", "v3", "save"])
        | ("POST", ["v1", "admin", "vault", "v3", "delete"])
        | ("POST", ["v1", "admin", "vault", "v3", "reveal"])
        | ("POST", ["v1", "admin", "vault", "v3", "reset"])
        | ("POST", ["v1", "admin", "vault", "v3", "codes"])
        | ("POST", ["v1", "admin", "vault", "v4", "save"])
        | ("POST", ["v1", "admin", "vault", "v4", "delete"])
        | ("POST", ["v1", "admin", "vault", "v4", "reveal"])
        | ("POST", ["v1", "admin", "vault", "v4", "reset"])
        | ("POST", ["v1", "admin", "vault", "v4", "codes"])
        | ("POST", ["v1", "admin", "vault", "import"]) => Err(vault::unavailable()),
        // Routine webhook secrets (`webhook-agent-secret-v1`,
        // `webhook-sender-secret-v1`): no webhook routines are stored on
        // this host, so both routes are honest 400s. Deliberately not
        // announced. See src/secrets.rs.
        ("POST", ["v1", "admin", "events", "routines", "give-secret-to-agent"])
        | ("POST", ["v1", "admin", "events", "routines", "set-secret"]) => {
            Err(secrets::webhook_unavailable())
        }
        // Browser secret vault (`browser-secret-vault-v1`): no browser
        // engine on this host, so the respond-and-save route is an honest
        // 400. Deliberately not announced. See src/secrets.rs.
        ("POST", ["v1", "browser-secrets", "respond-and-save"]) => {
            Err(secrets::browser_vault_unavailable())
        }
        // Honest-400 zero-served capabilities (round 3, R3-A6, R3-A8,
        // R3-A9): no producer on this host, so every route is an
        // explicit 400 with the body never inspected. Deliberately not
        // announced. See src/honest_400.rs.
        // NEAR wallet (`near-wallet-v1`, 16 routes): no NEAR Intents
        // SDK/gateway/passkey/encrypted state on this host.
        ("POST", ["v1", "admin", "near-wallet", "v1", "status"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "create"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "set-budget"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "set-agents"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "renew-grant"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "freeze"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "unfreeze"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "deposit"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "save-rule"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "remove-rule"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "allow-payment"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "cancel-signing"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "check-backup"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "disconnect"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "signing-page"])
        | ("POST", ["v1", "admin", "near-wallet", "v1", "signature"]) => {
            Err(honest_400::near_wallet_unavailable())
        }
        // Context compaction (`context-compact-v1`, announced):
        // host-side handoff rotation — `compact` parks a history
        // packet for the agent and drops the shared ACP session so the
        // next turn starts fresh behind the packet; `compact-task`
        // always refuses 409 unavailable (Bun/opencode parity: the
        // rotation only serves the main thread). Handlers, budgets and
        // documented divergences live in `rpc_shared.rs`.
        ("POST", ["v1", "agent-context", "compact"]) => Ok((
            http_result(200, compact_agent_context(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-context", "compact-task"]) => Ok((
            http_result(200, compact_task_context(ctx, &body).await?),
            Vec::new(),
        )),
        // Host key rotation (`host-key-rotation-v1`, 1 route): no keystore
        // on this host, so there is no key to rotate.
        ("POST", ["v1", "admin", "host", "key", "rotate"]) => {
            Err(honest_400::host_key_rotation_unavailable())
        }
        // Browser secret handoff (`browser-secret-handoff`, 1 route): no
        // browser engine on this host, so there is never a pending secret
        // request to answer.
        ("POST", ["v1", "browser-secrets", "respond"]) => {
            Err(honest_400::browser_secret_unavailable())
        }
        // Host surface: host/personality (5) answers the stored response
        // style (default natural) and client/focus (2-3) is a POST answered
        // with the empty object because focus takes no action. Client/focus
        // is not an announced capability; host/personality is
        // (`host-personality-v1`, whose update lives in src/host_admin.rs).
        // Analytics moved to src/host_analytics.rs (real activity
        // aggregation, `host-analytics` not announced).
        // MCP servers moved to src/mcp_servers.rs (the real list,
        // `mcp-servers-v1` + `mcp-many-servers-v1` announced).
        // See src/host_surface.rs.
        ("GET", ["v1", "analytics"]) => Ok((
            http_result(200, host_analytics::analytics(ctx, &body, &query).await?),
            Vec::new(),
        )),
        // Per-agent analytics: the same real aggregation as
        // `GET /v1/analytics`, with the path agentId injected as the
        // `agentId` query filter (it wins over any query `agentId`).
        // Not announced: `agent-analytics` shares the host report's
        // missing usage producer (tokens null/0), same as
        // `host-analytics`. See src/host_analytics.rs.
        ("GET", ["v1", "agents", agent_id, "analytics"]) => {
            let mut q: Vec<(String, String)> = query
                .iter()
                .filter(|(k, _)| k != "agentId")
                .cloned()
                .collect();
            q.insert(0, ("agentId".to_string(), agent_id.to_string()));
            Ok((
                http_result(200, host_analytics::analytics(ctx, &body, &q).await?),
                Vec::new(),
            ))
        }
        // MCP servers (`mcp-v1.ts`): the list is the bare array of stored
        // configs; save/delete/toggle answer the full list; test probes
        // the config and counts tools. Announced as `mcp-servers-v1` and
        // `mcp-many-servers-v1` (limit 100). See src/mcp_servers.rs.
        ("GET", ["v1", "mcp-servers"]) => Ok((
            http_result(200, mcp_servers::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-servers", "save"]) => Ok((
            http_result(200, mcp_servers::save(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-servers", "delete"]) => Ok((
            http_result(200, mcp_servers::delete(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-servers", "toggle"]) => Ok((
            http_result(200, mcp_servers::toggle(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-servers", "test"]) => Ok((
            http_result(200, mcp_servers::test(ctx, &body).await?),
            Vec::new(),
        )),
        // MCP sign-in (`mcp-sign-in-v1.ts`): the reads answer the empty
        // sign-ins list (nothing is signed in); the OAuth flows are an
        // honest 400 — sign-in needs a browser this host has none of.
        // Not an announced capability.
        ("POST", ["v1", "admin", "mcp-servers", "sign-ins"]) => Ok((
            http_result(200, mcp_servers::sign_ins_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "mcp-servers", "sign-out"]) => Ok((
            http_result(200, mcp_servers::sign_out(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "mcp-servers", "sign-in", "start"])
        | ("POST", ["v1", "admin", "mcp-servers", "sign-in", "status"])
        | ("POST", ["v1", "admin", "mcp-servers", "sign-in", "cancel"]) => {
            Err(mcp_servers::sign_in_unavailable())
        }
        // MCP sign-in app (`mcp-sign-in-app-v1`): the per-server OAuth
        // app credentials (redirect URL, client id/secret, scope). No
        // OAuth flow and no app store on this host, so all three routes
        // are an honest 400 — and the 400 comes before any body parsing,
        // so a client secret in the request is never read. Not an
        // announced capability. See src/mcp_servers.rs.
        ("POST", ["v1", "admin", "mcp-servers", "sign-in-app"])
        | ("POST", ["v1", "admin", "mcp-servers", "sign-in-app", "save"])
        | ("POST", ["v1", "admin", "mcp-servers", "sign-in-app", "remove"]) => {
            Err(mcp_servers::sign_in_app_unavailable())
        }
        ("POST", ["v1", "host", "personality"]) => Ok((
            http_result(200, host_surface::personality(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "client", "focus"]) => Ok((
            http_result(200, host_surface::client_focus(ctx, &body).await?),
            Vec::new(),
        )),
        // Host admin appearance (`host-appearance-v1`): the app sets the
        // server appearance; the value is stored in a settings section.
        // See src/host_admin.rs.
        ("POST", ["v1", "admin", "host", "appearance"]) => Ok((
            http_result(200, host_admin::appearance(ctx, &body).await?),
            Vec::new(),
        )),
        // Host admin personality update (`host-personality-v1`): the app
        // sets the response style; the settings route above reads the same
        // section. See src/host_admin.rs.
        ("POST", ["v1", "admin", "host", "personality", "update"]) => Ok((
            http_result(200, host_admin::personality_update(ctx, &body).await?),
            Vec::new(),
        )),
        // Host admin identity (`host-admin-v1`): the app sets the server
        // name and logo; the values are merged into a settings section.
        // See src/host_admin.rs.
        ("POST", ["v1", "admin", "host", "identity"]) => Ok((
            http_result(200, host_admin::identity(ctx, &body).await?),
            Vec::new(),
        )),
        // Remote chat content (`remote-chat-content-v1`): the `{enabled}`
        // snapshot over the `remote-chat-content` settings section.
        // Announced — both routes of the codec are served.
        // See src/host_admin.rs.
        ("POST", ["v1", "host", "remote-chat-content"]) => Ok((
            http_result(200, host_admin::remote_chat_content(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "remote-chat-content", "update"]) => Ok((
            http_result(
                200,
                host_admin::remote_chat_content_update(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        // Round-3 real capabilities (R3-A1–R3-A3): the browsing-memory,
        // memory-review and claude-user-setup preferences are real
        // settings sections (`browsing-memory`, `memory-review`,
        // `claude-user-setup`), read and written like remote chat
        // content above. Announced — both routes of each codec are
        // served. See src/round3_real_caps.rs.
        ("POST", ["v1", "admin", "host", "browsing-memory"]) => Ok((
            http_result(200, round3_real_caps::browsing_memory(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "browsing-memory", "update"]) => Ok((
            http_result(
                200,
                round3_real_caps::browsing_memory_update(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "memory-review"]) => Ok((
            http_result(200, round3_real_caps::memory_review(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "memory-review", "update"]) => Ok((
            http_result(
                200,
                round3_real_caps::memory_review_update(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "claude-user-setup"]) => Ok((
            http_result(200, round3_real_caps::claude_user_setup(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "claude-user-setup", "update"]) => Ok((
            http_result(
                200,
                round3_real_caps::claude_user_setup_update(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        // Round-3 real capabilities (R3-A4–R3-A5): `shared-tables`
        // list is the true empty and delete is always 409 (no tables
        // producer exists), and `feedback-withdraw` answers the exact
        // `{status: "notFound"}` shape for a known agent (404 for an
        // unknown one). Announced — every route of both codecs is
        // served. See src/round3_real_caps.rs.
        ("POST", ["v1", "admin", "shared-tables", "list"]) => Ok((
            http_result(200, round3_real_caps::shared_tables_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "shared-tables", "delete"]) => Ok((
            http_result(
                200,
                round3_real_caps::shared_tables_delete(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "feedback", "withdraw"]) => Ok((
            http_result(200, round3_real_caps::feedback_withdraw(ctx, &body).await?),
            Vec::new(),
        )),
        // Instance transfer (`instance-transfer-v1`): the summary and
        // the v1 export are real (export without settings, streamed
        // over the files channel like an attachment download); the
        // chunk/full-copy exports are a delimited future project and
        // import/apply waits on an owner decision, so none of the
        // three transfer capabilities is announced (announcing any
        // lights up the client's whole transfer UI) and the other
        // routes keep the fallback 400. Served but not announced,
        // like notification rules. See src/instance_transfer.rs.
        ("POST", ["v1", "instance-transfer", "summary"]) => Ok((
            http_result(200, instance_transfer::summary(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "instance-transfer", "export"]) => {
            instance_transfer::export(ctx, &body, request_id).await
        }
        // Event routines (`events-v1`): honest 400s — this host has no
        // events service (no webhook-triggered routine store, no webhook
        // receiver, no per-routine secrets). Deliberately not announced.
        // See src/host_admin_settings.rs.
        ("POST", ["v1", "admin", "events", "status"])
        | ("POST", ["v1", "admin", "events", "routines", "list"])
        | ("POST", ["v1", "admin", "events", "routines", "save"])
        | ("POST", ["v1", "admin", "events", "routines", "delete"])
        | ("POST", ["v1", "admin", "events", "routines", "test"])
        | ("POST", ["v1", "admin", "events", "routines", "rotate-secret"])
        | ("POST", ["v1", "admin", "events", "activity"]) => {
            Err(host_admin_settings::events_unavailable())
        }
        // Webhook tests (`webhook-tests-v1`): an honest 400 — sending a
        // test event needs the same events service. Deliberately not
        // announced. See src/host_admin_settings.rs.
        ("POST", ["v1", "admin", "webhook-tests", "send"]) => {
            Err(host_admin_settings::webhook_test_unavailable())
        }
        // Dashboard (`dashboard-v1`): honest 400s — this host has no
        // dashboard store (no card producer). Deliberately not announced.
        // See src/host_analytics.rs.
        ("POST", ["v1", "dashboard"]) | ("POST", ["v1", "dashboard", "actions"]) => {
            Err(host_analytics::dashboard_unavailable())
        }
        // Server audit log (`server-audit-v1`): the newest 500 entries of
        // the `server_audit_entries` table, written by `agent_access::set`.
        // Announced — the codec's only route is served.
        // See src/server_audit.rs.
        ("POST", ["v1", "admin", "host", "audit"]) => Ok((
            http_result(200, server_audit::read(ctx, &body).await?),
            Vec::new(),
        )),
        // Host voice model (`host-voice-model-v1`): the settings snapshot
        // is real (every local model is `missing` — this host has no voice
        // engine and no model files); `change` is an honest 400 because no
        // action can take effect. Deliberately not announced.
        // See src/host_voice_model.rs.
        ("POST", ["v1", "admin", "host", "voice-model"]) => {
            Ok((http_result(200, host_voice_model::snapshot()), Vec::new()))
        }
        ("POST", ["v1", "admin", "host", "voice-model", "change"]) => {
            Err(host_voice_model::change_unavailable())
        }
        // Host restart (`host-restart-v1`): the app asks the host to
        // restart; the host answers `{}` and exits gracefully, and the
        // module watchdog resurrects it. Served but not announced: the
        // exit + resurrection is untested on a device. See
        // src/host_lifecycle.rs.
        ("POST", ["v1", "admin", "host", "restart"]) => Ok((
            http_result(200, host_lifecycle::restart(ctx, &body).await?),
            Vec::new(),
        )),
        // Server safe-mode reason (`server-safe-mode-v1`): the reason the
        // host is in safe mode. GET is what the app and the desktop
        // safe-mode server use; POST is what the contract's codec
        // declares — both answer the same honest 400, because this host
        // never enters safe mode. Served but not announced: announcing
        // would claim a feature that cannot fire.
        // See src/host_lifecycle.rs.
        ("GET" | "POST", ["v1", "server", "safe-mode"]) => Ok((
            http_result(200, host_lifecycle::safe_mode_reason(ctx, &body).await?),
            Vec::new(),
        )),
        // Workspace directory (`workspace-directory-v1`): one directory
        // listing of the agent workspace (the host workdir). Announced.
        // See src/host_files.rs.
        ("POST", ["v1", "workspace-directory"]) => Ok((
            http_result(200, host_files::workspace_directory(ctx, &body).await?),
            Vec::new(),
        )),
        // Hosted sites (`hosted-sites-v1`): the list is the honest empty
        // (this host uploads no sites) and remove is an honest 400.
        // Deliberately not announced — the sites live on the central
        // service, which this host cannot reach. See src/host_files.rs.
        ("POST", ["v1", "hosted-sites", "list"]) => Ok((
            http_result(200, host_files::hosted_sites_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "hosted-sites", "delete"]) => Ok((
            http_result(200, host_files::hosted_sites_remove(ctx, &body).await?),
            Vec::new(),
        )),
        // Connector reads (round 3, R3-B1): the Bun headless host has no
        // connector subsystem at all, so its guard answers 400
        // `error.team.connectorsUnsupported` for every connector route —
        // reads included — before reading the body. The 200 empty shapes
        // imitated the desktop host, where the subsystem exists even with
        // zero connectors configured. This host has no connector
        // subsystem either, so every read here is the same honest 400,
        // checked before the body is ever inspected (no token or
        // credential from a rejected body is ever read, as in
        // `bitwarden_unavailable()` / `onepassword_unavailable()`).
        // Not an announced capability. See src/connectors.rs.
        ("POST", ["v1", "admin", "connectors", "whatsapp", "link", "state"])
        | ("POST", ["v1", "admin", "connectors", "github", "status"])
        | ("POST", ["v1", "admin", "connectors", "onepassword", "status"])
        | ("POST", ["v1", "admin", "connectors", "bitwarden", "status"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "overview"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "groups"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "every-message"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "read-only"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "status-reactions"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "working-message"])
        | ("POST", ["v1", "admin", "connectors", "github", "repositories"])
        | ("POST", ["v1", "admin", "connectors", "discord", "access"])
        | ("POST", ["v1", "admin", "connectors", "discord", "roles"]) => {
            Err(connectors::connectors_unavailable())
        }
        // Connector flows (`whatsapp-connector-v1` link/connect/disconnect/
        // reconnect/enabled/orchestrator/senders/requests/own-number and
        // the four per-number updates, `connectors-v1` github connect/
        // cancel/disconnect and messaging connect/complete/disconnect/
        // reconnect/enabled/orchestrator, `discord-access-v1` access/update,
        // `bitwarden-connector-v1` and `onepassword-connector-v1` connect/
        // disconnect): no engine on this host — no WhatsApp link engine,
        // no GitHub OAuth, no messaging bot token, no Discord guild
        // access, no vault access — so every flow is an honest 400.
        // Deliberately not announced. See src/connectors.rs.
        ("POST", ["v1", "admin", "connectors", "whatsapp", "link", "start"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "link", "cancel"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "disconnect"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "reconnect"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "enabled"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "orchestrator"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "senders", "add"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "senders", "remove"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "requests", "answer"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "own-number"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "every-message", "update"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "read-only", "update"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "status-reactions", "update"])
        | ("POST", ["v1", "admin", "connectors", "whatsapp", "working-message", "update"]) => {
            Err(connectors::whatsapp_unavailable())
        }
        ("POST", ["v1", "admin", "connectors", "github", "connect"])
        | ("POST", ["v1", "admin", "connectors", "github", "cancel"])
        | ("POST", ["v1", "admin", "connectors", "github", "disconnect"]) => {
            Err(connectors::github_unavailable())
        }
        ("POST", ["v1", "admin", "connectors", "messaging", "connect"])
        | ("POST", ["v1", "admin", "connectors", "messaging", "complete"])
        | ("POST", ["v1", "admin", "connectors", "messaging", "disconnect"])
        | ("POST", ["v1", "admin", "connectors", "messaging", "reconnect"])
        | ("POST", ["v1", "admin", "connectors", "messaging", "enabled"])
        | ("POST", ["v1", "admin", "connectors", "messaging", "orchestrator"]) => {
            Err(connectors::messaging_unavailable())
        }
        ("POST", ["v1", "admin", "connectors", "discord", "access", "update"]) => {
            Err(connectors::discord_unavailable())
        }
        ("POST", ["v1", "admin", "connectors", "bitwarden", "connect"])
        | ("POST", ["v1", "admin", "connectors", "bitwarden", "disconnect"]) => {
            Err(connectors::bitwarden_unavailable())
        }
        ("POST", ["v1", "admin", "connectors", "onepassword", "connect"])
        | ("POST", ["v1", "admin", "connectors", "onepassword", "disconnect"]) => {
            Err(connectors::onepassword_unavailable())
        }
        _ => Err(RpcError::unsupported(
            "route not supported by the Rust host yet",
        )),
    }
}
