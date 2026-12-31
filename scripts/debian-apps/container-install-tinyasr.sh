#!/usr/bin/env bash
set -euo pipefail

# The RKNN worker still needs the upstream Chinese decoder and vocabulary.
# Fetch at build time, never on the board or in the offline package stage.
readonly DEST=${1:?application bundle directory required}
readonly REV=0b8ad96c026b90e3d47e20fa2b3d7b0c87a68239
readonly SHA256=533cd1ccf30fc6f4e0308dfa81f80f0323bacc51a927c1850a24e7a8e176bb59
readonly URL=https://huggingface.co/TelegramMessenger/TinyASR/resolve/${REV}/models/zh.tzf.gz
readonly CACHE=${DEBIAN_APPS_CACHE_DIR:-/work/.cache/debian-apps}/tinyasr
readonly ARCHIVE=${CACHE}/${REV}-zh.tzf.gz
mkdir -p "${CACHE}" "${DEST}/share/tinyasr" "${DEST}/metadata"
if ! echo "${SHA256}  ${ARCHIVE}" | sha256sum -c - >/dev/null 2>&1; then
    temp=$(mktemp "${CACHE}/.zh.XXXXXX")
    trap 'rm -f "${temp}"' EXIT
    curl -fsSL --retry 3 --retry-all-errors --connect-timeout 20 --max-time 300 \
        -o "${temp}" "${URL}"
    echo "${SHA256}  ${temp}" | sha256sum -c -
    mv -f "${temp}" "${ARCHIVE}"
    trap - EXIT
fi
gzip -dc "${ARCHIVE}" >"${DEST}/share/tinyasr/zh.tzf"
(cd "${DEST}" && sha256sum share/tinyasr/zh.tzf >metadata/tinyasr-files.sha256)
