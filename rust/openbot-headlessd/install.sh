#!/bin/sh
# Installs the Rust host and the controller from the checkout or a release bundle.
#   sudo sh install.sh                         # files next to this script
#   sudo sh install.sh ./openbot-headlessd-…   # explicit binary
set -e
here=$(cd "$(dirname "$0")" && pwd)
root=${OPENBOT_ROOT:-}

if [ -z "$root" ]; then
  [ "$(id -u)" -eq 0 ] || { echo "run as root inside the Arch chroot" >&2; exit 1; }
fi

bin=${1:-}
if [ -z "$bin" ]; then
  bin=$here/openbot-headlessd
  [ -f "$bin" ] || bin=$here/target/release/openbot-headlessd
fi
[ -f "$bin" ] || { echo "openbot-headlessd binary not found next to $here" >&2; exit 1; }

install -Dm755 "$bin" "$root/usr/local/bin/openbot-headlessd"
echo "openbot-headlessd installed in $root/usr/local/bin/openbot-headlessd"

# The controller needs to know two hosts (Bun and Rust): the new one finds the
# Rust pidfile and cmdline, stops it, and keeps working with the Bun host.
controller_installer=$here/controller-install.sh
[ -f "$controller_installer" ] || controller_installer=$here/../../bun/install.sh
if [ -f "$controller_installer" ] || [ -f "$here/openbot-headless" ]; then
  controller="$root/usr/local/bin/openbot-headless"
  if [ -f "$controller" ]; then
    backup="$controller.bak.$(date +%Y%m%d%H%M%S)"
    cp -an "$controller" "$backup"
    echo "previous controller saved as $backup"
  fi
  if [ -f "$controller_installer" ]; then
    OPENBOT_ROOT="$root" sh "$controller_installer"
  else
    install -Dm755 "$here/openbot-headless" "$controller"
  fi
fi

if [ ! -d "$root/opt/openbot" ]; then
  if [ -z "$root" ] && id openbot >/dev/null 2>&1; then
    install -d -m755 -o openbot -g "$(id -gn openbot)" /opt/openbot
  else
    install -d -m755 "$root/opt/openbot"
  fi
fi
if [ -z "$root" ] && ! id openbot >/dev/null 2>&1; then
  echo "Create the openbot service user and give it write access to the workdir before starting." >&2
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
