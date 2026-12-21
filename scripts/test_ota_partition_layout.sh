#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
layout_script="$repo_root/scripts/ota_partition_layout.sh"

if [ ! -f "$layout_script" ]; then
  echo "missing $layout_script" >&2
  exit 1
fi

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

board_path="$tmp_dir/BoardConfig.mk"

(
  unset AICO_OTA_BOARD_CONFIG_PATH AICO_OTA_DEVICE_PATH
  source "$layout_script"
  expected_board_path="$repo_root/scripts/debian-system/BoardConfig-EMMC-Debian13-RV1106_Luckfox_Pico_Zero-IPC.mk"
  if [ "$AICO_OTA_BOARD_CONFIG_PATH" != "$expected_board_path" ]; then
    echo "default OTA layout must use the Debian system board config" >&2
    exit 1
  fi
  if [ "$AICO_OTA_DEVICE_PATH" != "/dev/disk/by-partlabel/ota" ]; then
    echo "default OTA device path must use the Debian partlabel layout" >&2
    exit 1
  fi
  # The reference eMMC is 7,818,182,656 bytes; p10 starts at sector 13,772,352.
  if [ "$(aico_ota_partition_size_bytes)" != "$((7818182656 - 13772352 * 512))" ]; then
    echo "OTA capacity must cover exactly the tail of the reference eMMC" >&2
    exit 1
  fi
  if [ "$(aico_ota_manifest_max_download_bytes)" != "$((641 * 1024 * 1024))" ]; then
    echo "Debian OTA download budget must be 641 MiB after ext4 and runtime margins" >&2
    exit 1
  fi
)

printf '%s\n' \
  'export RK_PARTITION_CMD_IN_ENV="32K(env),3G(userdata),301M(ota)"' \
  > "$board_path"

AICO_OTA_BOARD_CONFIG_PATH="$board_path"
source "$layout_script"

if [ "$(aico_ota_partition_size_bytes)" != "$((301 * 1024 * 1024))" ]; then
  echo "OTA image size must be read from the selected board config" >&2
  exit 1
fi
if [ "$(aico_ota_download_safety_margin_bytes)" != "16777216" ]; then
  echo "OTA download safety margin must be 16 MiB" >&2
  exit 1
fi
if [ "$(aico_ota_manifest_max_download_bytes)" != "$((254 * 1024 * 1024))" ]; then
  echo "OTA budget must round the 10% filesystem allowance up to 31 MiB" >&2
  exit 1
fi
if [ "$(AICO_OTA_FILESYSTEM_OVERHEAD_MIB=40 aico_ota_manifest_max_download_bytes)" != "$((245 * 1024 * 1024))" ]; then
  echo "OTA budget must respect a custom filesystem allowance" >&2
  exit 1
fi

# Include a gap and a sub-MiB offset. Only the download budget rounds down.
printf '%s\n' 'AICO_MIN_EMMC_MIB=2048' \
  'RK_PARTITION_CMD_IN_ENV="32K(env),1G@512K(userdata),-(ota)"' > "$board_path"
if [ "$(aico_ota_partition_size_bytes)" != "$((1024 * 1024 * 1024 - 512 * 1024))" ] ||
   [ "$(aico_ota_partition_size_mib)" != "1023" ]; then
  echo "OTA capacity must account for the explicit start of the preceding partition" >&2
  exit 1
fi

for layout in '3G(userdata)' '1G(userdata),-(ota),32M(extra)' \
              '2G(userdata),-(ota)' '3G(userdata),-(ota)' '-(userdata),-(ota)'; do
  printf 'AICO_MIN_EMMC_MIB=2048\nRK_PARTITION_CMD_IN_ENV="%s"\n' "$layout" > "$board_path"
  if aico_ota_partition_size_bytes 2>/dev/null; then
    echo "partition lookup accepted an invalid layout: $layout" >&2
    exit 1
  fi
done
printf '%s\n' 'RK_PARTITION_CMD_IN_ENV="1G(userdata),-(ota)"' > "$board_path"
if aico_ota_manifest_max_download_bytes 2>/dev/null; then
  echo "a grow-to-end partition requires a minimum eMMC capacity" >&2
  exit 1
fi

echo "OTA partition layout tests passed"
