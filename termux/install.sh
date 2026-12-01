#!/data/data/com.termux/files/usr/bin/sh
# OpenBot Android Server no Termux — sem root, sem chroot, sem container.
#
#   pkg install bun git
#   sh termux/install.sh
#   ~/.local/bin/openbot-headless start
set -eu

REPO=${OPENBOT_REPO:-https://github.com/Deivisan/openbot}
REF=${OPENBOT_REF:-headless-server-mode}
SRC=${OPENBOT_SRC:-$HOME/openbot}
HERE=$(cd "$(dirname "$0")" && pwd)
STATE=$HOME/.local/state/openbot
RUNDIR=$HOME/.run/openbot-headless

for bin in bun git; do
  command -v "$bin" >/dev/null 2>&1 || { echo "instalando $bin…"; pkg install -y "$bin"; }
done

if [ ! -d "$SRC/.git" ]; then
  echo "clonando $REPO ($REF) em $SRC"
  git clone --depth 1 --branch "$REF" "$REPO" "$SRC"
else
  echo "usando checkout existente em $SRC"
fi

(
  cd "$SRC"
  bun install --frozen-lockfile 2>/dev/null || bun install
)

mkdir -p "$HOME/.local/bin" "$STATE" "$RUNDIR" "$HOME/.config/OpenBot"
install -Dm755 "$HERE/../bun/openbot-headless" "$HOME/.local/bin/openbot-headless"

# O controlador é o mesmo do chroot; aqui apontamos tudo para o HOME.
cat > "$HOME/.config/openbot-headless.conf" <<CONF
# Termux — sem root
OPENBOT_HEADLESS_ALLOW_UNPRIVILEGED=1
OPENBOT_HEADLESS_WORKDIR=$SRC
OPENBOT_HEADLESS_BUN=$(command -v bun)
OPENBOT_HEADLESS_USER_DATA=$HOME/.config/OpenBot
OPENBOT_HEADLESS_RUNTIME=$RUNDIR
OPENBOT_PERSIST_DIR=$STATE
OPENBOT_HEADLESS_LOG=$STATE/host.log
CONF

cat > "$HOME/.local/bin/openbot" <<'WRAP'
#!/data/data/com.termux/files/usr/bin/sh
exec env OPENBOT_HEADLESS_CONFIG="$HOME/.config/openbot-headless.conf" \
  "$HOME/.local/bin/openbot-headless" "$@"
WRAP
chmod 755 "$HOME/.local/bin/openbot"

echo
echo "pronto. uso:"
echo "  openbot start        # sobe o host"
echo "  openbot status --json"
echo "  openbot logs"
echo "  openbot stop"
echo
echo "conf: $HOME/.config/openbot-headless.conf"
echo "log : $STATE/host.log"
echo
echo "(adicione \$HOME/.local/bin ao PATH se ainda não estiver)"
