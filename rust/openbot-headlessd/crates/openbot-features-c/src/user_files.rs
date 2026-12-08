//! `storage-user-files-v1` (`POST|GET /v1/storage/user-files`).
//!
//! Codec (`packages/contracts/src/team-protocol/storage-user-files-v1.ts`):
//! empty request -> `{freeBytes, totalBytes, userBytes}`, each
//! `nullable(count)`. The codec has no per-file list and no pagination, so
//! the wire shape is exactly those three aggregates.
//!
//! `userBytes` is the real byte count of the user attachment store:
//! regular files under `<userData>/attachment-drafts/<id>/` (the same drafts
//! `storage::list_files` reports). The scan is internal and capped at
//! `MAX_USER_FILES` entries to bound memory, but the sum keeps accounting
//! every draft so a store past the cap still reports its true size.
//!
//! Roots: only `<userData>/attachment-drafts` is enumerated. Draft ids must
//! pass `storage::is_identifier` (no separators, no dots) and neither draft
//! dirs nor their contents are followed through symlinks, so a file outside
//! the allowed root can never contribute bytes. The recursive scan and the
//! `df` probe run on `spawn_blocking`, never on the async runtime (the same
//! rule `storage::usage` follows).

use openbot_core::*;
use serde_json::{json, Value};
use std::path::{Path, PathBuf};

use std::fs;

use openbot_core::storage;

/// Entry cap for the internal listing (same bound as `storage::MAX_FILES`).
/// It only caps how many rows are materialised; the byte sum is over every
/// draft found.
const MAX_USER_FILES: usize = 2_000;

/// Recursive byte sum of one draft dir. Symlinks are skipped, never
/// followed; unreadable entries contribute nothing.
fn draft_bytes(root: &Path) -> u64 {
    let mut total = 0u64;
    let mut stack = vec![root.to_path_buf()];
    while let Some(dir) = stack.pop() {
        let Ok(entries) = fs::read_dir(&dir) else {
            continue;
        };
        for entry in entries.flatten() {
            let Ok(md) = fs::symlink_metadata(entry.path()) else {
                continue;
            };
            let ft = md.file_type();
            if ft.is_symlink() {
                continue;
            }
            if ft.is_dir() {
                stack.push(entry.path());
            } else if ft.is_file() {
                total = total.saturating_add(md.len());
            }
        }
    }
    total
}

/// Lists the real user files (one row per draft dir) up to `max` rows and
/// returns the total bytes of every draft found. Only identifier-validated
/// child dirs of `<base>/attachment-drafts` are considered, so traversal and
/// symlinked escapes are rejected before any read.
fn scan_user_files(base: &Path, max: usize) -> (Vec<(String, u64)>, u64) {
    let drafts = base.join("attachment-drafts");
    let mut rows: Vec<(String, PathBuf)> = Vec::new();
    let Ok(entries) = fs::read_dir(&drafts) else {
        return (Vec::new(), 0);
    };
    for entry in entries.flatten() {
        let Ok(ft) = entry.file_type() else {
            continue;
        };
        if !ft.is_dir() {
            continue;
        }
        let id = entry.file_name().to_string_lossy().into_owned();
        if !storage::is_identifier(&id) {
            continue;
        }
        rows.push((id, entry.path()));
    }
    rows.sort_by(|a, b| a.0.cmp(&b.0));

    let mut files: Vec<(String, u64)> = Vec::new();
    let mut total = 0u64;
    for (id, dir) in rows {
        let bytes = draft_bytes(&dir);
        total = total.saturating_add(bytes);
        if files.len() < max && bytes > 0 {
            files.push((id, bytes));
        }
    }
    (files, total)
}

/// `POST|GET /v1/storage/user-files`: filesystem free/total (nullable, same
/// probe as `storage-disk-v1`) plus the real bytes held by the user's
/// attachment drafts. A failed scan reports `userBytes: null`, never a 500.
pub async fn user_files(ctx: &Ctx) -> Value {
    let base = storage::base_dir(&ctx.user_data);
    let scan = tokio::task::spawn_blocking(move || scan_user_files(&base, MAX_USER_FILES)).await;
    let user_bytes = match scan {
        Ok((_files, total)) => Some(total),
        Err(_) => None,
    };
    let disk = storage::disk(ctx).await;
    json!({
        "freeBytes": disk.get("freeBytes").cloned().unwrap_or(Value::Null),
        "totalBytes": disk.get("totalBytes").cloned().unwrap_or(Value::Null),
        "userBytes": user_bytes,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use openbot_core::files::Store;
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let dir = std::env::temp_dir().join(format!("{prefix}-{}-{nanos}", std::process::id()));
        fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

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

    fn write(path: &Path, bytes: usize) {
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent).expect("parent dir");
        }
        fs::write(path, vec![b'x'; bytes]).expect("write file");
    }

    /// Test 1 — two real drafts are listed as two items and summed; the
    /// route answers exactly the codec fields with `userBytes` = 10 + 5.
    #[tokio::test]
    async fn lists_two_drafts_and_sums_their_bytes() {
        let dir = scratch("user-files-two");
        write(&dir.join("attachment-drafts/att1/note.txt"), 10);
        write(&dir.join("attachment-drafts/att2/report.pdf"), 5);
        // Host metadata and unrelated files are not user drafts.
        write(&dir.join("attachment-drafts/att1.json"), 3);
        write(&dir.join("logs/app.log"), 7);

        let (files, total) = scan_user_files(&dir, MAX_USER_FILES);
        assert_eq!(files.len(), 2, "one row per draft");
        assert_eq!(total, 15);

        let ctx = ctx_for(&dir);
        let body = user_files(&ctx).await;
        let mut keys: Vec<&str> = body
            .as_object()
            .expect("object")
            .keys()
            .map(String::as_str)
            .collect();
        keys.sort_unstable();
        assert_eq!(keys, ["freeBytes", "totalBytes", "userBytes"], "{body}");
        assert_eq!(body["userBytes"], 15);
        assert!(body["freeBytes"].as_u64().is_some_and(|n| n > 0), "{body}");
        assert!(body["totalBytes"].as_u64().is_some_and(|n| n > 0), "{body}");
        let _ = fs::remove_dir_all(&dir);
    }

    /// Test 2 — the internal cap bounds the listing but not the sum.
    #[tokio::test]
    async fn limit_bounds_rows_but_not_the_total() {
        let dir = scratch("user-files-limit");
        write(&dir.join("attachment-drafts/att1/a.txt"), 4);
        write(&dir.join("attachment-drafts/att2/b.txt"), 6);

        let (files, total) = scan_user_files(&dir, 1);
        assert_eq!(files.len(), 1, "cap respected");
        assert_eq!(total, 10, "sum covers every draft");
        let _ = fs::remove_dir_all(&dir);
    }

    /// Test 3 — an empty store (and a missing drafts dir) is [] and zero
    /// bytes, never an error.
    #[tokio::test]
    async fn empty_store_is_empty() {
        let dir = scratch("user-files-empty");
        let (files, total) = scan_user_files(&dir, MAX_USER_FILES);
        assert!(files.is_empty());
        assert_eq!(total, 0);

        let ctx = ctx_for(&dir);
        let body = user_files(&ctx).await;
        assert_eq!(body["userBytes"], 0, "{body}");
        let _ = fs::remove_dir_all(&dir);
    }

    /// Test 4 — a symlinked draft dir and a symlinked file inside a draft
    /// never contribute: only paths inside `attachment-drafts` count.
    #[test]
    fn symlinks_outside_the_root_never_count() {
        let dir = scratch("user-files-symlink");
        write(&dir.join("outside/secret.txt"), 9);
        fs::create_dir_all(dir.join("attachment-drafts")).expect("drafts dir");
        std::os::unix::fs::symlink(dir.join("outside"), dir.join("attachment-drafts/att-out"))
            .expect("symlink dir");
        write(&dir.join("attachment-drafts/att-in/real.txt"), 2);
        std::os::unix::fs::symlink(
            dir.join("outside/secret.txt"),
            dir.join("attachment-drafts/att-in/link.txt"),
        )
        .expect("symlink file");

        let (files, total) = scan_user_files(&dir, MAX_USER_FILES);
        assert_eq!(files.len(), 1, "only the real draft is listed");
        assert_eq!(total, 2, "symlinked escapes contribute nothing");
        let _ = fs::remove_dir_all(&dir);
    }
}
