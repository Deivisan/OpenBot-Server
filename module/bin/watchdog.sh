#!/system/bin/sh
# watchdog — ressuscita o host OpenBot headless se ele cair.
#
# Não briga com o dono: com manual-stop gravado (botão "Desligar") ou com o
# autostart desligado, ele fica quieto. Um só watchdog por vez (lock por mkdir,
# portátil no mksh do Android).
MODDIR=$(cd "${0%/*}/.." 2>/dev/null && pwd)
[ -n "$MODDIR" ] || MODDIR=/data/adb/modules/OpenBot
STATE=${OPENBOT_MODULE_STATE:-/data/adb/openbot}
INTERVAL=${OPENBOT_WATCHDOG_INTERVAL:-60}
RECHECK=${OPENBOT_WATCHDOG_RECHECK:-5}
CTL=$MODDIR/bin/openbotctl
LOCK=$STATE/watchdog.lock

mkdir -p "$STATE" 2>/dev/null

if ! mkdir "$LOCK" 2>/dev/null; then
  old=$(cat "$STATE/watchdog.pid" 2>/dev/null)
  if [ -n "$old" ] && kill -0 "$old" 2>/dev/null; then
    exit 0
  fi
  rm -rf "$LOCK" 2>/dev/null
  mkdir "$LOCK" 2>/dev/null || exit 0
fi
echo $$ > "$STATE/watchdog.pid"
trap 'rm -rf "$LOCK"; rm -f "$STATE/watchdog.pid"' EXIT
trap 'exit 0' INT TERM

log() { echo "$(date '+%F %T') watchdog: $*" >> "$STATE/module.log"; }
log "iniciado (pid $$, intervalo ${INTERVAL}s)"

enabled() {
  [ "$(cat "$STATE/autostart" 2>/dev/null || echo 1)" != 0 ] &&
    [ ! -e "$STATE/manual-stop" ] &&
    [ -x "${ARCH_ROOT:-/data/arch}/usr/bin/env" ]
}

probe() {
  timeout 15 sh "$CTL" status 2>/dev/null | awk -F= '
    $1 == "running" { running = $2 }
    $1 == "control_ok" { control = $2 }
    $1 == "pid" { pid = $2 }
    END {
      if (running == "0") print "down"
      else if (running == "1" && control == "0" && pid ~ /^[1-9][0-9]*$/) print "hung:" pid
      else if (running == "1" && control == "1") print "healthy"
      else print "unknown"
    }'
}

wait_cycles=0
backoff=0
last_hung=
while :; do
  sleep "$INTERVAL"
  enabled || { wait_cycles=0; backoff=0; last_hung=; continue; }
  status=$(probe)
  case "$status" in
    healthy) wait_cycles=0; backoff=0; last_hung=; continue ;;
    down) action=on; last_hung= ;;
    hung:*) action=restart ;;
    *) last_hung=; continue ;; # No control probe: never restart on a guess.
  esac
  if [ "$wait_cycles" -gt 0 ]; then
    wait_cycles=$((wait_cycles - 1))
    continue
  fi
  sleep "$RECHECK"
  enabled || continue
  [ "$status" = "$(probe)" ] || { last_hung=; continue; }
  enabled || continue
  # Give a newly started host a full interval before replacing a live PID.
  if [ "$action" = restart ] && [ "${last_hung:-}" != "$status" ]; then
    last_hung=$status
    continue
  fi
  last_hung=
  log "host $status; action=$action"
  timeout 150 sh "$CTL" "$action" >> "$STATE/module.log" 2>&1
  log "action=$action exit=$?"
  # Back off even when `start` briefly succeeded but the next probe finds
  # the process gone again. A healthy socket resets the cooldown.
  if [ "$backoff" -eq 0 ]; then backoff=1
  elif [ "$backoff" -lt 8 ]; then backoff=$((backoff * 2))
  fi
  wait_cycles=$backoff
done
