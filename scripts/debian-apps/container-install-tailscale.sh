#!/usr/bin/env bash
set -euo pipefail

# Official static ARM build: no package-manager repository or installer script
# is executed on the board. Keep the release and digest reviewed together.
readonly VERSION=1.106.6
readonly SHA256=ea9d0c86cc5018233ad4a0669e0ddda5de9b38c97d86782ff59cbfee04d620fc
readonly ARCHIVE=tailscale_${VERSION}_arm.tgz
readonly URL=https://pkgs.tailscale.com/stable/${ARCHIVE}
readonly DEST=${1:?application bundle directory required}
readonly CACHE=${DEBIAN_APPS_CACHE_DIR:-/work/.cache/debian-apps}
mkdir -p "$CACHE" "$DEST/bin" "$DEST/metadata"
if ! echo "$SHA256  $CACHE/$ARCHIVE" | sha256sum -c - >/dev/null 2>&1; then
    temp=$(mktemp "$CACHE/.tailscale.XXXXXX")
    trap 'rm -f "$temp"' EXIT
    curl -fLsS --retry 3 --retry-all-errors --connect-timeout 20 \
        --speed-limit 1024 --speed-time 30 --max-time 300 -o "$temp" "$URL"
    echo "$SHA256  $temp" | sha256sum -c -
    mv -f "$temp" "$CACHE/$ARCHIVE"
    trap - EXIT
fi
extract=$(mktemp -d)
trap 'rm -rf "$extract"' EXIT
tar -xzf "$CACHE/$ARCHIVE" -C "$extract" --no-same-owner
for binary in tailscale tailscaled; do
    install -m 0755 "$extract/tailscale_${VERSION}_arm/$binary" "$DEST/bin/$binary"
done
printf 'version=%s\nsha256=%s\nurl=%s\n' "$VERSION" "$SHA256" "$URL" > "$DEST/metadata/tailscale.txt"
