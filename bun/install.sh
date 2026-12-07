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

version=$(cat "$here/VERSION" 2>/dev/null || true)
if [ -z "$version" ] && [ -f "$here/../module/module.prop" ]; then
  version=$(sed -n 's/^version=//p' "$here/../module/module.prop" | head -n 1)
fi

[ -f "$bin" ] || { echo "openbot-headless não encontrado perto de $here"; exit 1; }
if [ -z "$root" ]; then
  [ "$(id -u)" -eq 0 ] || { echo "precisa ser root (dentro do chroot Arch)"; exit 1; }
fi

install -Dm755 "$bin" "$root/usr/local/bin/openbot-headless"
if [ ! -f "$root/etc/openbot-headless.conf" ] && [ -f "$conf" ]; then
  install -Dm644 "$conf" "$root/etc/openbot-headless.conf"
fi

# Rust é o host que este repo entrega. Semeia os dois confs de modo e aponta o
# conf vivo para rust quando o daemon está instalado, para que
# `openbot-host-mode rust|bun` funcione num aparelho novo (antes ele respondia
# "sem rust.conf": o repo não trazia nenhum dos dois arquivos).
live="$root/etc/openbot-headless.conf"
if [ -f "$live" ] && [ ! -L "$live" ]; then
  bun_conf="$root/etc/openbot-headless-bun.conf"
  rust_conf="$root/etc/openbot-headless-rust.conf"
  grep -v '^OPENBOT_HEADLESS_HOST_BIN=' "$live" >"$bun_conf" 2>/dev/null || : >"$bun_conf"
  if [ ! -f "$rust_conf" ]; then
    cat "$bun_conf" >"$rust_conf"
    printf '%s\n' 'OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd' >>"$rust_conf"
  fi
  if [ -x "$root/usr/local/bin/openbot-headlessd" ] || [ -x /usr/local/bin/openbot-headlessd ]; then
    ln -sf "$rust_conf" "$live"
    mode="rust"
  else
    mode="bun até instalar /usr/local/bin/openbot-headlessd"
  fi
fi

echo "openbot-headless ${version:-?} instalado em $root/usr/local/bin/openbot-headless"
echo "config: $root/etc/openbot-headless.conf (opcional)"
# `set -e`: a failing `[ -n ] && echo` would abort the install on the second run,
# when the live conf is already a symlink and no mode is computed.
if [ -n "${mode:-}" ]; then echo "host:   $mode"; fi
echo "teste:  openbot-headless status --json"
