#!/usr/bin/env bash
# Derive the factory test image from the finished production image.
#
# A production image ships the aico login locked: aico-lan-access-sync locks
# it on every boot until the owner sets a device password. The SMT test
# station logs in on the debug UART, so the factory test image is the same
# image with a device password already in userdata. The unchanged sync script
# applies it to the aico account at boot, so console login and sudo work with
# it. Nothing in boot, rootfs or the production image/ directory changes.
#
# The factory test image is for the test station only: flash the production
# update.img before a board ships.
set -euo pipefail

readonly OUTPUT_DIR=/out
readonly SOURCE_DIR=${OUTPUT_DIR}/image
readonly TARGET_DIR=${OUTPUT_DIR}/image-factory-test
readonly MOUNT_DIR=${OUTPUT_DIR}/factory-test-work/userdata
readonly PASSWORD_TARGET=${MOUNT_DIR}/system/device-password
readonly MARKER_TARGET=${MOUNT_DIR}/system/factory-test

mounted=false
cleanup() {
    if ${mounted} && mountpoint -q "${MOUNT_DIR}"; then
        umount "${MOUNT_DIR}"
    fi
    rm -rf "${OUTPUT_DIR}/factory-test-work"
}
trap cleanup EXIT

password=${AICO_FACTORY_TEST_PASSWORD:-}
# The same rules as a device password set in Config Web (lanaccess.ValidatePassword).
if [ "${#password}" -lt 6 ] || [ "$(printf '%s' "${password}" | wc -c)" -gt 72 ]; then
    echo "AICO_FACTORY_TEST_PASSWORD must be 6 to 72 bytes" >&2
    exit 1
fi
for image in env.img idblock.img uboot.img misc.img boot_a.img boot_b.img \
    rootfs.img userdata.img ota.img download.bin; do
    test -s "${SOURCE_DIR}/${image}" || {
        echo "Missing production image ${SOURCE_DIR}/${image}; run the images and config actions first" >&2
        exit 1
    }
done

# libxcrypt, which verifies the aico password on the board, also makes the
# hash: crypt_gensalt draws the salt from the system's random source. Go's
# bcrypt (Config Web) accepts the same $2b$ string.
hash=$(AICO_PASSWORD="${password}" python3 - <<'PY'
import ctypes, os, sys
libcrypt = ctypes.CDLL("libcrypt.so.1")
libcrypt.crypt_gensalt.restype = ctypes.c_char_p
libcrypt.crypt_gensalt.argtypes = [ctypes.c_char_p, ctypes.c_ulong, ctypes.c_char_p, ctypes.c_int]
libcrypt.crypt.restype = ctypes.c_char_p
libcrypt.crypt.argtypes = [ctypes.c_char_p, ctypes.c_char_p]
salt = libcrypt.crypt_gensalt(b"$2b$", 10, None, 0)
if not salt:
    sys.exit("crypt_gensalt failed")
result = libcrypt.crypt(os.environ["AICO_PASSWORD"].encode(), salt)
if not result or not result.startswith(b"$2b$10$") or len(result) != 60:
    sys.exit("bcrypt hashing failed")
print(result.decode())
PY
)

rm -rf "${TARGET_DIR}"
install -d -m 0755 "${TARGET_DIR}"
for image in env.img idblock.img uboot.img misc.img boot_a.img boot_b.img \
    rootfs.img userdata.img ota.img download.bin; do
    cp --reflink=auto --sparse=always "${SOURCE_DIR}/${image}" "${TARGET_DIR}/${image}"
done

mkdir -p "${MOUNT_DIR}"
mount -o loop "${TARGET_DIR}/userdata.img" "${MOUNT_DIR}"
mounted=true
test ! -e "${PASSWORD_TARGET}" || {
    echo "the production userdata already holds a device password" >&2
    exit 1
}
# Modes as lanaccess.writeFileAtomic creates them.
install -d -m 0700 "$(dirname "${PASSWORD_TARGET}")"
printf '%s\n' "${hash}" >"${PASSWORD_TARGET}"
chmod 0600 "${PASSWORD_TARGET}"
printf 'factory test image: flash the production update.img before shipping\n' >"${MARKER_TARGET}"
chmod 0644 "${MARKER_TARGET}"
sync -f "${PASSWORD_TARGET}"
umount "${MOUNT_DIR}"
mounted=false
e2fsck -fy "${TARGET_DIR}/userdata.img"

(
    cd "${TARGET_DIR}"
    sha256sum boot_a.img boot_b.img rootfs.img userdata.img ota.img \
        >prepack-images.sha256
)
chown -R "${HOST_UID:-0}:${HOST_GID:-0}" "${TARGET_DIR}"
