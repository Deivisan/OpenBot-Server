//! Host info for the remote RPC surface: account usage (empty limits),
//! machine metrics (`machine-resources-v1`) and the host timezone
//! (`host-timezone-v1`).
//!
//! Shapes follow the codecs in `packages/contracts/src/team-protocol/`
//! (`v1.ts` `isV1AccountUsage`, `machine-resources-v1.ts`,
//! `host-timezone-v1.ts`). The Bun sampler
//! (`src/main/machine-metrics.ts`) is the semantic reference: CPU percent
//! is the busy/total delta between two `/proc/stat` samples at least 1 s
//! apart, `cpuMillicores` is the core *capacity* (`cores * 1000`), and
//! disk comes from the filesystem holding the host data directory
//! (`df` here, `statfs` there). Memory is `MemTotal`/`MemAvailable` from
//! `/proc/meminfo`. No new dependencies.
//!
//! Timezone updates are gated: the `/etc/localtime` symlink is only
//! rewritten when `OPENBOT_HEADLESS_ALLOW_HOST_WRITES=1`; otherwise the
//! update is refused with 501 and the system is not touched.

use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

use serde_json::{json, Value};

const ZONEINFO_ROOT: &str = "/usr/share/zoneinfo";
const LOCALTIME_PATH: &str = "/etc/localtime";
const HOST_WRITES_ENV: &str = "OPENBOT_HEADLESS_ALLOW_HOST_WRITES";
/// Minimum gap between the CPU delta samples (Bun `CPU_FIRST_SAMPLE_MS`).
const CPU_SAMPLE_MIN_GAP: Duration = Duration::from_millis(1000);

/// Error carried back to the RPC layer, which maps it onto its own
/// `RpcError` (code/message/status) unchanged.
pub struct HostInfoError {
    pub code: String,
    pub message: String,
    pub status: u16,
}

impl HostInfoError {
    fn new(code: &str, message: &str, status: u16) -> Self {
        Self {
            code: code.to_string(),
            message: message.to_string(),
            status,
        }
    }

    fn invalid(message: &str) -> Self {
        Self::new("invalid_request", message, 400)
    }

    fn host_error(message: &str) -> Self {
        Self::new("host_error", message, 500)
    }
}

/// `GET /v1/agents/usage` and `GET /v1/agents/<id>/usage`: this host has
/// no subscription plan, and `isV1AccountUsage` accepts an empty limits
/// list.
pub fn account_usage() -> Value {
    json!({"limits": []})
}

// ---------------------------------------------------------------------------
// Machine metrics (machine-resources-v1)
// ---------------------------------------------------------------------------

struct DiskReading {
    used_bytes: u64,
    free_bytes: u64,
    total_bytes: u64,
}

#[derive(Clone, Copy)]
struct CpuSample {
    at: Instant,
    busy: u64,
    total: u64,
    cores: u64,
}

fn cpu_sample_slot() -> &'static Mutex<Option<CpuSample>> {
    static PREVIOUS: OnceLock<Mutex<Option<CpuSample>>> = OnceLock::new();
    PREVIOUS.get_or_init(|| Mutex::new(None))
}

fn previous_cpu_sample() -> Option<CpuSample> {
    cpu_sample_slot()
        .lock()
        .ok()
        .and_then(|mut guard| guard.take())
}

fn store_cpu_sample(sample: CpuSample) {
    if let Ok(mut guard) = cpu_sample_slot().lock() {
        *guard = Some(sample);
    }
}

fn cores() -> u64 {
    std::thread::available_parallelism()
        .map(|n| n.get() as u64)
        .unwrap_or(1)
        .max(1)
}

/// Aggregate `cpu` line of `/proc/stat`: `busy` excludes idle+iowait,
/// `total` sums the first eight fields (guest counts are already inside
/// user/nice in the kernel accounting).
fn parse_cpu_stat(text: &str, cores: u64) -> Option<CpuSample> {
    let line = text.lines().find(|line| line.starts_with("cpu "))?;
    let mut fields = line.split_whitespace().skip(1);
    let mut values = [0u64; 8];
    for slot in &mut values {
        *slot = fields.next()?.parse().ok()?;
    }
    let total: u64 = values
        .iter()
        .try_fold(0u64, |acc, value| acc.checked_add(*value))?;
    let idle_all = values[3].checked_add(values[4])?;
    Some(CpuSample {
        at: Instant::now(),
        busy: total.checked_sub(idle_all)?,
        total,
        cores,
    })
}

fn read_cpu_sample() -> Option<CpuSample> {
    let text = std::fs::read_to_string("/proc/stat").ok()?;
    parse_cpu_stat(&text, cores())
}

/// Busy percent (integer 0..=100) between the previous sample and now.
/// Mirrors the Bun sampler: without a usable previous sample (missing,
/// less than 1 s old, or a different core count) it takes one, waits the
/// minimum gap and samples again.
async fn cpu_percent() -> Option<u64> {
    let mut current = read_cpu_sample()?;
    let previous = match previous_cpu_sample() {
        Some(previous)
            if previous.cores == current.cores && previous.at.elapsed() >= CPU_SAMPLE_MIN_GAP =>
        {
            previous
        }
        _ => {
            let first = current;
            tokio::time::sleep(CPU_SAMPLE_MIN_GAP).await;
            current = read_cpu_sample()?;
            first
        }
    };
    store_cpu_sample(current);
    let total_delta = current.total.checked_sub(previous.total)?;
    if total_delta == 0 {
        return None;
    }
    let busy_delta = current.busy.saturating_sub(previous.busy);
    let ratio = (busy_delta as f64 / total_delta as f64).clamp(0.0, 1.0);
    Some((ratio * 100.0).round() as u64)
}

/// `(available_bytes, total_bytes)` from `/proc/meminfo` (kB units);
/// `MemFree` stands in when `MemAvailable` is absent.
fn parse_meminfo(text: &str) -> (Option<u64>, Option<u64>) {
    let mut total = None;
    let mut available = None;
    let mut free = None;
    for line in text.lines() {
        let (slot, rest) = if let Some(rest) = line.strip_prefix("MemTotal:") {
            (&mut total, rest)
        } else if let Some(rest) = line.strip_prefix("MemAvailable:") {
            (&mut available, rest)
        } else if let Some(rest) = line.strip_prefix("MemFree:") {
            (&mut free, rest)
        } else {
            continue;
        };
        if slot.is_none() {
            if let Some(kib) = rest
                .split_whitespace()
                .next()
                .and_then(|value| value.parse::<u64>().ok())
            {
                *slot = kib.checked_mul(1024);
            }
        }
    }
    (available.or(free), total.filter(|bytes| *bytes > 0))
}

fn memory_reading() -> (Option<u64>, Option<u64>) {
    match std::fs::read_to_string("/proc/meminfo") {
        Ok(text) => parse_meminfo(&text),
        Err(_) => (None, None),
    }
}

/// Filesystem figures for `path` via `df -kP` (1K blocks): total, used
/// and available, in bytes. Any failure reads as `None` (the codec's
/// disk fields are nullable).
fn disk_reading(path: &Path) -> Option<DiskReading> {
    let output = Command::new("df")
        .args(["-kP", "--"])
        .arg(path)
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }
    let text = String::from_utf8_lossy(&output.stdout);
    let line = text.lines().nth(1)?;
    let mut fields = line.split_whitespace();
    let _filesystem = fields.next()?;
    let total_kib: u64 = fields.next()?.parse().ok()?;
    let used_kib: u64 = fields.next()?.parse().ok()?;
    let free_kib: u64 = fields.next()?.parse().ok()?;
    Some(DiskReading {
        used_bytes: used_kib.checked_mul(1024)?,
        free_bytes: free_kib.checked_mul(1024)?,
        total_bytes: total_kib.checked_mul(1024)?,
    })
}

fn checked_at() -> String {
    chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Millis, true)
}

/// `POST /v1/admin/host/machine/metrics` (the app's read; GET is accepted
/// by the RPC layer too). `disk_path` is the directory whose filesystem
/// is reported — the host data dir, like the Bun `statfs(dataPath)`.
pub async fn machine_metrics(disk_path: &Path) -> Value {
    let (memory_available, memory_total) = memory_reading();
    let disk = disk_reading(disk_path);
    let cpu_percent = cpu_percent().await;
    json!({
        "diskUsedBytes": disk.as_ref().map(|reading| reading.used_bytes),
        "diskFreeBytes": disk.as_ref().map(|reading| reading.free_bytes),
        "diskTotalBytes": disk.as_ref().map(|reading| reading.total_bytes),
        "memoryAvailableBytes": memory_available,
        "memoryTotalBytes": memory_total,
        "cpuPercent": cpu_percent,
        "cpuMillicores": cores() * 1000,
        "checkedAt": checked_at(),
    })
}

// ---------------------------------------------------------------------------
// Host timezone (host-timezone-v1)
// ---------------------------------------------------------------------------

/// A zone name the host may accept: relative, at most 128 chars, plain
/// path components (no `..`, no empty or dot components).
fn valid_zone_syntax(zone: &str) -> bool {
    if zone.is_empty() || zone.len() > 128 || zone.starts_with('/') || zone.ends_with('/') {
        return false;
    }
    zone.split('/').all(|component| {
        !component.is_empty()
            && component != "."
            && component != ".."
            && component
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'+' | b'.'))
    })
}

/// Zone name out of a symlink target like
/// `/usr/share/zoneinfo/America/Sao_Paulo`; `None` when the target does
/// not point into a `zoneinfo/` tree (or is not a valid zone name).
fn zone_from_link_target(target: &str) -> Option<String> {
    let zone = target.rsplit("zoneinfo/").next()?;
    if zone == target || !valid_zone_syntax(zone) {
        return None;
    }
    Some(zone.to_string())
}

/// The system zone: `/etc/localtime` symlink first, then `/etc/timezone`,
/// then `$TZ` (POSIX rules with commas are not zone names and are
/// skipped). `None` when nothing names a zone.
fn system_timezone() -> Option<String> {
    if let Ok(target) = std::fs::read_link(LOCALTIME_PATH) {
        if let Some(zone) = zone_from_link_target(&target.to_string_lossy()) {
            return Some(zone);
        }
    }
    if let Ok(text) = std::fs::read_to_string("/etc/timezone") {
        let zone = text.lines().next().unwrap_or("").trim();
        if valid_zone_syntax(zone) {
            return Some(zone.to_string());
        }
    }
    if let Ok(tz) = std::env::var("TZ") {
        let zone = tz.trim().strip_prefix(':').unwrap_or(tz.trim());
        if valid_zone_syntax(zone) {
            return Some(zone.to_string());
        }
    }
    None
}

fn timezone_snapshot() -> Value {
    let detected = system_timezone();
    json!({
        "timezone": detected.clone(),
        "systemTimezone": detected.unwrap_or_else(|| "UTC".to_string()),
    })
}

/// `GET|POST /v1/admin/host/timezone`: the name read from
/// `/etc/localtime`. This host keeps no separate override preference:
/// changing the setting rewrites the system symlink itself, so the
/// configured timezone and the system timezone are the same value
/// (`null` only when no zone can be detected at all).
pub fn host_timezone() -> Value {
    timezone_snapshot()
}

/// `POST /v1/admin/host/timezone/update` with `{timezone: string|null}`.
/// `null` clears back to the system zone — a no-op here, since there is
/// no separate override. A string must name a file under
/// `/usr/share/zoneinfo`; the `/etc/localtime` symlink is only rewritten
/// when `OPENBOT_HEADLESS_ALLOW_HOST_WRITES=1`, otherwise the update is
/// refused with 501 and nothing on the system changes.
pub fn update_host_timezone(body: &Value) -> Result<Value, HostInfoError> {
    let requested = match body.get("timezone") {
        Some(Value::Null) => None,
        Some(Value::String(zone)) => Some(zone.clone()),
        _ => return Err(HostInfoError::invalid("timezone is required")),
    };
    let Some(zone) = requested else {
        return Ok(timezone_snapshot());
    };
    if !valid_zone_syntax(&zone) {
        return Err(HostInfoError::invalid("timezone is invalid"));
    }
    let zone_path = PathBuf::from(ZONEINFO_ROOT).join(&zone);
    if !zone_path.is_file() {
        return Err(HostInfoError::invalid("timezone is invalid"));
    }
    if std::env::var(HOST_WRITES_ENV).ok().as_deref() != Some("1") {
        return Err(HostInfoError::new(
            "unsupported_operation",
            "changing the host timezone is not enabled on this host",
            501,
        ));
    }
    let _ = std::fs::remove_file(LOCALTIME_PATH);
    std::os::unix::fs::symlink(&zone_path, LOCALTIME_PATH)
        .map_err(|_| HostInfoError::host_error("cannot set the host timezone"))?;
    Ok(timezone_snapshot())
}

/// Alert thresholds the app edits in the machine panel
/// (`machine-resources-v1`). They round-trip here; the host does not run an
/// alert engine yet, so no `machine-alert` events are emitted.
#[derive(Clone, Default)]
struct Alerts {
    disk_percent: u64,
    memory_percent: u64,
    cpu_percent: u64,
    responsible_member_id: Option<String>,
}

static ALERTS: std::sync::OnceLock<std::sync::Mutex<Alerts>> = std::sync::OnceLock::new();

fn alerts_state() -> &'static std::sync::Mutex<Alerts> {
    ALERTS.get_or_init(|| std::sync::Mutex::new(Alerts::default()))
}

fn alerts_value(alerts: &Alerts) -> Value {
    json!({
        "diskPercent": alerts.disk_percent,
        "memoryPercent": alerts.memory_percent,
        "cpuPercent": alerts.cpu_percent,
        "responsibleMemberId": alerts.responsible_member_id,
    })
}

pub fn alerts() -> Value {
    let guard = alerts_state()
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    alerts_value(&guard)
}

fn alert_percent(body: &Value, key: &str) -> Result<u64, HostInfoError> {
    body.get(key)
        .and_then(Value::as_u64)
        .filter(|value| *value <= 100)
        .ok_or_else(|| HostInfoError::invalid(&format!("{key} must be 0-100")))
}

pub fn update_alerts(body: &Value) -> Result<Value, HostInfoError> {
    let disk = alert_percent(body, "diskPercent")?;
    let memory = alert_percent(body, "memoryPercent")?;
    let cpu = alert_percent(body, "cpuPercent")?;
    let responsible = match body.get("responsibleMemberId") {
        None | Some(Value::Null) => None,
        Some(Value::String(id)) if !id.is_empty() && id.len() <= 128 => Some(id.clone()),
        _ => return Err(HostInfoError::invalid("responsibleMemberId is invalid")),
    };
    let mut guard = alerts_state()
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    *guard = Alerts {
        disk_percent: disk,
        memory_percent: memory,
        cpu_percent: cpu,
        responsible_member_id: responsible,
    };
    Ok(alerts_value(&guard))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn zone_names_are_validated() {
        assert!(valid_zone_syntax("America/Sao_Paulo"));
        assert!(valid_zone_syntax("UTC"));
        assert!(valid_zone_syntax("Etc/GMT+12"));
        assert!(!valid_zone_syntax(""));
        assert!(!valid_zone_syntax("/etc/passwd"));
        assert!(!valid_zone_syntax("../UTC"));
        assert!(!valid_zone_syntax("America//Bahia"));
        assert!(!valid_zone_syntax("America/"));
        assert!(!valid_zone_syntax("..\\UTC"));
    }

    #[test]
    fn zone_comes_from_the_localtime_target() {
        assert_eq!(
            zone_from_link_target("/usr/share/zoneinfo/America/Bahia").as_deref(),
            Some("America/Bahia")
        );
        assert_eq!(
            zone_from_link_target("../usr/share/zoneinfo/UTC").as_deref(),
            Some("UTC")
        );
        assert_eq!(zone_from_link_target("/etc/localtime"), None);
        assert_eq!(zone_from_link_target("zoneinfo/../../etc/passwd"), None);
    }

    #[test]
    fn meminfo_reads_total_and_available_in_bytes() {
        let (available, total) = parse_meminfo(
            "MemTotal:       2048 kB\nMemFree:        512 kB\nMemAvailable:   1024 kB\n",
        );
        assert_eq!(total, Some(2048 * 1024));
        assert_eq!(available, Some(1024 * 1024));
        let (available, _) = parse_meminfo("MemTotal: 2048 kB\nMemFree: 512 kB\n");
        assert_eq!(available, Some(512 * 1024));
    }

    #[test]
    fn cpu_stat_reads_the_aggregate_line() {
        let sample = parse_cpu_stat(
            "cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 100 0 100 700 100 0 0 0 0 0\n",
            4,
        )
        .expect("aggregate cpu line");
        assert_eq!(sample.total, 1000);
        assert_eq!(sample.busy, 200);
        assert_eq!(sample.cores, 4);
    }
}
