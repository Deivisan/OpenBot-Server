#!/bin/bash
# check-host-sync — is the Bun host fork still a clean, additive overlay?
#
#   scripts/check-host-sync.sh [--repo DIR] [--branch NAME] [--base REF]
#                              [--max-behind N] [--json] [--no-fetch]
#
# The Bun host lives in the fork (Deivisan/openbot) because it imports ~12k files of
# upstream. The rule in docs/REPOS.md is: the fork may ONLY add files. The single
# exception is the two-line bridge P0 patches in src/backend/browser-*.ts (known
# patches, listed below) and the changelog entry; any *new* edited upstream file is
# drift and fails the check.
#
# The overlay is measured from the last upstream base the branch merged (the second
# parent of its latest merge commit, or --base). Comparing against upstream/main is
# wrong once main diverges from the release tag: releases ship as tags, not as main.
#
# Exit codes: 0 clean (or behind within --max-behind), 1 drift, 2 usage/error.
set -uo pipefail

REPO="${OPENBOT_FORK_DIR:-$HOME/Projetos/openbot}"
BRANCH="headless-server-mode-0850"
BASE=""
MAX_BEHIND=""
JSON=0
NO_FETCH=0

while [ $# -gt 0 ]; do
  case "$1" in
    --repo) shift; REPO=${1:-} ;;
    --branch) shift; BRANCH=${1:-} ;;
    --base) shift; BASE=${1:-} ;;
    --max-behind) shift; MAX_BEHIND=${1:-} ;;
    --no-fetch) NO_FETCH=1 ;;
    --json) JSON=1 ;;
    -h|--help) sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "check-host-sync: argumento inválido: $1" >&2; exit 2 ;;
  esac
  shift
done

[ -n "$(git -C "$REPO" rev-parse --git-dir 2>/dev/null)" ] ||
  { echo "check-host-sync: $REPO não é um repositório git" >&2; exit 2; }
cd "$REPO" || exit 2

for remote in origin upstream; do
  git remote get-url "$remote" >/dev/null 2>&1 ||
    { echo "check-host-sync: remoto '$remote' ausente em $REPO" >&2; exit 2; }
done

if [ "$NO_FETCH" = 0 ]; then
  git fetch --quiet origin "+refs/heads/$BRANCH:refs/remotes/origin/$BRANCH" || exit 2
  git fetch --quiet upstream "+refs/heads/main:refs/remotes/upstream/main" || exit 2
fi

head=$(git rev-parse --short "origin/$BRANCH" 2>/dev/null) || exit 2
upstream_head=$(git rev-parse --short upstream/main 2>/dev/null) || exit 2

# Base: explicit --base, else the newest upstream release tag merged into the
# branch, else the second parent of the branch's latest merge commit.
if [ -z "$BASE" ]; then
  latest_tag=$(git for-each-ref --sort=-v:refname --format='%(refname:short)' 'refs/tags/v*' 2>/dev/null | head -1)
  if [ -n "$latest_tag" ] && git merge-base --is-ancestor "$latest_tag" "origin/$BRANCH" 2>/dev/null; then
    BASE=$latest_tag
  else
    BASE=$(git log -1 --merges --format='%P' "origin/$BRANCH" 2>/dev/null | awk '{print $2}')
    [ -n "$BASE" ] || BASE=$(git merge-base "origin/$BRANCH" upstream/main 2>/dev/null)
  fi
fi
[ -n "$BASE" ] || { echo "check-host-sync: não achei a base upstream; use --base" >&2; exit 2; }
base_short=$(git rev-parse --short "$BASE") || exit 2

# Behind: release lag (base..newest tag), not main's dev commits. --max-behind
# only applies when a newer release tag is an ancestor of main (or unknown base).
latest_tag=$(git for-each-ref --sort=-v:refname --format='%(refname:short)' 'refs/tags/v*' 2>/dev/null | head -1)
behind=0
behind_ref=""
if [ -n "$latest_tag" ] && [ "$latest_tag" != "$BASE" ] && git merge-base --is-ancestor "$BASE" "$latest_tag" 2>/dev/null; then
  behind=$(git rev-list --count "$BASE..$latest_tag" 2>/dev/null || echo 0)
  behind_ref=$latest_tag
fi

# Every path the overlay touches must be one we own. Known upstream patches are
# the bridge P0s (two small edits) and their changelog entry; anything else is
# new drift.
allowed='^(packages/server-headless/|\.github/workflows/headless\.yml$|bun\.lock$|docs/)'
known='^(changelog\.d/|src/backend/browser-cdp\.ts$|src/backend/browser-host\.ts$)'
touched=$(git diff --name-only "$BASE..origin/$BRANCH" 2>/dev/null)
overlay_count=$(printf '%s\n' "$touched" | grep -c . || true)
modified=$(printf '%s\n' "$touched" | grep -Ev "$allowed" | grep -v '^$' || true)
known_files=$(printf '%s\n' "$modified" | grep -E "$known" || true)
known_count=$(printf '%s\n' "$known_files" | grep -c . || true)
foreign=$(printf '%s\n' "$modified" | grep -Ev "$known" || true)
foreign_count=$(printf '%s\n' "$foreign" | grep -c . || true)

status="ok"
reason=""
if [ "$foreign_count" -gt 0 ]; then
  status="drift"
  reason="o fork modifica arquivos do upstream (não listados como patch conhecido)"
elif [ -n "$MAX_BEHIND" ] && [ "$behind" -gt "$MAX_BEHIND" ]; then
  status="behind"
  reason="fork $behind commits atrás do release $behind_ref (limite $MAX_BEHIND)"
fi

if [ "$JSON" = 1 ]; then
  printf '{"repo":"%s","branch":"%s","head":"%s","base":"%s","upstream":"%s","latest_tag":"%s","behind":%s,"overlay_files":%s,"known_patches":%s,"foreign_files":%s,"status":"%s"}\n' \
    "$REPO" "$BRANCH" "$head" "$base_short" "$upstream_head" "${latest_tag:-}" "$behind" "$overlay_count" "$known_count" "$foreign_count" "$status"
else
  printf 'repo       : %s\n' "$REPO"
  printf 'branch     : %s @ %s\n' "$BRANCH" "$head"
  printf 'base       : %s\n' "$base_short"
  printf 'upstream   : main @ %s (info only)\n' "$upstream_head"
  printf 'release    : %s\n' "${latest_tag:-none}"
  printf 'lag        : %s commits atrás do release\n' "$behind"
  printf 'overlay    : %s arquivos\n' "$overlay_count"
  if [ "$known_count" -gt 0 ]; then
    printf 'PATCHES CONHECIDOS (%s):\n' "$known_count"
    printf '%s\n' "$known_files"
  fi
  if [ "$foreign_count" -gt 0 ]; then
    printf 'ARQUIVOS DO UPSTREAM MODIFICADOS (%s):\n' "$foreign_count"
    printf '%s\n' "$foreign"
  fi
  printf 'status     : %s%s\n' "$status" "${reason:+ — $reason}"
fi

[ "$status" = ok ] || exit 1
