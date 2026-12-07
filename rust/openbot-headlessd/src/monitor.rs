//! /proc readers used by /v1/status and /v1/metrics. No dependencies, no polling.

use std::fs;

pub fn meminfo() -> (u64, u64) {
    let text = fs::read_to_string("/proc/meminfo").unwrap_or_default();
    let mut total = 0;
    let mut available = 0;
    for line in text.lines() {
        if let Some(rest) = line.strip_prefix("MemTotal:") {
            total = first_kb(rest);
        } else if let Some(rest) = line.strip_prefix("MemAvailable:") {
            available = first_kb(rest);
        }
    }
    (total * 1024, available * 1024)
}

fn first_kb(s: &str) -> u64 {
    s.split_whitespace()
        .next()
        .and_then(|v| v.parse::<u64>().ok())
        .unwrap_or(0)
}

pub fn turn_limit(total_bytes: u64) -> u32 {
    const GIB: u64 = 1024 * 1024 * 1024;
    if total_bytes <= 5 * GIB {
        2
    } else if total_bytes <= 10 * GIB {
        8
    } else {
        16
    }
}

pub fn memory_level(total: u64, available: u64) -> &'static str {
    let mib = 1024 * 1024;
    let critical = (256 * mib).max(total / 16);
    let low = (critical + 64 * mib)
        .max(total / 8)
        .max((512 * mib).min(total / 5));
    if available <= critical {
        "critical"
    } else if available <= low {
        "low"
    } else {
        "ok"
    }
}

pub fn self_rss_kb() -> u64 {
    let text = fs::read_to_string("/proc/self/status").unwrap_or_default();
    for line in text.lines() {
        if let Some(rest) = line.strip_prefix("VmRSS:") {
            return first_kb(rest);
        }
    }
    0
}

pub fn self_threads() -> u64 {
    let text = fs::read_to_string("/proc/self/status").unwrap_or_default();
    for line in text.lines() {
        if let Some(rest) = line.strip_prefix("Threads:") {
            return first_kb(rest);
        }
    }
    0
}

pub fn load1() -> String {
    fs::read_to_string("/proc/loadavg")
        .ok()
        .and_then(|s| s.split_whitespace().next().map(str::to_string))
        .unwrap_or_else(|| "0.00".into())
}

pub fn hostname() -> String {
    fs::read_to_string("/etc/hostname")
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| "openbot".into())
}
