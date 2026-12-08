#!/system/bin/sh
# webroot — o WebView do KernelSU lê a interface via root: dono 0:0, 755/644 e
# contexto system_file. Se o módulo for atualizado por adb push o contexto vira
# adb_data_file e a página abre EM BRANCO; auto-cura a cada boot.
MODDIR=${0%/*}
STATE=${OPENBOT_MODULE_STATE:-/data/adb/openbot}
LOG=$STATE/module.log

mkdir -p "$STATE" 2>/dev/null
chmod 755 "$STATE" 2>/dev/null

{
  echo "=== post-fs-data $(date '+%F %T') ==="
  W="$MODDIR/webroot"
  if [ -d "$W" ]; then
    chown -R 0:0 "$W" 2>/dev/null
    find "$W" -type d -exec chmod 755 {} + 2>/dev/null
    find "$W" -type f -exec chmod 644 {} + 2>/dev/null
    chcon -R u:object_r:system_file:s0 "$W" 2>/dev/null
    echo "  [ ok ] webroot (0:0, 755/644, system_file)"
  else
    echo "  [ aviso ] webroot ausente"
  fi
  # Os scripts do módulo precisam ser executáveis pelo shell root (zip de
  # terceiros nem sempre preserva o modo).
  chmod 755 "$MODDIR"/bin/* 2>/dev/null
  chmod 755 "$MODDIR"/service.sh "$MODDIR"/action.sh "$MODDIR"/uninstall.sh \
            "$MODDIR"/post-fs-data.sh 2>/dev/null
  # opencode.json holds provider apiKeys in plaintext (audit 2026-12-07 §5).
  # opencode itself writes the file, so this repo cannot set its mode at
  # creation; tighten it to 600 here at every boot instead. Best-effort:
  # the file may not exist yet on a fresh install, and a failure here must
  # never break the boot.
  _oc_json="${ARCH_ROOT:-/data/arch}/var/lib/openbot/.config/opencode/opencode.json"
  if [ -f "$_oc_json" ]; then
    if chmod 600 "$_oc_json" 2>/dev/null; then
      echo "  [ ok ] opencode.json 600"
    else
      echo "  [ aviso ] opencode.json sem 600"
    fi
  fi
  echo "=== fim ==="
} >> "$LOG" 2>&1

exit 0
