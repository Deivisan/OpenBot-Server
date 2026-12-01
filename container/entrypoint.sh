#!/bin/sh
# Prepara os diretórios e sobe o host headless do OpenBot.
set -eu
CTRL="${OPENBOT_HEADLESS_CONTROL_DIR:-/run/openbot-headless}"
DATA="${OPENBOT_HEADLESS_USER_DATA:-/data}"
WORKDIR="${OPENBOT_HEADLESS_WORKDIR:-/app}"

mkdir -p "$CTRL" "$DATA"
chmod 700 "$CTRL" 2>/dev/null || true

echo "OpenBot Android Server · container"
echo "workdir : $WORKDIR"
echo "userData: $DATA"
echo "control : $CTRL/control.sock"
echo "model   : ${OPENBOT_HEADLESS_MODEL:-default}"

cd "$WORKDIR"
exec bun run packages/server-headless/src/main.ts
