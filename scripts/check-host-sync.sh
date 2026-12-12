#!/bin/bash
# check-host-sync — is the Bun host fork still a clean, additive overlay?
#
#   scripts/check-host-sync.sh [--repo DIR] [--branch NAME] [--base REF] [--max-behind N] [--json]
#
# The Bun host lives in the fork (Deivisan/openbot) because it imports ~12k files of
# upstream. The rule in docs/REPOS.md is: the fork may ONLY add files — the moment it
# edits a file that upstream owns, every sync becomes a conflict. This script proves it.
#
# The base is the commit the branch was built on: upstream/main when it is an
# ancestor, otherwise the branch's nearest release tag (upstream rewrites its
# history). `--base` overrides it.
#
# Exit codes: 0 clean (or behind within --max-behind), 1 drift, 2 usage/error.
set -uo pipefail

REPO="${OPENBOT_FORK_DIR:-$HOME/Projetos/openbot}"
BRANCH="headless-server-mode-0850"
MAX_BEHIND=""
JSON=0
NO_FETCH=0
BASE=""

while [ $# -gt 0 ]; do
  case "$1" in
    --repo) shift; REPO=${1:-} ;;
    --branch) shift; BRANCH=${1:-} ;;
    --base) shift; BASE=${1:-} ;;
    --max-behind) shift; MAX_BEHIND=${1:-} ;;
    --no-fetch) NO_FETCH=1 ;;
    --json) JSON=1 ;;
    -h|--help) sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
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
# The overlay must be measured against the commit the branch was actually
# built on. When upstream history is rewritten (force-pushed release line),
# upstream/main is no longer an ancestor and the merge-base is ancient; the
# branch's nearest release tag is the real base then. `--base` overrides.
base_ref=$BASE
comparable=1
if [ -z "$base_ref" ]; then
  if git merge-base --is-ancestor upstream/main "origin/$BRANCH" 2>/dev/null; then
    base_ref=upstream/main
  else
    base_ref=$(git describe --tags --abbrev=0 --match 'v*' "origin/$BRANCH" 2>/dev/null || true)
    comparable=0
    [ -n "$base_ref" ] || base_ref=upstream/main
  fi
elif ! git rev-parse --verify --quiet "$base_ref^{commit}" >/dev/null; then
  echo "check-host-sync: base inválida: $base_ref" >&2
  exit 2
fi
base_head=$(git rev-parse --short "$base_ref") || exit 2
counts=$(git rev-list --left-right --count "origin/$BRANCH...$base_ref" 2>/dev/null) || exit 2
ahead=${counts%%[[:space:]]*}
behind=${counts##*[[:space:]]}
lag=""
[ "$comparable" = 1 ] || lag="unknown (base is a release tag, not current upstream/main)"

# Every path the overlay touches must be one we own. Anything else is an upstream file
# the fork modified — the one thing that turns a 5-minute sync into a day of conflicts.
allowed='^(packages/server-headless/|\.github/workflows/headless\.yml$|bun\.lock$|docs/|changelog\.d/)'
touched=$(git diff --name-only "$base_ref...origin/$BRANCH" 2>/dev/null)
foreign=$(printf '%s\n' "$touched" | grep -Ev "$allowed" | grep -v '^$' || true)
foreign_count=$(printf '%s\n' "$foreign" | grep -c . || true)
overlay_count=$(printf '%s\n' "$touched" | grep -c . || true)

status="ok"
reason=""
if [ "$foreign_count" -gt 0 ]; then
  status="drift"
  reason="o fork modifica arquivos do upstream"
elif [ "$comparable" = 1 ] && [ -n "$MAX_BEHIND" ] && [ "$behind" -gt "$MAX_BEHIND" ]; then
  status="behind"
  reason="fork $behind commits atrás do upstream (limite $MAX_BEHIND)"
fi

if [ "$JSON" = 1 ]; then
  printf '{"repo":"%s","branch":"%s","head":"%s","upstream":"%s","base":"%s","ahead":%s,"behind":%s,"lag":"%s","overlay_files":%s,"foreign_files":%s,"status":"%s"}\n' \
    "$REPO" "$BRANCH" "$head" "$upstream_head" "$base_head" "$ahead" "$behind" "$lag" "$overlay_count" "$foreign_count" "$status"
else
  printf 'repo       : %s\n' "$REPO"
  printf 'branch     : %s @ %s\n' "$BRANCH" "$head"
  printf 'upstream   : main @ %s\n' "$upstream_head"
  printf 'base       : %s @ %s\n' "$base_ref" "$base_head"
  printf 'posição    : %s à frente, %s atrás%s\n' "$ahead" "$behind" "${lag:+ — $lag}"
  printf 'overlay    : %s arquivos\n' "$overlay_count"
  if [ "$foreign_count" -gt 0 ]; then
    printf 'ARQUIVOS DO UPSTREAM MODIFICADOS (%s):\n' "$foreign_count"
    printf '%s\n' "$foreign"
  fi
  printf 'status     : %s%s\n' "$status" "${reason:+ — $reason}"
fi

[ "$status" = ok ] || exit 1
