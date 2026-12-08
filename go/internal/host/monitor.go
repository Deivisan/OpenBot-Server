// Package host implements the Go headless host control surface: the Unix
// control socket with /v1/status (key=value, Bun dialect), /v1/health,
// /v1/metrics, /v1/models and /v1/logs (Rust blueprint).
//
// Sources of truth: the Bun ServerMode in the pinned fork
// (src/main/server-mode.ts @ e65d5921e7) for the /v1/status dialect, and the
// archived Rust host (branch `rust`, crates/openbot-headlessd/src/main.rs and
// crates/openbot-core/src/monitor.rs) for the socket lifecycle and the
// metrics/models/logs shapes. The Bun control socket serves no
// /v1/metrics, /v1/models or /v1/logs routes: the controller computes
// metrics itself from /proc and tails the log file, so those three endpoints
// follow the Rust host, the only host that serves them on the socket.
package host

import (
	"os"
	"strconv"
	"strings"
)

const (
	mib = 1024 * 1024
	gib = 1024 * 1024 * 1024
)

// meminfo reads MemTotal and MemAvailable from /proc/meminfo, in bytes.
func meminfo() (total, available uint64) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			total = firstKB(rest) * 1024
		} else if rest, ok := strings.CutPrefix(line, "MemAvailable:"); ok {
			available = firstKB(rest) * 1024
		}
	}
	return total, available
}

func firstKB(s string) uint64 {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0
	}
	n, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// turnLimit mirrors the Bun host: total <= 5 GiB -> 2, <= 10 GiB -> 8, else 16.
func turnLimit(totalBytes uint64) uint32 {
	if totalBytes <= 5*gib {
		return 2
	}
	if totalBytes <= 10*gib {
		return 8
	}
	return 16
}

// memoryLevel mirrors the Rust monitor: critical is max(256 MiB, total/16),
// low is max(critical+64 MiB, total/8, min(512 MiB, total/5)).
func memoryLevel(total, available uint64) string {
	critical := max(256*mib, total/16)
	low := max(critical+64*mib, total/8, min(512*mib, total/5))
	if available <= critical {
		return "critical"
	}
	if available <= low {
		return "low"
	}
	return "ok"
}

// selfRSSKB reads VmRSS of this process in KiB.
func selfRSSKB() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			return firstKB(rest)
		}
	}
	return 0
}

// selfThreads reads the thread count of this process.
func selfThreads() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "Threads:"); ok {
			return firstKB(rest)
		}
	}
	return 0
}

// load1 reads the 1-minute load average, "0.00" when unreadable.
func load1() string {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return "0.00"
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return "0.00"
	}
	return fields[0]
}

// hostname reads /etc/hostname, "openbot" when unreadable or empty.
func hostname() string {
	data, err := os.ReadFile("/etc/hostname")
	if err != nil {
		return "openbot"
	}
	name := strings.TrimSpace(string(data))
	if name == "" {
		return "openbot"
	}
	return name
}
