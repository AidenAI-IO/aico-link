#!/bin/bash
# Native policy checks and a standalone armhf D80 experiment.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
out=${1:?pass a new output path for the armhf program}
if [[ -e "$out" || -L "$out" ]]; then
    echo "Refusing to overwrite $out" >&2
    exit 1
fi
test_bin=$(mktemp)
trap 'rm -f -- "$test_bin"' EXIT
flags=(-std=c11 -O2 -Wall -Wextra -Werror)
cc "${flags[@]}" "$here/check-omn.c" -o "$test_bin"
"$test_bin"
arm-linux-gnueabihf-gcc "${flags[@]}" -s -I/usr/include/libnl3 \
    "$here/omn.c" -lnl-genl-3 -lnl-3 -o "$out"
sha256sum "$out"
