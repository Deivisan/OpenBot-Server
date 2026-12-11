//! Per-section JSON settings files under `<userData>/settings/<section>.json`.
//!
//! The generic persistence the agent/host settings routes (`agent_settings.rs`)
//! share: a lazy load that never fails (missing or corrupt file yields `{}`)
//! for polling routes, a strict load for read-modify-write (a corrupt
//! section is an error, never silently overwritten), and an atomic save
//! through the shared [`atomic_write`] helper (unpredictable temp file,
//! `O_EXCL|O_NOFOLLOW`, 0600, `fsync`, `rename`) into a 0700 settings
//! directory. This mirrors the UI-state store in `rpc.rs`, with one file
//! per section so unrelated features do not collide.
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

/// `O_NOFOLLOW` for the target Unix (no `libc` dependency in this
/// crate, so the values are spelled out, as in `instance_transfer.rs`):
/// Linux/Android `0400000` (octal), macOS/iOS `0x0100`, other Unixes 0
/// (the `O_EXCL` create still refuses a pre-planted temp name there).
#[cfg(unix)]
const O_NOFOLLOW: i32 = if cfg!(any(target_os = "macos", target_os = "ios")) {
    0x0100
} else if cfg!(any(target_os = "linux", target_os = "android")) {
    0o400_000
} else {
    0
};

/// Create `dir` (and parents) and pin it to mode 0700 on Unix: state
/// directories hold settings and other per-user data, so other local
/// users get no listing or traversal. A pre-existing symlink at `dir`
/// is refused rather than followed (chmod through it would retarget
/// whatever it points at); a chmod failure is an error, not ignored.
pub fn ensure_private_dir(dir: &Path) -> std::io::Result<()> {
    if let Ok(meta) = std::fs::symlink_metadata(dir) {
        if meta.file_type().is_symlink() {
            return Err(std::io::Error::new(
                std::io::ErrorKind::PermissionDenied,
                "state directory is a symlink",
            ));
        }
    }
    std::fs::create_dir_all(dir)?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(dir, std::fs::Permissions::from_mode(0o700))?;
    }
    Ok(())
}

/// Random suffix for a temp file name: 8 bytes from `/dev/urandom`
/// where available, else the process UUID generator (time/pid/counter
/// — only a fallback; `O_EXCL` below is what actually refuses a
/// pre-planted name either way).
fn temp_suffix() -> String {
    use std::io::Read;
    let mut bytes = [0u8; 8];
    if std::fs::File::open("/dev/urandom")
        .and_then(|mut file| file.read_exact(&mut bytes))
        .is_ok()
    {
        return bytes.iter().map(|byte| format!("{byte:02x}")).collect();
    }
    new_uuid().replace('-', "")
}

/// The one atomic-write path for settings/state files: write `bytes`
/// to an unpredictable sibling temp file created with
/// `O_EXCL|O_NOFOLLOW` at `mode` (0600 for state, 0644 where the
/// target is a user-facing file), `fsync`, then `rename` over `path`.
/// A predictable temp name opened without `O_EXCL` let another local
/// user pre-plant a symlink and redirect the write; here a collision
/// or a planted symlink just retries under a fresh name, and any
/// failure removes the temp file and returns the error — success is
/// only reported after the rename. The parent directory must already
/// exist (callers create it, private where it holds state).
pub fn atomic_write(path: &Path, bytes: &[u8], mode: u32) -> std::io::Result<()> {
    let dir = path.parent().filter(|dir| !dir.as_os_str().is_empty());
    let dir = dir.unwrap_or_else(|| Path::new("."));
    let name = path
        .file_name()
        .map(|name| name.to_string_lossy().into_owned())
        .unwrap_or_else(|| "state".to_string());
    let mut last_error = None;
    for _ in 0..16 {
        let tmp = dir.join(format!(".{name}.{}.tmp", temp_suffix()));
        let mut opts = std::fs::OpenOptions::new();
        opts.write(true).create_new(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(mode).custom_flags(O_NOFOLLOW);
        }
        #[cfg(not(unix))]
        let _ = mode;
        let mut file = match opts.open(&tmp) {
            Ok(file) => file,
            Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => {
                last_error = Some(error);
                continue;
            }
            Err(error) => return Err(error),
        };
        let written = file.write_all(bytes).and_then(|()| file.sync_all());
        drop(file);
        if let Err(error) = written {
            let _ = std::fs::remove_file(&tmp);
            return Err(error);
        }
        match std::fs::rename(&tmp, path) {
            Ok(()) => {
                // Best-effort directory fsync so the rename itself is
                // durable; the write has already landed, so a failure
                // here is logged, not reported as a failed save.
                #[cfg(unix)]
                if let Err(error) = std::fs::File::open(dir).and_then(|d| d.sync_all()) {
                    eprintln!("rpc: atomic write dir fsync failed: {error}");
                }
                return Ok(());
            }
            Err(error) => {
                let _ = std::fs::remove_file(&tmp);
                return Err(error);
            }
        }
    }
    Err(last_error.unwrap_or_else(|| {
        std::io::Error::new(std::io::ErrorKind::AlreadyExists, "temp name collision")
    }))
}

/// Per-section-file async lock registry (one lock per section file
/// path, process-wide, so two user-data roots never serialise against
/// each other). The registry mutex is only held long enough to clone
/// the section's `Arc`; idle entries are pruned past a bound.
fn section_lock(path: &Path) -> Arc<tokio::sync::Mutex<()>> {
    static LOCKS: std::sync::OnceLock<
        std::sync::Mutex<std::collections::HashMap<PathBuf, Arc<tokio::sync::Mutex<()>>>>,
    > = std::sync::OnceLock::new();
    let locks = LOCKS.get_or_init(|| std::sync::Mutex::new(std::collections::HashMap::new()));
    let mut guard = locks.lock().unwrap_or_else(|e| e.into_inner());
    if guard.len() > 256 {
        guard.retain(|_, lock| Arc::strong_count(lock) > 1);
    }
    guard
        .entry(path.to_path_buf())
        .or_insert_with(|| Arc::new(tokio::sync::Mutex::new(())))
        .clone()
}

/// Strict load from an explicit path (the blocking-thread half of
/// `mutate`).
fn load_strict_path(path: &Path) -> Result<Value, ()> {
    let text = match std::fs::read_to_string(path) {
        Ok(text) => text,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(json!({})),
        Err(_) => return Err(()),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(value) if value.is_object() => Ok(value),
        _ => Err(()),
    }
}

/// Atomic save to an explicit path (the blocking-thread half of
/// `mutate`/`save_async`).
fn save_path(path: &Path, value: &Value) -> Result<(), RpcError> {
    let text =
        serde_json::to_string(value).map_err(|_| RpcError::host_error("settings unavailable"))?;
    let dir = path
        .parent()
        .ok_or_else(|| RpcError::host_error("settings unavailable"))?;
    ensure_private_dir(dir)
        .and_then(|()| atomic_write(path, text.as_bytes(), 0o600))
        .map_err(|_| {
            eprintln!("rpc: settings save failed");
            RpcError::host_error("settings unavailable")
        })
}

/// Serialised read-modify-write for one section: takes the section lock,
/// loads the current document, hands it to `f`, and saves it back — all
/// while holding the lock, so concurrent updates cannot lose each other's
/// writes (the `load` -> mutate -> `save` sequence is not atomic on its
/// own). If `f` returns an error the file is left untouched. Returns the
/// saved document.
///
/// The load is strict ([`load_strict`]): a section file that exists but
/// is corrupt, unreadable, or not an object fails the mutation instead
/// of being treated as `{}` and overwritten, which would silently
/// destroy whatever the damaged file still held. The original bytes are
/// preserved for manual recovery; only a missing file starts empty.
pub async fn mutate<F>(ctx: &Ctx, section: &str, f: F) -> Result<Value, RpcError>
where
    F: FnOnce(&mut Value) -> Result<(), RpcError>,
{
    let path = section_path(ctx, section);
    let lock = section_lock(&path);
    let _guard = lock.lock().await;
    // The file IO (read, fsync'd atomic write) runs on blocking
    // threads; only the caller's pure mutation runs here. The section
    // lock is held across both, so the RMW stays serialised.
    let mut doc = {
        let path = path.clone();
        tokio::task::spawn_blocking(move || load_strict_path(&path))
            .await
            .map_err(|_| RpcError::host_error("settings unavailable"))?
            .map_err(|()| {
                eprintln!("rpc: settings section corrupt; refusing to overwrite");
                RpcError::host_error("settings unavailable")
            })?
    };
    f(&mut doc)?;
    {
        let doc = doc.clone();
        tokio::task::spawn_blocking(move || save_path(&path, &doc))
            .await
            .map_err(|_| RpcError::host_error("settings unavailable"))??;
    }
    Ok(doc)
}

/// [`save`] under the section lock with the IO on a blocking thread,
/// for async callers: a plain `save` racing a `mutate` on the same
/// section could otherwise lose the mutate's update (or vice versa).
pub async fn save_async(ctx: &Ctx, section: &str, value: &Value) -> Result<(), RpcError> {
    let path = section_path(ctx, section);
    let lock = section_lock(&path);
    let _guard = lock.lock().await;
    let value = value.clone();
    tokio::task::spawn_blocking(move || save_path(&path, &value))
        .await
        .map_err(|_| RpcError::host_error("settings unavailable"))?
}

/// [`remove`] under the section lock with the IO on a blocking
/// thread, for async callers (see `save_async`).
pub async fn remove_async(ctx: &Ctx, section: &str) -> Result<(), RpcError> {
    let path = section_path(ctx, section);
    let lock = section_lock(&path);
    let _guard = lock.lock().await;
    tokio::task::spawn_blocking(move || match std::fs::remove_file(&path) {
        Ok(()) => Ok(()),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(_) => {
            eprintln!("rpc: settings remove failed");
            Err(RpcError::host_error("settings unavailable"))
        }
    })
    .await
    .map_err(|_| RpcError::host_error("settings unavailable"))?
}

/// Atomic save: ensure the 0700 `<userData>/settings` directory, then
/// [`atomic_write`] the document over the target at mode 0600. This is a
/// full-document replace supplied by the caller; read-modify-write
/// callers must go through [`mutate`] so a corrupt section is never
/// silently discarded, and async callers should prefer [`save_async`]
/// (section lock + blocking IO) over this synchronous form.
pub fn save(ctx: &Ctx, section: &str, value: &Value) -> Result<(), RpcError> {
    save_path(&section_path(ctx, section), value)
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

    #[tokio::test]
    async fn mutate_refuses_to_overwrite_a_corrupt_section() {
        let dir = scratch("settings-mutate-corrupt");
        let ctx = ctx_for(&dir);
        save(&ctx, "mutate-corrupt", &json!({"keep": true}))
            .map_err(|e| e.code)
            .unwrap();
        let path = section_path(&ctx, "mutate-corrupt");
        // Corrupt and non-object sections both fail loud, byte for byte
        // preserved, instead of loading as `{}` and being overwritten.
        for damaged in [b"{ not json".as_slice(), b"[1, 2]".as_slice(), b""] {
            std::fs::write(&path, damaged).unwrap();
            let result = mutate(&ctx, "mutate-corrupt", |doc| {
                doc.as_object_mut()
                    .expect("settings doc is an object")
                    .insert("keep".to_string(), json!(false));
                Ok(())
            })
            .await;
            assert!(result.is_err(), "mutate over a corrupt section must fail");
            assert_eq!(std::fs::read(&path).unwrap(), damaged);
        }
        // Removing the damaged file is the recovery path: a missing
        // section starts empty again.
        std::fs::remove_file(&path).unwrap();
        let doc = mutate(&ctx, "mutate-corrupt", |doc| {
            doc.as_object_mut()
                .expect("settings doc is an object")
                .insert("keep".to_string(), json!(true));
            Ok(())
        })
        .await
        .map_err(|e| e.code)
        .unwrap();
        assert_eq!(doc, json!({"keep": true}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn save_pins_settings_dir_private_and_leaves_no_temp() {
        let dir = scratch("settings-private-dir");
        let ctx = ctx_for(&dir);
        save(&ctx, "private", &json!({"keep": true}))
            .map_err(|e| e.code)
            .unwrap();
        let settings_dir = dir.join("settings");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&settings_dir)
                .unwrap()
                .permissions()
                .mode();
            assert_eq!(mode & 0o777, 0o700, "settings dir must be owner-only");
        }
        let leftovers: Vec<String> = std::fs::read_dir(&settings_dir)
            .unwrap()
            .flatten()
            .map(|entry| entry.file_name().to_string_lossy().into_owned())
            .filter(|name| name.ends_with(".tmp"))
            .collect();
        assert!(
            leftovers.is_empty(),
            "temp files left behind: {leftovers:?}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[test]
    fn atomic_write_never_follows_a_planted_temp_symlink() {
        let dir = scratch("settings-atomic-symlink");
        let target = dir.join("state.json");
        let victim = dir.join("victim.txt");
        std::fs::write(&victim, b"original").unwrap();
        // The old predictable temp name, pre-planted as a symlink: the
        // write must land in the target, never through the link.
        std::os::unix::fs::symlink(&victim, dir.join("state.json.tmp")).unwrap();
        atomic_write(&target, b"{\"keep\":true}", 0o600).unwrap();
        assert_eq!(std::fs::read(&target).unwrap(), b"{\"keep\":true}");
        assert_eq!(std::fs::read(&victim).unwrap(), b"original");
        // A symlink at the target itself is replaced, not followed.
        let linked = dir.join("linked.json");
        std::os::unix::fs::symlink(&victim, &linked).unwrap();
        atomic_write(&linked, b"{}", 0o600).unwrap();
        assert!(!linked.symlink_metadata().unwrap().file_type().is_symlink());
        assert_eq!(std::fs::read(&victim).unwrap(), b"original");
        // A symlinked state directory is refused outright.
        let real = dir.join("real-settings");
        std::fs::create_dir_all(&real).unwrap();
        let link_dir = dir.join("settings-link");
        std::os::unix::fs::symlink(&real, &link_dir).unwrap();
        assert!(ensure_private_dir(&link_dir).is_err());
        let _ = std::fs::remove_dir_all(&dir);
    }
}
