#!/bin/bash
# verify-go — the Go host gates in one command.
#
#   scripts/verify-go.sh            # all Go gates
#   scripts/verify-go.sh --fast     # skip the linux/arm64 cross-compile
#   scripts/verify-go.sh --fork DIR # also check the extras capabilities
#                                   # against the fork contracts
#
# Mirrors scripts/verify-headless.sh (step/ok/no, one gate per step, exit
# 1 on any failure) for the Go front: gofmt, go build, go vet, go test
# (hermetic), the in-process capability guard, and the linux/arm64 device
# binary (same artifact the `go` CI workflow uploads). Provider-free and
# network-free: the tests are hermetic (no dials, no device).
#
# VM note: Go sees nproc=4 but the runtime quota is 1.5 CPU, so this
# gate defaults to GOMAXPROCS=1 and `go test -p 1` to bound peak RSS.
# Override with GOMAXPROCS=<n> in the environment when the machine is
# bigger. The CI workflow (.github/workflows/go.yml) runs the same gates
# without the single-job limit.
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
GO_DIR="$ROOT/go"
: "${GOMAXPROCS:=1}"
export GOMAXPROCS
FAST=0
FORK=""

while [ $# -gt 0 ]; do
  case "$1" in
    --fast) FAST=1 ;;
    --fork) shift; FORK=${1:-} ;;
    -h|--help) sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "verify-go: argumento inválido: $1" >&2; exit 2 ;;
  esac
  shift
done

fail=0
STEP_START=$SECONDS
step() { printf '\n== %s\n' "$*"; STEP_START=$SECONDS; }
ok() { printf 'PASS %s (%ss)\n' "$*" "$((SECONDS - STEP_START))"; }
no() { printf 'FAIL %s (%ss)\n' "$*" "$((SECONDS - STEP_START))"; fail=1; }

step "shell syntax"
if bash -n "$0"; then
  ok "verify-go.sh parseia"
else
  no "bash -n $0"
fi

step "go toolchain"
if go version >/dev/null 2>&1; then
  ok "$(go version)"
else
  no "go não encontrado no PATH (esperado: ~/sdk/go1.27.5/bin)"
fi

step "gofmt"
unformatted=$(cd "$GO_DIR" && gofmt -l .)
if [ -z "$unformatted" ]; then
  ok "gofmt -l vazio"
else
  no "arquivos sem formatação:"
  printf '%s\n' "$unformatted"
fi

step "go build"
if (cd "$GO_DIR" && go build ./... >/dev/null 2>&1); then
  ok "go build ./..."
else
  no "go build ./..."
fi

step "go vet"
if (cd "$GO_DIR" && go vet ./... >/dev/null 2>&1); then
  ok "go vet ./..."
else
  no "go vet ./..."
  (cd "$GO_DIR" && go vet ./... 2>&1 | head -n 15)
fi

step "go test (hermético)"
test_log=$(mktemp)
if (cd "$GO_DIR" && go test -p 1 -count=1 ./... >"$test_log" 2>&1); then
  count=$(grep -c '^ok[[:space:]]' "$test_log" || true)
  ok "go test -p 1 -count=1 ./... (${count} pacotes)"
else
  no "go test ./..."
  tail -n 15 "$test_log"
fi
rm -f "$test_log"

step "capability guard"
guard_log=$(mktemp)
if (cd "$GO_DIR" && go test -count=1 -run 'TestCapabilityGuard' ./internal/extras/ >"$guard_log" 2>&1); then
  ok "extras: nenhuma capability anunciada sem handler"
else
  no "capability guard (extras)"
  tail -n 15 "$guard_log"
fi
rm -f "$guard_log"

step "testes herméticos (sem rede)"
# The Go tests must not dial anything: no network clients, no
# listeners, no device addresses in the test files.
if grep -rInE 'net\.Dial|http\.Get|http\.Post|ListenAndServe|127\.0\.0\.1|localhost:[0-9]' \
    "$GO_DIR"/internal/extras "$GO_DIR"/internal/store "$GO_DIR"/internal/teamapi \
    --include='*_test.go' >/dev/null 2>&1; then
  no "teste com acesso à rede encontrado"
  grep -rInE 'net\.Dial|http\.Get|http\.Post|ListenAndServe|127\.0\.0\.1|localhost:[0-9]' \
    "$GO_DIR"/internal/extras "$GO_DIR"/internal/store "$GO_DIR"/internal/teamapi \
    --include='*_test.go' | head -n 10
else
  ok "nenhum dial/listener nos testes de extras/store/teamapi"
fi

if [ "$FAST" = 0 ]; then
  step "cross-compile linux/arm64 (binário do aparelho)"
  arm_dir=$(mktemp -d)
  arm_log=$(mktemp)
  if (cd "$GO_DIR" && GOOS=linux GOARCH=arm64 go build -o "$arm_dir/openbot-go-hostd" ./cmd/openbot-go-hostd >"$arm_log" 2>&1); then
    size=$(stat -c %s "$arm_dir/openbot-go-hostd")
    ok "openbot-go-hostd-arm64 (${size} bytes)"
  else
    no "cross-compile linux/arm64"
    tail -n 15 "$arm_log"
  fi
  rm -rf "$arm_dir" "$arm_log"
fi

if [ -n "$FORK" ]; then
  step "extras capabilities vs contratos do fork ($FORK)"
  contracts="$FORK/packages/contracts/src/team-protocol"
  missing=0
  # The capabilities the extras package announces (extras.Capabilities):
  # each one must have its contract file in the fork, and the ones it
  # deliberately does NOT announce must have a contract too (they exist,
  # they are just not served by this host yet).
  for name in dashboard-v1 sidebar-pins-v1 sidebar-folders-v1 library-folders-v1 \
              agent-publish-v1 agent-install-v1 agent-import-v1 hermes-import-v1; do
    if [ ! -f "$contracts/$name.ts" ]; then
      echo "falta o contrato: $contracts/$name.ts" >&2
      missing=1
    fi
  done
  if [ "$missing" = 0 ]; then
    ok "8 contratos do extras presentes no fork"
  else
    no "contratos do extras ausentes no fork"
  fi
fi

printf '\n'
if [ "$fail" = 0 ]; then
  echo "VERIFY PASS"
else
  echo "VERIFY FAILED"
  exit 1
fi
