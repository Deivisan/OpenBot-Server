//! `host-update-v1` status and check (`POST /v1/admin/host/update/status`,
//! `POST /v1/admin/host/update/check`): the headless host never self-updates
//! — releases arrive through the KernelSU module updater, the controller, or
//! a CI artifact install — so `remoteUpdates` is `disabled` and there is no
//! download, install, or restart to report. The one live fact is whether a
//! newer `vX.Y.Z-rust` release exists on GitHub: a background refresher
//! (once an hour, spawned by `main`) polls the public releases list, and
//! `check` runs the same poll on demand. Until the first poll finishes the
//! snapshot honestly reports `idle`; a failed on-demand check reports
//! `error` with `check_failed`, while a failed background poll keeps the
//! last known state. `OPENBOT_HEADLESS_UPDATE_CHECK=0` disables the poll
//! entirely (snapshot `unsupported`).
//!
//! The capability is deliberately NOT announced: `start`/`cancel`/
//! `settings` do not exist on this host, and the guard fails an announced
//! capability with missing routes. Status and check are served unannounced,
//! like `pending-prompts-v1`.

use std::sync::Mutex;
use std::sync::OnceLock;
use std::time::Duration;

use serde_json::{json, Value};

/// Public releases of this repository, newest first.
const RELEASES_URL: &str =
    "https://api.github.com/repos/Deivisan/OpenBot-Server/releases?per_page=20";
/// One background poll per hour at most; a manual `check` ignores the cache.
const CHECK_TTL: Duration = Duration::from_secs(3600);
/// Bound for one poll, background or on demand.
const CHECK_TIMEOUT: Duration = Duration::from_secs(10);

/// The version this binary reports as current (bare semver, no `v` prefix).
fn current_version() -> &'static str {
    env!("CARGO_PKG_VERSION")
}

/// Whether the release poll runs (`OPENBOT_HEADLESS_UPDATE_CHECK=0`
/// disables it; anything else, including unset, enables it).
pub(crate) fn check_enabled() -> bool {
    std::env::var("OPENBOT_HEADLESS_UPDATE_CHECK")
        .ok()
        .as_deref()
        != Some("0")
}

/// `1.2.3` -> `(1, 2, 3)`; anything else is not a dotted version.
fn parse_dotted(version: &str) -> Option<(u64, u64, u64)> {
    let mut parts = version.split('.');
    let major = parse_part(parts.next()?)?;
    let minor = parse_part(parts.next()?)?;
    let patch = parse_part(parts.next()?)?;
    if parts.next().is_some() {
        return None;
    }
    Some((major, minor, patch))
}

fn parse_part(part: &str) -> Option<u64> {
    if part.is_empty() || !part.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    part.parse().ok()
}

/// `v0.0.5-rust` -> `(0, 0, 5)`; module tags, suffixed versions, and junk
/// are not Rust host releases.
fn parse_rust_tag(tag: &str) -> Option<(u64, u64, u64)> {
    parse_dotted(tag.strip_prefix('v')?.strip_suffix("-rust")?)
}

/// Whether bare `candidate` is newer than bare `current` (semver order).
fn is_newer_release(candidate: &str, current: &str) -> bool {
    match (parse_dotted(candidate), parse_dotted(current)) {
        (Some(next), Some(now)) => next > now,
        _ => false,
    }
}

/// Newest Rust release version in a GitHub releases list (`tag_name` per
/// item, drafts ignored), as bare `X.Y.Z`. Prereleases count: this
/// repository publishes its `-rust` releases flagged as prereleases.
fn newest_rust_release(releases: &Value) -> Option<String> {
    let items = releases.as_array()?;
    let mut newest: Option<(u64, u64, u64)> = None;
    for item in items {
        if item.get("draft").and_then(Value::as_bool).unwrap_or(false) {
            continue;
        }
        let Some(tag) = item.get("tag_name").and_then(Value::as_str) else {
            continue;
        };
        let Some(version) = parse_rust_tag(tag) else {
            continue;
        };
        if newest.is_none_or(|known| version > known) {
            newest = Some(version);
        }
    }
    newest.map(|(major, minor, patch)| format!("{major}.{minor}.{patch}"))
}

/// The `host-update-v1.ts` snapshot: exactly the nine contract keys.
/// `progress` and `restart` are always null — this host never downloads or
/// stages an update — and `errorCode` is set only with phase `error`.
fn snapshot(phase: &str, available: Option<&str>, error: Option<&str>) -> Value {
    json!({
        "phase": phase,
        "currentVersion": current_version(),
        "availableVersion": available,
        "progress": Value::Null,
        "errorCode": error,
        "remoteUpdates": "disabled",
        "autoDownload": false,
        "autoInstall": false,
        "restart": Value::Null,
    })
}

/// Last known release-check outcome, shared by the status arm, the check
/// arm, and the background refresher `main` spawns.
struct Known {
    phase: &'static str,
    available: Option<String>,
    error: Option<&'static str>,
}

static KNOWN: OnceLock<Mutex<Known>> = OnceLock::new();

fn lock_known() -> std::sync::MutexGuard<'static, Known> {
    KNOWN
        .get_or_init(|| {
            Mutex::new(Known {
                phase: "idle",
                available: None,
                error: None,
            })
        })
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner())
}

/// The cached snapshot for `status`: never touches the network. Until the
/// first poll finishes the phase is honestly `idle`; afterwards it is the
/// last known outcome. When the poll is disabled the host does not support
/// remote updates at all, so the snapshot says `unsupported`.
pub(crate) fn status_snapshot() -> Value {
    if !check_enabled() {
        return snapshot("unsupported", None, None);
    }
    let state = lock_known();
    snapshot(state.phase, state.available.as_deref(), state.error)
}

/// The `check` route: one poll right now, then the snapshot. A failed poll
/// reports `error` with `check_failed`; a failed background poll keeps the
/// last known state instead (see `refresh_once`).
pub(crate) async fn check_now() -> Value {
    if !check_enabled() {
        return snapshot("unsupported", None, None);
    }
    refresh_once(true).await;
    status_snapshot()
}

/// The background refresher `main` spawns at boot: poll now, then once an
/// hour. Infallible by construction — a failed poll only keeps the cache.
pub(crate) async fn refresh_loop() {
    loop {
        refresh_once(false).await;
        tokio::time::sleep(CHECK_TTL).await;
    }
}

async fn refresh_once(explicit: bool) {
    if !check_enabled() {
        return;
    }
    let newest = poll_releases().await;
    let mut state = lock_known();
    match newest {
        Some(version) => {
            if is_newer_release(&version, current_version()) {
                state.phase = "available";
                state.available = Some(version);
            } else {
                state.phase = "up-to-date";
                state.available = None;
            }
            state.error = None;
        }
        None if explicit => {
            state.phase = "error";
            state.error = Some("check_failed");
        }
        None => {}
    }
}

/// One poll of the releases list: the newest Rust release version
/// (`X.Y.Z`), or `None` when the poll fails or finds no Rust release.
async fn poll_releases() -> Option<String> {
    let client = reqwest::Client::builder()
        .timeout(CHECK_TIMEOUT)
        .user_agent(concat!("openbot-headlessd/", env!("CARGO_PKG_VERSION")))
        .build()
        .ok()?;
    let response = client
        .get(RELEASES_URL)
        .header("Accept", "application/vnd.github+json")
        .send()
        .await
        .ok()?;
    if !response.status().is_success() {
        return None;
    }
    let body: Value = response.json().await.ok()?;
    newest_rust_release(&body)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rust_tags_parse_and_compare() {
        assert_eq!(parse_rust_tag("v0.0.5-rust"), Some((0, 0, 5)));
        assert_eq!(parse_rust_tag("v1.2.3-rust"), Some((1, 2, 3)));
        assert_eq!(parse_rust_tag("v0.0.4"), None);
        assert_eq!(parse_rust_tag("0.0.5-rust"), None);
        assert_eq!(parse_rust_tag("v0.0.5-rust.1"), None);
        assert_eq!(parse_rust_tag("v0.0.5-rc1-rust"), None);
        assert_eq!(parse_rust_tag("v0.0-rust"), None);
        assert_eq!(parse_rust_tag("garbage"), None);
        assert!(is_newer_release("0.0.6", "0.0.5"));
        assert!(!is_newer_release("0.0.5", "0.0.5"));
        assert!(!is_newer_release("0.0.4", "0.0.5"));
        assert!(is_newer_release("1.0.0", "0.9.9"));
        assert!(!is_newer_release("garbage", "0.0.5"));
    }

    #[test]
    fn newest_rust_release_ignores_drafts_and_module_tags() {
        let releases = json!([
            {"tag_name": "v0.0.6", "draft": false, "prerelease": false},
            {"tag_name": "v0.0.7-rust", "draft": false, "prerelease": true},
            {"tag_name": "v0.0.6-rust", "draft": true, "prerelease": false},
            {"tag_name": "v0.0.5-rust", "draft": false, "prerelease": false},
            {"tag_name": "v0.0.4-rust", "draft": false, "prerelease": false},
        ]);
        assert_eq!(
            newest_rust_release(&releases).as_deref(),
            Some("0.0.7"),
            "{releases}"
        );
        assert_eq!(newest_rust_release(&json!([])), None);
        assert_eq!(newest_rust_release(&json!({})), None);
    }

    #[test]
    fn snapshot_carries_the_contract_shape() {
        let snap = snapshot("available", Some("0.0.6"), None);
        assert_eq!(snap["phase"], "available");
        assert_eq!(snap["currentVersion"], env!("CARGO_PKG_VERSION"));
        assert_eq!(snap["availableVersion"], "0.0.6");
        assert!(snap["progress"].is_null());
        assert!(snap["errorCode"].is_null());
        assert_eq!(snap["remoteUpdates"], "disabled");
        assert_eq!(snap["autoDownload"], false);
        assert_eq!(snap["autoInstall"], false);
        assert!(snap["restart"].is_null());
        let err = snapshot("error", None, Some("check_failed"));
        assert_eq!(err["phase"], "error");
        assert_eq!(err["errorCode"], "check_failed");
    }
}
