#!/bin/sh
# Produce separate KernelSU and Arch chroot artifacts. Never installs either.
set -eu
if [ "$#" -ne 2 ]; then
  echo "usage: sh scripts/package-android.sh <aarch64-openbot-headlessd> <output-dir>" >&2
  exit 2
fi

repo=$(cd "$(dirname "$0")/.." && pwd)
bin=$(realpath "$1")
test -x "$bin"
LC_ALL=C readelf -h "$bin" | grep -Eq 'Machine:[[:space:]]+AArch64$' || {
  echo "expected an AArch64 Linux ELF executable: $bin" >&2
  exit 1
}
host_version=$(sed -n 's/^version = "\(.*\)"/\1/p' "$repo/rust/openbot-headlessd/crates/openbot-headlessd/Cargo.toml" | head -n1)
module_version=$(sed -n 's/^version=//p' "$repo/module/module.prop")
# The KernelSU controller and the Rust daemon ship independently.
for version in "$host_version" "$module_version"; do
  case "$version" in
    ''|*[!0-9.]*|.*|*.|*..*) echo "invalid Android artifact version" >&2; exit 1 ;;
  esac
done
mkdir -p "$2"
output=$(cd "$2" && pwd)
module="openbot-module-$module_version.zip"
bundle="openbot-server-$host_version-android-aarch64"
for name in "$module" "$bundle.tar.gz" SHA256SUMS; do
  [ ! -e "$output/$name" ] || { echo "output already exists: $output/$name" >&2; exit 1; }
done

stage=$(mktemp -d "$output/.openbot-package.XXXXXX")
trap 'rm -rf "$stage"' EXIT INT TERM
mkdir "$stage/$bundle"
install -m755 "$bin" "$stage/$bundle/openbot-headlessd"
install -m755 "$repo/rust/openbot-headlessd/install.sh" "$stage/$bundle/install.sh"
install -m755 "$repo/bun/install.sh" "$stage/$bundle/controller-install.sh"
install -m755 "$repo/bun/openbot-headless" "$repo/scripts/openbot-host-mode" "$stage/$bundle/"
install -m644 "$repo/bun/openbot-headless.conf.example" "$stage/$bundle/"
printf '%s\n' "$host_version" >"$stage/$bundle/VERSION"
(cd "$repo/module" && zip -X -qr "$stage/$module" .)
tar -czf "$stage/$bundle.tar.gz" -C "$stage" "$bundle"
(cd "$stage" && sha256sum "$module" "$bundle.tar.gz" >SHA256SUMS)
mv "$stage/$module" "$stage/$bundle.tar.gz" "$stage/SHA256SUMS" "$output/"
printf '%s\n' "$output/$module" "$output/$bundle.tar.gz"
