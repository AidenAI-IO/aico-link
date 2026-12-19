#!/usr/bin/env bash

AICO_OTA_PARTITION_NAME="${AICO_OTA_PARTITION_NAME:-ota}"
AICO_OTA_MOUNT_POINT="${AICO_OTA_MOUNT_POINT:-/userdata/ota}"
AICO_OTA_DEVICE_PATH="${AICO_OTA_DEVICE_PATH:-/dev/disk/by-partlabel/ota}"
AICO_OTA_FILESYSTEM="${AICO_OTA_FILESYSTEM:-ext4}"
AICO_OTA_DOWNLOAD_SAFETY_MARGIN_MIB="${AICO_OTA_DOWNLOAD_SAFETY_MARGIN_MIB:-16}"
AICO_OTA_LAYOUT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
AICO_OTA_BOARD_CONFIG_PATH="${AICO_OTA_BOARD_CONFIG_PATH:-$AICO_OTA_LAYOUT_ROOT/scripts/debian-system/BoardConfig-EMMC-Debian13-RV1106_Luckfox_Pico_Zero-IPC.mk}"

aico_load_board_config() {
  if [ ! -f "$AICO_OTA_BOARD_CONFIG_PATH" ]; then
    echo "ota_partition_layout.sh: missing board config: $AICO_OTA_BOARD_CONFIG_PATH" >&2
    return 1
  fi
  unset RK_PARTITION_CMD_IN_ENV AICO_MIN_EMMC_MIB
  source "$AICO_OTA_BOARD_CONFIG_PATH" || return 1
  : "${RK_PARTITION_CMD_IN_ENV:?missing board partition layout}"
}

aico_board_partition_layout() (
  aico_load_board_config || return 1
  printf '%s\n' "$RK_PARTITION_CMD_IN_ENV"
)

aico_partition_kib() {
  [[ "$1" =~ ^([0-9]+)([KkMmGg])$ ]] || return 1
  local value=$((10#${BASH_REMATCH[1]}))
  case "${BASH_REMATCH[2]}" in
    K|k) echo "$value" ;;
    M|m) echo $((value * 1024)) ;;
    G|g) echo $((value * 1024 * 1024)) ;;
  esac
}

# At build time a trailing -(ota) is bounded by the smallest supported eMMC.
# Keep KiB precision through the fixed prefix, including explicit size@offset.
aico_ota_partition_size_bytes() (
  local -a partitions
  local index spec name size_kib offset_kib start_kib=0
  aico_load_board_config || return 1
  IFS=, read -ra partitions <<<"$RK_PARTITION_CMD_IN_ENV"
  for index in "${!partitions[@]}"; do
    [[ "${partitions[index]}" =~ ^([^()]+)\(([^()]+)\)$ ]] || break
    spec=${BASH_REMATCH[1]}
    name=${BASH_REMATCH[2]}
    if [[ "$spec" == *@* ]]; then
      offset_kib=$(aico_partition_kib "${spec#*@}") || break
      (( offset_kib >= start_kib )) || break
      start_kib=$offset_kib
      spec=${spec%%@*}
    fi
    if [ "$spec" = "-" ]; then
      (( index + 1 == ${#partitions[@]} )) || break
      [ "$name" = "$AICO_OTA_PARTITION_NAME" ] || break
      [[ "${AICO_MIN_EMMC_MIB:-}" =~ ^[1-9][0-9]*$ ]] || break
      size_kib=$((AICO_MIN_EMMC_MIB * 1024 - start_kib))
    else
      size_kib=$(aico_partition_kib "$spec") || break
    fi
    (( size_kib > 0 )) || break
    if [ "$name" = "$AICO_OTA_PARTITION_NAME" ]; then
      echo $((size_kib * 1024))
      return 0
    fi
    start_kib=$((start_kib + size_kib))
  done

  echo "ota_partition_layout.sh: invalid partition layout or missing eMMC capacity for ${AICO_OTA_PARTITION_NAME} in $AICO_OTA_BOARD_CONFIG_PATH" >&2
  return 1
)

aico_ota_partition_size_mib() {
  local bytes
  bytes=$(aico_ota_partition_size_bytes) || return 1
  echo $((bytes / 1024 / 1024))
}

aico_ota_download_safety_margin_bytes() {
  echo $((AICO_OTA_DOWNLOAD_SAFETY_MARGIN_MIB * 1024 * 1024))
}

aico_ota_manifest_max_download_bytes() {
  local partition_mib overhead_mib usable_mib
  partition_mib="$(aico_ota_partition_size_mib)" || return 1
  # Allow 10% for ext4 metadata and reserved blocks, rounded up to whole MiB.
  overhead_mib=${AICO_OTA_FILESYSTEM_OVERHEAD_MIB:-$(((partition_mib + 9) / 10))}
  usable_mib=$((partition_mib - AICO_OTA_DOWNLOAD_SAFETY_MARGIN_MIB - overhead_mib))
  if [ "$usable_mib" -le 0 ]; then
    echo "ota_partition_layout.sh: OTA partition has no usable download capacity" >&2
    return 1
  fi
  echo $((usable_mib * 1024 * 1024))
}
