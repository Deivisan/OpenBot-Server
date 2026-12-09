//! Self-status collection, shaped after the real host's status fields.
//!
//! Field names come from the real controller output
//! (`openbot-headless status --json`, keys: phase, host_impl, version,
//! uptime_s, rss_mb, threads, pid). Values here are computed from the
//! live process (VmRSS/Threads from /proc/self/status, pid from
//! getpid, uptime from CLOCK_MONOTONIC) — no constants except the
//! identity fields host_impl/version/phase.

const std = @import("std");
const builtin = @import("builtin");
const capi = @import("capi.zig");

pub const VERSION = "0.1.0";
pub const HOST_IMPL = "zig";

pub fn versionLineAlloc(alloc: std.mem.Allocator) ![]u8 {
    return std.fmt.allocPrint(alloc, "openbot-zig-proto {s} (zig {d}.{d}.{d})", .{
        VERSION,
        builtin.zig_version.major,
        builtin.zig_version.minor,
        builtin.zig_version.patch,
    });
}

pub const SelfStatus = struct {
    phase: []const u8 = "online",
    host_impl: []const u8 = HOST_IMPL,
    version: []const u8 = VERSION,
    uptime_s: u64 = 0,
    rss_mb: u64 = 0,
    threads: u64 = 0,
    pid: i32 = 0,
};

fn parseLeadingInt(s: []const u8) u64 {
    var i: usize = 0;
    while (i < s.len and (s[i] == ' ' or s[i] == '\t')) : (i += 1) {}
    var value: u64 = 0;
    var any = false;
    while (i < s.len and s[i] >= '0' and s[i] <= '9') : (i += 1) {
        value = value * 10 + (s[i] - '0');
        any = true;
    }
    return if (any) value else 0;
}

fn readProcSelfStatus(rss_kb: *u64, threads: *u64) void {
    const fd = capi.open("/proc/self/status", capi.O_RDONLY, 0);
    if (fd < 0) return;
    defer _ = capi.close(fd);
    var buf: [8192]u8 = undefined;
    var total: usize = 0;
    while (total < buf.len) {
        const n = capi.read(fd, buf[total..].ptr, buf.len - total);
        if (n <= 0) break;
        total += @intCast(n);
    }
    var it = std.mem.splitScalar(u8, buf[0..total], '\n');
    while (it.next()) |line| {
        if (std.mem.startsWith(u8, line, "VmRSS:")) {
            rss_kb.* = parseLeadingInt(line["VmRSS:".len..]);
        } else if (std.mem.startsWith(u8, line, "Threads:")) {
            threads.* = parseLeadingInt(line["Threads:".len..]);
        }
    }
}

pub fn collect(start: capi.timespec) SelfStatus {
    var rss_kb: u64 = 0;
    var threads: u64 = 0;
    readProcSelfStatus(&rss_kb, &threads);
    return .{
        .uptime_s = capi.elapsedS(start, capi.nowMonotonic()),
        .rss_mb = rss_kb / 1024,
        .threads = threads,
        .pid = capi.getpid(),
    };
}

pub fn toJsonAlloc(alloc: std.mem.Allocator, st: SelfStatus) ![]u8 {
    return std.json.Stringify.valueAlloc(alloc, st, .{});
}

/// key=value lines, mirroring the real control-socket /v1/status body
/// (version=, phase=, host_impl=, uptime_s=, rss_mb=, ...).
pub fn formatKeyValueAlloc(alloc: std.mem.Allocator, st: SelfStatus) ![]u8 {
    return std.fmt.allocPrint(alloc, "version={s}\nphase={s}\nhost_impl={s}\nuptime_s={d}\nrss_mb={d}\nthreads={d}\npid={d}\n", .{
        st.version,
        st.phase,
        st.host_impl,
        st.uptime_s,
        st.rss_mb,
        st.threads,
        st.pid,
    });
}

test "self status values are computed, not constants" {
    const st = collect(capi.nowMonotonic());
    try std.testing.expect(st.rss_mb > 0);
    try std.testing.expect(st.threads > 0);
    try std.testing.expect(st.pid > 0);
    try std.testing.expectEqualStrings("zig", st.host_impl);
    try std.testing.expectEqualStrings("online", st.phase);
}

test "key=value formatter matches control socket shape" {
    const alloc = std.testing.allocator;
    const st = SelfStatus{ .uptime_s = 1234, .rss_mb = 42, .threads = 7, .pid = 4242 };
    const out = try formatKeyValueAlloc(alloc, st);
    defer alloc.free(out);
    try std.testing.expect(std.mem.startsWith(u8, out, "version=0.1.0\n"));
    try std.testing.expect(std.mem.indexOf(u8, out, "phase=online\n") != null);
    try std.testing.expect(std.mem.indexOf(u8, out, "host_impl=zig\n") != null);
    try std.testing.expect(std.mem.indexOf(u8, out, "uptime_s=1234\n") != null);
    try std.testing.expect(std.mem.indexOf(u8, out, "rss_mb=42\n") != null);
}

fn readFixtureAlloc(alloc: std.mem.Allocator) ![]u8 {
    // NOTE: @embedFile("../tests/...") is rejected in Zig 0.17.1
    // ("embed of file outside package path" — the package root is src/).
    // The test therefore reads the fixture from disk, trying the cwd
    // layouts used by scripts/build.sh and by repo-root invocations.
    const chunked = @import("chunked.zig");
    const candidates = [_][*:0]const u8{
        "tests/fixtures/status.json",
        "experiments/zig/tests/fixtures/status.json",
        "/home/deivi/Projetos/.wt/server-zig/experiments/zig/tests/fixtures/status.json",
        "/home/deivi/Projetos/OpenBot-Server/experiments/zig/tests/fixtures/status.json",
    };
    for (candidates) |path| {
        var hashes: std.ArrayList([32]u8) = .empty;
        defer hashes.deinit(alloc);
        if (chunked.readFileChunked(alloc, path, &hashes)) |bytes| return bytes else |_| continue;
    }
    return error.IoFailed;
}

test "json fixture round-trip (shape from real status output)" {
    const alloc = std.testing.allocator;
    const fixture = try readFixtureAlloc(alloc);
    defer alloc.free(fixture);
    var parsed = try std.json.parseFromSlice(SelfStatus, alloc, fixture, .{});
    defer parsed.deinit();
    try std.testing.expectEqualStrings("online", parsed.value.phase);
    try std.testing.expectEqualStrings("zig", parsed.value.host_impl);
    try std.testing.expectEqualStrings("0.1.0", parsed.value.version);
    try std.testing.expectEqual(@as(u64, 1234), parsed.value.uptime_s);
    try std.testing.expectEqual(@as(u64, 42), parsed.value.rss_mb);
    try std.testing.expectEqual(@as(u64, 7), parsed.value.threads);
    try std.testing.expectEqual(@as(i32, 4242), parsed.value.pid);

    const out = try toJsonAlloc(alloc, parsed.value);
    defer alloc.free(out);

    var reparsed = try std.json.parseFromSlice(std.json.Value, alloc, out, .{});
    defer reparsed.deinit();
    const obj = reparsed.value.object;
    // Every field name of the real status payload must survive the round-trip.
    const expected_keys = [_][]const u8{ "phase", "host_impl", "version", "uptime_s", "rss_mb", "threads", "pid" };
    for (expected_keys) |key| {
        try std.testing.expect(obj.get(key) != null);
    }
    try std.testing.expectEqualStrings("zig", obj.get("host_impl").?.string);
    try std.testing.expectEqual(@as(i64, 1234), obj.get("uptime_s").?.integer);
    try std.testing.expectEqual(@as(i64, 42), obj.get("rss_mb").?.integer);
}
