#!/system/bin/sh
# service — sobe o host OpenBot headless no boot (a menos que o dono tenha
# desligado pela WebUI). Idempotente: openbot-headless start trava e reusa.
MODDIR=${0%/*}
STATE=${OPENBOT_MODULE_STATE:-/data/adb/openbot}
ARCH=${ARCH_ROOT:-/data/arch}
ENTER=/usr/local/bin/openbot-headless
LOG=$STATE/module.log

mkdir -p "$STATE" 2>/dev/null
exec >> "$LOG" 2>&1
echo "=== service $(date '+%F %T') ==="

# CPU governor: sugov_ext when the kernel offers it (stock schedutil stays as
# the fallback). Best-effort at boot — a denied /sys write never fails the boot.
for g in /sys/devices/system/cpu/cpu[0-9]*/cpufreq/scaling_governor; do
  [ -f "$g" ] || continue
  grep -qw sugov_ext "${g%/*}/scaling_available_governors" 2>/dev/null && echo sugov_ext > "$g" 2>/dev/null || true
done

# GPU devfreq cap (thermal, owner decision 2026-12-08): sustained junction
# temps sit in the 80s under load; capping the Mali max_freq at 450 MHz
# (of 520) pulls the GPU die down with a small sustained-perf cost. The
# ROM powerhal/LineageParts restores max_freq within seconds (measured:
# 520->450 oscillation under a 20s loop), so the loop runs every 2s — the
# write sticks until the next restore, and 2s keeps the cap ~always on.
# CPU scaling_max_freq is NOT capped here: the MTK powerhal owns it
# outright (writes revert instantly, even a 0.2s loop-writer), and the
# 119C passive thermal trips have no cooling bindings to act on. The
# honest CPU lever is keeping our own heavy jobs off the prime core
# (taskset) — see AGENTS.local.md. Backgrounded like the other boot
# daemons; runs regardless of the host autostart toggle below.
(
  while true; do
    cur=$(cat /sys/class/devfreq/13000000.mali/max_freq 2>/dev/null)
    [ "$cur" != "450000000" ] && echo 450000000 > /sys/class/devfreq/13000000.mali/max_freq 2>/dev/null
    sleep 2
  done
) >/dev/null 2>&1 &

[ "$(cat "$STATE/autostart" 2>/dev/null || echo 1)" = 0 ] && { echo "autostart desligado"; exit 0; }
[ -e "$STATE/manual-stop" ] && { echo "stop manual ativo"; exit 0; }

i=0
while [ "$(getprop sys.boot_completed)" != "1" ] && [ "$i" -lt 300 ]; do sleep 1; i=$((i + 1)); done
sleep 12

i=0
while [ ! -x "$ARCH/usr/bin/env" ] && [ "$i" -lt 60 ]; do sleep 1; i=$((i + 1)); done
if [ ! -x "$ARCH/usr/bin/env" ]; then
  echo "chroot ausente em $ARCH; nada a fazer"
  exit 0
fi

# O módulo ArchLinux monta /proc /sys /dev etc.; se a marca não estiver lá,
# pede o reparo antes de entrar.
if [ ! -e "$ARCH/run/.devsan-mounts-ok" ] && [ -x /data/adb/modules/ArchLinux/bin/archctl ]; then
  echo "pedindo reparo das montagens ao módulo ArchLinux"
  sh /data/adb/modules/ArchLinux/bin/archctl repair --quiet
fi

# /run é tmpfs: recria o runtime do host headless antes do start. O binário
# também faz isso (ensure_dirs), mas aqui é defesa em profundidade caso uma
# versão antiga do openbot-headless esteja instalada.
mkdir -p "$ARCH/run/openbot-headless" 2>/dev/null || true

echo "start $(date '+%F %T')"
timeout 120 chroot "$ARCH" /usr/bin/env -i \
  HOME=/root \
  PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  "$ENTER" start
rc=$?
echo "start rc=$rc $(date '+%F %T')"

# Vigia: se o host cair, sobe de novo (respeita manual-stop/autostart).
# Sobe mesmo quando o start desta rodada falhou: o chroot pode demorar a montar
# e o vigia tenta de novo (com o guarda de chroot dele).
if [ -r "$STATE/watchdog.pid" ] && kill -0 "$(cat "$STATE/watchdog.pid" 2>/dev/null)" 2>/dev/null; then
  echo "watchdog já ativo (pid $(cat "$STATE/watchdog.pid"))"
else
  setsid nohup sh "$MODDIR/bin/watchdog.sh" >/dev/null 2>&1 &
  echo "watchdog iniciado (start rc=$rc)"
fi
echo "fim $(date '+%F %T')"
