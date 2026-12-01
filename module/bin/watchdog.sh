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
trap 'rm -rf "$LOCK"; rm -f "$STATE/watchdog.pid"' EXIT INT TERM

log() { echo "$(date '+%F %T') watchdog: $*" >> "$STATE/module.log"; }
log "iniciado (pid $$, intervalo ${INTERVAL}s)"

while :; do
  sleep "$INTERVAL"
  [ "$(cat "$STATE/autostart" 2>/dev/null || echo 1)" = 0 ] && continue
  [ -e "$STATE/manual-stop" ] && continue
  [ -x "${ARCH_ROOT:-/data/arch}/usr/bin/env" ] || continue   # chroot fora: nada a fazer
  running=$(timeout 15 sh "$CTL" status 2>/dev/null | awk -F= '$1=="running"{print $2; exit}')
  if [ "$running" != 1 ]; then
    # segunda opinião: um start em andamento pode levar ~45 s até abrir o socket.
    # Sem isso o vigia subia um host POR CIMA do que estava nascendo (dois pids).
    sleep 5
    again=$(timeout 15 sh "$CTL" status 2>/dev/null | awk -F= '$1=="running"{print $2; exit}')
    if [ "$again" = 1 ]; then
      log "status instavel (running='${running:-?}' -> '$again'); nada a fazer"
      continue
    fi
    log "host parado (running='${running:-?}'); subindo"
    timeout 150 sh "$CTL" on >> "$STATE/module.log" 2>&1
    log "resultado: $(tail -n 1 "$STATE/module.log" 2>/dev/null)"
  fi
done
