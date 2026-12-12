#!/usr/bin/env bash
# Go server-mode gate. Works on the PC (16 cores) and on the phone
# (Termux/Arch proot); picks GOMAXPROCS/taskset automatically.
#
#   scripts/go-gate.sh          # gofmt + vet + test
#   scripts/go-gate.sh --full   # + build hostd, capability dump, parity ruler
#   scripts/go-gate.sh --fast   # gofmt + vet + test (same as default, explicit)
#
# Exit code is non-zero on the first failing step.
set -euo pipefail

ROOT=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
GO_DIR="$ROOT/go"
MODE=${1:---fast}

if [ "$MODE" != "--fast" ] && [ "$MODE" != "--full" ]; then
  echo "usage: $0 [--fast|--full]" >&2
  exit 2
fi

# Environment: phone => 2 procs pinned to the little cluster; PC => 8 procs.
if [ -d /sys/class/thermal ] && [ "$(nproc)" -le 8 ]; then
  HOST=phone
  export GOMAXPROCS=2
  if command -v taskset >/dev/null 2>&1; then
    RUN=(taskset -c 0-3)
  else
    RUN=()
  fi
else
  HOST=pc
  export GOMAXPROCS=8
  RUN=()
fi

step() {
  local name=$1
  shift
  local start
  start=$(date +%s)
  printf '\n== %s ==\n' "$name"
  "$@"
  printf '   %s: %ss\n' "$name" "$(( $(date +%s) - start ))"
}

cd "$GO_DIR"

echo "host=$HOST nproc=$(nproc) GOMAXPROCS=$GOMAXPROCS"

# gofmt: fail if any file is unformatted (paths from the orchestrator contract).
UNFMT=$(gofmt -l .)
if [ -n "$UNFMT" ]; then
  echo "gofmt: files need formatting:" >&2
  echo "$UNFMT" >&2
  exit 1
fi
echo "gofmt: clean"

step "go mod verify" go mod verify
step "go vet ./..." "${RUN[@]}" go vet ./...
step "go test ./... -count=1" "${RUN[@]}" go test ./... -count=1

if [ "$MODE" = "--full" ]; then
  OUT=${TMPDIR:-/tmp}/opencode
  mkdir -p "$OUT"
  step "go build hostd" "${RUN[@]}" go build -trimpath -o "$OUT/go-hostd" ./cmd/openbot-go-hostd
  step "build linux/arm64" "${RUN[@]}" env GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o "$OUT/go-hostd-arm64" ./cmd/openbot-go-hostd

  D=$(mktemp -d)
  W=$(mktemp -d)
  trap 'rm -rf "$D" "$W"' EXIT
  dump_caps() {
    OPENBOT_HEADLESS_USER_DATA="$D" OPENBOT_HEADLESS_WORKDIR="$W" \
      "$OUT/go-hostd" --dump-capabilities > "$OUT/caps.txt"
  }
  step "capability dump" dump_caps

  step "parity coverage" python3 "$ROOT/scripts/go-capability-coverage.py" "$OUT/caps.txt" --min-p9 124 --min-p10 179 --expect-p9-total 135 --expect-p10-total 196
fi

echo
echo "gate ok ($HOST, $MODE)"
