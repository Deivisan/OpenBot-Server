#!/bin/sh
# Instala o controlador do host OpenBot (Bun) no Arch do celular.
# Rode DENTRO do chroot Arch, como root:  sh install.sh
#
# Funciona nos dois formatos:
#   árvore do repo  -> bun/install.sh + bun/openbot-headless (versão em module/module.prop)
#   tarball da release -> openbot-headless-X.Y.Z/{bin,etc,VERSION}
#
# OPENBOT_ROOT=<dir> instala sob outra raiz (contêiner/teste); o padrão é /.
set -e
here=$(cd "$(dirname "$0")" && pwd)
root=${OPENBOT_ROOT:-}
bin=$here/bin/openbot-headless
[ -f "$bin" ] || bin=$here/openbot-headless
conf=$here/etc/openbot-headless.conf.example
[ -f "$conf" ] || conf=$here/openbot-headless.conf.example
mode_bin=$here/openbot-host-mode
[ -f "$mode_bin" ] || mode_bin=$here/../scripts/openbot-host-mode

version=$(cat "$here/VERSION" 2>/dev/null || true)
if [ -z "$version" ] && [ -f "$here/../module/module.prop" ]; then
  version=$(sed -n 's/^version=//p' "$here/../module/module.prop" | head -n 1)
fi

[ -f "$bin" ] || { echo "openbot-headless não encontrado perto de $here"; exit 1; }
if [ -z "$root" ]; then
  [ "$(id -u)" -eq 0 ] || { echo "precisa ser root (dentro do chroot Arch)"; exit 1; }
fi

install -Dm755 "$bin" "$root/usr/local/bin/openbot-headless"
[ ! -f "$mode_bin" ] || install -Dm755 "$mode_bin" "$root/usr/local/bin/openbot-host-mode"
fresh_conf=0
if [ ! -f "$root/etc/openbot-headless.conf" ] && [ -f "$conf" ]; then
  install -Dm644 "$conf" "$root/etc/openbot-headless.conf"
  fresh_conf=1
fi

# Seed both modes, but change the live mode only on a fresh install.
# An existing regular file may intentionally select a different host.
live="$root/etc/openbot-headless.conf"
bun_conf="$root/etc/openbot-headless-bun.conf"
rust_conf="$root/etc/openbot-headless-rust.conf"
if [ -f "$live" ] && [ ! -L "$live" ]; then
  umask 077
  if [ ! -f "$bun_conf" ]; then
    grep -v '^OPENBOT_HEADLESS_HOST_BIN=' "$live" >"$bun_conf" || [ "$?" -eq 1 ]
  fi
  if [ ! -f "$rust_conf" ]; then
    cat "$bun_conf" >"$rust_conf"
    printf '\n%s\n' 'OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd' >>"$rust_conf"
  fi
  if [ "$fresh_conf" = 1 ] && [ -x "$root/usr/local/bin/openbot-headlessd" ]; then
    ln -sf openbot-headless-rust.conf "$live"
    mode="rust"
  elif [ "$fresh_conf" = 1 ]; then
    mode="bun; use openbot-host-mode rust depois de instalar o daemon"
  fi
fi
# Never keep an idle ACP resident without an explicit choice; existing
# WARMUP/IDLE settings are left untouched. Runs for an existing symlinked
# install too (live -> rust.conf), not only for a regular file.
if [ -f "$rust_conf" ]; then
  umask 077
  grep -Eq '^[[:space:]]*(export[[:space:]]+)?OPENBOT_HEADLESS_WARMUP=' "$rust_conf" ||
    printf '%s\n' 'OPENBOT_HEADLESS_WARMUP=0' >>"$rust_conf"
  grep -Eq '^[[:space:]]*(export[[:space:]]+)?OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=' "$rust_conf" ||
    printf '%s\n' 'OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=900' >>"$rust_conf"
fi

echo "openbot-headless ${version:-?} instalado em $root/usr/local/bin/openbot-headless"
echo "config: $root/etc/openbot-headless.conf (opcional)"
# `set -e`: a failing `[ -n ] && echo` would abort the install on the second run,
# when the live conf is already a symlink and no mode is computed.
if [ -n "${mode:-}" ]; then echo "host:   $mode"; fi
echo "teste:  openbot-headless status --json"
