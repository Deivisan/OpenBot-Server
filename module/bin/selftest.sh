#!/system/bin/sh
# selftest — verifica o host OpenBot headless depois de uma atualização.
#
# Somente leitura: não reinicia o host, não escreve configuração, não baixa
# nada e não exige rede. Cada verificação imprime "ok   <nome>" ou
# "falha <nome>: <motivo>"; o script sai 1 se qualquer uma falhar, 0 se
# todas passarem. Última linha: "selftest: N ok, M falhas".
set -u

MODDIR=$(cd "${0%/*}/.." 2>/dev/null && pwd)
[ -n "$MODDIR" ] || MODDIR=/data/adb/modules/OpenBot
STATE=${OPENBOT_MODULE_STATE:-/data/adb/openbot}

# Raiz do chroot, como no openbotctl: ARCH_ROOT, senão /data/arch se existir,
# senão vazio (o Android não-populado não tem chroot nenhum).
if [ -n "${ARCH_ROOT:-}" ]; then
  ARCH=$ARCH_ROOT
elif [ -d /data/arch ]; then
  ARCH=/data/arch
else
  ARCH=
fi
ENTER=${OPENBOT_HEADLESS_ENTRY:-/usr/local/bin/openbot-headless}
RUNDIR=${OPENBOT_CTL_RUNTIME:-${ARCH:+$ARCH/run/openbot-headless}}
[ -n "$RUNDIR" ] || RUNDIR=/run/openbot-headless
SOCK=$RUNDIR/control.sock
# O mesmo ambiente que o openbotctl usa para entrar no chroot.
ENV_PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

inside() { # caminho dentro do chroot -> caminho visto do Android
  case "$1" in
    /*) printf '%s%s\n' "$ARCH" "$1" ;;
    *)  printf '%s/%s\n' "$ARCH" "$1" ;;
  esac
}

active_host_impl() { # live conf -> rust|bun|go (same mapping as openbotctl)
  local link
  link=$(readlink "$ARCH/etc/openbot-headless.conf" 2>/dev/null)
  case "$link" in
    *-go.conf|*openbot-go*) echo go ;;
    *-rust.conf|*openbot-headlessd*) echo rust ;;
    *-bun.conf|*server-headless*) echo bun ;;
    *) echo bun ;;
  esac
}

ok_n=0
falha_n=0
ok() { ok_n=$((ok_n + 1)); printf 'ok   %s\n' "$1"; }
falha() { falha_n=$((falha_n + 1)); printf 'falha %s: %s\n' "$1" "$2"; }

CTL_BIN=$(inside "$ENTER")
HOST_IMPL=$(active_host_impl)
case "$HOST_IMPL" in
  go) HOST_BIN=${OPENBOT_GO_HOST_BIN:-/usr/local/bin/openbot-go-hostd} ;;
  bun) HOST_BIN=${OPENBOT_BUN_BIN:-/usr/local/bin/bun} ;;
  *) HOST_BIN=${OPENBOT_HEADLESS_HOST_BIN:-/usr/local/bin/openbot-headlessd} ;;
esac
HOST_PATH=$(inside "$HOST_BIN")

# 1) Raiz do chroot resolvível (a prova do openbotctl é o env executável).
if [ -n "$ARCH" ] && [ -d "$ARCH" ] && [ -x "$ARCH/usr/bin/env" ]; then
  ok chroot
else
  falha chroot "raiz do chroot não resolvível (procurado em ${ARCH:-/data/arch})"
fi

# 2) Controller presente e executável.
if [ -n "$ARCH" ] && [ -x "$CTL_BIN" ]; then
  ok controller
else
  falha controller "openbot-headless não executável em $CTL_BIN"
fi

# 3) Binário do host ativo presente e executável (rust, bun ou go).
if [ -n "$ARCH" ] && [ -x "$HOST_PATH" ]; then
  ok "host ($HOST_IMPL)"
else
  falha host "$HOST_IMPL não executável em $HOST_PATH"
fi

# 4) control.sock existe e GET /v1/status responde em até 3 s, com o mesmo
#    cliente do controller (curl --unix-socket); sem curl no Android, o curl
#    de dentro do chroot, pelo caminho que o openbotctl já usa para entrar.
sock_resp=
sock_checked=0
if [ -z "$ARCH" ]; then
  falha control-socket "chroot ausente: sem control.sock para consultar"
elif [ ! -e "$SOCK" ]; then
  falha control-socket "control.sock ausente em $SOCK"
else
  sock_in=/run/openbot-headless/control.sock
  case "$SOCK" in
    "$ARCH"/*) sock_in=${SOCK#$ARCH} ;;
  esac
  if command -v curl >/dev/null 2>&1; then
    sock_resp=$(timeout 3 curl -sS --max-time 3 --unix-socket "$SOCK" http://openbot/v1/status 2>/dev/null)
    sock_checked=1
  elif [ -x "$ARCH/usr/bin/curl" ]; then
    sock_resp=$(timeout 3 chroot "$ARCH" /usr/bin/env -i PATH="$ENV_PATH" TERM=dumb \
      /usr/bin/curl -sS --max-time 3 --unix-socket "$sock_in" http://openbot/v1/status 2>/dev/null)
    sock_checked=1
  else
    falha control-socket "curl não disponível para consultar a control socket"
  fi
  if [ "$sock_checked" = 1 ]; then
    if [ -n "$sock_resp" ]; then
      ok control-socket
    else
      falha control-socket "GET /v1/status sem resposta em até 3 s"
    fi
  fi
fi

# 5) openbot-headless status --json devolve JSON válido e traz host_impl,
#    entrando no chroot do mesmo jeito que o openbotctl status.
status_json=
if [ -z "$ARCH" ]; then
  falha status-json "chroot ausente: openbot-headless status --json não executado"
elif [ ! -x "$CTL_BIN" ]; then
  falha status-json "controller ausente em $CTL_BIN"
else
  status_json=$(timeout 10 chroot "$ARCH" /usr/bin/env -i HOME=/root PATH="$ENV_PATH" TERM=dumb \
    "$ENTER" status --json 2>/dev/null)
  json_ok=0
  case "$status_json" in
    '{'*'}') json_ok=1 ;;
  esac
  if [ "$json_ok" = 1 ] && printf '%s' "$status_json" | grep -Eq '"host_impl"[[:space:]]*:[[:space:]]*"[^"]+"'; then
    ok status-json
  else
    falha status-json "openbot-headless status --json sem JSON válido com host_impl"
  fi
fi

# 6) Espaço livre >= 100 MB no diretório de dados (o chroot mora no /data).
disk_dir=$STATE
if [ -n "$ARCH" ] && [ -d "$ARCH" ]; then
  disk_dir=$ARCH
fi
[ -d "$disk_dir" ] || disk_dir=/
free_kb=$(df -kP "$disk_dir" 2>/dev/null | awk 'NR==2{print $4}')
[ -n "$free_kb" ] || free_kb=$(df -k "$disk_dir" 2>/dev/null | awk 'NR==2{print $4}')
case "$free_kb" in
  ''|*[!0-9]*)
    falha disco "não foi possível medir o espaço livre em $disk_dir" ;;
  *)
    if [ "$free_kb" -ge 102400 ]; then
      ok disco
    else
      falha disco "espaço livre de $((free_kb / 1024)) MB em $disk_dir, abaixo de 100 MB"
    fi ;;
esac

# 7) Rust starts ACP lazily and reaps it after inactivity. Idle is
# healthy, but unlike ready it does not prove a successful agent turn.
agent_state=
agent_seen=0
if [ -n "$status_json" ] && printf '%s' "$status_json" | grep -q '"agent_state"'; then
  agent_seen=1
  agent_state=$(printf '%s' "$status_json" | sed -n 's/.*"agent_state" *: *"\([^"]*\)".*/\1/p' | head -n 1)
fi
if [ "$agent_seen" = 0 ] && [ -n "$sock_resp" ]; then
  agent_state=$(printf '%s\n' "$sock_resp" | awk -F= '$1=="agent_state"{print $2; exit}')
  [ -n "$agent_state" ] && agent_seen=1
fi
if [ "$agent_seen" = 0 ] || [ -z "$agent_state" ]; then
  ok "agente (sem agent_state no status)"
elif [ "$agent_state" = ready ]; then
  ok agente
elif [ "$HOST_IMPL" = rust ] && [ "$agent_state" = idle ]; then
  ok "agente (ocioso, ativação sob demanda)"
else
  falha agente "agent_state=$agent_state, esperado ready"
fi

printf 'selftest: %s ok, %s falhas\n' "$ok_n" "$falha_n"
if [ "$falha_n" -eq 0 ]; then
  exit 0
fi
exit 1
