//! In-process event emitter: topic-filtered fan-out to subscribers.
//! Each subscriber owns dup'ed payloads in its queue; `deinit` on the
//! emitter (or `unsubscribe` on a subscriber) frees everything, which
//! the testing allocator verifies.

const std = @import("std");
const Allocator = std.mem.Allocator;

pub const Subscriber = struct {
    /// Owned dup of the topic filter, or null = receive everything.
    topic: ?[]const u8 = null,
    queue: std.ArrayList([]u8) = .empty,
    delivered: usize = 0,
};

pub const Emitter = struct {
    alloc: Allocator,
    subs: std.ArrayList(*Subscriber) = .empty,

    pub fn init(alloc: Allocator) Emitter {
        return .{ .alloc = alloc };
    }

    fn destroySub(self: *Emitter, sub: *Subscriber) void {
        for (sub.queue.items) |payload| self.alloc.free(payload);
        sub.queue.deinit(self.alloc);
        if (sub.topic) |t| self.alloc.free(t);
        self.alloc.destroy(sub);
    }

    pub fn deinit(self: *Emitter) void {
        for (self.subs.items) |sub| self.destroySub(sub);
        self.subs.deinit(self.alloc);
    }

    pub fn subscribe(self: *Emitter, topic: ?[]const u8) !*Subscriber {
        const sub = try self.alloc.create(Subscriber);
        errdefer self.alloc.destroy(sub);
        sub.* = .{};
        if (topic) |t| sub.topic = try self.alloc.dupe(u8, t);
        try self.subs.append(self.alloc, sub);
        return sub;
    }

    pub fn unsubscribe(self: *Emitter, target: *Subscriber) void {
        for (self.subs.items, 0..) |sub, i| {
            if (sub == target) {
                _ = self.subs.orderedRemove(i);
                self.destroySub(target);
                return;
            }
        }
    }

    /// Deliver a dup of `payload` to every matching subscriber.
    /// Returns how many subscribers received it.
    pub fn emit(self: *Emitter, topic: []const u8, payload: []const u8) !usize {
        var count: usize = 0;
        for (self.subs.items) |sub| {
            const matches = (sub.topic == null) or std.mem.eql(u8, sub.topic.?, topic);
            if (!matches) continue;
            const copy = try self.alloc.dupe(u8, payload);
            errdefer self.alloc.free(copy);
            try sub.queue.append(self.alloc, copy);
            sub.delivered += 1;
            count += 1;
        }
        return count;
    }
};

test "emitter fan-out by topic, ownership freed" {
    const alloc = std.testing.allocator;
    var em = Emitter.init(alloc);
    defer em.deinit();

    const all = try em.subscribe(null);
    const sub_a = try em.subscribe("chat.message");
    const sub_b = try em.subscribe("host.status");

    try std.testing.expectEqual(@as(usize, 2), try em.emit("chat.message", "hello-a"));
    try std.testing.expectEqual(@as(usize, 2), try em.emit("host.status", "online"));
    try std.testing.expectEqual(@as(usize, 1), try em.emit("other.topic", "nobody-but-all"));

    try std.testing.expectEqual(@as(usize, 3), all.queue.items.len);
    try std.testing.expectEqual(@as(usize, 1), sub_a.queue.items.len);
    try std.testing.expectEqual(@as(usize, 1), sub_b.queue.items.len);
    try std.testing.expectEqualStrings("hello-a", sub_a.queue.items[0]);
    try std.testing.expectEqualStrings("online", sub_b.queue.items[0]);
    try std.testing.expectEqual(@as(usize, 3), all.delivered);

    em.unsubscribe(sub_b);
    try std.testing.expectEqual(@as(usize, 1), try em.emit("host.status", "still-online"));
}
