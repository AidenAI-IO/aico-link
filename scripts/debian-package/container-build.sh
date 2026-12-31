#!/usr/bin/env bash
set -euo pipefail
readonly REPO_ROOT=/work APPS_DIR=/apps OUTPUT_DIR=/out
source "${REPO_ROOT}/scripts/debian-package/version.sh"
readonly PKG_ROOT=${OUTPUT_DIR}/package-root
readonly VERSION=${AICO_BUSINESS_VERSION}
readonly REVISION=${AICO_BUSINESS_REVISION}
readonly PACKAGE_VERSION=${VERSION}-${REVISION}
readonly PACKAGE_NAME=aico-business
readonly BINARIES=(
  agent device-cli audio_service audio_service_cli ble_service mcu_service ltvox ekho frame_service
  frame_service_cli rknn_vad smart_turn_helper speaker_verify_fbank speaker_verify_rknn speaker_verify_tail ota abctl aico-environment ttyd tailscale tailscaled
)
rm -rf "${PKG_ROOT}" "${OUTPUT_DIR}/${PACKAGE_NAME}_"*.deb
install -d -m 0755 "${PKG_ROOT}/DEBIAN" "${PKG_ROOT}/usr/lib/aico" "${PKG_ROOT}/usr/share/aico/config-web" "${PKG_ROOT}/usr/share/aico/skills" "${PKG_ROOT}/usr/share/aico/audio" "${PKG_ROOT}/usr/lib/aico/models" "${PKG_ROOT}/usr/share/doc/${PACKAGE_NAME}"
for binary in "${BINARIES[@]}"; do
  test -x "${APPS_DIR}/bin/${binary}" || { echo "missing application binary: ${binary}" >&2; exit 1; }
  install -m 0755 "${APPS_DIR}/bin/${binary}" "${PKG_ROOT}/usr/lib/aico/${binary}"
done
install -m 0644 "${APPS_DIR}/metadata/tailscale.txt" "${PKG_ROOT}/usr/share/doc/${PACKAGE_NAME}/tailscale.txt"
install -m 0644 "${REPO_ROOT}/scripts/debian-apps/tailscale-LICENSE" "${PKG_ROOT}/usr/share/doc/${PACKAGE_NAME}/tailscale-LICENSE"
for file in build.txt LICENSE NOTICE licenses/CMUdict.txt licenses/PYPINYIN.txt; do
  test -s "${APPS_DIR}/share/doc/ltvox/${file}" || { echo "missing LtVox ${file}" >&2; exit 1; }
done
(cd "${APPS_DIR}" && sha256sum -c metadata/ltvox-files.sha256 >/dev/null)
rsync -aH --chown=0:0 "${APPS_DIR}/share/doc/ltvox/" "${PKG_ROOT}/usr/share/doc/${PACKAGE_NAME}/ltvox/"
test -s "${APPS_DIR}/share/ekho-data/pinyin.voice" || { echo "missing Ekho Mandarin data" >&2; exit 1; }
test -s "${APPS_DIR}/share/doc/ekho/build.txt" || { echo "missing Ekho build provenance" >&2; exit 1; }
(cd "${APPS_DIR}" && sha256sum -c metadata/ekho-files.sha256 >/dev/null)
rsync -aH --chown=0:0 "${APPS_DIR}/share/ekho-data/" "${PKG_ROOT}/usr/share/aico/ekho-data/"
rsync -aH --chown=0:0 "${APPS_DIR}/share/doc/ekho/" "${PKG_ROOT}/usr/share/doc/${PACKAGE_NAME}/ekho/"
rsync -aH --chown=0:0 /config-web/ "${PKG_ROOT}/usr/share/aico/config-web/"
rsync -aH --chown=0:0 "${REPO_ROOT}/src/agent/config/skills/" "${PKG_ROOT}/usr/share/aico/skills/"
install -m 0644 "${REPO_ROOT}/src/agent/internal/agent/quick_actions.json" "${PKG_ROOT}/usr/share/aico/quick_actions.json"
install -d -m 0755 "${PKG_ROOT}/usr/share/aico/agent-tools"
install -m 0644 "${REPO_ROOT}/scripts/generate_agent_files_report.py" \
  "${REPO_ROOT}/scripts/agent_files_template.html" \
  "${PKG_ROOT}/usr/share/aico/agent-tools/"
install -m 0755 "${REPO_ROOT}/scripts/view_agent_files.sh" "${PKG_ROOT}/usr/share/aico/agent-tools/"
rsync -aH --chown=0:0 "${REPO_ROOT}/assets/business/audio/" "${PKG_ROOT}/usr/share/aico/audio/"
rsync -aH --chown=0:0 "${REPO_ROOT}/assets/business/models/" "${PKG_ROOT}/usr/lib/aico/models/"
# The Classic worker resolves its private Mini Runtime and models relative to
# its executable. Stage only the pinned deployment files, not a build tree.
readonly TINYASR_DIR=${REPO_ROOT}/assets/business/tinyasr
awk '{print $2}' "${TINYASR_DIR}/SHA256SUMS" |
    rsync -aH --chown=0:0 --files-from=- "${TINYASR_DIR}/" "${PKG_ROOT}/usr/lib/aico/"
(cd "${PKG_ROOT}/usr/lib/aico" && sha256sum --strict --check "${TINYASR_DIR}/SHA256SUMS")
(cd "${APPS_DIR}" && sha256sum --strict --check metadata/tinyasr-files.sha256)
install -m 0644 "${APPS_DIR}/share/tinyasr/zh.tzf" "${PKG_ROOT}/usr/lib/aico/models/zh.tzf"
install -m 0644 "${TINYASR_DIR}/README.md" "${PKG_ROOT}/usr/share/doc/${PACKAGE_NAME}/tinyasr.md"
# Vendor libraries are supplied by the platform rootfs through ld.so.conf.d.
cat >"${PKG_ROOT}/DEBIAN/control" <<CTL
Package: ${PACKAGE_NAME}
Version: ${PACKAGE_VERSION}
Section: misc
Priority: optional
Architecture: armhf
Maintainer: Aico <contact@aico.link>
Pre-Depends: python3
Depends: libc6, libgcc-s1, libstdc++6, libsndfile1, libflite1, libsonic0, libmpg123-0t64, systemd, sudo
Homepage: https://aico.link
Description: Aico Link firmware and Aico AI Agent runtime
 Aico AI Agent, Aico Link hardware services, configuration web assets, bundled skills
 and runtime models, with offline TinyASR recognition and LtVox and Ekho speech synthesis.
CTL
bash "${REPO_ROOT}/scripts/debian-package/write-maintainer-scripts.sh" "${PKG_ROOT}/DEBIAN"
python3 "${REPO_ROOT}/scripts/release/contract.py" package \
    "${PKG_ROOT}/usr/share/doc/${PACKAGE_NAME}/release-manifest.json"
find "${PKG_ROOT}" -type d -exec chmod 0755 {} +
find "${PKG_ROOT}" -type f ! -path '*/DEBIAN/*' -exec chmod 0644 {} +
for binary in "${BINARIES[@]}"; do chmod 0755 "${PKG_ROOT}/usr/lib/aico/${binary}"; done
chmod 0755 "${PKG_ROOT}/usr/share/aico/agent-tools/view_agent_files.sh"
chmod 0755 "${PKG_ROOT}/usr/lib/aico/tinyasr_helper"
python3 "${REPO_ROOT}/scripts/debian-package/system_config.py" stage "${PKG_ROOT}"
dpkg-deb --build --root-owner-group "${PKG_ROOT}" "${OUTPUT_DIR}/${PACKAGE_NAME}_${PACKAGE_VERSION}_armhf.deb"
dpkg-deb --info "${OUTPUT_DIR}/${PACKAGE_NAME}_${PACKAGE_VERSION}_armhf.deb" >"${OUTPUT_DIR}/${PACKAGE_NAME}.deb.info"
dpkg-deb --contents "${OUTPUT_DIR}/${PACKAGE_NAME}_${PACKAGE_VERSION}_armhf.deb" >"${OUTPUT_DIR}/${PACKAGE_NAME}.deb.contents"
chown "${HOST_UID:-0}:${HOST_GID:-0}" \
    "${OUTPUT_DIR}/${PACKAGE_NAME}_${PACKAGE_VERSION}_armhf.deb" \
    "${OUTPUT_DIR}/${PACKAGE_NAME}.deb.info" "${OUTPUT_DIR}/${PACKAGE_NAME}.deb.contents"
