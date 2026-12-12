//! Agent instruction files — `agent-instructions-v1` (contract
//! `packages/contracts/src/team-protocol/agent-instructions-v1.ts`):
//!
//! * `POST /v1/admin/agents/instructions` `{agentId}` ->
//!   `{fileName, exists, text}`. `fileName` is whichever instruction file
//!   already exists in the agent working directory, preferring
//!   `AGENTS.md` over `CLAUDE.md`; when neither exists the reply is
//!   `AGENTS.md` with `exists: false` and empty text. Reads truncate at
//!   256_000 UTF-16 units (never an error).
//! * `POST /v1/admin/agents/instructions/save` `{agentId, text, expected}`
//!   -> same shape. `expected` is the content the client last read: if
//!   the on-disk content differs, the save is rejected with 409
//!   `conflict` and nothing is overwritten (creation is `expected == ""`
//!   with no file on disk). `text` over 32_000 UTF-16 units is 400
//!   `invalid_request`.
//!
//! Workdir: this host runs a single ACP agent in one working directory
//! (`ctx.workdir`, also the cwd handed to the agent), so instruction
//! files live directly in `ctx.workdir` — or in `ctx.workdir/<agentId>`
//! when such a subdirectory exists. Every target is canonicalized and
//! must stay inside the canonicalized workdir (symlink escapes are
//! refused before any read/write). Writes are atomic: an unpredictable
//! `O_EXCL|O_NOFOLLOW` sibling tmp file (mode 0644) renamed over the target.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`is_identifier`, `invalid_request`, `truncate_utf16`, `utf16_len_ok`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::path::{Path, PathBuf};

/// Read cap from the contract codec (`string(256_000)`), in UTF-16
/// units (JS `.length`); reads truncate.
const READ_LIMIT: usize = 256_000;
/// Save cap from the contract codec (`string(32_000)`), in UTF-16
/// units; saves validate.
const SAVE_LIMIT: usize = 32_000;
/// Instruction file candidates, in preference order.
const CANDIDATES: [&str; 2] = ["AGENTS.md", "CLAUDE.md"];

/// Reads one required identifier field from a request body (400 when
/// absent or outside the wire identifier pattern — which also keeps
/// `..` and path separators out of every path built here).
fn body_id(body: &Value, key: &str) -> Result<String, RpcError> {
    body.get(key)
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string)
        .ok_or_else(|| invalid_request(&format!("{key} is required")))
}

/// The agent working directory for `agentId`: the single host workdir,
/// or its `<agentId>` subdirectory when one exists. A subdirectory that
/// is a symlink escaping the workdir is refused outright (not silently
/// replaced by the workdir, which would read/write another agent's
/// file): containment is checked on canonical paths, so `resolve_within`
/// below cannot be fooled by a canonicalised-outside `dir`.
fn agent_workdir(ctx: &Ctx, agent_id: &str) -> Result<PathBuf, RpcError> {
    let nested = ctx.workdir.join(agent_id);
    if !nested.is_dir() {
        return Ok(ctx.workdir.clone());
    }
    let canon_workdir = std::fs::canonicalize(&ctx.workdir)
        .map_err(|_| RpcError::host_error("agent workdir unavailable"))?;
    let canon_nested = std::fs::canonicalize(&nested)
        .map_err(|_| RpcError::host_error("agent workdir unavailable"))?;
    if canon_nested.starts_with(&canon_workdir) {
        Ok(nested)
    } else {
        Err(invalid_request(
            "instruction file escapes the agent workdir",
        ))
    }
}

/// Resolves `name` inside `dir`, refusing anything whose canonical form
/// escapes the canonicalized `dir`. Existing targets resolve to their
/// real path; new targets resolve through their canonicalized parent.
fn resolve_within(dir: &Path, name: &str) -> Result<PathBuf, RpcError> {
    let canon_dir = std::fs::canonicalize(dir)
        .map_err(|_| RpcError::host_error("agent workdir unavailable"))?;
    let target = dir.join(name);
    match std::fs::canonicalize(&target) {
        Ok(canon) => {
            if canon.starts_with(&canon_dir) && canon.is_file() {
                Ok(canon)
            } else {
                Err(invalid_request(
                    "instruction file escapes the agent workdir",
                ))
            }
        }
        Err(_) => {
            let parent = target
                .parent()
                .ok_or_else(|| invalid_request("instruction file escapes the agent workdir"))?;
            let canon_parent = std::fs::canonicalize(parent)
                .map_err(|_| RpcError::host_error("agent workdir unavailable"))?;
            if canon_parent.starts_with(&canon_dir) {
                Ok(target)
            } else {
                Err(invalid_request(
                    "instruction file escapes the agent workdir",
                ))
            }
        }
    }
}

/// The existing instruction file in `dir`, preferring `AGENTS.md`.
fn existing_file(dir: &Path) -> Option<&'static str> {
    CANDIDATES
        .iter()
        .copied()
        .find(|name| dir.join(name).is_file())
}

/// Reads an instruction file lossily (never fails on invalid UTF-8);
/// shared by the read and the save-conflict compare so both sides see
/// exactly the same text.
fn read_lossy(path: &Path) -> Result<String, RpcError> {
    let bytes = std::fs::read(path)
        .map_err(|_| RpcError::host_error("cannot read the instruction file"))?;
    Ok(String::from_utf8_lossy(&bytes).into_owned())
}

/// `POST /v1/admin/agents/instructions` `{agentId}`.
pub fn read_instructions(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let dir = agent_workdir(ctx, &agent_id)?;
    match existing_file(&dir) {
        Some(name) => {
            let path = resolve_within(&dir, name)?;
            let text = read_lossy(&path)?;
            Ok(json!({
                "fileName": name,
                "exists": true,
                "text": truncate_utf16(&text, READ_LIMIT),
            }))
        }
        None => Ok(json!({"fileName": "AGENTS.md", "exists": false, "text": ""})),
    }
}

/// Serializes the read-check-write of `save_instructions`: without
/// it, two concurrent saves carrying the same `expected` both pass
/// the optimistic-concurrency check and the second silently
/// overwrites the first instead of answering 409. One lock for all
/// instruction files; saves are rare and short.
static SAVE_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

/// `POST /v1/admin/agents/instructions/save` `{agentId, text, expected}`.
pub fn save_instructions(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let text = body
        .get("text")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("text is required"))?;
    if !utf16_len_ok(text, SAVE_LIMIT) {
        return Err(invalid_request("text exceeds 32000 characters"));
    }
    let expected = body
        .get("expected")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("expected is required"))?;
    if !utf16_len_ok(expected, READ_LIMIT) {
        return Err(invalid_request("expected exceeds 256000 characters"));
    }

    let dir = agent_workdir(ctx, &agent_id)?;
    // Held across the on-disk check and the write below (poison
    // recovery: a panicked save must not wedge every later save).
    let _guard = SAVE_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let file_name = existing_file(&dir).unwrap_or("AGENTS.md");

    // Optimistic concurrency: what is on disk must be what the client
    // read (an absent file reads as "", so creation requires an empty
    // `expected`). A file longer than the read cap can therefore never
    // match a client copy — 409 rather than a blind overwrite.
    let on_disk = if dir.join(file_name).is_file() {
        read_lossy(&resolve_within(&dir, file_name)?)?
    } else {
        String::new()
    };
    if on_disk != expected {
        return Err(RpcError::new(
            "conflict",
            "the instruction file changed since it was read",
            409,
        ));
    }

    let target = resolve_within(&dir, file_name)?;
    // Shared atomic write (unpredictable `O_EXCL|O_NOFOLLOW` temp,
    // fsync, rename). Mode stays 0644 and the workdir is not pinned
    // private: this is a user-facing file in the agent workspace, not
    // host state. A pid-named temp opened with plain `fs::write`
    // followed a pre-planted symlink; this never does.
    if settings::atomic_write(&target, text.as_bytes(), 0o644).is_err() {
        return Err(RpcError::host_error("cannot save the instruction file"));
    }

    Ok(json!({"fileName": file_name, "exists": true, "text": text}))
}

// ---------------------------------------------------------------------------
// Turn context (lane B4): prompt-ready instruction file
// ---------------------------------------------------------------------------

/// Prompt cap from Bun `promptInstructionsFile`: `INPUT_LIMITS.
/// agentInstructionsFile` = 32_000 UTF-16 units (JS `.length`; the
/// editor read cap is larger).
pub const PROMPT_INSTRUCTIONS_LIMIT: usize = 32_000;

/// Pure prompt shape of an instruction file, mirroring Bun
/// `promptInstructionsFile` + `instructionsFileLines`: the text is
/// trimmed, cut at 32_000 UTF-16 units with an explicit `truncated`
/// flag, and an
/// absent or whitespace-only file yields `text: null` (no section is
/// emitted for it). `readByCli` is provider-dependent (whether the CLI
/// reads AGENTS.md/CLAUDE.md itself) and unknown to this store, so it is
/// explicitly unsupported rather than guessed.
pub fn prompt_instructions_context(file_name: &str, exists: bool, raw_text: &str) -> Value {
    let trimmed = raw_text.trim();
    if !exists || trimmed.is_empty() {
        return json!({
            "supported": true,
            "fileName": file_name,
            "exists": exists,
            "text": Value::Null,
            "truncated": false,
            "readByCli": {"supported": false, "value": Value::Null,
                          "reason": "provider-dependent; caller must decide"},
            "unsupported": ["readByCli"],
        });
    }
    let truncated = !utf16_len_ok(trimmed, PROMPT_INSTRUCTIONS_LIMIT);
    json!({
        "supported": true,
        "fileName": file_name,
        "exists": true,
        "text": truncate_utf16(trimmed, PROMPT_INSTRUCTIONS_LIMIT),
        "truncated": truncated,
        "readByCli": {"supported": false, "value": Value::Null,
                      "reason": "provider-dependent; caller must decide"},
        "unsupported": ["readByCli"],
    })
}

/// Effective instruction context from the real store: same workdir,
/// candidate preference (AGENTS.md over CLAUDE.md) and containment checks
/// as the read route, shaped for the prompt by
/// [`prompt_instructions_context`].
pub fn effective_instructions_context(ctx: &Ctx, agent_id: &str) -> Result<Value, RpcError> {
    if !is_identifier(agent_id) {
        return Err(invalid_request("agentId is required"));
    }
    let dir = agent_workdir(ctx, agent_id)?;
    match existing_file(&dir) {
        Some(name) => {
            let path = resolve_within(&dir, name)?;
            let text = read_lossy(&path)?;
            Ok(prompt_instructions_context(name, true, &text))
        }
        None => Ok(prompt_instructions_context("AGENTS.md", false, "")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    #[cfg(unix)]
    use std::os::unix::fs::PermissionsExt;
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("instr-{prefix}-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    /// `RpcError` has no `Debug`, so `expect`/`expect_err` cannot be used
    /// on these results directly.
    fn ok_or_panic(result: Result<Value, RpcError>, what: &str) -> Value {
        match result {
            Ok(value) => value,
            Err(error) => panic!(
                "{what}: expected ok, got {} {} ({})",
                error.status, error.code, error.message
            ),
        }
    }

    fn err_or_panic(result: Result<Value, RpcError>, what: &str) -> RpcError {
        match result {
            Ok(value) => panic!("{what}: expected error, got ok {value}"),
            Err(error) => error,
        }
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

    #[test]
    fn read_of_missing_file_reports_agents_md_not_existing() {
        let dir = scratch("missing");
        let ctx = ctx_for(&dir);
        let reply = ok_or_panic(
            read_instructions(&ctx, &json!({"agentId": "agent-1"})),
            "read",
        );
        assert_eq!(reply["fileName"], "AGENTS.md");
        assert_eq!(reply["exists"], false);
        assert_eq!(reply["text"], "");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn read_prefers_agents_md_then_claude_md() {
        let dir = scratch("prefer");
        let ctx = ctx_for(&dir);
        std::fs::write(dir.join("CLAUDE.md"), "claude text").expect("seed claude");
        let reply = ok_or_panic(
            read_instructions(&ctx, &json!({"agentId": "agent-1"})),
            "read",
        );
        assert_eq!(reply["fileName"], "CLAUDE.md");
        assert_eq!(reply["exists"], true);
        assert_eq!(reply["text"], "claude text");

        std::fs::write(dir.join("AGENTS.md"), "agents text").expect("seed agents");
        let reply = ok_or_panic(
            read_instructions(&ctx, &json!({"agentId": "agent-1"})),
            "read",
        );
        assert_eq!(reply["fileName"], "AGENTS.md");
        assert_eq!(reply["text"], "agents text");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn save_creates_the_file_atomically_with_0644() {
        let dir = scratch("create");
        let ctx = ctx_for(&dir);
        let reply = ok_or_panic(
            save_instructions(
                &ctx,
                &json!({"agentId": "agent-1", "text": "# Rules\nBe kind.", "expected": ""}),
            ),
            "save",
        );
        assert_eq!(reply["fileName"], "AGENTS.md");
        assert_eq!(reply["exists"], true);
        assert_eq!(reply["text"], "# Rules\nBe kind.");
        let on_disk = std::fs::read_to_string(dir.join("AGENTS.md")).expect("file on disk");
        assert_eq!(on_disk, "# Rules\nBe kind.");
        let mode = std::fs::metadata(dir.join("AGENTS.md"))
            .expect("metadata")
            .permissions()
            .mode();
        assert_eq!(mode & 0o777, 0o644);
        // No tmp leftovers.
        let leftovers: Vec<_> = std::fs::read_dir(&dir)
            .expect("read dir")
            .filter_map(|entry| entry.ok())
            .filter(|entry| entry.file_name().to_string_lossy().ends_with(".tmp"))
            .collect();
        assert!(leftovers.is_empty(), "tmp leftovers: {leftovers:?}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn save_with_stale_expected_conflicts_and_preserves_content() {
        let dir = scratch("conflict");
        let ctx = ctx_for(&dir);
        std::fs::write(dir.join("AGENTS.md"), "current").expect("seed");
        let error = err_or_panic(
            save_instructions(
                &ctx,
                &json!({"agentId": "agent-1", "text": "overwrite", "expected": "stale copy"}),
            ),
            "stale expected must conflict",
        );
        assert_eq!(error.code, "conflict");
        assert_eq!(error.status, 409);
        let on_disk = std::fs::read_to_string(dir.join("AGENTS.md")).expect("file on disk");
        assert_eq!(on_disk, "current");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn save_over_the_limit_is_a_400_and_writes_nothing() {
        let dir = scratch("toolong");
        let ctx = ctx_for(&dir);
        let big = "x".repeat(SAVE_LIMIT + 1);
        let error = err_or_panic(
            save_instructions(
                &ctx,
                &json!({"agentId": "agent-1", "text": big, "expected": ""}),
            ),
            "oversized text must be rejected",
        );
        assert_eq!(error.code, "invalid_request");
        assert_eq!(error.status, 400);
        assert!(!dir.join("AGENTS.md").exists());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn traversal_agent_ids_and_escaping_symlinks_never_write_outside() {
        let dir = scratch("escape");
        let ctx = ctx_for(&dir);
        for bad in ["..", "../escape", "a/b", "/etc"] {
            let error = err_or_panic(
                save_instructions(
                    &ctx,
                    &json!({"agentId": bad, "text": "pwned", "expected": ""}),
                ),
                "traversal agentId must be rejected",
            );
            assert_eq!(error.code, "invalid_request", "agentId {bad:?}");
            assert_eq!(error.status, 400, "agentId {bad:?}");
        }

        // A symlinked AGENTS.md pointing outside the workdir must be
        // refused on both read and save, and the outside file untouched.
        let outside = scratch("outside");
        let secret = outside.join("secret.md");
        std::fs::write(&secret, "secret").expect("seed outside");
        std::os::unix::fs::symlink(&secret, dir.join("AGENTS.md")).expect("symlink");
        let error = err_or_panic(
            read_instructions(&ctx, &json!({"agentId": "agent-1"})),
            "escaping symlink must be refused on read",
        );
        assert_eq!(error.code, "invalid_request");
        let error = err_or_panic(
            save_instructions(
                &ctx,
                &json!({"agentId": "agent-1", "text": "pwned", "expected": "secret"}),
            ),
            "escaping symlink must be refused on save",
        );
        assert_eq!(error.code, "invalid_request");
        let untouched = std::fs::read_to_string(&secret).expect("outside file");
        assert_eq!(untouched, "secret");
        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&outside);
    }

    #[test]
    fn symlinked_agent_subdir_escaping_the_workdir_is_refused() {
        let dir = scratch("subdir-escape");
        let ctx = ctx_for(&dir);
        let outside = scratch("subdir-outside");
        std::fs::write(outside.join("AGENTS.md"), "outside secret").expect("seed outside");
        // `<workdir>/agent-1` is a symlink to a directory outside the
        // workdir: neither read nor save may follow it.
        std::os::unix::fs::symlink(&outside, dir.join("agent-1")).expect("symlink subdir");
        let error = err_or_panic(
            read_instructions(&ctx, &json!({"agentId": "agent-1"})),
            "escaping agent subdir must be refused on read",
        );
        assert_eq!(error.code, "invalid_request");
        let error = err_or_panic(
            save_instructions(
                &ctx,
                &json!({"agentId": "agent-1", "text": "pwned", "expected": "outside secret"}),
            ),
            "escaping agent subdir must be refused on save",
        );
        assert_eq!(error.code, "invalid_request");
        assert_eq!(
            std::fs::read_to_string(outside.join("AGENTS.md")).expect("outside file"),
            "outside secret",
            "the outside file must be untouched"
        );

        // A real subdirectory inside the workdir still works.
        std::fs::remove_file(dir.join("agent-1")).expect("remove symlink");
        std::fs::create_dir_all(dir.join("agent-1")).expect("create real subdir");
        std::fs::write(dir.join("agent-1/AGENTS.md"), "inside").expect("seed inside");
        let reply = ok_or_panic(
            read_instructions(&ctx, &json!({"agentId": "agent-1"})),
            "real subdir read",
        );
        assert_eq!(reply["text"], "inside");
        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&outside);
    }

    #[tokio::test]
    async fn routes_and_capability_are_wired_into_dispatch() {
        let dir = scratch("dispatch");
        let ctx = ctx_for(&dir);
        let request = |id: &str, path: &str, body: Value| {
            json!({
                "version": 2,
                "type": "request",
                "requestId": id,
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": path,
                    "body": body,
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string()
        };
        let rpc_frame = |frames: &[(String, String)]| -> Value {
            let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
            assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
            serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
        };

        let frame = rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &request(
                    "i1",
                    "/v1/admin/agents/instructions",
                    json!({"agentId": "a1"}),
                ),
            )
            .await,
        );
        assert_eq!(frame["result"]["status"], 200);
        assert_eq!(frame["result"]["body"]["exists"], false);

        let frame = rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &request(
                    "i2",
                    "/v1/admin/agents/instructions/save",
                    json!({"agentId": "a1", "text": "hello", "expected": ""}),
                ),
            )
            .await,
        );
        assert_eq!(frame["result"]["status"], 200);
        assert_eq!(frame["result"]["body"]["text"], "hello");

        let frame = rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &json!({
                    "version": 2,
                    "type": "request",
                    "requestId": "i3",
                    "operation": "http.request",
                    "payload": {
                        "method": "GET",
                        "path": "/v1/compatibility",
                        "body": Value::Null,
                        "capabilities": ["capability-baseline-v1"],
                    },
                })
                .to_string(),
            )
            .await,
        );
        let caps = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        assert!(
            caps.iter().any(|cap| cap == "agent-instructions-v1"),
            "capability must be advertised: {caps:?}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn prompt_context_trims_truncates_and_omits_empty() {
        let value = prompt_instructions_context("AGENTS.md", true, "  be kind\n");
        assert_eq!(value["text"], "be kind");
        assert_eq!(value["truncated"], false);
        assert_eq!(value["readByCli"]["supported"], false);

        let missing = prompt_instructions_context("AGENTS.md", false, "");
        assert_eq!(missing["exists"], false);
        assert!(missing["text"].is_null());
        let blank = prompt_instructions_context("CLAUDE.md", true, "  \n ");
        assert!(blank["text"].is_null());

        // Astral characters count two UTF-16 units each (JS `.length`):
        // 16_001 emoji are over the cap even though they are fewer chars.
        let astral = "\u{1F600}".repeat(PROMPT_INSTRUCTIONS_LIMIT / 2 + 1);
        let value = prompt_instructions_context("AGENTS.md", true, &astral);
        assert_eq!(value["truncated"], true);
        assert_eq!(
            value["text"].as_str().unwrap().encode_utf16().count(),
            PROMPT_INSTRUCTIONS_LIMIT
        );

        let long = "x".repeat(PROMPT_INSTRUCTIONS_LIMIT + 5);
        let value = prompt_instructions_context("AGENTS.md", true, &long);
        assert_eq!(value["truncated"], true);
        assert_eq!(
            value["text"].as_str().unwrap().chars().count(),
            PROMPT_INSTRUCTIONS_LIMIT
        );
    }

    #[test]
    fn effective_context_reads_the_saved_file() {
        let dir = scratch("instructions-context");
        let ctx = ctx_for(&dir);
        let missing = ok_or_panic(
            effective_instructions_context(&ctx, "agent-1"),
            "missing context",
        );
        assert_eq!(missing["exists"], false);
        ok_or_panic(
            save_instructions(
                &ctx,
                &json!({"agentId": "agent-1", "text": "  ship it  ", "expected": ""}),
            ),
            "save",
        );
        let value = ok_or_panic(
            effective_instructions_context(&ctx, "agent-1"),
            "saved context",
        );
        assert_eq!(value["fileName"], "AGENTS.md");
        assert_eq!(value["text"], "ship it");
        let _ = std::fs::remove_dir_all(&dir);
    }
}
