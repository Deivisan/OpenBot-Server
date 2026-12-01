#!/bin/sh
# Instala o controlador do host OpenBot (Bun) no Arch do celular.
# Rode DENTRO do chroot Arch, como root:  sh install.sh
set -e
here=$(cd "$(dirname "$0")" && pwd)
[ "$(id -u)" -eq 0 ] || { echo "precisa ser root (dentro do chroot Arch)"; exit 1; }
install -Dm755 "$here/bin/openbot-headless" /usr/local/bin/openbot-headless
if [ ! -f /etc/openbot-headless.conf ]; then
  install -Dm644 "$here/etc/openbot-headless.conf.example" /etc/openbot-headless.conf
fi
echo "openbot-headless $(cat "$here/VERSION") instalado em /usr/local/bin/openbot-headless"
echo "config: /etc/openbot-headless.conf (opcional)"
echo "teste:  openbot-headless status --json"
