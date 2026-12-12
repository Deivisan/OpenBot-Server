#!/usr/bin/env bash
# Build the Go host for the phone (linux/arm64), without deploying or
# touching a running host. Prints the artifact path, checksum and the
# manual install commands from docs/go-scope-and-phone-2026-12-09.md.
#
#   scripts/go-phone-build.sh [out]
#
# Default out: /tmp/opencode/openbot-go-hostd-linux-arm64
# No auto-update: this script never copies to /data/arch, never restarts
# the host and never switches openbot-host-mode.
set -euo pipefail

ROOT=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
VERSION=$(tr -d '[:space:]' < "$ROOT/go/VERSION")
OUT=${1:-/tmp/opencode/openbot-go-hostd-v${VERSION}-linux-arm64}

mkdir -p "$(dirname "$OUT")"

if [ -d /sys/class/thermal ] && [ "$(nproc)" -le 8 ]; then
  export GOMAXPROCS=2
  RUN=(taskset -c 0-3)
else
  export GOMAXPROCS=8
  RUN=()
fi

cd "$ROOT/go"
echo "building linux/arm64 (CGO_ENABLED=0) -> $OUT"
"${RUN[@]}" env CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$OUT" ./cmd/openbot-go-hostd

echo "artifact: $OUT"
ls -lh "$OUT"
sha256sum "$OUT"
echo
cat <<'EOF'
Instalar no celular (root, chroot Arch em /data/arch) — manual:

  cp /data/arch/usr/local/bin/openbot-go-hostd \
     /root/openbot-backup-go-hostd-$(date +%s) 2>/dev/null || true
  cp <artifact> /data/arch/usr/local/bin/openbot-go-hostd
  chmod 755 /data/arch/usr/local/bin/openbot-go-hostd
  openbot-host-mode go
  openbot-headless status --json

Validar sem derrubar:

  curl --unix-socket /run/openbot-headless/control.sock http://openbot/v1/status

Rollback: openbot-host-mode bun
EOF
