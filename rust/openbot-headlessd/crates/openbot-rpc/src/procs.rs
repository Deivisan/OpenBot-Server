//! Background processes started by this host (contract
//! `background-processes-v1`, routes
//! `POST /v1/admin/background-processes/list|stop`).
//!
//! Safety scope is the whole point of this module: only descendants of
//! this very process are ever listed or signalled. Discovery walks the
//! ppid column of `/proc/<pid>/stat` starting from `std::process::id()`,
//! so a foreign process can neither appear in the list nor be stopped
//! (the caller maps that to 403; a pid that does not exist at all is
//! 404). Nothing is ever matched by name or by user.
//!
//! Wire shape (codec `background-processes-v1.ts`):
//! `{id, pid, command, startedAt, ports, agentId}` where `startedAt` is
//! an epoch-milliseconds count, `command` is capped at 500 chars, at
//! most 200 processes and 64 ports each are reported, and `agentId` is
//! always null here (this host does not track which agent spawned a
//! process). When `/proc` is unreadable the list is simply empty.

use std::collections::{HashMap, HashSet};
use std::process::Command;
use std::time::{Duration, Instant};

use serde_json::{json, Value};

/// Codec limits (`BACKGROUND_PROCESSES_*` in the TS contract).
pub const BACKGROUND_PROCESSES_LIMIT: usize = 200;
pub const BACKGROUND_PROCESS_COMMAND_LIMIT: usize = 500;
pub const BACKGROUND_PROCESS_PORTS_LIMIT: usize = 64;

/// `USER_HZ` on Linux: `/proc/<pid>/stat` starttime ticks per second.
const TICKS_PER_SECOND: u64 = 100;
/// How long `stop_process` waits for SIGTERM to take effect.
const STOP_TIMEOUT: Duration = Duration::from_secs(3);
const STOP_POLL: Duration = Duration::from_millis(50);

#[derive(Debug, PartialEq, Eq)]
pub enum ProcsError {
    /// The id does not name a running process.
    NotFound,
    /// The process exists but was not started by this host.
    Forbidden,
    /// Signalling or waiting failed.
    Host(String),
}

/// Splits `/proc/<pid>/stat` after the `(comm)` field, which may contain
/// spaces and parentheses. Indices follow the proc(5) field numbers
/// minus 3: `[0]` = state (field 3), `[1]` = ppid (field 4),
/// `[19]` = starttime (field 22). `None` when unreadable.
fn stat_fields(pid: u32) -> Option<Vec<String>> {
    let raw = std::fs::read_to_string(format!("/proc/{pid}/stat")).ok()?;
    let close = raw.rfind(')')?;
    let rest = raw.get(close + 2..)?;
    Some(rest.split_whitespace().map(str::to_string).collect())
}

fn is_zombie(fields: &[String]) -> bool {
    fields.first().map(String::as_str) == Some("Z")
}

/// Every live descendant of this process (any depth), zombies excluded.
/// Empty when `/proc` is unreadable. No limit is applied here: the
/// stop path needs the full set, the list path truncates.
fn descendant_set() -> HashSet<u32> {
    let root = std::process::id();
    let Ok(entries) = std::fs::read_dir("/proc") else {
        return HashSet::new();
    };
    let mut children: HashMap<u32, Vec<u32>> = HashMap::new();
    for entry in entries.flatten() {
        let Some(pid) = entry
            .file_name()
            .to_str()
            .and_then(|n| n.parse::<u32>().ok())
        else {
            continue;
        };
        let Some(fields) = stat_fields(pid) else {
            continue;
        };
        if is_zombie(&fields) {
            continue;
        }
        if let Some(ppid) = fields.get(1).and_then(|v| v.parse::<u32>().ok()) {
            children.entry(ppid).or_default().push(pid);
        }
    }
    let mut seen: HashSet<u32> = HashSet::from([root]);
    let mut frontier = vec![root];
    while let Some(pid) = frontier.pop() {
        if let Some(kids) = children.get(&pid) {
            for &kid in kids {
                if seen.insert(kid) {
                    frontier.push(kid);
                }
            }
        }
    }
    seen.remove(&root);
    seen
}

/// Boot time (seconds since epoch) from the `btime` line of `/proc/stat`.
fn boot_time_s() -> Option<u64> {
    std::fs::read_to_string("/proc/stat")
        .ok()?
        .lines()
        .find_map(|line| line.strip_prefix("btime "))
        .and_then(|v| v.trim().parse::<u64>().ok())
}

/// Process start as epoch milliseconds: `btime` + starttime ticks.
/// Falls back to 0 (the epoch) when either input is unavailable.
fn started_at_ms(pid: u32, btime: Option<u64>) -> u64 {
    let (Some(btime), Some(fields)) = (btime, stat_fields(pid)) else {
        return 0;
    };
    let Some(ticks) = fields.get(19).and_then(|v| v.parse::<u64>().ok()) else {
        return 0;
    };
    btime
        .saturating_mul(1000)
        .saturating_add(ticks.saturating_mul(1000) / TICKS_PER_SECOND)
}

/// `/proc/<pid>/cmdline` with NULs turned into spaces, capped at the
/// codec limits (500 chars and 500 bytes, so JS `.length` holds too).
fn command_of(pid: u32) -> String {
    let Ok(bytes) = std::fs::read(format!("/proc/{pid}/cmdline")) else {
        return String::new();
    };
    let text = String::from_utf8_lossy(&bytes).replace('\0', " ");
    let text = text.trim_end();
    let mut out = String::new();
    for ch in text.chars() {
        if out.chars().count() >= BACKGROUND_PROCESS_COMMAND_LIMIT
            || out.len() + ch.len_utf8() > BACKGROUND_PROCESS_COMMAND_LIMIT
        {
            break;
        }
        out.push(ch);
    }
    out
}

/// TCP listening ports owned by `pid`, by crossing the socket inodes in
/// `/proc/<pid>/fd` with the LISTEN (`st` 0A) rows of `/proc/net/tcp{,6}`.
/// Empty whenever anything is unreadable — never guessed.
fn listen_ports_of(pid: u32) -> Vec<u64> {
    let mut inodes: HashSet<&str> = HashSet::new();
    let mut targets: Vec<String> = Vec::new();
    if let Ok(fd_dir) = std::fs::read_dir(format!("/proc/{pid}/fd")) {
        for entry in fd_dir.flatten() {
            if let Ok(target) = std::fs::read_link(entry.path()) {
                targets.push(target.to_string_lossy().into_owned());
            }
        }
    }
    for target in &targets {
        if let Some(inode) = target
            .strip_prefix("socket:[")
            .and_then(|t| t.strip_suffix(']'))
        {
            inodes.insert(inode);
        }
    }
    if inodes.is_empty() {
        return Vec::new();
    }
    let mut ports: Vec<u64> = Vec::new();
    for path in ["/proc/net/tcp", "/proc/net/tcp6"] {
        let Ok(text) = std::fs::read_to_string(path) else {
            continue;
        };
        for line in text.lines().skip(1) {
            let f: Vec<&str> = line.split_whitespace().collect();
            // sl, local_address, rem_address, st, ..., uid, timeout, inode
            if f.len() < 10 || f[3] != "0A" || !inodes.contains(f[9]) {
                continue;
            }
            if let Some((_, hex)) = f[1].rsplit_once(':') {
                if let Ok(port) = u64::from_str_radix(hex, 16) {
                    if (1..=65_535).contains(&port) && !ports.contains(&port) {
                        ports.push(port);
                    }
                }
            }
        }
    }
    ports.sort_unstable();
    ports.truncate(BACKGROUND_PROCESS_PORTS_LIMIT);
    ports
}

/// `POST /v1/admin/background-processes/list`: this host's own live
/// descendant processes, lowest pid first, capped at the codec limit.
pub fn list_processes() -> Vec<Value> {
    let btime = boot_time_s();
    let mut pids: Vec<u32> = descendant_set().into_iter().collect();
    pids.sort_unstable();
    pids.truncate(BACKGROUND_PROCESSES_LIMIT);
    pids.into_iter()
        .filter_map(|pid| {
            let fields = stat_fields(pid)?;
            if is_zombie(&fields) {
                return None;
            }
            Some(json!({
                "id": pid.to_string(),
                "pid": pid,
                "command": command_of(pid),
                "startedAt": started_at_ms(pid, btime),
                "ports": listen_ports_of(pid),
                "agentId": Value::Null,
            }))
        })
        .collect()
}

fn fields_starttime(fields: &[String]) -> Option<&str> {
    fields.get(19).map(String::as_str)
}

/// `POST /v1/admin/background-processes/stop` by id (the pid as a
/// string). Sends SIGTERM — never SIGKILL — and only to a verified
/// descendant of this host; the starttime is re-read right before
/// signalling so a recycled pid is not hit. Synchronous by design
/// (the wait is a 50 ms poll, 3 s at the very most).
pub fn stop_process(id: &str) -> Result<(), ProcsError> {
    let Ok(pid) = id.parse::<u32>() else {
        return Err(ProcsError::NotFound);
    };
    if pid == 0 {
        return Err(ProcsError::NotFound);
    }
    let Some(before) = stat_fields(pid) else {
        return Err(ProcsError::NotFound);
    };
    if pid == std::process::id() || !descendant_set().contains(&pid) {
        return Err(ProcsError::Forbidden);
    }
    // Re-read immediately before signalling: same pid + same starttime
    // means it is still the process we just verified as ours.
    let Some(now) = stat_fields(pid) else {
        return Err(ProcsError::NotFound);
    };
    if fields_starttime(&now) != fields_starttime(&before) {
        return Err(ProcsError::NotFound);
    }
    match Command::new("/bin/kill")
        .args(["-TERM", &pid.to_string()])
        .status()
    {
        Ok(status) if status.success() => {}
        Ok(_) => {
            return Err(ProcsError::Host("failed to signal process".into()));
        }
        Err(e) => {
            return Err(ProcsError::Host(format!("failed to run kill: {e}")));
        }
    }
    let deadline = Instant::now() + STOP_TIMEOUT;
    loop {
        match stat_fields(pid) {
            None => return Ok(()),
            Some(fields) if is_zombie(&fields) => return Ok(()),
            _ => {}
        }
        if Instant::now() >= deadline {
            return Err(ProcsError::Host(
                "process did not terminate within 3s of SIGTERM".into(),
            ));
        }
        std::thread::sleep(STOP_POLL);
    }
}

#[cfg(test)]
mod tests {
    use std::process::Command as StdCommand;
    use std::sync::Arc;

    use serde_json::{json, Value};

    use super::{list_processes, stop_process, ProcsError};

    fn spawn_sleep() -> std::process::Child {
        StdCommand::new("sleep")
            .arg("30")
            .stdin(std::process::Stdio::null())
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .spawn()
            .expect("sleep must spawn")
    }

    fn listed_pid(pids: &[Value], pid: u32) -> Option<Value> {
        pids.iter().find(|p| p["pid"] == pid).cloned()
    }

    #[test]
    fn list_includes_spawned_child_and_stop_removes_it() {
        let mut child = spawn_sleep();
        let pid = child.id();

        let listed = list_processes();
        let entry = listed_pid(&listed, pid).expect("spawned sleep must be listed");
        assert_eq!(entry["id"], pid.to_string());
        assert!(
            entry["command"]
                .as_str()
                .is_some_and(|c| c.contains("sleep")),
            "command must name the process: {entry}"
        );
        assert!(entry["startedAt"].as_u64().is_some_and(|v| v > 0));
        assert_eq!(entry["agentId"], Value::Null);

        stop_process(&pid.to_string()).expect("stop of our own child must succeed");
        let _ = child.wait();

        let after = list_processes();
        assert!(
            listed_pid(&after, pid).is_none(),
            "stopped process must leave the list"
        );
    }

    #[test]
    fn stop_rejects_foreign_and_unknown_processes() {
        // pid 1 exists but is never our descendant.
        assert_eq!(stop_process("1"), Err(ProcsError::Forbidden));
        assert_eq!(stop_process("0"), Err(ProcsError::NotFound));
        assert_eq!(stop_process("999999999"), Err(ProcsError::NotFound));
        assert_eq!(stop_process("not-a-pid"), Err(ProcsError::NotFound));
    }

    fn rpc_ctx() -> (openbot_core::Ctx, std::path::PathBuf) {
        let dir = std::env::temp_dir().join(format!("openbot-procs-test-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("scratch dir");
        let ctx = openbot_core::Ctx {
            acp: Arc::new(openbot_core::acp::Acp::new(
                "/nonexistent-acp-agent".to_string(),
            )),
            workdir: dir.clone(),
            user_data: dir.clone(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(&dir)),
        };
        (ctx, dir)
    }

    fn rpc_request(id: &str, method: &str, path: &str, body: Value) -> String {
        json!({
            "version": 2,
            "type": "request",
            "requestId": id,
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        })
        .to_string()
    }

    fn only_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    #[tokio::test]
    async fn routes_list_stop_and_status_codes() {
        use crate::rpc::handle_text;

        let (ctx, dir) = rpc_ctx();
        let mut child = spawn_sleep();
        let pid = child.id();

        let frame = only_frame(
            &handle_text(
                &ctx,
                "rpc",
                &rpc_request(
                    "p1",
                    "POST",
                    "/v1/admin/background-processes/list",
                    json!({}),
                ),
            )
            .await,
        );
        assert_eq!(frame["result"]["status"], 200);
        let processes = frame["result"]["body"]["processes"]
            .as_array()
            .expect("processes must be an array");
        let entry = listed_pid(processes, pid).expect("route list must include the child");
        assert!(entry["command"]
            .as_str()
            .is_some_and(|c| c.contains("sleep")));

        // pid 1 is not ours: 403, and it must survive untouched.
        let frame = only_frame(
            &handle_text(
                &ctx,
                "rpc",
                &rpc_request(
                    "p2",
                    "POST",
                    "/v1/admin/background-processes/stop",
                    json!({"id": "1"}),
                ),
            )
            .await,
        );
        assert_eq!(frame["error"]["status"], 403);

        // Unknown id: 404.
        let frame = only_frame(
            &handle_text(
                &ctx,
                "rpc",
                &rpc_request(
                    "p3",
                    "POST",
                    "/v1/admin/background-processes/stop",
                    json!({"id": "999999999"}),
                ),
            )
            .await,
        );
        assert_eq!(frame["error"]["status"], 404);

        // Our own child: 200 `{}` and gone from the next list.
        let frame = only_frame(
            &handle_text(
                &ctx,
                "rpc",
                &rpc_request(
                    "p4",
                    "POST",
                    "/v1/admin/background-processes/stop",
                    json!({"id": pid.to_string()}),
                ),
            )
            .await,
        );
        assert_eq!(frame["result"]["status"], 200);
        assert_eq!(frame["result"]["body"], json!({}));
        let _ = child.wait();

        let frame = only_frame(
            &handle_text(
                &ctx,
                "rpc",
                &rpc_request(
                    "p5",
                    "POST",
                    "/v1/admin/background-processes/list",
                    json!({}),
                ),
            )
            .await,
        );
        let processes = frame["result"]["body"]["processes"]
            .as_array()
            .expect("processes must be an array");
        assert!(listed_pid(processes, pid).is_none());

        let _ = std::fs::remove_dir_all(&dir);
    }
}
