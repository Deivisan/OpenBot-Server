#!/system/bin/sh
# Garante UM watchdog com o código atual (sem casar com o próprio shell).
for p in $(ps -A -o pid=,args= 2>/dev/null | awk '$0 ~ /sh \/data\/adb\/modules\/OpenBot\/bin\/watchdog\.sh/ {print $1}'); do
  [ "$p" = "$$" ] && continue
  kill -9 "$p" 2>/dev/null
done
sleep 1
rm -rf /data/adb/openbot/watchdog.lock /data/adb/openbot/watchdog.pid 2>/dev/null
setsid nohup sh /data/adb/modules/OpenBot/bin/watchdog.sh >/dev/null 2>&1 &
sleep 1
echo "watchdog pid=$(cat /data/adb/openbot/watchdog.pid 2>/dev/null)"
ps -A -o pid=,args= 2>/dev/null | awk '$0 ~ /OpenBot\/bin\/watchdog\.sh/ {print "vivo: " $0}'
