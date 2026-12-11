//! File transfers over the `files` data channel, plus attachment drafts.
//!
//! Wire contract (`docs/rust-remote-protocol.md` §3.5): control frames are
//! JSON text; chunks are raw binary reassembled by `signal.rs` before they
//! reach this module:
//!
//! ```text
//! u8      version = 2
//! u8      transferId byte length
//! ...     transferId (UTF-8)
//! u64 BE  byte offset within the file
//! ...     payload bytes (non-empty)
//! ```
//!
//! Uploads are staged under `<userData>/file-transfers`, verified by size and
//! sha256 on `file-complete`, and either consumed by an `http.request` that
//! carries `bodyTransferId` (attachment drafts) or dropped by the 60 s idle
//! sweep. Downloads are served from `<userData>/attachment-drafts/<id>/`.
//!
//! Limits mirror the contracts package: 100 MiB per file, 250 MiB per
//! transfer set, 60 KiB per chunk, 255 bytes for name and mime type.

use std::collections::HashMap;
use std::fs;
use std::io::{Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};
use std::sync::{Mutex, MutexGuard};
use std::time::{Duration, Instant};

use serde_json::{json, Value};
use sha2::{Digest, Sha256};

use crate::rpc_shared::new_uuid;

pub const MAX_FILE_BYTES: u64 = 100 * 1024 * 1024;
pub const MAX_SET_BYTES: u64 = 250 * 1024 * 1024;
pub const DOWNLOAD_CHUNK_BYTES: usize = 60 * 1024;
const MAX_NAME: usize = 255;
const MAX_MIME: usize = 255;
const ACK_EVERY_BYTES: u64 = 1024 * 1024;
const UPLOAD_IDLE: Duration = Duration::from_secs(60);
/// Grace period before a consumed staging file is swept.  Between
/// `take_staged` and the request actually reading/saving the file
/// there is an unbounded window (queueing, a slow save); deleting
/// on the next sweep in that window loses the attachment.  An hour
/// is far past any single request and still bounds staging growth
/// from consumed-but-never-saved uploads.
const CONSUMED_GRACE: Duration = Duration::from_secs(60 * 60);
const MAX_UPLOADS: usize = 64;

/// A protocol-level failure that becomes a `file-cancel` control frame.
#[derive(Debug)]
pub struct Fault {
    pub code: &'static str,
    pub message: String,
}

impl Fault {
    fn new(code: &'static str, message: impl Into<String>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }

    fn cancel(&self) -> Value {
        json!({
            "version": 2,
            "type": "file-cancel",
            "reason": self.code,
            "message": self.message,
        })
    }
}

#[derive(Debug, Clone)]
struct Upload {
    name: String,
    mime: String,
    size: u64,
    sha256: String,
    path: PathBuf,
    received: u64,
    acked: u64,
    completed: bool,
    /// When `take_staged` handed the file to a request; `None` until
    /// then.  The sweeper only deletes consumed files older than
    /// [`CONSUMED_GRACE`].
    consumed_at: Option<Instant>,
    updated: Instant,
}

/// A staged file ready to be used as an HTTP body or an attachment.
#[derive(Debug, Clone)]
pub struct Staged {
    pub path: PathBuf,
    pub name: String,
    pub mime: String,
    pub size: u64,
}

pub struct Store {
    staging: PathBuf,
    drafts: PathBuf,
    uploads: Mutex<HashMap<String, Upload>>,
}

impl Store {
    pub fn new(base: &Path) -> Self {
        let staging = base.join("file-transfers");
        let drafts = base.join("attachment-drafts");
        let _ = fs::create_dir_all(&staging);
        let _ = fs::create_dir_all(&drafts);
        Self {
            staging,
            drafts,
            uploads: Mutex::new(HashMap::new()),
        }
    }

    fn guard(&self) -> MutexGuard<'_, HashMap<String, Upload>> {
        self.uploads.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Handles one `files`-channel control frame. Returns the replies to send
    /// back (acks, cancels); a `file-open` that fails answers with a cancel.
    pub fn control(&self, value: &Value) -> Vec<Value> {
        let frame_type = value.get("type").and_then(Value::as_str).unwrap_or("");
        let transfer_id = value
            .get("transferId")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        match frame_type {
            "file-open" => match self.open(value) {
                Ok(ack) => vec![ack],
                Err(fault) => vec![fault.cancel()],
            },
            "file-ack" => {
                // Download side: the client confirms what it received. Nothing
                // to do — downloads are pushed in order and never resumed here.
                Vec::new()
            }
            "file-complete" => match self.complete(&transfer_id) {
                Ok(()) => Vec::new(),
                Err(fault) => vec![fault.cancel()],
            },
            "file-cancel" => {
                self.drop_upload(&transfer_id, true);
                Vec::new()
            }
            _ => Vec::new(),
        }
    }

    fn open(&self, value: &Value) -> Result<Value, Fault> {
        let transfer_id = value
            .get("transferId")
            .and_then(Value::as_str)
            .filter(|id| is_identifier(id))
            .ok_or_else(|| Fault::new("invalid_transfer", "invalid transferId"))?
            .to_string();
        let name = value
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or("file")
            .to_string();
        if name.is_empty() || name.len() > MAX_NAME {
            return Err(Fault::new("invalid_name", "invalid file name"));
        }
        let mime = value
            .get("mimeType")
            .and_then(Value::as_str)
            .unwrap_or("application/octet-stream")
            .to_string();
        if mime.len() > MAX_MIME {
            return Err(Fault::new("invalid_mime", "invalid mime type"));
        }
        let size = value
            .get("size")
            .and_then(Value::as_u64)
            .ok_or_else(|| Fault::new("invalid_size", "invalid file size"))?;
        if size == 0 {
            return Err(Fault::new("invalid_size", "empty file"));
        }
        if size > MAX_FILE_BYTES {
            return Err(Fault::new(
                "file_too_large",
                "file is over the 100 MiB limit",
            ));
        }
        let sha256 = value
            .get("sha256")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        if !sha256.is_empty() && !is_sha256(&sha256) {
            return Err(Fault::new("invalid_hash", "invalid sha256"));
        }

        self.sweep();
        let mut uploads = self.guard();
        if uploads.len() >= MAX_UPLOADS {
            return Err(Fault::new(
                "too_many_transfers",
                "too many concurrent uploads",
            ));
        }
        let total: u64 = uploads
            .values()
            .filter(|upload| !upload.completed)
            .map(|upload| upload.size)
            .sum();
        if total.saturating_add(size) > MAX_SET_BYTES {
            return Err(Fault::new(
                "transfer_set_too_large",
                "transfer set over 250 MiB",
            ));
        }

        let path = self.staging.join(format!("{transfer_id}.part"));
        if let Err(e) = fs::File::create(&path) {
            eprintln!("files: staging create failed: {e}");
            return Err(Fault::new("host_error", "cannot stage the upload"));
        }
        uploads.insert(
            transfer_id.clone(),
            Upload {
                name,
                mime,
                size,
                sha256,
                path,
                received: 0,
                acked: 0,
                completed: false,
                consumed_at: None,
                updated: Instant::now(),
            },
        );
        Ok(json!({
            "version": 2,
            "type": "file-ack",
            "transferId": transfer_id,
            "receivedThrough": 0,
        }))
    }

    /// Handles one binary chunk frame. Returns an ack when a megabyte boundary
    /// was crossed, or a cancel when the frame is invalid.
    pub fn chunk(&self, data: &[u8]) -> Vec<Value> {
        match self.write_chunk(data) {
            Ok(Some(ack)) => vec![ack],
            Ok(None) => Vec::new(),
            Err(fault) => vec![fault.cancel()],
        }
    }

    fn write_chunk(&self, data: &[u8]) -> Result<Option<Value>, Fault> {
        if data.len() < 12 || data[0] != 2 {
            return Err(Fault::new("invalid_chunk", "malformed file chunk"));
        }
        let id_len = data[1] as usize;
        let payload_at = 10 + id_len;
        if id_len == 0 || payload_at >= data.len() {
            return Err(Fault::new("invalid_chunk", "malformed file chunk"));
        }
        let transfer_id = std::str::from_utf8(&data[2..2 + id_len])
            .map_err(|_| Fault::new("invalid_chunk", "transferId is not UTF-8"))?
            .to_string();
        if !is_identifier(&transfer_id) {
            return Err(Fault::new("invalid_chunk", "invalid transferId"));
        }
        let offset = u64::from_be_bytes(
            data[2 + id_len..10 + id_len]
                .try_into()
                .map_err(|_| Fault::new("invalid_chunk", "malformed offset"))?,
        );
        let payload = &data[payload_at..];

        self.sweep();
        let mut uploads = self.guard();
        let Some(upload) = uploads.get_mut(&transfer_id) else {
            return Err(Fault::new("unknown_transfer", "unknown transfer"));
        };
        if upload.completed {
            return Ok(None);
        }
        if offset > upload.received {
            return Err(Fault::new("offset_gap", "chunk past the received offset"));
        }
        if offset.saturating_add(payload.len() as u64) > upload.size {
            return Err(Fault::new(
                "file_too_large",
                "chunk exceeds the declared size",
            ));
        }
        let written = (|| -> std::io::Result<()> {
            let mut file = fs::OpenOptions::new().write(true).open(&upload.path)?;
            file.seek(SeekFrom::Start(offset))?;
            file.write_all(payload)
        })();
        if written.is_err() {
            return Err(Fault::new("host_error", "cannot write the upload"));
        }
        upload.received = upload.received.max(offset + payload.len() as u64);
        upload.updated = Instant::now();
        if upload.received / ACK_EVERY_BYTES > upload.acked / ACK_EVERY_BYTES {
            upload.acked = upload.received;
            return Ok(Some(json!({
                "version": 2,
                "type": "file-ack",
                "transferId": transfer_id,
                "receivedThrough": upload.received,
            })));
        }
        Ok(None)
    }

    fn complete(&self, transfer_id: &str) -> Result<(), Fault> {
        if !is_identifier(transfer_id) {
            return Err(Fault::new("invalid_transfer", "invalid transferId"));
        }
        let (path, size, sha256) = {
            let mut uploads = self.guard();
            let Some(upload) = uploads.get_mut(transfer_id) else {
                return Err(Fault::new("unknown_transfer", "unknown transfer"));
            };
            if upload.received != upload.size {
                return Err(Fault::new(
                    "incomplete",
                    "upload did not reach the declared size",
                ));
            }
            upload.completed = true;
            upload.updated = Instant::now();
            (upload.path.clone(), upload.size, upload.sha256.clone())
        };
        let actual =
            sha256_file(&path).map_err(|_| Fault::new("host_error", "cannot hash the upload"))?;
        if !sha256.is_empty() && !actual.eq_ignore_ascii_case(&sha256) {
            self.drop_upload(transfer_id, true);
            return Err(Fault::new("hash_mismatch", "sha256 mismatch"));
        }
        if size == 0 {
            self.drop_upload(transfer_id, true);
            return Err(Fault::new("invalid_size", "empty upload"));
        }
        Ok(())
    }

    /// Staged file for `bodyTransferId`; marks it consumed (single
    /// take).  The file itself stays on disk for [`CONSUMED_GRACE`]
    /// so the sweeper cannot delete it between this call and the
    /// request reading/saving it.
    pub fn take_staged(&self, transfer_id: &str) -> Option<Staged> {
        let mut uploads = self.guard();
        let upload = uploads.get_mut(transfer_id)?;
        if !upload.completed || upload.consumed_at.is_some() {
            return None;
        }
        upload.consumed_at = Some(Instant::now());
        Some(Staged {
            path: upload.path.clone(),
            name: upload.name.clone(),
            mime: upload.mime.clone(),
            size: upload.size,
        })
    }

    /// Peeks at a staged upload without consuming it (tests and diagnostics).
    #[cfg(test)]
    pub fn staged(&self, transfer_id: &str) -> Option<Staged> {
        let uploads = self.guard();
        let upload = uploads.get(transfer_id)?;
        if !upload.completed {
            return None;
        }
        Some(Staged {
            path: upload.path.clone(),
            name: upload.name.clone(),
            mime: upload.mime.clone(),
            size: upload.size,
        })
    }

    fn drop_upload(&self, transfer_id: &str, delete_file: bool) {
        let upload = self.guard().remove(transfer_id);
        if let Some(upload) = upload {
            if delete_file {
                let _ = fs::remove_file(&upload.path);
            }
        }
    }

    /// Expires incomplete uploads and deletes consumed staging files
    /// past their grace period.  A freshly consumed file is never
    /// swept: its request may not have read/saved it yet.
    fn sweep(&self) {
        let now = Instant::now();
        let mut guard = self.guard();
        let stale: Vec<String> = guard
            .iter()
            .filter(|(_, upload)| {
                (!upload.completed && now.duration_since(upload.updated) > UPLOAD_IDLE)
                    || upload
                        .consumed_at
                        .is_some_and(|at| now.duration_since(at) > CONSUMED_GRACE)
            })
            .map(|(id, _)| id.clone())
            .collect();
        for id in stale {
            if let Some(upload) = guard.remove(&id) {
                let _ = fs::remove_file(&upload.path);
            }
        }
    }

    /// Moves a staged upload into the attachment store and returns the
    /// `AttachmentSummary` the app expects (`POST /v1/attachments`).
    pub fn save_attachment(
        &self,
        staged: &Staged,
        name: Option<&str>,
        mime: Option<&str>,
    ) -> Result<Value, Fault> {
        let name = sanitize_name(name.unwrap_or(&staged.name));
        if name.is_empty() || name.len() > MAX_NAME {
            return Err(Fault::new("invalid_name", "invalid file name"));
        }
        let mime = mime
            .filter(|m| !m.is_empty() && m.len() <= MAX_MIME)
            .unwrap_or(&staged.mime)
            .to_string();
        let id = new_uuid();
        let dir = self.drafts.join(&id);
        fs::create_dir_all(&dir)
            .map_err(|_| Fault::new("host_error", "cannot store the attachment"))?;
        let path = dir.join(&name);
        fs::rename(&staged.path, &path)
            .or_else(|_| fs::copy(&staged.path, &path).and_then(|_| fs::remove_file(&staged.path)))
            .map_err(|_| Fault::new("host_error", "cannot store the attachment"))?;
        let sha256 = sha256_file(&path).unwrap_or_default();
        let summary = attachment_json(&id, &name, staged.size, &mime);
        let metadata = json!({
            "id": id,
            "name": name,
            "size": staged.size,
            "kind": summary["kind"],
            "mimeType": mime,
            "previewKind": summary["previewKind"],
            "previewUrl": summary["previewUrl"],
            "path": path.to_string_lossy(),
            "sha256": sha256,
            "createdAt": now_rfc3339_millis(),
        });
        let meta_path = self.drafts.join(format!("{id}.json"));
        if let Err(e) = fs::write(&meta_path, metadata.to_string()) {
            eprintln!("files: attachment metadata write failed: {e}");
        }
        Ok(summary)
    }

    /// Attachment for a download (`GET /v1/attachments/{id}`).
    pub fn attachment(&self, id: &str) -> Option<Staged> {
        if !is_identifier(id) {
            return None;
        }
        let meta_path = self.drafts.join(format!("{id}.json"));
        let text = fs::read_to_string(&meta_path).ok()?;
        let meta: Value = serde_json::from_str(&text).ok()?;
        let claimed = PathBuf::from(meta.get("path")?.as_str()?);
        // The metadata file is not trusted: a planted `path` (or a symlink
        // inside the draft dir) must not turn a download into an arbitrary
        // file read. Canonicalise everything and require the real file to
        // live inside `<drafts>/<id>/`, the same containment rule
        // `storage::is_deletable_attachment` applies before deleting. Any
        // escape or canonicalisation failure is "not found", never served.
        let real_drafts = fs::canonicalize(&self.drafts).ok()?;
        let real_dir = fs::canonicalize(self.drafts.join(id)).ok()?;
        if real_dir.parent() != Some(real_drafts.as_path())
            || real_dir.file_name().is_none_or(|name| name != id)
        {
            return None;
        }
        let path = fs::canonicalize(&claimed).ok()?;
        if !path.is_file() || path == real_dir || !path.starts_with(&real_dir) {
            return None;
        }
        Some(Staged {
            name: meta.get("name")?.as_str()?.to_string(),
            mime: meta
                .get("mimeType")
                .and_then(Value::as_str)
                .unwrap_or("application/octet-stream")
                .to_string(),
            size: meta.get("size").and_then(Value::as_u64).unwrap_or(0),
            path,
        })
    }

    pub fn summary(&self, id: &str) -> Option<Value> {
        let text = fs::read_to_string(self.drafts.join(format!("{id}.json"))).ok()?;
        let meta: Value = serde_json::from_str(&text).ok()?;
        Some(attachment_json(
            meta.get("id")?.as_str()?,
            meta.get("name")?.as_str()?,
            meta.get("size")?.as_u64()?,
            meta.get("mimeType").and_then(Value::as_str).unwrap_or(""),
        ))
    }

    pub fn delete_attachment(&self, id: &str) -> bool {
        if !is_identifier(id) {
            return false;
        }
        let dir = self.drafts.join(id);
        let meta = self.drafts.join(format!("{id}.json"));
        let removed_dir = fs::remove_dir_all(&dir).is_ok();
        let removed_meta = fs::remove_file(&meta).is_ok();
        removed_dir || removed_meta
    }

    /// Chunk a file for a download: `file-open`, the binary chunks, then
    /// `file-complete` — in that order on the wire.
    ///
    /// The file is read fully, in one pass, before any frame is built: the
    /// advertised sha256 is the hash of exactly the bytes in the chunks.
    /// An open/read failure, or a byte count that does not match the
    /// declared size, yields `file-cancel` frames and no chunks — never a
    /// `file-complete` over a truncated or unverified download. Callers
    /// always send the first and third frames, so a failure repeats the
    /// cancel in both slots rather than opening a transfer that cannot
    /// finish.
    pub fn download_frames(
        staged: &Staged,
        transfer_id: &str,
        request_id: Option<&str>,
    ) -> (Value, Vec<Vec<u8>>, Value) {
        let cancel = |reason: &str, message: &str| {
            json!({
                "version": 2,
                "type": "file-cancel",
                "transferId": transfer_id,
                "reason": reason,
                "message": message,
            })
        };
        let read = (|| -> std::io::Result<(Vec<Vec<u8>>, u64, String)> {
            let mut file = fs::File::open(&staged.path)?;
            let mut hasher = Sha256::new();
            let mut chunks = Vec::new();
            let mut buf = vec![0u8; DOWNLOAD_CHUNK_BYTES];
            let mut offset: u64 = 0;
            loop {
                let n = file.read(&mut buf)?;
                if n == 0 {
                    break;
                }
                hasher.update(&buf[..n]);
                chunks.push(encode_chunk(transfer_id, offset, &buf[..n]));
                offset += n as u64;
            }
            Ok((chunks, offset, format!("{:x}", hasher.finalize())))
        })();
        let (chunks, size, sha256) = match read {
            Ok(done) => done,
            Err(e) => {
                eprintln!("files: download read failed: {e}");
                let frame = cancel("host_error", "cannot read the file");
                return (frame.clone(), Vec::new(), frame);
            }
        };
        if size != staged.size {
            eprintln!(
                "files: download size mismatch: declared {} read {size}",
                staged.size
            );
            let frame = cancel("size_mismatch", "file size does not match its metadata");
            return (frame.clone(), Vec::new(), frame);
        }
        let open = json!({
            "version": 2,
            "type": "file-open",
            "transferId": transfer_id,
            "name": staged.name,
            "size": staged.size,
            "mimeType": staged.mime,
            "sha256": sha256,
            "requestId": request_id,
        });
        let complete = json!({
            "version": 2,
            "type": "file-complete",
            "transferId": transfer_id,
        });
        (open, chunks, complete)
    }
}

fn encode_chunk(transfer_id: &str, offset: u64, bytes: &[u8]) -> Vec<u8> {
    let id = transfer_id.as_bytes();
    let mut out = Vec::with_capacity(10 + id.len() + bytes.len());
    out.push(2u8);
    out.push(id.len() as u8);
    out.extend_from_slice(id);
    out.extend_from_slice(&offset.to_be_bytes());
    out.extend_from_slice(bytes);
    out
}

/// `AttachmentSummary` for a stored file. `kind`/`previewKind` follow the
/// contracts package: raster images preview as `image`, PDFs as `pdf`,
/// text-ish files as `text`, everything else as `none`.
pub fn attachment_json(id: &str, name: &str, size: u64, mime: &str) -> Value {
    let extension = name
        .rsplit_once('.')
        .map(|(_, ext)| ext.to_ascii_lowercase())
        .unwrap_or_default();
    let image = mime.starts_with("image/")
        && matches!(
            extension.as_str(),
            "png" | "jpg" | "jpeg" | "gif" | "webp" | "avif"
        );
    let kind = if image { "image" } else { "file" };
    let preview = if image {
        "image"
    } else if extension == "pdf" {
        "pdf"
    } else if mime.starts_with("text/") || is_text_extension(&extension) {
        "text"
    } else {
        "none"
    };
    let preview_url = if preview == "none" {
        Value::Null
    } else {
        json!(format!("openbot-attachment://file/{id}"))
    };
    json!({
        "id": id,
        "name": name,
        "size": size,
        "kind": kind,
        "mimeType": mime,
        "previewKind": preview,
        "previewUrl": preview_url,
    })
}

fn is_text_extension(extension: &str) -> bool {
    matches!(
        extension,
        "txt"
            | "md"
            | "markdown"
            | "csv"
            | "json"
            | "jsonl"
            | "log"
            | "xml"
            | "yaml"
            | "yml"
            | "toml"
            | "ini"
            | "conf"
            | "sh"
            | "bash"
            | "zsh"
            | "fish"
            | "py"
            | "js"
            | "jsx"
            | "ts"
            | "tsx"
            | "mjs"
            | "mts"
            | "rs"
            | "go"
            | "c"
            | "h"
            | "cc"
            | "cpp"
            | "hpp"
            | "cs"
            | "css"
            | "html"
            | "htm"
            | "sql"
            | "vue"
            | "svelte"
            | "swift"
            | "kt"
            | "kts"
            | "java"
            | "rb"
            | "php"
            | "scala"
            | "tex"
            | "env"
            | "lock"
    )
}

/// Basename only, control characters and separators removed: an upload name
/// must never be able to escape the attachment directory.
fn sanitize_name(name: &str) -> String {
    let base = name.rsplit(['/', '\\']).next().unwrap_or(name);
    base.chars()
        .filter(|c| !c.is_control() && *c != '\0')
        .take(MAX_NAME)
        .collect::<String>()
        .trim()
        .to_string()
}

pub fn sha256_file(path: &Path) -> std::io::Result<String> {
    let mut file = fs::File::open(path)?;
    let mut hasher = Sha256::new();
    let mut buf = vec![0u8; 64 * 1024];
    loop {
        let read = file.read(&mut buf)?;
        if read == 0 {
            break;
        }
        hasher.update(&buf[..read]);
    }
    Ok(format!("{:x}", hasher.finalize()))
}

fn is_identifier(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b':' || b == b'-')
}

fn is_sha256(value: &str) -> bool {
    value.len() == 64 && value.bytes().all(|b| b.is_ascii_hexdigit())
}

fn now_rfc3339_millis() -> String {
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default();
    // Coarse date from the epoch (no chrono dependency): days since 1970.
    let secs = now.as_secs();
    let days = secs / 86_400;
    let seconds_of_day = secs % 86_400;
    let (year, month, day) = civil_from_days(days as i64);
    format!(
        "{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}.{:03}Z",
        seconds_of_day / 3600,
        (seconds_of_day % 3600) / 60,
        seconds_of_day % 60,
        now.subsec_millis()
    )
}

fn civil_from_days(days_since_epoch: i64) -> (i64, u32, u32) {
    let z = days_since_epoch + 719_468;
    let era = if z >= 0 { z } else { z - 146_096 } / 146_097;
    let doe = (z - era * 146_097) as u64;
    let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
    let y = yoe as i64 + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = (doy - (153 * mp + 2) / 5 + 1) as u32;
    let m = if mp < 10 { mp + 3 } else { mp - 9 } as u32;
    (if m <= 2 { y + 1 } else { y }, m, d)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn store() -> (Store, PathBuf) {
        let root = std::env::temp_dir().join(format!("files-{}", new_uuid()));
        fs::create_dir_all(&root).unwrap();
        (Store::new(&root), root)
    }

    fn open(store: &Store, id: &str, name: &str, bytes: &[u8]) {
        let sha = {
            let mut hasher = Sha256::new();
            hasher.update(bytes);
            format!("{:x}", hasher.finalize())
        };
        let replies = store.control(&json!({
            "version": 2,
            "type": "file-open",
            "transferId": id,
            "name": name,
            "size": bytes.len(),
            "mimeType": "text/plain",
            "sha256": sha,
        }));
        assert_eq!(replies.len(), 1);
        assert_eq!(replies[0]["type"], "file-ack");
    }

    fn chunk_frame(id: &str, offset: u64, bytes: &[u8]) -> Vec<u8> {
        encode_chunk(id, offset, bytes)
    }

    #[test]
    fn upload_completes_and_is_hash_verified() {
        let (store, root) = store();
        let payload = b"hello attachment";
        open(&store, "t1", "nota.txt", payload);
        assert!(store.chunk(&chunk_frame("t1", 0, payload)).is_empty());
        assert!(store
            .control(&json!({"type": "file-complete", "transferId": "t1"}))
            .is_empty());
        let staged = store.staged("t1").expect("staged");
        assert_eq!(staged.size, payload.len() as u64);
        assert_eq!(fs::read(&staged.path).unwrap(), payload);
        let summary = store.save_attachment(&staged, None, None).expect("save");
        assert_eq!(summary["kind"], "file");
        assert_eq!(summary["previewKind"], "text");
        assert_eq!(summary["name"], "nota.txt");
        assert!(store.delete_attachment(summary["id"].as_str().unwrap()));
        let _ = fs::remove_dir_all(root);
    }

    #[test]
    fn sweep_keeps_a_freshly_consumed_file_until_the_grace_expires() {
        let (store, root) = store();
        let payload = b"attachment in use";
        open(&store, "t-grace", "nota.txt", payload);
        assert!(store.chunk(&chunk_frame("t-grace", 0, payload)).is_empty());
        assert!(store
            .control(&json!({"type": "file-complete", "transferId": "t-grace"}))
            .is_empty());

        // The request takes the file but has not saved it yet; a sweep
        // triggered by unrelated upload traffic must not delete it
        // from under the request (the old sweep removed every consumed
        // file unconditionally).
        let staged = store.take_staged("t-grace").expect("take staged");
        assert!(store.take_staged("t-grace").is_none(), "single take");
        store.sweep();
        assert_eq!(fs::read(&staged.path).unwrap(), payload);
        let summary = store.save_attachment(&staged, None, None).expect("save");
        assert_eq!(summary["name"], "nota.txt");

        // Once the grace period has passed the consumed entry (and any
        // staging file left behind) is swept.
        let payload2 = b"never saved";
        open(&store, "t-old", "velho.txt", payload2);
        assert!(store.chunk(&chunk_frame("t-old", 0, payload2)).is_empty());
        assert!(store
            .control(&json!({"type": "file-complete", "transferId": "t-old"}))
            .is_empty());
        let staged2 = store.take_staged("t-old").expect("take staged 2");
        {
            let mut uploads = store.guard();
            let upload = uploads.get_mut("t-old").expect("upload entry");
            upload.consumed_at = Instant::now().checked_sub(CONSUMED_GRACE + UPLOAD_IDLE);
            assert!(upload.consumed_at.is_some());
        }
        store.sweep();
        assert!(!staged2.path.exists(), "consumed past grace is swept");
        assert!(store.staged("t-old").is_none());
        let _ = fs::remove_dir_all(root);
    }

    #[test]
    fn hash_mismatch_cancels_and_removes_the_file() {
        let (store, root) = store();
        let replies = store.control(&json!({
            "version": 2,
            "type": "file-open",
            "transferId": "t2",
            "name": "x.bin",
            "size": 4,
            "mimeType": "application/octet-stream",
            "sha256": "0".repeat(64),
        }));
        assert_eq!(replies[0]["type"], "file-ack");
        assert!(store.chunk(&chunk_frame("t2", 0, b"abcd")).is_empty());
        let cancel = store.control(&json!({"type": "file-complete", "transferId": "t2"}));
        assert_eq!(cancel[0]["type"], "file-cancel");
        assert_eq!(cancel[0]["reason"], "hash_mismatch");
        assert!(store.staged("t2").is_none());
        let _ = fs::remove_dir_all(root);
    }

    #[test]
    fn limits_and_malformed_chunks_are_rejected() {
        let (store, root) = store();
        // over 100 MiB
        let replies = store.control(&json!({
            "type": "file-open",
            "transferId": "big",
            "name": "big.iso",
            "size": MAX_FILE_BYTES + 1,
            "mimeType": "application/octet-stream",
        }));
        assert_eq!(replies[0]["reason"], "file_too_large");
        // empty
        let replies = store.control(&json!({
            "type": "file-open",
            "transferId": "empty",
            "name": "e.txt",
            "size": 0,
            "mimeType": "text/plain",
        }));
        assert_eq!(replies[0]["reason"], "invalid_size");
        // bad chunk magic/short
        open(&store, "t3", "a.txt", b"abcd");
        let cancel = store.chunk(b"xx");
        assert_eq!(cancel[0]["reason"], "invalid_chunk");
        // offset gap
        let cancel = store.chunk(&chunk_frame("t3", 3, b"x"));
        assert_eq!(cancel[0]["reason"], "offset_gap");
        // unknown transfer
        let cancel = store.chunk(&chunk_frame("nope", 0, b"x"));
        assert_eq!(cancel[0]["reason"], "unknown_transfer");
        let _ = fs::remove_dir_all(root);
    }

    #[test]
    fn retransmitted_chunks_overwrite_without_gaps() {
        let (store, root) = store();
        let payload = b"0123456789";
        open(&store, "t4", "n.txt", payload);
        assert!(store.chunk(&chunk_frame("t4", 0, b"01234")).is_empty());
        assert!(store.chunk(&chunk_frame("t4", 0, b"01234")).is_empty());
        assert!(store.chunk(&chunk_frame("t4", 5, b"56789")).is_empty());
        assert!(store
            .control(&json!({"type": "file-complete", "transferId": "t4"}))
            .is_empty());
        let staged = store.staged("t4").unwrap();
        assert_eq!(fs::read(&staged.path).unwrap(), payload);
        let _ = fs::remove_dir_all(root);
    }

    #[test]
    fn download_frames_carry_the_hash_and_ordered_chunks() {
        let (store, root) = store();
        let payload = vec![7u8; DOWNLOAD_CHUNK_BYTES + 100];
        open(&store, "t5", "d.bin", &payload);
        assert!(store.chunk(&chunk_frame("t5", 0, &payload)).is_empty());
        let _ = store.control(&json!({"type": "file-complete", "transferId": "t5"}));
        let staged = store.staged("t5").unwrap();
        let (open, chunks, complete) = Store::download_frames(&staged, "dl-1", Some("req-1"));
        assert_eq!(open["type"], "file-open");
        assert_eq!(open["size"], payload.len() as u64);
        assert_eq!(open["sha256"].as_str().unwrap().len(), 64);
        assert_eq!(complete["type"], "file-complete");
        assert_eq!(chunks.len(), 2);
        // decode the first chunk back
        let first = &chunks[0];
        assert_eq!(first[0], 2);
        let id_len = first[1] as usize;
        assert_eq!(&first[2..2 + id_len], b"dl-1");
        let offset = u64::from_be_bytes(first[2 + id_len..10 + id_len].try_into().unwrap());
        assert_eq!(offset, 0);
        assert_eq!(first.len(), 10 + id_len + DOWNLOAD_CHUNK_BYTES);
        let _ = fs::remove_dir_all(root);
    }

    #[test]
    fn planted_metadata_cannot_point_a_download_outside_the_draft_dir() {
        let (store, root) = store();
        let outside = root.join("outside.txt");
        fs::write(&outside, b"not an attachment").unwrap();
        // Metadata planted with a path outside `<drafts>/<id>/`, even though
        // the draft dir itself exists.
        let id = "planted-1";
        fs::create_dir_all(store.drafts.join(id)).unwrap();
        fs::write(
            store.drafts.join(format!("{id}.json")),
            json!({
                "id": id,
                "name": "outside.txt",
                "size": 17,
                "mimeType": "text/plain",
                "path": outside.to_string_lossy(),
            })
            .to_string(),
        )
        .unwrap();
        assert!(store.attachment(id).is_none());
        // A symlink inside the draft dir pointing out is refused too:
        // containment is checked on the canonical path.
        #[cfg(unix)]
        {
            let link = store.drafts.join(id).join("link.txt");
            std::os::unix::fs::symlink(&outside, &link).unwrap();
            fs::write(
                store.drafts.join(format!("{id}.json")),
                json!({
                    "id": id,
                    "name": "link.txt",
                    "size": 17,
                    "mimeType": "text/plain",
                    "path": link.to_string_lossy(),
                })
                .to_string(),
            )
            .unwrap();
            assert!(store.attachment(id).is_none());
        }
        // The real layout `save_attachment` writes still resolves, to the
        // canonical path inside the draft dir.
        let payload = b"real attachment";
        open(&store, "t6", "real.txt", payload);
        assert!(store.chunk(&chunk_frame("t6", 0, payload)).is_empty());
        assert!(store
            .control(&json!({"type": "file-complete", "transferId": "t6"}))
            .is_empty());
        let staged = store.staged("t6").unwrap();
        let summary = store.save_attachment(&staged, None, None).expect("save");
        let saved_id = summary["id"].as_str().unwrap();
        let found = store.attachment(saved_id).expect("attachment resolves");
        assert_eq!(fs::read(&found.path).unwrap(), payload);
        assert!(found
            .path
            .starts_with(fs::canonicalize(store.drafts.join(saved_id)).unwrap()));
        let _ = fs::remove_dir_all(root);
    }

    #[test]
    fn download_read_failure_cancels_instead_of_completing() {
        let (_store, root) = store();
        // Missing file: open fails.
        let missing = Staged {
            path: root.join("gone.bin"),
            name: "gone.bin".to_string(),
            mime: "application/octet-stream".to_string(),
            size: 4,
        };
        let (open, chunks, last) = Store::download_frames(&missing, "dl-missing", None);
        assert_eq!(open["type"], "file-cancel");
        assert_eq!(open["transferId"], "dl-missing");
        assert!(chunks.is_empty());
        assert_eq!(last["type"], "file-cancel");
        // A directory opens but fails on read.
        let dir = Staged {
            path: root.clone(),
            name: "dir.bin".to_string(),
            mime: "application/octet-stream".to_string(),
            size: 4,
        };
        let (open, chunks, last) = Store::download_frames(&dir, "dl-dir", None);
        assert_eq!(open["type"], "file-cancel");
        assert!(chunks.is_empty());
        assert_eq!(last["type"], "file-cancel");
        // Declared size does not match the bytes on disk.
        let path = root.join("short.bin");
        fs::write(&path, b"abc").unwrap();
        let short = Staged {
            path,
            name: "short.bin".to_string(),
            mime: "application/octet-stream".to_string(),
            size: 10,
        };
        let (open, chunks, last) = Store::download_frames(&short, "dl-short", None);
        assert_eq!(open["type"], "file-cancel");
        assert_eq!(open["reason"], "size_mismatch");
        assert!(chunks.is_empty());
        assert_eq!(last["type"], "file-cancel");
        let _ = fs::remove_dir_all(root);
    }

    #[test]
    fn names_cannot_escape_the_attachment_directory() {
        assert_eq!(sanitize_name("../../etc/passwd"), "passwd");
        assert_eq!(sanitize_name("C:\\Users\\x\\file.txt"), "file.txt");
        assert_eq!(sanitize_name("a\u{0}b.txt"), "ab.txt");
    }

    #[test]
    fn attachment_summaries_are_bounded() {
        let image = attachment_json("id-1", "photo.png", 10, "image/png");
        assert_eq!(image["kind"], "image");
        assert_eq!(image["previewKind"], "image");
        assert_eq!(image["previewUrl"], "openbot-attachment://file/id-1");
        let pdf = attachment_json("id-2", "doc.pdf", 10, "application/pdf");
        assert_eq!(pdf["kind"], "file");
        assert_eq!(pdf["previewKind"], "pdf");
        let bin = attachment_json("id-3", "a.bin", 10, "application/octet-stream");
        assert_eq!(bin["previewKind"], "none");
        assert!(bin["previewUrl"].is_null());
    }
}
