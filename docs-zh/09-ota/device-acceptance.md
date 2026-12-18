---
sidebar_position: 3
---

# OTA 设备验收流程

在启用生产 OTA 推送之前，应在具有代表性的硬件上完成以下验收测试。建议在每一步记录设备序列号、硬件版本、起始槽位、目标发布版本，以及 `abctl read` 和 `ota status` 的输出。

## 前提条件

- 生产镜像使用生产 Ed25519 公钥构建。
- 本地或自托管的 HTTP(S) 端点包含签名的 `manifest.json` 以及压缩镜像归档：
  `boot_a.img.tar.gz`、`boot_b.img.tar.gz`、`rootfs.img.tar.gz` 和 `update.img.tar.gz`。
- `update.img.tar.gz` 中的 `update.img` 包含专用的空 `ota` 分区，以及 userdata 中位于 `/debian/ota/config.json` 的出厂基线。
- 如果有 UART，建议同时记录 SPL 回滚日志。

`aico-ota-health.service` 只在启动时处理 `/userdata/ota/pending_boot.json`；它不执行网络或
GitHub 更新检查。手动更新必须通过 `ota update` 触发。

## 1. USB 工厂烧录验收

下载本地构建的 `update.img.tar.gz`，解压出 `update.img`，然后使用常规 USB 恢复流程烧录：

```bash
tar -xzf update.img.tar.gz update.img
FLASH_TOOL=pico-sdk/tools/linux/Linux_Upgrade_Tool/upgrade_tool
scripts/flash.sh inspect --tool "${FLASH_TOOL}"
sudo scripts/flash.sh flash --tool "${FLASH_TOOL}" \
  --image ./update.img --sha256 "<verified-sha256>" \
  --confirm-erase-all-data
```

仓库根目录下的 `upgrade_tool/upgrade_tool` 是 macOS Mach-O 二进制文件；在 Linux 主机上请使用
上面的 Linux SDK 工具。

设备启动后，在板上以 root 身份用 Bash 运行整个代码块。任何一项检查失败时，都必须停止验收，解决问题后再继续。

```bash
(
set -e
fail() { echo "FAIL: $*" >&2; exit 1; }
cat /proc/cmdline
findmnt /
ota_device=$(readlink -e /dev/disk/by-partlabel/ota) || fail "Missing OTA device"
userdata_device=$(readlink -e /dev/disk/by-partlabel/userdata) || fail "Missing userdata device"
disk_bytes=$(blockdev --getsize64 /dev/mmcblk0)
ota_start=$(cat /sys/class/block/"${ota_device##*/}"/start)
ota_bytes=$(blockdev --getsize64 "$ota_device")
test "$disk_bytes" -ge 7818182656 || fail "eMMC has $disk_bytes bytes; need at least 7818182656"
test "$ota_start" -eq 13772352 || fail "OTA starts at sector $ota_start; expected 13772352"
test "$ota_bytes" -eq "$((disk_bytes - ota_start * 512))" || fail "OTA does not extend to the end of eMMC"
test "$userdata_device" != "$ota_device" || fail "Userdata and OTA share a device"
check_mount() {
    source_device=$(findmnt -rn -t ext4 -o SOURCE -M "$1") || fail "No ext4 mount at $1"
    test "$(readlink -e "$source_device")" = "$2" || fail "Wrong device mounted at $1"
}
check_mount /userdata "$userdata_device"
check_mount /userdata/ota "$ota_device"
geometry=$(LC_ALL=C dumpe2fs -h "$ota_device")
blocks=$(awk '/^Block count:/ {print $3}' <<<"$geometry")
block_size=$(awk '/^Block size:/ {print $3}' <<<"$geometry")
test "$block_size" -gt 0 || fail "Invalid OTA block size"
test "$blocks" -eq "$((ota_bytes / block_size))" || fail "OTA filesystem did not fill its partition"
available=$(stat -f -c '%a' /userdata/ota)
unit=$(stat -f -c '%S' /userdata/ota)
test "$((available * unit))" -ge "$(((641 + 16) * 1024 * 1024))" || fail "Less than 657 MiB available for OTA"
df -h /userdata /userdata/ota
/usr/lib/aico/abctl read /dev/disk/by-partlabel/misc
/usr/lib/aico/ota status
)
```

预期：

- 出厂启动位于槽位 A。
- `/proc/cmdline` 包含 `aico.slot_suffix=_a` 和 `root=PARTLABEL=rootfs_a`。
- `/` 挂载自 `rootfs_a`（`/dev/mmcblk0p7`）；不存在 `/oem`。
- 内核使用 `blkdevparts`，而不是 GPT。`ota` 从扇区 `13772352` 一直延伸到 `mmcblk0` 末尾（在 7456 MiB 的设备上为 766,738,432 字节），无需为备份 GPT 预留扇区。
- 首次启动扩容后，ext4 填满 OTA 分区，至少有 657 MiB 可用空间，满足 641 MiB 下载预算和 16 MiB 安全余量。
- `/userdata/ota` 是 ext4 挂载，其来源解析为 `/dev/disk/by-partlabel/ota`，并且显示为独立于 `/userdata` 的文件系统。
- 可以从字节偏移 `2048` 处正常解析 `misc` 元数据，槽位 A 为成功状态。
- `/userdata/debian/ota/config.json` 存在，`ota status` 不报告缺少出厂基线。

## 2. 手动切换槽位

切换到非活动槽位：

```bash
/usr/lib/aico/abctl set-active /dev/disk/by-partlabel/misc b --tries 3
sync
reboot
```

重启后检查：

```bash
cat /proc/cmdline
findmnt /
/usr/lib/aico/abctl read /dev/disk/by-partlabel/misc
```

预期：

- `/proc/cmdline` 包含 `aico.slot_suffix=_b` 和 `root=PARTLABEL=rootfs_b`。
- `/` 挂载自 `rootfs_b`（`/dev/mmcblk0p8`）；不存在 `/oem`。
- 在标记成功之前，槽位 B 仍有剩余尝试次数。

## 3. 标记成功

确认新槽位可用后，提交：

```bash
/usr/lib/aico/abctl mark-successful /dev/disk/by-partlabel/misc b
sync
/usr/lib/aico/abctl read /dev/disk/by-partlabel/misc
```

预期：槽位 B 为成功状态且尝试次数为 0；之前的槽位仍作为回退槽位保留。

## 4. 回滚试启动

强制试启动到另一个槽位，但不标记成功：

```bash
/usr/lib/aico/abctl set-active /dev/disk/by-partlabel/misc a --tries 1
sync
reboot
```

为阻止健康确认成功，可以在这次有限的测试中 mask `aico-ota-health-marker.service`，或在试启动
期间阻止应用就绪。尝试次数耗尽后再次重启，然后移除 mask。

预期：SPL 返回到上一个成功的槽位。使用 UART、`cat /proc/cmdline` 和 `abctl read` 确认。

## 5. OTA 正常路径

确认配置：

```bash
cat /userdata/debian/ota/config.json
```

配置应指向目标 repo/channel，并在 `factory_partition_hashes.a` 和 `factory_partition_hashes.b` 中包含 `boot`、`rootfs` 哈希。

执行一次 OTA：

```bash
/usr/lib/aico/ota update
```

预期流程：

1. 下载并校验签名清单。
2. 选择非活动槽位的资源。
3. 下载、校验并写入非活动分区。
4. 写入 `/userdata/ota/pending_boot.json`。
5. 切换 `misc` 并重启。
6. 新槽位启动后，写入匹配的 `/userdata/ota/health.ok`。
7. `ota` 标记成功并删除待定文件。

成功后检查：

```bash
/usr/lib/aico/ota status
/usr/lib/aico/abctl read /dev/disk/by-partlabel/misc
ls -l /userdata/ota/pending_boot.json /userdata/ota/health.ok 2>&1 || true
```

预期：

- `ota status` 显示已提交的版本/构建时间。
- 活动槽位为成功状态且尝试次数为 0。
- `pending_boot.json` 和 `health.ok` 已被清理。

## 6. 失败场景

至少覆盖以下失败场景：

| 场景 | 预期 |
| --- | --- |
| 签名无效或清单无效 | 拒绝更新，不写入分区，不切换槽位 |
| 归档 SHA256 或大小不匹配 | 在写入目标分区之前拒绝更新 |
| 解压后镜像 SHA256 不匹配 | 在流式写入期间拒绝更新；目标槽位保持不可启动，不切换槽位 |
| 降级发布 | 拒绝更新，不切换槽位 |
| 健康标记缺失或不匹配 | 目标槽位不会被标记为成功，尝试次数耗尽后回滚 |
| 非活动 boot 镜像损坏 | SPL 不应卡死，应回退到上一个成功的槽位 |
| 下载中断 | 不切换槽位；网络恢复后可以重试或重新下载 |
| 专用 OTA 分区未挂载 | `ota status`、`ota health` 和 `ota update` 失败，且不会在 userdata 挂载点下创建文件 |
| OTA 分区剩余容量不足以完成下载 | 在请求任何分区资源之前拒绝；非活动槽位保持不变 |

分区写入期间的断电测试应通过可控电源或 HIL 测试台进行；不建议手动随机断电。
