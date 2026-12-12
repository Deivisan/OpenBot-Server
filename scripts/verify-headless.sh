#!/bin/bash
# verify-headless — everything that can be proven on this machine, in one command.
#
#   scripts/verify-headless.sh                 # all deterministic gates for this branch's mode
#   scripts/verify-headless.sh --fast          # rust: skip remote-e2e + fork gates (inner loop)
#                                              # bun: does NOT skip fork gates (they are the gate)
#   scripts/verify-headless.sh --with-agent    # rust only: real-provider e2e (opt-in); bun: SKIP
#   scripts/verify-headless.sh --fork DIR      # also the Bun host gates (worktree of the fork)
#
# Modes (branch-aware):
#   OPENBOT_VERIFY_MODE=bun|rust|auto   # explicit override (default: auto = detect)
#   auto: branch bun|bun/* -> bun; rust|rust/*|master -> rust; any other branch ->
#     bun when local branch `bun` is an ancestor of HEAD, else rust. No git -> rust.
#   bun mode: skips every rust/* step with explicit SKIP (cargo build/clippy/test/fmt,
#     capability-routes vs rpc.rs, smoke, acp, remote-e2e, with-agent); keeps shell
#     syntax, painel, controller status, host-mode, memory-check and, with --fork,
#     overlay check + Bun gates (quality incl. registered gates 13-18, bridge,
#     remote-host). --fast semantics in bun mode: ignored for fork gates; without
#     --fork it only runs the light steps above.
#   rust mode (master/rust): previous behaviour intact.
#
# What runs here is provider-free and network-free. Anything that needs the phone
# (chroot, KSU, battery, LMK, network switch) is in docs/test-gates/01-device-inventory.md.
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
RUST="$ROOT/rust/openbot-headlessd"
WITH_AGENT=0
FAST=0
FORK=""

while [ $# -gt 0 ]; do
  case "$1" in
    --fast) FAST=1 ;;
    --with-agent) WITH_AGENT=1 ;;
    --fork) shift; FORK=${1:-} ;;
    -h|--help) sed -n '2,23p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "verify-headless: argumento inválido: $1" >&2; exit 2 ;;
  esac
  shift
done

# Mode: env override wins; auto detects from branch/ancestry (see header).
VERIFY_MODE=${OPENBOT_VERIFY_MODE:-auto}
case "$VERIFY_MODE" in
  bun|rust|auto) ;;
  *) echo "verify-headless: OPENBOT_VERIFY_MODE inválido: $VERIFY_MODE (use bun|rust|auto)" >&2; exit 2 ;;
esac
MODE_SOURCE="OPENBOT_VERIFY_MODE=$VERIFY_MODE"
if [ "$VERIFY_MODE" = auto ]; then
  branch=$(git -C "$ROOT" rev-parse --abbrev-ref HEAD 2>/dev/null || true)
  case "$branch" in
    bun|bun/*) VERIFY_MODE=bun; MODE_SOURCE="branch $branch" ;;
    rust|rust/*|master) VERIFY_MODE=rust; MODE_SOURCE="branch $branch" ;;
    *)
      if git -C "$ROOT" rev-parse --verify -q refs/heads/bun >/dev/null 2>&1 \
        && git -C "$ROOT" merge-base --is-ancestor bun HEAD 2>/dev/null; then
        VERIFY_MODE=bun; MODE_SOURCE="bun ancestor of HEAD (branch ${branch:-detached})"
      else
        VERIFY_MODE=rust; MODE_SOURCE="default rust (branch ${branch:-detached/no-git})"
      fi
      ;;
  esac
fi
printf 'verify-headless: mode=%s (%s)\n' "$VERIFY_MODE" "$MODE_SOURCE"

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
if printf '%s' "$json" | python3 -c 'import json,sys; d=json.load(sys.stdin); assert "running" in d and "stale" in d and d["control_ok"] in ("0","1")' 2>/dev/null; then
  ok "status --json é JSON válido com os campos novos"
else
  no "invalid status --json (payload omitted)"
fi
if bash "$ROOT/scripts/test-control-status.bash"; then
  ok "control socket and stale cache"
else
  no "control socket and stale cache"
fi

step "memory budget (guard #6; SKIP sem host rodando)"
if MEMORY_CHECK_INTERVAL=2 sh "$ROOT/scripts/memory-check.sh"; then
  ok "memory-check dentro do orçamento (ou SKIP sem host)"
else
  no "memory-check: host acima do orçamento de memória"
fi

step "host mode (bun é o padrão nesta branch)"
hm=$(mktemp -d)
mkdir -p "$hm/etc"
printf '%s\n' '# base' 'OPENBOT_HEADLESS_WORKDIR=/opt/openbot' >"$hm/etc/openbot-headless.conf"
if OPENBOT_ROOT="$hm" OPENBOT_HOST_MODE_NO_RESTART=1 sh "$ROOT/scripts/openbot-host-mode" bun >/dev/null 2>&1 \
  && [ "$(readlink "$hm/etc/openbot-headless.conf")" = "$hm/etc/openbot-headless-bun.conf" ] \
  && ! grep -q '^OPENBOT_HEADLESS_HOST_BIN=' "$hm/etc/openbot-headless-bun.conf" \
  && grep -q '^OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd$' "$hm/etc/openbot-headless-rust.conf" \
  && grep -q '^OPENBOT_HEADLESS_WORKDIR=/opt/openbot$' "$hm/etc/openbot-headless-rust.conf"; then
  ok "bun cria os dois confs e aponta o vivo para bun (padrão)"
else
  no "host mode bun não produziu o estado esperado"
fi
if OPENBOT_ROOT="$hm" OPENBOT_HOST_MODE_NO_RESTART=1 sh "$ROOT/scripts/openbot-host-mode" rust >/dev/null 2>&1 \
  && [ "$(readlink "$hm/etc/openbot-headless.conf")" = "$hm/etc/openbot-headless-rust.conf" ] \
  && grep -q '^OPENBOT_HEADLESS_HOST_BIN=' "$hm/etc/openbot-headless-rust.conf" \
  && ! grep -q '^OPENBOT_HEADLESS_HOST_BIN=' "$hm/etc/openbot-headless-bun.conf"; then
  ok "rust (arquivado) troca só o symlink (bun.conf preservado sem HOST_BIN)"
else
  no "host mode rust não trocou o symlink"
fi
rm -rf "$hm"

if [ "$VERIFY_MODE" = rust ]; then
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
  if python3 "$ROOT/scripts/check-capability-routes.py" --rpc "$RUST/src/rpc.rs" --protocol "$contracts"; then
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
if ( cd "$RUST" && sh tests/smoke.sh >"$smoke_log" 2>&1 ); then
  ok "smoke.sh ($(grep -c '^ok' "$smoke_log") checks)"
else
  no "smoke.sh"; tail -n 15 "$smoke_log"
fi
rm -f "$smoke_log"

step "rust ACP (acp.sh, agente falso)"
( cd "$RUST" && sh tests/acp.sh >/dev/null 2>&1 ) && ok "acp.sh" || no "acp.sh"

if [ "$FAST" = 0 ]; then
  step "rust remote e2e (local signal)"
  e2e_log=$(mktemp)
  if ( cd "$RUST" && sh tests/remote-e2e.sh >"$e2e_log" 2>&1 ); then
    ok "remote-e2e.sh"
  else
    no "remote-e2e.sh"; tail -n 25 "$e2e_log"
  fi
  rm -f "$e2e_log"
fi

if [ "$WITH_AGENT" = 1 ]; then
  step "rust e2e com provider real (opt-in)"
  e2e_log=$(mktemp)
  if ( cd "$RUST" && sh tests/e2e-agent.sh >"$e2e_log" 2>&1 ); then
    ok "e2e-agent.sh"; tail -n 3 "$e2e_log"
  else
    no "e2e-agent.sh"; tail -n 15 "$e2e_log"
  fi
  rm -f "$e2e_log"
fi
else
  step "rust steps (bun mode: Rust arquivado nesta branch)"
  echo "SKIP cargo build --release --bins --examples (bun mode)"
  echo "SKIP cargo clippy -D warnings (bun mode)"
  echo "SKIP capability routes (self-test + check vs rpc.rs) (bun mode)"
  echo "SKIP cargo test (bun mode)"
  echo "SKIP cargo fmt --check (bun mode)"
  echo "SKIP smoke.sh (bun mode)"
  echo "SKIP acp.sh (bun mode)"
  echo "SKIP remote-e2e.sh (bun mode)"
  if [ "$WITH_AGENT" = 1 ]; then
    echo "SKIP e2e-agent.sh (--with-agent pedido, mas Rust arquivado em bun mode)"
  else
    echo "SKIP e2e-agent.sh (bun mode; --with-agent é opt-in de rust mode)"
  fi
fi

# Fork gates: rust mode mantém o comportamento atual (--fast pula); bun mode
# roda sempre que --fork é dado — lá eles são O gate (--fast é ignorado).
run_fork_gates=0
if [ -n "$FORK" ]; then
  if [ "$VERIFY_MODE" = bun ] || [ "$FAST" = 0 ]; then
    run_fork_gates=1
  else
    echo "SKIP fork gates (--fast em rust mode; em bun mode --fast não pula)"
  fi
fi

if [ "$run_fork_gates" = 1 ]; then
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
