//! JSON-RPC 2.0 dispatcher over `std.json.Value` requests.
//!
//! Registered method names are real team-protocol routes from the fork
//! contracts (/home/deivi/Projetos/openbot-0850/packages/contracts/
//! src/team-protocol/): "/v1/agents/status" appears in
//! webrtc-bodyless-requests.ts, "/v1/host/release/status" in
//! host-release-v1.ts, "/v1/admin/events/status" in events-v1.ts.
//! The dispatcher maps those route names to in-process handlers.
//! Errors follow JSON-RPC 2.0: -32700 parse error, -32601 method not
//! found, -32602 invalid params, -32603 internal error.

const std = @import("std");
const Allocator = std.mem.Allocator;

pub const StatusProvider = struct {
    ctx: *anyopaque,
    getStatusJson: *const fn (ctx: *anyopaque, alloc: Allocator) Allocator.Error![]u8,
};

pub const METHOD_AGENTS_STATUS = "/v1/agents/status";
pub const METHOD_HOST_RELEASE_STATUS = "/v1/host/release/status";

pub const Dispatcher = struct {
    alloc: Allocator,
    provider: ?StatusProvider = null,

    fn errorResponse(alloc: Allocator, id_raw: []const u8, code: i32, message: []const u8) ![]u8 {
        // id_raw and message are built by this file only (no user quotes).
        return std.fmt.allocPrint(alloc, "{{\"jsonrpc\":\"2.0\",\"id\":{s},\"error\":{{\"code\":{d},\"message\":\"{s}\"}}}}", .{ id_raw, code, message });
    }

    fn idRawAlloc(alloc: Allocator, obj: std.json.ObjectMap) ![]u8 {
        const idv = obj.get("id") orelse return alloc.dupe(u8, "null");
        return switch (idv) {
            .null => alloc.dupe(u8, "null"),
            .integer => |i| std.fmt.allocPrint(alloc, "{d}", .{i}),
            .string => |s| std.json.Stringify.valueAlloc(alloc, s, .{}),
            .bool => |b| alloc.dupe(u8, if (b) "true" else "false"),
            else => alloc.dupe(u8, "null"),
        };
    }

    /// Dispatch one JSON-RPC request document. Caller owns the returned
    /// response text. Malformed input yields a JSON-RPC error envelope,
    /// never a crash.
    pub fn dispatch(self: *const Dispatcher, request_json: []const u8) ![]u8 {
        const alloc = self.alloc;
        var parsed = std.json.parseFromSlice(std.json.Value, alloc, request_json, .{}) catch {
            return errorResponse(alloc, "null", -32700, "Parse error");
        };
        defer parsed.deinit();
        const root = parsed.value;
        if (root != .object) {
            return errorResponse(alloc, "null", -32600, "Invalid Request");
        }
        const obj = root.object;
        const id_raw = try idRawAlloc(alloc, obj);
        defer alloc.free(id_raw);

        const method_val = obj.get("method") orelse {
            return errorResponse(alloc, id_raw, -32600, "Invalid Request: missing method");
        };
        if (method_val != .string) {
            return errorResponse(alloc, id_raw, -32600, "Invalid Request: method must be a string");
        }
        const method = method_val.string;

        const is_status = std.mem.eql(u8, method, METHOD_AGENTS_STATUS) or
            std.mem.eql(u8, method, METHOD_HOST_RELEASE_STATUS);
        if (!is_status) {
            return errorResponse(alloc, id_raw, -32601, "Method not found");
        }

        const params = obj.get("params") orelse std.json.Value.null;
        switch (params) {
            .null, .object => {},
            else => return errorResponse(alloc, id_raw, -32602, "Invalid params: expected object or null"),
        }

        const provider = self.provider orelse {
            return errorResponse(alloc, id_raw, -32603, "Internal error: no status provider");
        };
        const result_json = provider.getStatusJson(provider.ctx, alloc) catch {
            return errorResponse(alloc, id_raw, -32603, "Internal error: status provider failed");
        };
        defer alloc.free(result_json);
        return std.fmt.allocPrint(alloc, "{{\"jsonrpc\":\"2.0\",\"id\":{s},\"result\":{s}}}", .{ id_raw, result_json });
    }
};

// ---------------------------------------------------------------- tests

const TestCtx = struct {
    fn getStatusJson(_: *anyopaque, alloc: Allocator) Allocator.Error![]u8 {
        return alloc.dupe(u8, "{\"phase\":\"online\",\"host_impl\":\"zig\",\"version\":\"0.1.0\",\"uptime_s\":5,\"rss_mb\":42,\"threads\":3,\"pid\":4242}");
    }
};

test "rpc ok: real status route returns provider result" {
    const alloc = std.testing.allocator;
    var ctx: TestCtx = .{};
    const d = Dispatcher{ .alloc = alloc, .provider = .{ .ctx = @ptrCast(&ctx), .getStatusJson = TestCtx.getStatusJson } };
    const resp = try d.dispatch("{\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"/v1/agents/status\",\"params\":{}}");
    defer alloc.free(resp);
    try std.testing.expect(std.mem.indexOf(u8, resp, "\"result\":{\"phase\":\"online\"") != null);
    try std.testing.expect(std.mem.indexOf(u8, resp, "\"id\":7") != null);
    try std.testing.expect(std.mem.indexOf(u8, resp, "\"host_impl\":\"zig\"") != null);
}

test "rpc unknown method -> -32601" {
    const alloc = std.testing.allocator;
    var ctx: TestCtx = .{};
    const d = Dispatcher{ .alloc = alloc, .provider = .{ .ctx = @ptrCast(&ctx), .getStatusJson = TestCtx.getStatusJson } };
    const resp = try d.dispatch("{\"jsonrpc\":\"2.0\",\"id\":\"abc\",\"method\":\"/v1/nope\",\"params\":{}}");
    defer alloc.free(resp);
    try std.testing.expect(std.mem.indexOf(u8, resp, "\"code\":-32601") != null);
    try std.testing.expect(std.mem.indexOf(u8, resp, "\"id\":\"abc\"") != null);
}

test "rpc invalid params -> -32602" {
    const alloc = std.testing.allocator;
    var ctx: TestCtx = .{};
    const d = Dispatcher{ .alloc = alloc, .provider = .{ .ctx = @ptrCast(&ctx), .getStatusJson = TestCtx.getStatusJson } };
    const resp = try d.dispatch("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"/v1/agents/status\",\"params\":\"bogus\"}");
    defer alloc.free(resp);
    try std.testing.expect(std.mem.indexOf(u8, resp, "\"code\":-32602") != null);
}

test "rpc malformed json -> -32700, no crash" {
    const alloc = std.testing.allocator;
    const d = Dispatcher{ .alloc = alloc };
    const resp = try d.dispatch("{not json at all");
    defer alloc.free(resp);
    try std.testing.expect(std.mem.indexOf(u8, resp, "\"code\":-32700") != null);
    try std.testing.expect(std.mem.indexOf(u8, resp, "\"id\":null") != null);

    const resp2 = try d.dispatch("[1,2,3]");
    defer alloc.free(resp2);
    try std.testing.expect(std.mem.indexOf(u8, resp2, "\"code\":-32600") != null);
}

test "rpc missing method -> -32600" {
    const alloc = std.testing.allocator;
    const d = Dispatcher{ .alloc = alloc };
    const resp = try d.dispatch("{\"jsonrpc\":\"2.0\",\"id\":3,\"params\":{}}");
    defer alloc.free(resp);
    try std.testing.expect(std.mem.indexOf(u8, resp, "\"code\":-32600") != null);
}
