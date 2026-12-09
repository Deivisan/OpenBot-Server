//! Minimal libc FFI declarations used by the prototype.
//!
//! Zig 0.17.1 moved most socket/process wrappers out of `std.posix`
//! (they now live behind `std.Io`/io_uring interfaces), so this file
//! declares the handful of Linux libc entry points the prototype needs
//! directly, with fixed ABI types. This is deliberate and documented in
//! AGENT_CAPABILITY.md as the largest API surprise of the evaluation.

pub const fd_t = c_int;
pub const pid_t = c_int;
pub const socklen_t = u32;

pub const pollfd = extern struct {
    fd: fd_t,
    events: i16,
    revents: i16 = 0,
};
pub const POLLIN: i16 = 0x001;
pub const POLLOUT: i16 = 0x004;
pub const POLLERR: i16 = 0x008;
pub const POLLHUP: i16 = 0x010;

pub const timespec = extern struct {
    sec: i64,
    nsec: i64,
};
pub const CLOCK_MONOTONIC: c_int = 1;

pub const sockaddr_in = extern struct {
    family: u16,
    port: u16,
    addr: [4]u8,
    zero: [8]u8 = @splat(0),
};
pub const sockaddr_un = extern struct {
    family: u16,
    path: [108]u8,
};

pub const AF_UNIX: c_int = 1;
pub const AF_INET: c_int = 2;
pub const SOCK_STREAM: c_int = 1;
pub const SOL_SOCKET: c_int = 1;
pub const SO_REUSEADDR: c_int = 2;
pub const MSG_NOSIGNAL: c_int = 0x4000;

pub const O_RDONLY: c_int = 0;
pub const O_WRONLY: c_int = 1;
pub const O_RDWR: c_int = 2;
pub const O_CREAT: c_int = 0o100;
pub const O_TRUNC: c_int = 0o1000;

pub const SIGINT_NUM: c_int = 2;
pub const SIGKILL_NUM: c_int = 9;
pub const SIGTERM_NUM: c_int = 15;

pub const WNOHANG: c_int = 1;
pub const F_OK: c_int = 0;
pub const X_OK: c_int = 1;

pub extern "c" fn socket(domain: c_int, sock_type: c_int, protocol: c_int) c_int;
pub extern "c" fn bind(fd: fd_t, addr: *const anyopaque, len: socklen_t) c_int;
pub extern "c" fn listen(fd: fd_t, backlog: c_int) c_int;
pub extern "c" fn accept(fd: fd_t, addr: ?*anyopaque, len: ?*socklen_t) c_int;
pub extern "c" fn setsockopt(fd: fd_t, level: c_int, optname: c_int, optval: *const anyopaque, optlen: socklen_t) c_int;
pub extern "c" fn poll(fds: [*]pollfd, nfds: c_ulong, timeout: c_int) c_int;
pub extern "c" fn send(fd: fd_t, buf: [*]const u8, len: usize, flags: c_int) isize;
pub extern "c" fn read(fd: fd_t, buf: [*]u8, count: usize) isize;
pub extern "c" fn write(fd: fd_t, buf: [*]const u8, count: usize) isize;
pub extern "c" fn close(fd: fd_t) c_int;
pub extern "c" fn open(path: [*:0]const u8, flags: c_int, mode: c_uint) c_int;
pub extern "c" fn unlink(path: [*:0]const u8) c_int;
pub extern "c" fn mkdir(path: [*:0]const u8, mode: c_uint) c_int;
pub extern "c" fn access(path: [*:0]const u8, mode: c_int) c_int;
pub extern "c" fn clock_gettime(clk: c_int, tp: *timespec) c_int;
pub extern "c" fn nanosleep(req: *const timespec, rem: ?*timespec) c_int;
pub extern "c" fn fork() pid_t;
pub extern "c" fn execve(path: [*:0]const u8, argv: [*:null]const ?[*:0]const u8, envp: [*:null]const ?[*:0]const u8) c_int;
pub extern "c" fn waitpid(pid: pid_t, status: *c_int, options: c_int) pid_t;
pub extern "c" fn pipe(fds: *[2]fd_t) c_int;
pub extern "c" fn dup2(old_fd: fd_t, new_fd: fd_t) c_int;
pub extern "c" fn kill(pid: pid_t, sig: c_int) c_int;
pub extern "c" fn getpid() pid_t;
pub extern "c" fn _exit(status: c_int) noreturn;

pub fn nowMonotonic() timespec {
    var ts: timespec = undefined;
    _ = clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts;
}

pub fn monotonicMs(ts: timespec) i64 {
    return ts.sec * 1000 + @divTrunc(ts.nsec, 1_000_000);
}

pub fn nowMs() i64 {
    return monotonicMs(nowMonotonic());
}

/// Seconds of `now` after `start`, clamped at zero.
pub fn elapsedS(start: timespec, now: timespec) u64 {
    const diff_ns = (now.sec - start.sec) * 1_000_000_000 + (now.nsec - start.nsec);
    if (diff_ns <= 0) return 0;
    return @intCast(@divTrunc(diff_ns, 1_000_000_000));
}

pub const IoError = error{ IoFailed, BrokenPipe };

pub fn writeAllFd(fd: fd_t, bytes: []const u8) IoError!void {
    var off: usize = 0;
    while (off < bytes.len) {
        const n = write(fd, bytes.ptr + off, bytes.len - off);
        if (n < 0) return error.IoFailed;
        if (n == 0) return error.BrokenPipe;
        off += @intCast(n);
    }
}

/// Like writeAllFd but with MSG_NOSIGNAL, so a vanished peer cannot
/// kill the process with SIGPIPE.
pub fn sendAllFd(fd: fd_t, bytes: []const u8) IoError!void {
    var off: usize = 0;
    while (off < bytes.len) {
        const n = send(fd, bytes.ptr + off, bytes.len - off, MSG_NOSIGNAL);
        if (n < 0) return error.IoFailed;
        if (n == 0) return error.BrokenPipe;
        off += @intCast(n);
    }
}

pub fn readFd(fd: fd_t, buf: []u8) IoError!usize {
    const n = read(fd, buf.ptr, buf.len);
    if (n < 0) return error.IoFailed;
    return @intCast(n);
}

pub fn sleepMs(ms: i64) void {
    const req = timespec{ .sec = @divTrunc(ms, 1000), .nsec = (@mod(ms, 1000)) * 1_000_000 };
    _ = nanosleep(&req, null);
}

/// Exit code if the child exited normally, null otherwise.
pub fn exitCodeOf(status: c_int) ?i32 {
    if ((status & 0x7f) == 0) return (status >> 8) & 0xff;
    return null;
}

/// Terminating signal if the child was killed, null otherwise.
pub fn termSignalOf(status: c_int) ?c_int {
    const sig = status & 0x7f;
    if (sig != 0 and sig != 0x7f) return sig;
    return null;
}
