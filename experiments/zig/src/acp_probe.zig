//! Subprocess probe (layer-1 items 5/6): fork a child with piped
//! stdio, send one JSON-RPC request line, read one response line
//! with a deadline, then terminate and reap the child — no zombies.
//! Raw fork/exec/pipe/waitpid is used because Zig 0.17's
//! `std.process.Child` is tied to its new `std.Io` interface; the
//! raw syscalls still express exactly the supervision semantics
//! (pipe, poll-with-deadline, SIGTERM escalation, waitpid reaping).

const std = @import("std");
const Allocator = std.mem.Allocator;
const capi = @import("capi.zig");

pub const Outcome = struct {
    /// Owned by the caller's allocator. First response line (without
    /// the trailing newline), or the whole output if EOF came first.
    response_line: []u8 = &.{},
    response_seen: bool = false,
    timed_out: bool = false,
    child_exit: ?i32 = null,
    child_signal: ?c_int = null,
    reaped: bool = false,
};

fn reapWithEscalation(pid: capi.pid_t, outcome: *Outcome) void {
    var status: c_int = 0;
    // Grace period: closing stdin already gives well-behaved children
    // (cat, ACP servers) their EOF; give them a moment to exit.
    var i: usize = 0;
    while (i < 50) : (i += 1) {
        const r = capi.waitpid(pid, &status, capi.WNOHANG);
        if (r == pid) {
            outcome.reaped = true;
            outcome.child_exit = capi.exitCodeOf(status);
            outcome.child_signal = capi.termSignalOf(status);
            return;
        }
        capi.sleepMs(10);
    }
    _ = capi.kill(pid, capi.SIGTERM_NUM);
    i = 0;
    while (i < 50) : (i += 1) {
        const r = capi.waitpid(pid, &status, capi.WNOHANG);
        if (r == pid) {
            outcome.reaped = true;
            outcome.child_exit = capi.exitCodeOf(status);
            outcome.child_signal = capi.termSignalOf(status);
            return;
        }
        capi.sleepMs(10);
    }
    _ = capi.kill(pid, capi.SIGKILL_NUM);
    const r = capi.waitpid(pid, &status, 0);
    if (r == pid) {
        outcome.reaped = true;
        outcome.child_exit = capi.exitCodeOf(status);
        outcome.child_signal = capi.termSignalOf(status);
    }
}

pub fn probe(
    alloc: Allocator,
    exe: [*:0]const u8,
    argv: [*:null]const ?[*:0]const u8,
    request_line: []const u8,
    timeout_ms: i64,
) !Outcome {
    var in_pipe: [2]capi.fd_t = undefined;
    var out_pipe: [2]capi.fd_t = undefined;
    if (capi.pipe(&in_pipe) < 0) return error.IoFailed;
    if (capi.pipe(&out_pipe) < 0) {
        _ = capi.close(in_pipe[0]);
        _ = capi.close(in_pipe[1]);
        return error.IoFailed;
    }

    const pid = capi.fork();
    if (pid < 0) {
        _ = capi.close(in_pipe[0]);
        _ = capi.close(in_pipe[1]);
        _ = capi.close(out_pipe[0]);
        _ = capi.close(out_pipe[1]);
        return error.IoFailed;
    }
    if (pid == 0) {
        // Child: stdin <- in_pipe[0], stdout -> out_pipe[1].
        _ = capi.dup2(in_pipe[0], 0);
        _ = capi.dup2(out_pipe[1], 1);
        _ = capi.close(in_pipe[0]);
        _ = capi.close(in_pipe[1]);
        _ = capi.close(out_pipe[0]);
        _ = capi.close(out_pipe[1]);
        const envp = [_]?[*:0]const u8{null};
        _ = capi.execve(exe, argv, @ptrCast(&envp));
        capi._exit(127);
    }

    // Parent.
    _ = capi.close(in_pipe[0]);
    _ = capi.close(out_pipe[1]);
    defer _ = capi.close(out_pipe[0]);

    var outcome = Outcome{};
    capi.writeAllFd(in_pipe[1], request_line) catch {};
    if (request_line.len == 0 or request_line[request_line.len - 1] != '\n') {
        capi.writeAllFd(in_pipe[1], "\n") catch {};
    }

    var received: std.ArrayList(u8) = .empty;
    defer received.deinit(alloc);
    const deadline = capi.nowMs() + timeout_ms;
    var newline_at: ?usize = null;
    var saw_eof = false;
    while (newline_at == null and !saw_eof) {
        const remaining = deadline - capi.nowMs();
        if (remaining <= 0) {
            outcome.timed_out = true;
            break;
        }
        var pfds = [_]capi.pollfd{.{ .fd = out_pipe[0], .events = capi.POLLIN, .revents = 0 }};
        const pr = capi.poll(&pfds, 1, @intCast(@min(remaining, 250)));
        if (pr < 0) continue; // EINTR etc: loop re-checks the deadline
        if (pr == 0) continue;
        if ((pfds[0].revents & (capi.POLLIN | capi.POLLHUP)) == 0) continue;
        var chunk: [4096]u8 = undefined;
        const n = capi.readFd(out_pipe[0], &chunk) catch {
            saw_eof = true;
            break;
        };
        if (n == 0) {
            saw_eof = true;
            break;
        }
        try received.appendSlice(alloc, chunk[0..n]);
        newline_at = std.mem.indexOfScalar(u8, received.items, '\n');
    }

    const line_end = newline_at orelse received.items.len;
    outcome.response_line = try alloc.dupe(u8, received.items[0..line_end]);
    outcome.response_seen = line_end > 0;

    _ = capi.close(in_pipe[1]); // EOF for the child
    reapWithEscalation(pid, &outcome);
    return outcome;
}

pub const INITIALIZE_REQUEST = "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":1,\"clientCapabilities\":{},\"clientInfo\":{\"name\":\"openbot-zig-proto\",\"version\":\"0.1.0\"}}}";

test "acp-probe against /bin/cat: pipe round-trip + clean reap" {
    const alloc = std.testing.allocator;
    const exe: [*:0]const u8 = "/bin/cat";
    const argv = [_]?[*:0]const u8{ exe, null };
    const outcome = try probe(alloc, exe, @ptrCast(&argv), INITIALIZE_REQUEST, 3000);
    defer alloc.free(outcome.response_line);
    try std.testing.expect(outcome.response_seen);
    try std.testing.expect(!outcome.timed_out);
    try std.testing.expect(outcome.reaped);
    // cat echoes the request line verbatim: proves real pipe I/O.
    try std.testing.expect(std.mem.indexOf(u8, outcome.response_line, INITIALIZE_REQUEST) != null);
    try std.testing.expectEqual(@as(?i32, 0), outcome.child_exit);
}
