#!/system/bin/sh
# uninstall — derruba o host e o vigia antes de o módulo sair do aparelho.
MODDIR=${0%/*}
CTL="$MODDIR/bin/openbotctl"
STATE=/data/adb/openbot

# 'off' sabe parar tanto pelo chroot quanto pelo /proc do Android (kill_tree).
[ -x "$CTL" ] && sh "$CTL" off >> "$STATE/module.log" 2>&1

if [ -r "$STATE/watchdog.pid" ]; then
  kill -TERM "$(cat "$STATE/watchdog.pid" 2>/dev/null)" 2>/dev/null || true
  sleep 1
  kill -KILL "$(cat "$STATE/watchdog.pid" 2>/dev/null)" 2>/dev/null || true
fi
rm -rf "$STATE/watchdog.lock" 2>/dev/null
rm -f "$STATE/watchdog.pid" "$STATE/manual-stop" "$STATE/restart-watchdog.sh" 2>/dev/null
exit 0
