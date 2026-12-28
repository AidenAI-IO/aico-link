#!/usr/bin/env bash
set -euo pipefail

readonly ROOT=${AICO_REPO_ROOT:-/work}
readonly PORT=${ROOT}/scripts/debian-apps/ltvox
readonly OUT=${DEBIAN_APPS_OUTPUT_DIR:-/out}
readonly DIST=${OUT}/apps
readonly CACHE=${ROOT}/.cache/debian-apps/ltvox
readonly REV=f2b93774ddef9b321db37f447f03d38f5ebe9dd9
readonly SHA=334b314ef306440c2ecdc50937f52ccff8371b885c2fb303593efabb6dae1d20
readonly URL=https://codeload.github.com/lotsbiss/ltvox-esp32c3/tar.gz/${REV}
readonly ARCHIVE=${CACHE}/${REV}.tar.gz
mkdir -p "${CACHE}" "${OUT}"
if [ ! -f "${ARCHIVE}" ]; then
    download=$(mktemp "${ARCHIVE}.XXXXXX")
    trap 'rm -f "${download}"' EXIT
    curl -fL --retry 3 --connect-timeout 20 --max-time 300 -o "${download}" "${URL}"
    mv "${download}" "${ARCHIVE}"
fi
if ! echo "${SHA}  ${ARCHIVE}" | sha256sum -c -; then
    rm -f "${ARCHIVE}"
    echo "LtVox source checksum mismatch" >&2
    exit 1
fi

readonly BUILD=${OUT}/ltvox-build
rm -rf "${BUILD}"
mkdir -p "${BUILD}"
cd "${BUILD}"
tar -xzf "${ARCHIVE}" --strip-components=1
patch --batch --fuzz=0 -p1 <"${PORT}/rv1106.patch"
readonly src=components/ltvox/src
cp "${PORT}/extended_han.inc" "${src}/engine/"
arm-linux-gnueabihf-g++ -std=c++17 -O3 -fwrapv -fno-strict-aliasing -fno-delete-null-pointer-checks \
    -mcpu=cortex-a7 -mfpu=neon-vfpv4 -mfloat-abi=hard -Wl,--enable-new-dtags,-rpath,'$ORIGIN/../lib' \
    -I"${PORT}" -I"${src}/engine" -I"${src}/opt/flow_acoustic" -I"${src}/opt/flow_speed/reuse" \
    -I"${src}/opt/flow_text" -I"${src}/rt" -Wa,-Icomponents/ltvox/models \
    -DLTVOX_AICO_IPA=1 -DCH8_TRI_LIVE=1 -DCH8_FLOW_SMOOTH=1 -DCH8_FLOW_FIRST_VOC=1 \
    -DCH8_RING -DCH8_MAX_PHONES=256 -DCH8_DMA_FRAMES=1 -DCH8_C3_FFT -DCH8_C3_MATH \
    -DCH8_C3_NORM -DLTVOX_SIMD=1 -DCH8_C3_TILES -DCH16_MORE -DCH8_C3_FLOW -DCH8_FLOW_REUSE \
    -DCH8_C3_STAGED -DCH8_C3_WIDE -DCH8_WIDE_FRAMES=40 -DCH8_WIDE_BYTES=65312 \
    -DCH8_VOC_WIDE -DCH8_C3_PANEL_CACHE -DCH8_C3_RENDER -DCH8_C3_RENDER_DRAM \
    "${src}"/engine/{stream8,text8,live8}.cpp "${src}/assets.S" "${PORT}/main.cpp" -s -o ltvox

readonly DOC=${DIST}/share/doc/ltvox
install -d -m 0755 "${DIST}/bin" "${DIST}/metadata" "${DOC}/licenses"
install -m 0755 ltvox "${DIST}/bin/ltvox"
install -m 0644 components/ltvox/{NOTICE,LICENSE} "${DOC}/"
install -m 0644 components/ltvox/licenses/{CMUdict,PYPINYIN}.txt "${DOC}/licenses/"
printf 'url=%s\ncommit=%s\nsource_sha256=%s\n' "${URL}" "${REV}" "${SHA}" >"${DOC}/build.txt"
(cd "${PORT}" && sha256sum rv1106.patch extended_han.inc main.cpp esp_*.h) >>"${DOC}/build.txt"
(
    cd "${DIST}"
    find bin/ltvox share/doc/ltvox -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum
) >"${DIST}/metadata/ltvox-files.sha256"
