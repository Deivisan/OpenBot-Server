#!/bin/sh
# Instala o controlador do host OpenBot (Bun) no Arch do celular.
# Rode DENTRO do chroot Arch, como root:  sh install.sh
#
# Funciona nos dois formatos:
#   árvore do repo  -> bun/install.sh + bun/openbot-headless (versão em module/module.prop)
#   tarball da release -> openbot-headless-X.Y.Z/{bin,etc,VERSION}
set -e
here=$(cd "$(dirname "$0")" && pwd)
[ "$(id -u)" -eq 0 ] || { echo "precisa ser root (dentro do chroot Arch)"; exit 1; }

bin=$here/bin/openbot-headless
[ -f "$bin" ] || bin=$here/openbot-headless
conf=$here/etc/openbot-headless.conf.example
[ -f "$conf" ] || conf=$here/openbot-headless.conf.example

version=$(cat "$here/VERSION" 2>/dev/null || true)
if [ -z "$version" ] && [ -f "$here/../module/module.prop" ]; then
  version=$(sed -n 's/^version=//p' "$here/../module/module.prop" | head -n 1)
fi

[ -f "$bin" ] || { echo "openbot-headless não encontrado perto de $here"; exit 1; }
install -Dm755 "$bin" /usr/local/bin/openbot-headless
if [ ! -f /etc/openbot-headless.conf ] && [ -f "$conf" ]; then
  install -Dm644 "$conf" /etc/openbot-headless.conf
fi
echo "openbot-headless ${version:-?} instalado em /usr/local/bin/openbot-headless"
echo "config: /etc/openbot-headless.conf (opcional)"
echo "teste:  openbot-headless status --json"
