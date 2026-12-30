#!/usr/bin/env bash
# Builds dist/glibc-armhf.tar.gz: minimal armhf glibc runtime + libpulse.so.0 shim
# for running Spotify Soloist (armhf glibc) on TECHO5 (Alpine/musl) without a chroot
# or PulseAudio daemon.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SYSROOT_LIB="${ARMHF_LIB_DIR:-/usr/arm-linux-gnueabihf/lib}"
OUT="${1:-$ROOT/dist/glibc-armhf.tar.gz}"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT

mkdir -p "$STAGE/lib" "$(dirname "$OUT")"

LIBS=(
  ld-linux-armhf.so.3
  libc.so.6
  libm.so.6
  libpthread.so.0
  libdl.so.2
  librt.so.1
  libatomic.so.1
  libnss_files.so.2
  libnss_dns.so.2
  libresolv.so.2
)

for lib in "${LIBS[@]}"; do
  src="$SYSROOT_LIB/$lib"
  if [ ! -e "$src" ]; then
    echo "ERROR: missing $src (install gcc-arm-linux-gnueabihf or set ARMHF_LIB_DIR)" >&2
    exit 1
  fi
  cp -L "$src" "$STAGE/lib/$lib"
  chmod 0755 "$STAGE/lib/$lib"
done

if [ ! -f "$ROOT/shim/libpulse.so.0" ]; then
  echo "ERROR: $ROOT/shim/libpulse.so.0 not built yet" >&2
  exit 1
fi
cp "$ROOT/shim/libpulse.so.0" "$STAGE/lib/libpulse.so.0"
chmod 0755 "$STAGE/lib/libpulse.so.0"

tar -C "$STAGE" -czf "$OUT" lib
ls -lh "$OUT"
