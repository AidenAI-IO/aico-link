#!/usr/bin/env bash
set -euo pipefail

tools=$1/tools/linux/Linux_Pack_Firmware
images=$2

# The SDK's mk-update_pack.sh skips all grow-to-end partitions. Pass the
# Debian image map directly to the same tools so a fresh flash seeds the
# ext4 filesystem on -(ota), and both rootfs slots share one payload.
trap 'rm -f "$images/package-file" "$images/update_tmp.img"' EXIT
cat >"$images/package-file" <<'EOF'
env	env.img
idblock	idblock.img
uboot	uboot.img
misc	misc.img
boot_a	boot_a.img
boot_b	boot_b.img
rootfs_a	rootfs.img
rootfs_b	rootfs.img
userdata	userdata.img
ota	ota.img
package-file	package-file
bootloader	download.bin
EOF

"$tools/afptool" -pack "$images" "$images/update_tmp.img"
"$tools/rkImageMaker" -RK1106 "$images/download.bin" "$images/update_tmp.img" \
    "$images/update.img" -os_type:androidos
