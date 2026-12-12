#!/bin/sh
# Offline install/mode/watchdog checks. Nothing is installed on the OS/app.
set -eu
repo=$(cd "$(dirname "$0")/.." && pwd)
scratch=$(mktemp -d "${TMPDIR:-/tmp/opencode}/openbot-android-host.XXXXXX")
trap 'rm -rf "$scratch"' EXIT
trap 'exit 1' INT TERM

# Installation accepts an executable as input; architecture is checked by
# the release packager, not by this test (which never starts a host).
root="$scratch/chroot"
OPENBOT_ROOT="$root" sh "$repo/rust/openbot-headlessd/install.sh" /bin/true >"$scratch/install.log"
for f in openbot-headlessd openbot-headless openbot-host-mode; do
  test -x "$root/usr/local/bin/$f"
done
test -d "$root/opt/openbot"
test "$(readlink "$root/etc/openbot-headless.conf")" = openbot-headless-rust.conf
grep -qx OPENBOT_HEADLESS_WARMUP=0 "$root/etc/openbot-headless.conf"
grep -qx OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=900 "$root/etc/openbot-headless.conf"
mv "$root" "$scratch/mounted-elsewhere"
root="$scratch/mounted-elsewhere"
test -f "$root/etc/openbot-headless.conf"
mode="$root/usr/local/bin/openbot-host-mode"
OPENBOT_ROOT="$root" OPENBOT_HOST_MODE_NO_RESTART=1 "$mode" bun
test "$(readlink "$root/etc/openbot-headless.conf")" = openbot-headless-bun.conf
if grep -q '^OPENBOT_HEADLESS_HOST_BIN=' "$root/etc/openbot-headless.conf"; then
  echo "FAIL Bun received the Rust host binary" >&2
  exit 1
fi
printf '%s\n' '# user setting survives upgrade' >>"$root/etc/openbot-headless.conf"
OPENBOT_ROOT="$root" sh "$repo/rust/openbot-headlessd/install.sh" /bin/true >"$scratch/upgrade.log"
grep -qx '# user setting survives upgrade' "$root/etc/openbot-headless.conf"
OPENBOT_ROOT="$root" OPENBOT_HOST_MODE_NO_RESTART=1 "$mode" rust
grep -qx OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd "$root/etc/openbot-headless.conf"
echo "PASS install, relocatable mode link, configuration preserved on upgrade"

legacy="$scratch/legacy-chroot"
mkdir -p "$legacy/etc"
printf '%s\n' 'OPENBOT_HEADLESS_WARMUP=1' 'OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=0' >"$legacy/etc/openbot-headless.conf"
OPENBOT_ROOT="$legacy" sh "$repo/rust/openbot-headlessd/install.sh" /bin/true >"$scratch/legacy.log"
test ! -L "$legacy/etc/openbot-headless.conf"
grep -qx OPENBOT_HEADLESS_WARMUP=1 "$legacy/etc/openbot-headless-rust.conf"
grep -qx OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=0 "$legacy/etc/openbot-headless-rust.conf"
echo "PASS legacy active config and explicit ACP lifecycle preserved"

old="$scratch/symlinked-chroot"
mkdir -p "$old/etc"
printf '%s\n' 'OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd' >"$old/etc/openbot-headless-rust.conf"
ln -s openbot-headless-rust.conf "$old/etc/openbot-headless.conf"
OPENBOT_ROOT="$old" sh "$repo/rust/openbot-headlessd/install.sh" /bin/true >"$scratch/symlinked.log"
test "$(readlink "$old/etc/openbot-headless.conf")" = openbot-headless-rust.conf
grep -qx OPENBOT_HEADLESS_WARMUP=0 "$old/etc/openbot-headless.conf"
grep -qx OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=900 "$old/etc/openbot-headless.conf"
echo "PASS existing symlinked install gains lazy defaults without a mode switch"

mkdir -p "$scratch/module/bin" "$root/usr/bin"
cp "$repo/module/bin/watchdog.sh" "$scratch/module/bin/"
cp /usr/bin/env "$root/usr/bin/"
cat >"$scratch/module/bin/openbotctl" <<'EOF'
#!/bin/sh
case "$1" in
  status) printf '%s\n' "$TEST_PROBE" ;;
  on|restart) printf '%s\n' "$1" >>"$OPENBOT_MODULE_STATE/actions"; exit 1 ;;
esac
EOF

probe_watchdog() {
  name=$1
  values=$2
  expected=$3
  state="$scratch/$name"
  mkdir "$state"
  : >"$state/actions"
  if [ "$name" = manual ]; then : >"$state/manual-stop"; fi
  rc=0
  OPENBOT_MODULE_STATE="$state" ARCH_ROOT="$root" OPENBOT_WATCHDOG_INTERVAL=1 \
    OPENBOT_WATCHDOG_RECHECK=0 TEST_PROBE="$values" \
    timeout --kill-after=2 5.5 sh "$scratch/module/bin/watchdog.sh" || rc=$?
  test "$rc" = 124
  if [ -n "$expected" ]; then
    grep -qx "$expected" "$state/actions"
    test "$(wc -l <"$state/actions")" -lt 5 # not a restart on every probe
  else
    test ! -s "$state/actions"
  fi
  test ! -e "$state/watchdog.pid"
  printf 'PASS watchdog: %s\n' "$name"
}

probe_watchdog hung 'running=1
control_ok=0
pid=123' restart &
a=$!
probe_watchdog down 'running=0
control_ok=0' on &
b=$!
probe_watchdog manual 'running=0
control_ok=0' '' &
c=$!
probe_watchdog unknown 'running=1
pid=123' '' &
d=$!
wait "$a"
wait "$b"
wait "$c"
wait "$d"
