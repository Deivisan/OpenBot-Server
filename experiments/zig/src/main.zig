//! openbot-headlessd (Zig prototype, layer 1 of the feasibility study).
//! Commands: version | serve | acp-probe [cat|rodin|<abs-path>]

const std = @import("std");
const capi = @import("capi.zig");
const status_mod = @import("status.zig");
const server = @import("server.zig");
const acp_probe = @import("acp_probe.zig");

const rpc_mod = @import("rpc.zig");
const events_mod = @import("events.zig");
const chunked_mod = @import("chunked.zig");

comptime {
    // Keep every module (and its tests) reachable from the root module.
    _ = rpc_mod;
    _ = events_mod;
    _ = chunked_mod;
}

fn printOut(text: []const u8) void {
    capi.writeAllFd(1, text) catch {};
}

fn printErr(text: []const u8) void {
    capi.writeAllFd(2, text) catch {};
}

const USAGE =
    \\usage: openbot-headlessd <command>
    \\  version                 print version line
    \\  serve                   HTTP 127.0.0.1:${OPENBOT_ZIG_PORT:-8791} + unix ${OPENBOT_ZIG_SOCK:-/tmp/opencode/zig-proto.sock}
    \\  acp-probe [cat|rodin]   spawn a child, send initialize, read one line
    \\
;

pub fn main(init: std.process.Init) !void {
    const alloc = init.arena.allocator();
    const args = try init.minimal.args.toSlice(alloc);
    if (args.len < 2) {
        printErr(USAGE);
        std.process.exit(2);
    }
    const cmd = args[1];
    if (std.mem.eql(u8, cmd, "version")) {
        const line = try status_mod.versionLineAlloc(alloc);
        printOut(line);
        printOut("\n");
    } else if (std.mem.eql(u8, cmd, "serve")) {
        try serve(init, alloc);
    } else if (std.mem.eql(u8, cmd, "acp-probe")) {
        try acpProbe(init, alloc, args);
    } else {
        printErr(USAGE);
        std.process.exit(2);
    }
}

fn envPosix(init: std.process.Init, key: [:0]const u8) ?[:0]const u8 {
    return std.process.Environ.getPosix(init.minimal.environ, key);
}

fn serve(init: std.process.Init, alloc: std.mem.Allocator) !void {
    server.installSignalHandlers();
    const start_ts = capi.nowMonotonic();

    var port: u16 = 8791;
    if (envPosix(init, "OPENBOT_ZIG_PORT")) |v| {
        port = std.fmt.parseInt(u16, v, 10) catch {
            printErr("openbot-headlessd: invalid OPENBOT_ZIG_PORT\n");
            std.process.exit(2);
        };
        if (port == 0) {
            printErr("openbot-headlessd: OPENBOT_ZIG_PORT must be 1..65535\n");
            std.process.exit(2);
        }
    }
    const sock_path_env = envPosix(init, "OPENBOT_ZIG_SOCK") orelse "/tmp/opencode/zig-proto.sock";
    const sock_path = try alloc.dupeSentinel(u8, sock_path_env, 0);

    const tcp_fd = server.makeTcpListener(port) catch {
        const msg = try std.fmt.allocPrint(alloc, "openbot-headlessd: cannot listen on 127.0.0.1:{d}\n", .{port});
        printErr(msg);
        std.process.exit(1);
    };
    const unix_fd = server.makeUnixListener(sock_path) catch {
        const msg = try std.fmt.allocPrint(alloc, "openbot-headlessd: cannot listen on unix {s}\n", .{sock_path_env});
        printErr(msg);
        _ = capi.close(tcp_fd);
        std.process.exit(1);
    };

    const ctx = try alloc.create(server.ServerCtx);
    ctx.* = .{ .start_ts = start_ts, .tcp_fd = tcp_fd, .unix_fd = unix_fd, .unix_path = sock_path };

    {
        const msg = try std.fmt.allocPrint(alloc, "openbot-headlessd: listening http=127.0.0.1:{d} unix={s}\n", .{ port, sock_path_env });
        printOut(msg);
    }

    const unix_thread = try std.Thread.spawn(.{}, server.serveUnixLoop, .{ctx});
    server.serveTcpLoop(ctx);
    unix_thread.join();

    _ = capi.close(tcp_fd);
    _ = capi.close(unix_fd);
    _ = capi.unlink(sock_path);
    printOut("openbot-headlessd: shutdown clean\n");
}

fn acpProbe(init: std.process.Init, alloc: std.mem.Allocator, args: []const [:0]const u8) !void {
    _ = init;
    const mode: []const u8 = if (args.len > 2) args[2] else "cat";

    var exe: [*:0]const u8 = "/bin/cat";
    var argv_cat = [_]?[*:0]const u8{ exe, null };
    var argv_rodin = [_]?[*:0]const u8{ "/var/lib/openbot/bin/opencode-rodin", "acp", null };
    var argv_any = [_]?[*:0]const u8{ null, null };
    var argv_ptr: [*:null]const ?[*:0]const u8 = undefined;
    var label: []const u8 = "cat";

    if (std.mem.eql(u8, mode, "cat")) {
        argv_ptr = @ptrCast(&argv_cat);
    } else if (std.mem.eql(u8, mode, "rodin")) {
        label = "rodin";
        exe = "/var/lib/openbot/bin/opencode-rodin";
        if (capi.access(exe, capi.X_OK) != 0) {
            const msg = try std.fmt.allocPrint(alloc, "acp-probe rodin: {s} not executable (access X_OK failed)\n", .{exe});
            printErr(msg);
            std.process.exit(3);
        }
        argv_rodin[0] = exe;
        argv_ptr = @ptrCast(&argv_rodin);
    } else if (std.mem.startsWith(u8, mode, "/")) {
        label = mode;
        const p: [*:0]const u8 = @ptrCast(args[2].ptr);
        exe = p;
        argv_any[0] = p;
        argv_ptr = @ptrCast(&argv_any);
    } else {
        printErr(USAGE);
        std.process.exit(2);
    }

    const outcome = acp_probe.probe(alloc, exe, argv_ptr, acp_probe.INITIALIZE_REQUEST, 3000) catch {
        printErr("acp-probe: spawn/read failed\n");
        std.process.exit(3);
    };
    const report = try std.fmt.allocPrint(alloc, "acp-probe child={s} request_method=initialize response_seen={} timed_out={} reaped={} child_exit={?} child_signal={?}\nresponse_line={s}\n", .{
        label,
        outcome.response_seen,
        outcome.timed_out,
        outcome.reaped,
        outcome.child_exit,
        outcome.child_signal,
        outcome.response_line,
    });
    printOut(report);
    if (!outcome.response_seen) std.process.exit(3);
}

test {
    std.testing.refAllDecls(@This());
}
