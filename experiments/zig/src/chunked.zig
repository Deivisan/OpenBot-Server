//! Chunked transfer with per-chunk SHA-256 (60 KiB chunks, the size
//! the file-transfer path uses): hash a buffer/file chunk by chunk,
//! reassemble, and verify every chunk digest.

const std = @import("std");
const Allocator = std.mem.Allocator;
const capi = @import("capi.zig");

pub const CHUNK_SIZE: usize = 60 * 1024;

pub fn hashChunk(data: []const u8) [32]u8 {
    var digest: [32]u8 = undefined;
    std.crypto.hash.sha2.Sha256.hash(data, &digest, .{});
    return digest;
}

pub fn hexDigestAlloc(alloc: Allocator, digest: [32]u8) ![]u8 {
    const hexdig = "0123456789abcdef";
    var out: [64]u8 = undefined;
    for (digest, 0..) |b, i| {
        out[i * 2] = hexdig[b >> 4];
        out[i * 2 + 1] = hexdig[b & 0x0f];
    }
    return alloc.dupe(u8, &out);
}

/// Append the SHA-256 of every CHUNK_SIZE slice of `data` to `out`.
pub fn hashBufferChunked(alloc: Allocator, data: []const u8, out: *std.ArrayList([32]u8)) !void {
    var off: usize = 0;
    while (off < data.len) {
        const end = @min(off + CHUNK_SIZE, data.len);
        try out.append(alloc, hashChunk(data[off..end]));
        off = end;
    }
    if (data.len == 0) try out.append(alloc, hashChunk(data));
}

pub fn verifyBuffer(data: []const u8, expected: []const [32]u8) bool {
    var off: usize = 0;
    var idx: usize = 0;
    if (data.len == 0) {
        return expected.len == 1 and std.mem.eql(u8, &expected[0], &hashChunk(data));
    }
    while (off < data.len) : (idx += 1) {
        if (idx >= expected.len) return false;
        const end = @min(off + CHUNK_SIZE, data.len);
        if (!std.mem.eql(u8, &expected[idx], &hashChunk(data[off..end]))) return false;
        off = end;
    }
    return idx == expected.len;
}

/// Deterministic pseudo-random fill (LCG) for tests/fixtures.
pub fn fillLcg(buf: []u8, state: *u32) void {
    var s = state.*;
    for (buf) |*b| {
        s = s *% 1664525 +% 1013904223;
        b.* = @truncate(s >> 24);
    }
    state.* = s;
}

/// Write `data` to `fd` in CHUNK_SIZE pieces. Returns chunk count.
pub fn writeDataChunked(fd: capi.fd_t, data: []const u8) !usize {
    if (data.len == 0) return 0;
    var count: usize = 0;
    var off: usize = 0;
    while (off < data.len) {
        const end = @min(off + CHUNK_SIZE, data.len);
        try capi.writeAllFd(fd, data[off..end]);
        count += 1;
        off = end;
    }
    return count;
}

/// Read a whole file in CHUNK_SIZE pieces, appending each chunk's
/// SHA-256 to `hashes_out` and the reassembled bytes to the result.
/// Caller owns both the returned slice and the list contents' buffer.
pub fn readFileChunked(alloc: Allocator, path: [*:0]const u8, hashes_out: *std.ArrayList([32]u8)) ![]u8 {
    const fd = capi.open(path, capi.O_RDONLY, 0);
    if (fd < 0) return error.IoFailed;
    defer _ = capi.close(fd);
    var result: std.ArrayList(u8) = .empty;
    errdefer result.deinit(alloc);
    var buf: [CHUNK_SIZE]u8 = undefined;
    while (true) {
        var filled: usize = 0;
        while (filled < buf.len) {
            const n = capi.readFd(fd, buf[filled..]) catch return error.IoFailed;
            if (n == 0) break;
            filled += n;
        }
        if (filled == 0) break;
        try hashes_out.append(alloc, hashChunk(buf[0..filled]));
        try result.appendSlice(alloc, buf[0..filled]);
        if (filled < buf.len) break;
    }
    return result.toOwnedSlice(alloc);
}

// ---------------------------------------------------------------- tests

test "chunked+sha256 round-trip: 1 MiB LCG in memory" {
    const alloc = std.testing.allocator;
    const data = try alloc.alloc(u8, 1024 * 1024);
    defer alloc.free(data);
    var state: u32 = 0x12345678;
    fillLcg(data, &state);

    var hashes: std.ArrayList([32]u8) = .empty;
    defer hashes.deinit(alloc);
    try hashBufferChunked(alloc, data, &hashes);
    // ceil(1048576 / 61440) = 18 chunks (17 full + 1 partial).
    try std.testing.expectEqual(@as(usize, 18), hashes.items.len);
    try std.testing.expect(verifyBuffer(data, hashes.items));

    // Corruption must be detected.
    data[700_000] ^= 0xff;
    try std.testing.expect(!verifyBuffer(data, hashes.items));
    data[700_000] ^= 0xff;
    try std.testing.expect(verifyBuffer(data, hashes.items));

    const hex = try hexDigestAlloc(alloc, hashes.items[0]);
    defer alloc.free(hex);
    try std.testing.expectEqual(@as(usize, 64), hex.len);
}

test "chunked+sha256 round-trip: via temp file" {
    const alloc = std.testing.allocator;
    const dir: [*:0]const u8 = "/tmp/opencode/zig-proto-test";
    _ = capi.mkdir(dir, 0o755); // EEXIST is fine

    const data = try alloc.alloc(u8, 1024 * 1024);
    defer alloc.free(data);
    var state: u32 = 0xdeadbeef;
    fillLcg(data, &state);

    const path: [*:0]const u8 = "/tmp/opencode/zig-proto-test/chunk1m.bin";
    const wfd = capi.open(path, capi.O_WRONLY | capi.O_CREAT | capi.O_TRUNC, 0o644);
    try std.testing.expect(wfd >= 0);
    const written_chunks = try writeDataChunked(wfd, data);
    try std.testing.expectEqual(@as(usize, 18), written_chunks);
    _ = capi.close(wfd);

    var file_hashes: std.ArrayList([32]u8) = .empty;
    defer file_hashes.deinit(alloc);
    const back = try readFileChunked(alloc, path, &file_hashes);
    defer alloc.free(back);
    try std.testing.expectEqualSlices(u8, data, back);
    try std.testing.expect(verifyBuffer(back, file_hashes.items));

    var mem_hashes: std.ArrayList([32]u8) = .empty;
    defer mem_hashes.deinit(alloc);
    try hashBufferChunked(alloc, data, &mem_hashes);
    try std.testing.expectEqualSlices([32]u8, mem_hashes.items, file_hashes.items);
}
