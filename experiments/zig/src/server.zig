//! Loopback-only servers: TCP HTTP on 127.0.0.1 and HTTP-over-unix on
//! a control socket, sharing one poll loop shape. Request parsing is
//! deliberately strict and bounded (8 KiB header cap); malformed input
//! gets a 400 and never crashes the loop. Responses are sent with
//! MSG_NOSIGNAL (see capi.sendAllFd).

const std = @import("std");
const capi = @import("capi.zig");
const status_mod = @import("status.zig");

pub var shutdown_flag: std.atomic.Value(bool) = .init(false);

fn onSignal(_: std.posix.SIG) callconv(.c) void {
    shutdown_flag.store(true, .seq_cst);
}

pub fn installSignalHandlers() void {
    const act: std.posix.Sigaction = .{
        .handler = .{ .handler = &onSignal },
        .mask = std.posix.sigemptyset(),
        .flags = 0,
        .restorer = null,
    };
    std.posix.sigaction(.TERM, &act, null);
    std.posix.sigaction(.INT, &act, null);
}

pub const ServerCtx = struct {
    start_ts: capi.timespec,
    tcp_fd: capi.fd_t = -1,
    unix_fd: capi.fd_t = -1,
    unix_path: [*:0]const u8 = "",
};

pub fn makeTcpListener(port: u16) !capi.fd_t {
    const fd = capi.socket(capi.AF_INET, capi.SOCK_STREAM, 0);
    if (fd < 0) return error.IoFailed;
    errdefer _ = capi.close(fd);
    const one: c_int = 1;
    _ = capi.setsockopt(fd, capi.SOL_SOCKET, capi.SO_REUSEADDR, @ptrCast(&one), @sizeOf(c_int));
    var addr: capi.sockaddr_in = .{
        .family = @intCast(capi.AF_INET),
        .port = std.mem.nativeToBig(u16, port),
        .addr = .{ 127, 0, 0, 1 },
    };
    if (capi.bind(fd, @ptrCast(&addr), @sizeOf(capi.sockaddr_in)) < 0) return error.IoFailed;
    if (capi.listen(fd, 16) < 0) return error.IoFailed;
    return fd;
}

pub fn makeUnixListener(path: [*:0]const u8) !capi.fd_t {
    const path_slice = std.mem.sliceTo(path, 0);
    if (path_slice.len == 0 or path_slice.len >= 108) return error.IoFailed;
    _ = capi.unlink(path);
    const fd = capi.socket(capi.AF_UNIX, capi.SOCK_STREAM, 0);
    if (fd < 0) return error.IoFailed;
    errdefer _ = capi.close(fd);
    var addr: capi.sockaddr_un = .{ .family = @intCast(capi.AF_UNIX), .path = @splat(0) };
    @memcpy(addr.path[0..path_slice.len], path_slice);
    const len: capi.socklen_t = @intCast(@sizeOf(u16) + path_slice.len);
    if (capi.bind(fd, @ptrCast(&addr), len) < 0) return error.IoFailed;
    if (capi.listen(fd, 16) < 0) return error.IoFailed;
    return fd;
}

const Request = struct { method: []const u8, path: []const u8 };

fn parseRequestLine(buf: []const u8) ?Request {
    const line_end = std.mem.indexOfScalar(u8, buf, '\n') orelse buf.len;
    var line = buf[0..line_end];
    if (line.len > 0 and line[line.len - 1] == '\r') line = line[0 .. line.len - 1];
    const sp1 = std.mem.indexOfScalar(u8, line, ' ') orelse return null;
    const rest = line[sp1 + 1 ..];
    const sp2 = std.mem.indexOfScalar(u8, rest, ' ') orelse return null;
    const method = line[0..sp1];
    const path = rest[0..sp2];
    const version = rest[sp2 + 1 ..];
    if (method.len == 0 or path.len == 0 or !std.mem.startsWith(u8, version, "HTTP/")) return null;
    return .{ .method = method, .path = path };
}

/// Read until header terminator, EOF, or the 8 KiB cap. Null = peer
/// went away without sending anything.
fn readRequest(fd: capi.fd_t, buf: []u8) ?[]const u8 {
    var total: usize = 0;
    while (total < buf.len) {
        const n = capi.readFd(fd, buf[total..]) catch return if (total == 0) null else buf[0..total];
        if (n == 0) break;
        total += n;
        if (std.mem.indexOf(u8, buf[0..total], "\r\n\r\n") != null) break;
        if (std.mem.indexOf(u8, buf[0..total], "\n\n") != null) break;
    }
    if (total == 0) return null;
    return buf[0..total];
}

fn respond(fd: capi.fd_t, code: u16, reason: []const u8, content_type: []const u8, body: []const u8) void {
    const header = std.fmt.allocPrint(std.heap.page_allocator, "HTTP/1.1 {d} {s}\r\nContent-Type: {s}\r\nContent-Length: {d}\r\nConnection: close\r\n\r\n", .{ code, reason, content_type, body.len }) catch return;
    defer std.heap.page_allocator.free(header);
    capi.sendAllFd(fd, header) catch return;
    capi.sendAllFd(fd, body) catch return;
}

const Health = struct {
    ok: bool = true,
    host_impl: []const u8 = status_mod.HOST_IMPL,
    version: []const u8 = status_mod.VERSION,
    uptime_s: u64 = 0,
};

fn handleConn(ctx: *ServerCtx, fd: capi.fd_t, is_unix: bool) void {
    var arena = std.heap.ArenaAllocator.init(std.heap.page_allocator);
    defer arena.deinit();
    const alloc = arena.allocator();

    var buf: [8192]u8 = undefined;
    const raw = readRequest(fd, &buf) orelse return;
    const req = parseRequestLine(raw) orelse {
        if (is_unix) {
            respond(fd, 400, "Bad Request", "text/plain", "error=bad_request\n");
        } else {
            respond(fd, 400, "Bad Request", "application/json", "{\"error\":\"bad_request\"}");
        }
        return;
    };

    const st = status_mod.collect(ctx.start_ts);

    if (is_unix) {
        if (!std.mem.eql(u8, req.path, "/v1/status")) {
            respond(fd, 404, "Not Found", "text/plain", "error=not_found\n");
            return;
        }
        if (!std.mem.eql(u8, req.method, "GET")) {
            respond(fd, 405, "Method Not Allowed", "text/plain", "error=method_not_allowed\n");
            return;
        }
        const body = status_mod.formatKeyValueAlloc(alloc, st) catch return;
        respond(fd, 200, "OK", "text/plain", body);
        return;
    }

    // TCP / HTTP
    if (std.mem.eql(u8, req.path, "/health")) {
        if (!std.mem.eql(u8, req.method, "GET")) {
            respond(fd, 405, "Method Not Allowed", "application/json", "{\"error\":\"method_not_allowed\"}");
            return;
        }
        const body = std.json.Stringify.valueAlloc(alloc, Health{ .uptime_s = st.uptime_s }, .{}) catch return;
        respond(fd, 200, "OK", "application/json", body);
    } else if (std.mem.eql(u8, req.path, "/v1/status")) {
        if (!std.mem.eql(u8, req.method, "GET")) {
            respond(fd, 405, "Method Not Allowed", "application/json", "{\"error\":\"method_not_allowed\"}");
            return;
        }
        const body = status_mod.toJsonAlloc(alloc, st) catch return;
        respond(fd, 200, "OK", "application/json", body);
    } else {
        respond(fd, 404, "Not Found", "application/json", "{\"error\":\"not_found\"}");
    }
}

fn serveLoop(ctx: *ServerCtx, listen_fd: capi.fd_t, is_unix: bool) void {
    while (!shutdown_flag.load(.seq_cst)) {
        var pfds = [_]capi.pollfd{.{ .fd = listen_fd, .events = capi.POLLIN, .revents = 0 }};
        const pr = capi.poll(&pfds, 1, 200);
        if (pr <= 0) continue; // timeout (re-check shutdown) or EINTR
        if ((pfds[0].revents & capi.POLLIN) == 0) continue;
        const cfd = capi.accept(listen_fd, null, null);
        if (cfd < 0) continue;
        handleConn(ctx, cfd, is_unix);
        _ = capi.close(cfd);
    }
}

pub fn serveTcpLoop(ctx: *ServerCtx) void {
    serveLoop(ctx, ctx.tcp_fd, false);
}

pub fn serveUnixLoop(ctx: *ServerCtx) void {
    serveLoop(ctx, ctx.unix_fd, true);
}
