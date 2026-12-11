//! Per-section JSON settings files under `<userData>/settings/<section>.json`.
//!
//! The generic persistence the agent/host settings routes (`agent_settings.rs`)
//! share: a lazy load that never fails (missing or corrupt file yields `{}`)
//! and an atomic save (0600 temp file in the same directory + `fsync` +
//! `rename`), so a damaged mirror can never wedge the polling routes. This
//! mirrors the UI-state store in `rpc.rs`, with one file per section so
//! unrelated features do not collide.
//!
//! Module of the `openbot-core` crate; it reuses the dispatch error type
//! (`RpcError`).

use super::*;
use serde_json::{json, Value};
use std::io::Write;
use std::path::{Path, PathBuf};
use std::sync::Arc;

/// `<userData>/settings/<section>.json` (a `user_data` that points at a
/// file contributes its parent directory, like `ui_state_path`).
fn section_path(ctx: &Ctx, section: &str) -> PathBuf {
    let dir = if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    };
    dir.join("settings").join(format!("{section}.json"))
}

/// Lazy load: missing/corrupt/non-object file yields `{}` (never an error).
pub fn load(ctx: &Ctx, section: &str) -> Value {
    let text = match std::fs::read_to_string(section_path(ctx, section)) {
        Ok(text) => text,
        Err(_) => return json!({}),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(value) if value.is_object() => value,
        _ => {
            eprintln!("rpc: settings section unreadable; using empty");
            json!({})
        }
    }
}

/// Strict load for callers that must fail closed: a missing file is
/// `Ok({})` (the section was never written), but a file that exists
/// and cannot be read, does not parse, or is not an object is `Err`.
/// `load` collapses all of those to `{}`, which is right for polling
/// routes and wrong for a secret scan that must not degrade silently.
/// The error is content-free: no file text ever leaves this function.
pub fn load_strict(ctx: &Ctx, section: &str) -> Result<Value, ()> {
    let text = match std::fs::read_to_string(section_path(ctx, section)) {
        Ok(text) => text,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(json!({})),
        Err(_) => return Err(()),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(value) if value.is_object() => Ok(value),
        _ => Err(()),
    }
}

/// Per-section async lock registry (one lock per section name, process-wide).
/// The registry mutex is only held long enough to clone the section's `Arc`.
fn section_lock(section: &str) -> Arc<tokio::sync::Mutex<()>> {
    static LOCKS: std::sync::OnceLock<
        std::sync::Mutex<std::collections::HashMap<String, Arc<tokio::sync::Mutex<()>>>>,
    > = std::sync::OnceLock::new();
    let locks = LOCKS.get_or_init(|| std::sync::Mutex::new(std::collections::HashMap::new()));
    let mut guard = locks.lock().unwrap_or_else(|e| e.into_inner());
    guard
        .entry(section.to_string())
        .or_insert_with(|| Arc::new(tokio::sync::Mutex::new(())))
        .clone()
}

/// Serialised read-modify-write for one section: takes the section lock,
/// loads the current document, hands it to `f`, and saves it back — all
/// while holding the lock, so concurrent updates cannot lose each other's
/// writes (the `load` -> mutate -> `save` sequence is not atomic on its
/// own). If `f` returns an error the file is left untouched. Returns the
/// saved document.
pub async fn mutate<F>(ctx: &Ctx, section: &str, f: F) -> Result<Value, RpcError>
where
    F: FnOnce(&mut Value) -> Result<(), RpcError>,
{
    let lock = section_lock(section);
    let _guard = lock.lock().await;
    let mut doc = load(ctx, section);
    f(&mut doc)?;
    save(ctx, section, &doc)?;
    Ok(doc)
}

/// Atomic save: create `<userData>/settings`, write a 0600 temp file in the
/// same directory, fsync, rename over the target.
pub fn save(ctx: &Ctx, section: &str, value: &Value) -> Result<(), RpcError> {
    let path = section_path(ctx, section);
    let text =
        serde_json::to_string(value).map_err(|_| RpcError::host_error("settings unavailable"))?;
    let dir = path
        .parent()
        .ok_or_else(|| RpcError::host_error("settings unavailable"))?;
    let create = (|| -> std::io::Result<()> {
        std::fs::create_dir_all(dir)?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = std::fs::set_permissions(dir, std::fs::Permissions::from_mode(0o755));
        }
        Ok(())
    })();
    if create.is_err() {
        eprintln!("rpc: settings save failed");
        return Err(RpcError::host_error("settings unavailable"));
    }
    let tmp = path.with_extension("json.tmp");
    let _ = std::fs::remove_file(&tmp);
    let write_result = (|| -> std::io::Result<()> {
        let mut opts = std::fs::OpenOptions::new();
        opts.write(true).create(true).truncate(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(0o600);
        }
        let mut file = opts.open(&tmp)?;
        file.write_all(text.as_bytes())?;
        file.sync_all()?;
        Ok(())
    })();
    if write_result.is_err() {
        eprintln!("rpc: settings save failed");
        return Err(RpcError::host_error("settings unavailable"));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600));
    }
    std::fs::rename(&tmp, &path).map_err(|_| {
        eprintln!("rpc: settings save failed");
        RpcError::host_error("settings unavailable")
    })
}

/// Remove one section file (retired sections, migration cleanup).
/// A missing file is success, so cleanup is idempotent.
pub fn remove(ctx: &Ctx, section: &str) -> Result<(), RpcError> {
    match std::fs::remove_file(section_path(ctx, section)) {
        Ok(()) => Ok(()),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(_) => {
            eprintln!("rpc: settings remove failed");
            Err(RpcError::host_error("settings unavailable"))
        }
    }
}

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

    #[test]
    fn section_round_trip_and_corrupt_file_default_to_empty() {
        let dir = scratch("settings-section");
        let ctx = ctx_for(&dir);
        assert_eq!(load(&ctx, "agent-settings"), json!({}));
        save(
            &ctx,
            "agent-settings",
            &json!({"agents": {"a1": {"autoApprove": true}}}),
        )
        .map_err(|e| e.code)
        .unwrap();
        assert_eq!(
            load(&ctx, "agent-settings")["agents"]["a1"]["autoApprove"],
            true
        );
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(section_path(&ctx, "agent-settings"))
                .unwrap()
                .permissions()
                .mode();
            assert_eq!(mode & 0o777, 0o600, "settings file must be owner-only");
        }
        std::fs::write(section_path(&ctx, "agent-settings"), b"{ not json").unwrap();
        assert_eq!(load(&ctx, "agent-settings"), json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn load_strict_distinguishes_missing_from_corrupt() {
        let dir = scratch("settings-strict");
        let ctx = ctx_for(&dir);
        // Missing: never written, an empty section.
        assert_eq!(load_strict(&ctx, "strict"), Ok(json!({})));
        save(&ctx, "strict", &json!({"keep": true}))
            .map_err(|e| e.code)
            .unwrap();
        assert_eq!(load_strict(&ctx, "strict"), Ok(json!({"keep": true})));
        // Present but corrupt or non-object: an error, never `{}`.
        std::fs::write(section_path(&ctx, "strict"), b"{ not json").unwrap();
        assert_eq!(load_strict(&ctx, "strict"), Err(()));
        std::fs::write(section_path(&ctx, "strict"), b"[1, 2]").unwrap();
        assert_eq!(load_strict(&ctx, "strict"), Err(()));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn mutate_serialises_concurrent_increments() {
        let dir = scratch("settings-mutate-concurrent");
        let ctx = Arc::new(ctx_for(&dir));
        let mut handles = Vec::new();
        for _ in 0..50 {
            let ctx = Arc::clone(&ctx);
            handles.push(tokio::spawn(async move {
                mutate(&ctx, "mutate-counter", |doc| {
                    let root = doc.as_object_mut().expect("settings doc is an object");
                    let entry = root.entry("count".to_string()).or_insert_with(|| json!(0));
                    let n = entry.as_u64().unwrap_or(0);
                    *entry = json!(n + 1);
                    Ok(())
                })
                .await
                .expect("mutate succeeds");
            }));
        }
        for handle in handles {
            handle.await.expect("increment task panicked");
        }
        assert_eq!(load(&ctx, "mutate-counter"), json!({"count": 50}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn mutate_error_leaves_file_untouched() {
        let dir = scratch("settings-mutate-error");
        let ctx = ctx_for(&dir);
        save(&ctx, "mutate-error", &json!({"keep": true}))
            .map_err(|e| e.code)
            .unwrap();
        let path = section_path(&ctx, "mutate-error");
        let before = std::fs::read_to_string(&path).unwrap();
        let result = mutate(&ctx, "mutate-error", |doc| {
            doc.as_object_mut()
                .expect("settings doc is an object")
                .insert("keep".to_string(), json!(false));
            Err(RpcError::host_error("boom"))
        })
        .await;
        assert!(result.is_err(), "mutate must propagate the closure error");
        assert_eq!(std::fs::read_to_string(&path).unwrap(), before);
        assert_eq!(load(&ctx, "mutate-error"), json!({"keep": true}));
        let _ = std::fs::remove_dir_all(&dir);
    }
}
