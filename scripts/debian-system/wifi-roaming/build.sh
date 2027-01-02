#!/bin/bash
# Build and validate a development-only wpa_supplicant without changing an image.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
src=$(cd "${1:?pass the directory containing Debian wpa source archives}" && pwd)
out=${2:?pass the path for the new ARM executable}
if [[ -e "$out" || -L "$out" ]]; then
    echo "Refusing to overwrite $out" >&2
    exit 1
fi
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
(
    cd "$src"
    sha256sum -c - <<'SUMS'
b39f85be9d8fd58adee1acae3735ec0a1f7bdc460fe3f6fd76a1d57e9ac910c6  wpa_2.10.orig.tar.xz
1dabcbcaa9f2c99e81b9b73b8deb258f4fb050bd8b3e2409e6b2eefc1fa3d8fe  wpa_2.10-24+deb13u2.debian.tar.xz
SUMS
)
tar -xf "$src/wpa_2.10.orig.tar.xz" -C "$tmp" --strip-components=1
tar -xf "$src/wpa_2.10-24+deb13u2.debian.tar.xz" -C "$tmp"
(
    cd "$tmp"
    while read -r patch_file flags; do
        case "$patch_file" in ''|'#'*) continue ;; esac
        case "$flags" in
            ''|'#'*) ;;
            *) echo "Unsupported series flags $flags" >&2; exit 1 ;;
        esac
        patch -s -p1 < "debian/patches/$patch_file"
    done < debian/patches/series
    patch -p1 --fuzz=0 < "$here/roaming.patch"

    cc -O1 -DCONFIG_HT_OVERRIDES -ffunction-sections -fdata-sections -Wl,--gc-sections \
        -DCONFIG_NO_STDOUT_DEBUG -DCONFIG_NO_WPA_MSG -Iwpa_supplicant -Isrc -Isrc/utils \
        "$here/check.c" wpa_supplicant/{bss,wpa_supplicant}.c \
        src/common/ieee802_11_common.c src/utils/{common,os_unix}.c -o check
    ./check

    # Drop unused event loop callbacks and their radio dependencies.
    cc -O2 -flto -ffunction-sections -fdata-sections -Wl,--gc-sections \
        -DCONFIG_NO_STDOUT_DEBUG -DCONFIG_NO_WPA_MSG -Iwpa_supplicant -Isrc -Isrc/utils \
        "$here/check-failures.c" wpa_supplicant/{bssid_ignore,wpa_supplicant}.c \
        src/utils/{common,os_unix}.c -o check-failures
    ./check-failures

    cd wpa_supplicant
    cp ../debian/config/wpasupplicant/linux .config
    export PKG_CONFIG_LIBDIR=/usr/lib/arm-linux-gnueabihf/pkgconfig:/usr/share/pkgconfig
    # Match the source path in the reference build's embedded diagnostics.
    make -j"${JOBS:-4}" CC=arm-linux-gnueabihf-gcc \
        EXTRA_CFLAGS="-ffile-prefix-map=$tmp=/tmp/trial" wpa_supplicant
)
arm-linux-gnueabihf-strip -o "$out" "$tmp/wpa_supplicant/wpa_supplicant"
sha256sum "$out"
