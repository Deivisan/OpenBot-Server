#!/bin/sh
# Sequential small builds: Debug + ReleaseSmall, tests, sizes/times.
# Memory discipline: refuse to build with <3 GiB available.
set -eu
cd "$(dirname "$0")/.."
ZIG="${ZIG:-$HOME/.local/bin/zig}"
mkdir -p /tmp/opencode/zig-proto-test results
LOG=results/proto-build.log
: > "$LOG"

avail_kb=$(awk '/MemAvailable/{print $2}' /proc/meminfo)
echo "MemAvailable: ${avail_kb} kB"
if [ "$avail_kb" -lt 3145728 ]; then
  echo "REFUSING to build: MemAvailable < 3 GiB" | tee -a "$LOG"
  exit 1
fi

now_ms() { date +%s%3N; }

run_timed() {
  label="$1"; shift
  start=$(now_ms)
  echo "+ $label: $*" | tee -a "$LOG"
  "$@" 2>&1 | tee -a "$LOG"
  end=$(now_ms)
  echo "${label}_ms=$((end - start))" | tee -a "$LOG"
}

"$ZIG" version | tee -a "$LOG"
run_timed test "$ZIG" build test --summary all
run_timed debug "$ZIG" build -Doptimize=Debug
cp zig-out/bin/openbot-headlessd /tmp/opencode/zig-proto-test/openbot-headlessd-debug
run_timed release_small "$ZIG" build -Doptimize=ReleaseSmall
cp zig-out/bin/openbot-headlessd /tmp/opencode/zig-proto-test/openbot-headlessd-small

for f in /tmp/opencode/zig-proto-test/openbot-headlessd-debug /tmp/opencode/zig-proto-test/openbot-headlessd-small; do
  size=$(stat -c %s "$f")
  echo "binary $f size_bytes=$size" | tee -a "$LOG"
done
echo "smoke version:" | tee -a "$LOG"
/tmp/opencode/zig-proto-test/openbot-headlessd-small version 2>&1 | tee -a "$LOG"
echo "smoke acp-probe cat:" | tee -a "$LOG"
/tmp/opencode/zig-proto-test/openbot-headlessd-small acp-probe cat 2>&1 | tee -a "$LOG"
echo "DONE" | tee -a "$LOG"
