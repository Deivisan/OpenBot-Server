#!/usr/bin/env bash
# Exercise the real cache and serializers without contacting a live host.
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export OPENBOT_HEADLESS_CONFIG=/dev/null OPENBOT_HEADLESS_RUNTIME="$tmp"
export OPENBOT_HEADLESS_USER_DATA="$tmp" OPENBOT_PERSIST_DIR="$tmp"
source "$(dirname "$0")/../bun/openbot-headless" help >/dev/null

bun_pid() { [[ $alive == 1 ]] && echo "$$"; }
tree_metrics() { echo '0 0'; }
socket_status() { [[ $responding == 1 ]] && printf 'server=online\naccount=signed_out\n'; }
check() {
  local alive=$1 responding=$2
  cmd_status --json | python3 -c '
import json, sys
d = json.load(sys.stdin)
actual = [d[k] for k in ("running", "control_ok", "stale")]
if actual != sys.argv[1:]:
    sys.exit(f"unexpected status: {actual}")
print("running/control_ok/stale:", *actual)
' "$alive" "$responding" "$3"
}
check 1 0 0  # no cache
check 1 1 0  # fresh
check 1 0 1  # cached
check 0 0 0  # dead PID takes precedence over cache
check 1 1 0  # recovered
