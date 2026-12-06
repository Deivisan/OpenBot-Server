#!/bin/sh
# Installs the Rust host and prints the two variables the controller needs.
#   sh install.sh                      # binary next to this script
#   sh install.sh path/to/openbot-headlessd
set -e
here=$(cd "$(dirname "$0")" && pwd)

[ "$(id -u)" -eq 0 ] || { echo "run as root (or with sudo): this writes /usr/local/bin" >&2; exit 1; }

bin=${1:-$here/openbot-headlessd}
[ -f "$bin" ] || bin=$here/target/release/openbot-headlessd
[ -f "$bin" ] || { echo "openbot-headlessd binary not found next to $here" >&2; exit 1; }

install -Dm755 "$bin" /usr/local/bin/openbot-headlessd

echo "openbot-headlessd installed in /usr/local/bin/openbot-headlessd"
echo
echo "Add to /etc/openbot-headless.conf (or export before start):"
echo "  OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd"
echo "  OPENBOT_HEADLESS_ACP_BIN=/usr/local/bin/opencode   # the agent, still TypeScript"
echo
echo "Then, with the usual module/controller installed:"
echo "  openbot-headless start && openbot-headless status --json"
