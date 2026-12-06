#!/bin/sh
# Installs the Rust host (and, when present next to it, the updated controller).
#   sudo sh install.sh                         # files next to this script
#   sudo sh install.sh ./openbot-headlessd-…   # explicit binary
set -e
here=$(cd "$(dirname "$0")" && pwd)

[ "$(id -u)" -eq 0 ] || { echo "run as root (or with sudo): this writes /usr/local/bin" >&2; exit 1; }

bin=${1:-$here/openbot-headlessd}
[ -f "$bin" ] || bin=$here/target/release/openbot-headlessd
[ -f "$bin" ] || { echo "openbot-headlessd binary not found next to $here" >&2; exit 1; }

install -Dm755 "$bin" /usr/local/bin/openbot-headlessd
echo "openbot-headlessd installed in /usr/local/bin/openbot-headlessd"

# The controller needs to know two hosts (Bun and Rust): the new one finds the
# Rust pidfile and cmdline, stops it, and keeps working with the Bun host.
if [ -f "$here/openbot-headless" ]; then
  if [ -f /usr/local/bin/openbot-headless ]; then
    backup="/usr/local/bin/openbot-headless.bak.$(date +%Y%m%d%H%M%S)"
    cp -a /usr/local/bin/openbot-headless "$backup"
    echo "previous controller saved as $backup"
  fi
  install -Dm755 "$here/openbot-headless" /usr/local/bin/openbot-headless
  echo "controller updated in /usr/local/bin/openbot-headless"
fi

echo
echo "Add to /etc/openbot-headless.conf (or export before start):"
echo "  OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd"
echo "  OPENBOT_HEADLESS_ACP_BIN=$(command -v opencode 2>/dev/null || echo /usr/local/bin/opencode)"
echo
echo "Then, with the usual module/controller installed:"
echo "  openbot-headless start && openbot-headless status --json"
echo
echo "Running it by hand? Use setsid so a later 'openbot-headless stop' signals"
echo "only the host group:"
echo "  setsid env OPENBOT_HEADLESS_CONTROL_DIR=/run/openbot-headlessd-test \\"
echo "    OPENBOT_HEADLESS_WORKDIR=/opt/openbot \\"
echo "    OPENBOT_HEADLESS_ACP_BIN=… /usr/local/bin/openbot-headlessd"
