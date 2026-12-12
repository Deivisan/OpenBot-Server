#!/bin/bash
# verify-headless — everything that can be proven on this machine, in one command.
#
#   scripts/verify-headless.sh                 # all deterministic gates
#   scripts/verify-headless.sh --fast          # skip remote-e2e (inner loop)
#   scripts/verify-headless.sh --with-agent    # also e2e with a real provider (opt-in)
#   scripts/verify-headless.sh --fork DIR      # also the Bun host gates (worktree of the fork)
#
# What runs here is provider-free and network-free. Anything that needs the phone
# (chroot, KSU, battery, LMK, network switch) is in docs/test-gates/01-device-inventory.md.
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
RUST="$ROOT/rust/openbot-headlessd"
# Local gate: use every core explicitly. CI pins CARGO_BUILD_JOBS=1
# (.github/workflows/ci.yml) to bound peak RSS on the runner; the PC
# gate must not inherit that (or a stray env) and crawl single-core.
: "${CARGO_BUILD_JOBS:=$(nproc 2>/dev/null || echo 1)}"
export CARGO_BUILD_JOBS
WITH_AGENT=0
FAST=0
FORK=""

while [ $# -gt 0 ]; do
  case "$1" in
    --fast) FAST=1 ;;
    --with-agent) WITH_AGENT=1 ;;
    --fork) shift; FORK=${1:-} ;;
    -h|--help) sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "verify-headless: argumento inválido: $1" >&2; exit 2 ;;
  esac
  shift
done

fail=0
STEP_START=$SECONDS
step() { printf '\n== %s\n' "$*"; STEP_START=$SECONDS; }
ok() { printf 'PASS %s (%ss)\n' "$*" "$((SECONDS - STEP_START))"; }
no() { printf 'FAIL %s (%ss)\n' "$*" "$((SECONDS - STEP_START))"; fail=1; }

step "shell syntax"
for f in "$ROOT/bun/openbot-headless" "$ROOT"/bun/*.sh "$ROOT"/module/bin/* "$ROOT"/module/*.sh "$ROOT"/scripts/*; do
  [ -f "$f" ] || continue
  case "$f" in
    *openbot-headless|*.sh) ;;
    *) continue ;;
  esac
  case "$f" in
    */openbot-headless) bash -n "$f" || { no "bash -n $f"; continue; } ;;
    *) sh -n "$f" || { no "sh -n $f"; continue; } ;;
  esac
done
[ "$fail" = 0 ] && ok "scripts parseiam"

step "painel (sintaxe do JS inline)"
panel_out=$(mktemp)
python3 - "$ROOT/module/webroot/index.html" "$panel_out" <<'PY'
import re, sys
html = open(sys.argv[1], encoding="utf-8").read()
blocks = re.findall(r"<script[^>]*>(.*?)</script>", html, re.S)
open(sys.argv[2], "w", encoding="utf-8").write("\n;\n".join(blocks))
PY
if command -v bun >/dev/null 2>&1; then
  if bun build --no-bundle "$panel_out" --outfile=/dev/null >/dev/null 2>&1; then
    ok "painel transpila"
  else
    no "painel não transpila"
  fi
else
  echo "skip bun não encontrado"
fi
rm -f "$panel_out"

step "controller (status --json)"
json=$(bash "$ROOT/bun/openbot-headless" status --json 2>/dev/null)
if printf '%s' "$json" | python3 -c 'import json,sys; d=json.load(sys.stdin); assert "running" in d and "stale" in d' 2>/dev/null; then
  ok "status --json é JSON válido com os campos novos"
else
  no "status --json: $json"
fi

step "host mode (rust é o padrão)"
hm=$(mktemp -d)
mkdir -p "$hm/etc"
printf '%s\n' '# base' 'OPENBOT_HEADLESS_WORKDIR=/opt/openbot' >"$hm/etc/openbot-headless.conf"
if OPENBOT_ROOT="$hm" OPENBOT_HOST_MODE_NO_RESTART=1 sh "$ROOT/scripts/openbot-host-mode" rust >/dev/null 2>&1 \
  && [ "$(readlink "$hm/etc/openbot-headless.conf")" = "openbot-headless-rust.conf" ] \
  && grep -q '^OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd$' "$hm/etc/openbot-headless-rust.conf" \
  && ! grep -q '^OPENBOT_HEADLESS_HOST_BIN=' "$hm/etc/openbot-headless-bun.conf" \
  && grep -q '^OPENBOT_HEADLESS_WORKDIR=/opt/openbot$' "$hm/etc/openbot-headless-rust.conf"; then
  ok "rust cria os dois confs e aponta o vivo para rust"
else
  no "host mode rust não produziu o estado esperado"
fi
if OPENBOT_ROOT="$hm" OPENBOT_HOST_MODE_NO_RESTART=1 sh "$ROOT/scripts/openbot-host-mode" bun >/dev/null 2>&1 \
  && [ "$(readlink "$hm/etc/openbot-headless.conf")" = "openbot-headless-bun.conf" ] \
  && grep -q '^OPENBOT_HEADLESS_HOST_BIN=' "$hm/etc/openbot-headless-rust.conf"; then
  ok "bun troca só o symlink (rust.conf preservado)"
else
  no "host mode bun não trocou o symlink"
fi
rm -rf "$hm"

step "instalação e watchdog Android (raiz simulada)"
if sh "$ROOT/scripts/test-android-host.sh"; then
  ok "bundle de instalação e watchdog"
else
  no "bundle de instalação ou watchdog"
fi

step "rust build"
if (cd "$RUST" && cargo build --release --bins --examples >/dev/null 2>&1); then ok "cargo build --release --bins --examples"; else no "cargo build --release --bins --examples"; fi

step "rust clippy"
clippy_log=$(mktemp)
if (cd "$RUST" && cargo clippy --release --bins --examples -- -D warnings >"$clippy_log" 2>&1); then
  ok "cargo clippy -D warnings"
else
  no "cargo clippy -D warnings"
  tail -n 15 "$clippy_log"
fi
rm -f "$clippy_log"

step "capability routes"
if self_test_out=$(python3 "$ROOT/scripts/check-capability-routes.py" --self-test 2>&1); then
  ok "capability routes self-test"
else
  no "capability routes self-test"
  printf '%s\n' "$self_test_out"
fi
contracts=""
if [ -n "$FORK" ]; then
  contracts="$FORK/packages/contracts/src"
elif [ -n "${OPENBOT_CONTRACTS:-}" ]; then
  contracts="$OPENBOT_CONTRACTS"
else
  echo "SKIP capability routes (no fork)"
fi
if [ -n "$contracts" ]; then
  if python3 "$ROOT/scripts/check-capability-routes.py" --rpc "$RUST/crates/openbot-rpc/src/rpc.rs" --protocol "$contracts"; then
    ok "capability routes"
  else
    no "capability routes"
  fi
fi

step "rust unit tests (cargo test)"
test_log=$(mktemp)
if (cd "$RUST" && cargo test --release >"$test_log" 2>&1); then
  count=$(grep -c '^test .* ok$' "$test_log" || true)
  ok "cargo test (${count} tests)"
else
  no "cargo test"
  tail -n 15 "$test_log"
fi
rm -f "$test_log"

step "rust fmt"
if (cd "$RUST" && cargo fmt --all -- --check >/dev/null 2>&1); then
  ok "cargo fmt --check"
else
  no "cargo fmt --check"
  (cd "$RUST" && cargo fmt --all -- --check 2>&1 | head -n 10)
fi

[ -x "$RUST/target/release/openbot-headlessd" ] || { echo "sem binário; e2e e smoke não rodam" >&2; exit 1; }

step "rust contrato (smoke.sh)"
smoke_log=$(mktemp)
if ( cd "$RUST" && sh crates/openbot-headlessd/tests/smoke.sh >"$smoke_log" 2>&1 ); then
  ok "smoke.sh ($(grep -c '^ok' "$smoke_log") checks)"
else
  no "smoke.sh"; tail -n 15 "$smoke_log"
fi
rm -f "$smoke_log"

step "rust ACP (acp.sh, agente falso)"
( cd "$RUST" && sh crates/openbot-headlessd/tests/acp.sh >/dev/null 2>&1 ) && ok "acp.sh" || no "acp.sh"

if [ "$FAST" = 0 ]; then
  step "rust remote e2e (local signal)"
  e2e_log=$(mktemp)
  if ( cd "$RUST" && sh crates/openbot-headlessd/tests/remote-e2e.sh >"$e2e_log" 2>&1 ); then
    ok "remote-e2e.sh"
  else
    no "remote-e2e.sh"; tail -n 25 "$e2e_log"
  fi
  rm -f "$e2e_log"
fi

if [ "$WITH_AGENT" = 1 ]; then
  step "rust e2e com provider real (opt-in)"
  e2e_log=$(mktemp)
  if ( cd "$RUST" && sh crates/openbot-headlessd/tests/e2e-agent.sh >"$e2e_log" 2>&1 ); then
    ok "e2e-agent.sh"; tail -n 3 "$e2e_log"
  else
    no "e2e-agent.sh"; tail -n 15 "$e2e_log"
  fi
  rm -f "$e2e_log"
fi

if [ -n "$FORK" ] && [ "$FAST" = 0 ]; then
  step "fork é overlay aditivo ($FORK)"
  if "$ROOT/scripts/check-host-sync.sh" --repo "$FORK" --no-fetch >/dev/null 2>&1; then
    ok "overlay aditivo, sem arquivos do upstream modificados"
  else
    no "o fork modifica arquivos do upstream"
    "$ROOT/scripts/check-host-sync.sh" --repo "$FORK" --no-fetch | tail -n 8
  fi

  step "Bun host gates ($FORK)"
  for gate in quality-gates webrtc-bridge-check headless-remote-host-check; do
    if ( cd "$FORK" && bun "packages/server-headless/scripts/$gate.ts" >/dev/null 2>&1 ); then
      ok "$gate"
    else
      no "$gate"
    fi
  done
fi

printf '\n'
if [ "$fail" = 0 ]; then
  echo "VERIFY PASS"
else
  echo "VERIFY FAILED"
  exit 1
fi
