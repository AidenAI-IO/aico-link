---
sidebar_position: 3
---

# 启动服务与运行时布局

Debian 使用 systemd 作为 PID 1。产品服务由 `aico.target` 归组；启动顺序、重启策略和失败传播在单元关系中声明，
而不是依靠文件名顺序。

## 核心单元

| 单元 | 用途 |
| --- | --- |
| `aico-slot-resolve.service` | 根据当前活动槽位解析 A/B 分区设备 |
| `userdata.mount`、`userdata-ota.mount` | 挂载产品数据分区 |
| `aico-rootfs-grow.service` | 将首次启动的 ext4 文件系统扩展到其分区大小 |
| `aico-userdata-migrate.service` | 验证并迁移持久化的 Debian userdata |
| `aico-machine-id.service` | 配置稳定的机器标识 |
| `aico-platform-ldconfig.service` | 从当前活动的 rootfs 槽位注册平台库 |
| `aico-environment.service` | 生成严格的运行时环境变量 |
| `aico-media-modules.service` | 加载媒体模块并准备视频设备访问 |
| `aico-audio-mixer.service` | 在音频采集之前初始化 RV1106 麦克风控制项 |
| `aico-wifi-driver.service` | 加载 AIC8800 Wi-Fi 和蓝牙固件 |
| `aico-bluetooth-attach.service` | 挂载 AIC8800 UART 传输 |
| `aico-usb-gadget.service` | 创建键盘、指针、Consumer Control 和 ECM 功能 |
| `aico-usb-dnsmasq.service` | 仅在 `usb0` 上提供 DHCP |
| `aico-usb-ecm-watchdog.service` | 恢复已确认停滞的 ECM 会话 |
| `aico-wlan-guard.service` | 执行有次数上限的 Wi-Fi 恢复（默认禁用） |
| `aico-frame.service` | 运行 HDMI frame 服务 |
| `aico-audio.service` | 运行音频采集和播放 |
| `aico-ble.service` | 运行 BLE 唤醒和 ANCS 集成 |
| `aico-mcu-event.service` | 运行 MCU UART、唤醒事件、硬件查询和关机协调 |
| `aico-wifi-proxy.service` | 运行固定的回环代理，并为每个 Wi-Fi 选择上游 |
| `aico-agent.service` | 运行 Go Agent |
| `aico-config-web.service` | 提供本地配置门户 |
| `aico-ttyd.service` | 在 USB 网络上提供 ttyd 浏览器终端 |
| `aico-ota-health-marker.service` | 汇总必需的本地健康状态 |
| `aico-ota-health.service` | 处理待定的 A/B OTA 状态 |

使用 systemd 查看当前的依赖图和失败项：

```bash
systemctl list-dependencies aico.target
systemctl --failed
```

Rockchip 的启动参数没有传递 `rw`，也没有对应的 fstab 条目，因此 `/` 以只读方式启动。
`aico-rootfs-grow.service` 会在每次启动时，在扩展 rootfs 以及挂载 userdata 和 OTA 工作区之前运行
`mount -o remount,rw /`，这就是它被排在 `aico-platform-ldconfig`、`systemd-timesyncd` 和媒体服务之前的原因。
如果这些单元以 `Read-only file system` 失败，请检查 `aico-rootfs-grow.service` 是否已运行。

在某个 rootfs 槽位首次启动时，该辅助脚本会扩展已挂载的 rootfs，并将 userdata 和 OTA ext4 的块数与其分区容量进行比较。
已经占满分区的数据文件系统会被跳过。只有确实需要扩展且未挂载的数据文件系统，才会在 `resize2fs` 之前用
`e2fsck -f -p` 检查；fsck 状态为 0 和 1 时允许扩展，其他状态会中止准备流程，且不写入完成标记。
已挂载的文件系统使用在线扩展，不进行离线 fsck。数据挂载要求准备流程成功，因此失败的检查无法通过之后针对已挂载文件系统的重试来绕过。
成功的准备在本次启动期间保持有效。该扩展服务会拒绝手动的停止和重启请求，防止这些请求通过 `Requires=` 依赖停止正在使用的数据挂载。
修正准备失败的原因之后，使用 `systemctl start aico-rootfs-grow.service` 重试。

ext4 回归测试套件使用镜像文件和模拟的挂载发现。其中的已挂载用例验证 userdata 和 OTA 都不会进行离线 fsck；
实际的在线扩展仍需要在开发板上对已挂载的文件系统进行验证。

当 OTA 替换某个 rootfs 槽位、同时保留之前使用过的 userdata 时，这一点很重要：即使未挂载的文件系统是干净的且已占满分区，
`resize2fs` 也可能要求先进行 fsck。此类失败会取消依赖它的服务启动任务。在较旧的固件上，数据挂载仍可能启动，
日志保留定时器之后也可能重试准备流程，但不会重新启动被取消的设备服务。请同时检查启动日志和服务组，
因为这样的重试可能会让 `systemctl --failed` 为空，而设备服务却处于非活动状态：

```bash
journalctl -b -u aico-rootfs-grow.service
systemctl status aico.target aico-agent.service aico-usb-gadget.service ssh.service
```

## USB HID 与 ECM

`aico-usb-gadget.service` 暴露一个复合 gadget（`1d6b:0104`），包含键盘、指针、Consumer Control 和一个 ECM 网络接口。
以下两个不变式保证它能够可靠地枚举：

- **HID 报告描述符使用 POSIX 八进制转义。** Debian 上的 `/bin/sh` 是 `dash`，它不解释 `\xNN`；
  否则描述符会被写成 ASCII 文本，主机会记录 `unknown main item tag`、`item fetching failed` 或
  `hid-generic ... error -22`。声明的长度分别为 45（键盘）、58（指针）和 47（Consumer Control）字节。
- **`usb0` 由 systemd-networkd 负责，并采用无载波配置。** `30-usb0.network` 单元设置了 `RequiredForOnline=no`
  和 `ConfigureWithoutCarrier=yes`，因此静态地址 `192.168.42.1/24` 不会在 USB 链路完成枚举之前被移除。
  gadget、ECM 看门狗和等待辅助脚本不得以会丢弃刚设置地址的方式调用 `networkctl reconfigure`。

Android、iOS、Windows、macOS 和 Linux 五种设备配置共用 USB 网络逻辑。
支持网桥的内核会同时提供 ECM 和供 Windows 使用的 RNDIS。可在
`/etc/aico_boot.conf` 中单独设置 `AICO_RNDIS_HOST_MAC`，地址规则与 ECM 相同。
每个接口应分配独立地址。RNDIS 地址缺失、无效或与 ECM 重复时，回退到
`02:aa:bb:cc:dd:03`。不支持网桥的内核仅提供 ECM。

部分华为手机的 Android 系统只管理 `ethN` 接口。如果 ECM 被识别为未受管理的
`usbN`，请在 `/etc/aico_boot.conf` 中将 `AICO_ECM_HOST_MAC` 设置为专门分配给
该板 ECM 主机端的唯一全球管理单播 MAC 地址（六组十六进制字节，以冒号分隔）。
重启板子后，使用 `adb shell ip -br addr` 和 `adb shell dumpsys ethernet` 验证。
未设置、留空或格式无效时沿用默认值 `02:aa:bb:cc:dd:01`。此设置不会改变
Android 在同时连接 Wi-Fi 时的路由选择。

Agent 通过可配置的 `AICO_USB_COMPOSITE_REFRESH_COMMAND` 刷新复合 gadget；Debian 的默认值是
`/usr/lib/aico/aico-usb-ecm-watchdog` 辅助脚本。

单独的 `error -71`（`device not accepting address`、`unable to enumerate USB
device`）是更底层的控制传输失败。
请检查线缆、电源和主机端口；描述符修复无法解释这一问题。

## Frame 服务

配置：`/etc/aico_frame_service.conf`

该单元启动 `/usr/lib/aico/aico-frame-start`，它会将 HDMI 配置传给 `/usr/lib/aico/frame_service`，不会写入桥接芯片。
采集线程在 `STREAMON` 前准备 EDID，在 `STREAMOFF` 后清除 EDID。User Agent 会话和视频订阅通过 UDS 控制持续采集。

```bash
systemctl start aico-frame.service
systemctl stop aico-frame.service
systemctl restart aico-frame.service
systemctl status aico-frame.service --no-pager
```

RK628 输入默认为 1080p60。使用 `sudo aico-hdmi-mode 1080p30` 切换到兼容模式，使用 `sudo aico-hdmi-mode 1080p60`
切换回来，使用 `aico-hdmi-mode status` 读取已保存的选择。该命令会重启采集，并把选择保存在 userdata 中，重启后依然有效。参见
[RK628 输入模式](../03-hardware/rk628f-adaptation.md#持久化输入模式)。


服务只在有采集需求时重试 HDMI，空闲时不重试。其持久化输出为 `/var/log/frame_service/frame_service.log`。

## 音频服务

配置：`/etc/aico_audio_service.conf`

`aico-audio.service` 在前台执行 `/usr/lib/aico/audio_service`，并由 systemd 负责重启和停止行为。

在采集开始之前，`aico-audio-mixer.service` 会等待 `rv1106acodec` ALSA 声卡上的所有麦克风控制项就绪，
并恢复麦克风增益、偏置、ADC 模式和 ALC 设置。它按 ID 选择声卡，与默认声卡和启动时的枚举顺序无关。
控制项缺失、mixer 辅助程序缺失或控制项写入失败都会阻止音频服务启动；详情请查看
`journalctl -u aico-audio-mixer.service`。

```bash
systemctl restart aico-audio.service
systemctl status aico-audio.service --no-pager
```

## Agent

Agent 单元执行：

```bash
/usr/lib/aico/agent -dir /userdata/agent -addr 0.0.0.0:8080
```

启动前，`aico-python-prepare` 会验证并准备持久化的 Python userbase。该单元加载 `/run/aico/system.env`，
然后将 pip 环境固定为 `/userdata/agent/python`。

```text
/userdata/agent/
├── agent.toml
├── python/
├── skills/
├── log/
└── memory/
```

Agent 输出持久化保存在 `/userdata/agent/log/agent.log`。

## Wi-Fi 连接与恢复

`aico-wifi-driver.service` 以 `he_on=${AICO_WIFI_HE:-1}` 加载 `aic8800_fdrv.ko`。开发板上的 Wi-Fi 模块是
AIC8800D80（SDIO `c8a1:0082`，功能 2 为 `c8a1:0182`）：一款双频、单流的 802.11ax 芯片，在 2.4 GHz 和 5 GHz
上都支持 HE，最高 80 MHz（HE-MCS 0-11）。镜像默认启用 Wi-Fi 6 HE。固件目录沿用 SDK 中的名称 `aic8800dc_fw`，
其中也包含 AIC8800D80 固件（`fmacfw_8800d80_u02.bin`）。

早期镜像默认使用 `he_on=0`。提交
[`2b08d9a9`](https://github.com/AidenAI-IO/aico-link/commit/2b08d9a945846252c3e0d9760187663176cfff57)
（2026-06-11，#177）在上一代硬件设计出现 HE 模式下 IPv4 停滞后加入了该覆盖，#682 又把它带入了 Debian 加载器。
当前的 AIC8800D80 设计不需要这一变通方案。

2026-10-27，一块以 `he_on=1` 加载的 AIC8800D80 开发板报告了 `HE supp 1`，在 `iw phy` 中两个频段都声明了 HE 能力，
并以最高 `HE-MCS 11`
（600 Mbit/s TX）关联到一个 5 GHz AP（信道 64，80 MHz）。在四分钟内，480 次网关 ICMP 探测和 240 次互联网 ICMP 探测
均无丢包，连续八次 16 MB 的 HTTPS 下载全部成功。

如果遇到不兼容的 AP，在 `/etc/aico_boot.conf` 中设置 `AICO_WIFI_HE=0` 即可回退到 HT/VHT。
该参数在模块加载时生效，因此需要重启才能应用；仅重启驱动服务不会重新加载已加载的模块。

Aico Link 镜像设置了 `AICO_WIFI_LOW_POWER=1`。匹配的 AIC8800D80 驱动会收到 `lp_on=1`，并在固件启动后、
station 接口打开时请求固件低功耗级别 1。常规的数据包收发保持启用；这不会启用厂商的挂起数据包过滤，
不会切断模块电源，也不会把 Wi-Fi 配置为系统唤醒源。常规的 `ps_on` 参数独立地保持启用。
此设置需要同时更新驱动模块和加载器。修改 `AICO_WIFI_LOW_POWER` 后请重启；将其设为 `0` 可以取消自动请求。
在当前保留的 BSP 绑定下，不支持仅重新加载 `aic8800_fdrv`，这样做可能导致 Wi-Fi 不可用。

如需在 RV1106 上临时对比，可以通过串口使用厂商命令：

```bash
# Request low-power level 1, keeping packet filtering disabled.
iw dev wlan0 vendor send 0x001a11 0x1018 \
    0x08 0x00 0x06 0x00 0x00 0x00 0x00 0x00

# Request level 0 again, keeping packet filtering disabled.
iw dev wlan0 vendor send 0x001a11 0x1018 \
    0x08 0x00 0x06 0x00 0x01 0x00 0x00 0x00
```

负载是一个小端序的 netlink 属性：长度 8、类型 6，以及一个 32 位的延迟模式值。值 0 请求低功耗运行；值 1 请求级别 0。
该命令需要一个已打开的 station 接口。其返回码报告的是提交错误；固件的单独确认请查看内核日志。
`/sys/module/aic8800_fdrv/parameters/lp_on` 报告的是启动策略，而不是实际的睡眠驻留情况或之后的运行时覆盖。
请单独测量开发板功耗，并确保两次读数的流量、服务和挂起状态相同。此 Wi-Fi 控制不会启用蓝牙单独的厂商低功耗模式。

`aico-wlan-guard.service` 默认禁用：`/etc/aico_boot.conf` 中的 `ENABLE_WLAN_GUARD=0` 会让它的 `ExecCondition` 跳过启动。
将其设为 `1` 后，运行 `sudo systemctl start aico-wlan-guard.service` 或重启设备即可启用，因为启动时被跳过的 guard 不会自行启动。启用后，它每 10 秒检查一次 Wi-Fi 网关。ICMP 响应或新的 ARP 应答都会被接受，因此过滤 ping 的 AP
不会触发反复断开。连续五次检查失败后，它会重新关联，必要时再循环重启接口并重启 supplicant。DHCP 仍由
systemd-networkd 负责。guard 对 supplicant 使用 `Wants=`，因此重启 supplicant 不会终止它自己的恢复流程。

恢复最多尝试三次，直到连续六次健康检查成功后才恢复次数预算。预算耗尽后，guard 会继续监控，但不再断开接口。
`/etc/aico_boot.conf` 中的 `WLAN_GUARD_MAX_RECOVERIES` 和 `WLAN_GUARD_HEALTHY_THRESHOLD` 可以覆盖这些默认值；
修改后请重启 guard。重启 guard 也会重置其预算。不使用 `iw ... set power_save off` 作为修复手段：
在内置驱动的 `rwnx_cfg80211_set_power_mgmt` 实现中，该操作不起任何作用。

驱动、supplicant 和 guard 还会保留有大小上限的持久化诊断信息：

| 组件 | 路径 | 内容 |
| --- | --- | --- |
| 驱动加载器 | `/var/log/wifi_driver/wifi_driver.log` | 模块路径、加载结果、参数以及 `wlan0` 的创建；超过 2,000 行时裁剪为最新的 1,000 行 |
| Supplicant | `/var/log/wpa_supplicant/wlan0.log` | 配置解析、关联、认证和重启错误；超过 2,000 行时裁剪为最新的 1,000 行 |
| 恢复 guard | `/var/log/wlan_guard/wlan_guard.log` | 链路状态变化、网关失败、恢复尝试以及预算耗尽 |

这些文件是对 journald 的补充，而不是替代。驱动和 supplicant 日志会在服务启动时以及每个 guard 监控周期内检查一次，
超过 2,000 行后裁剪为最新的 1,000 行；guard 日志在超过 2,000 行后限制为最新的 1,000 行。
不会写入任何 Wi-Fi 配置内容或 PSK。这样既避免了增加一个持续运行的诊断服务，又能跨重启保留证据。

排查无线连接问题时，请使用 USB 连接：

```bash
ssh aico@192.168.42.1
sudo journalctl -u aico-wlan-guard -u wpa_supplicant@wlan0 --since '-10 min'
sudo ip neigh show dev wlan0
sudo ping -c 10 -W 1 -I wlan0 <wifi-gateway>
sudo arping -c 3 -w 4 -I wlan0 <wifi-gateway>
```

通过从局域网客户端反复建立 SSH 连接（包括空闲一段时间之后）来验证无线通路；仅凭 DHCP 成功和 `wpa_state=COMPLETED`
并不能证明单播流量正常。

如果链路保持关联但单播流量停滞，请重启后与 `AICO_WIFI_HE=0` 的情况进行对比。上一代硬件设计曾在 2.4 GHz AP 上于 HE 模式下
复现这一故障；在那里禁用 HE 恢复了网关流量。

### 漫游

每次启动 `wpa_supplicant@wlan0` 前，`aico-wifi-roaming` 会读取 `/etc/aico/wifi-roaming.conf`
和当前选用的主配置（通常为 `/userdata/debian/wifi/wpa_supplicant-wlan0.conf`），生成
`/run/aico/wifi-roaming.conf`。supplicant 最后通过 `-I` 加载这个文件。

Config Web 会设置 `update_config=1`。允许写回时，`wpa_cli save_config` 会把补充配置中的选项和
`SET bgscan` 设置的当前值一并保存到主配置。为避免写入临时策略，辅助脚本不会向 supplicant
传入扫描选项，守护服务也不会修改 `bgscan`。符合条件的连接仍会进行候选 AP 和网关检查。
如需设置原生扫描选项，请直接写入主配置。

当 `update_config=0` 或未指定该选项时，辅助脚本会为主配置中缺少的全局选项提供以下默认值。
网络配置块中的 `bgscan` 仅适用于该网络。修改 `update_config` 后，请重启 `wpa_supplicant@wlan0`。
仅执行 `reconfigure` 会复用补充配置文件，加载默认值期间仍会禁止写回。

- `bgscan="simple:30:-70:3600"` 是原生后备策略。信号低于 -70 dBm 时，supplicant 每 30 秒扫描一次，
  否则每小时扫描一次。连续 121 次短间隔扫描后会退避，直到再次收到低信号事件或完成长间隔扫描。
  AIC8800 驱动通过 `NL80211_CMD_NOTIFY_CQM` 报告信号越过阈值的事件。
  下文的候选检查默认启用，会在符合条件的连接上临时调低这个阈值。
- 可选的管理帧保护（PMF）保持 supplicant 默认值（关闭）。AP 若仍保留着受保护的旧关联，
  会以状态码 30 拒绝返回的设备。在双 AP mesh 网络上，`pmf=1` 时 14 次漫游有 5 次因此多花约 1.5 秒，
  关闭时 14 次均未出现。未启用 PMF 时，wpa_supplicant 2.10 在支持多频段操作（MBO）的网络上
  可能忽略 802.11v 的 BSS 切换请求。主配置中的 `pmf` 或 `ieee80211w` 设置仍然有效。
- `bss_expiration_scan_count=4` 表示在候选 AP 所在信道上连续四次扫描都没有发现该 AP 后才将其移除。
  原有的缓存时限仍然生效。断开后的首次扫描可利用缓存的同一网络的信道。
- `autoscan=exponential:2:5` 让设备断开且找不到匹配网络时，按 2 秒、4 秒、随后每 5 秒的间隔请求重扫。
  间隔不包含扫描和关联本身的时间。设备仍可选择其他已保存的网络。

禁止写回时，如需调整后备扫描阈值，请编辑 `/etc/aico/wifi-roaming.conf`，
再于维护时段重启 `wpa_supplicant@wlan0`。重启会中断 Wi-Fi。策略文件缺失时服务无法启动。

2026-10-29，一块开发板在双 AP mesh 网络（5 GHz，信道 64）上以 -30 dBm 的测试阈值运行 `bgscan simple`。
被移到较弱的 AP（-38 到 -46 dBm）后，它收到了 CQM 低信号事件，进行了扫描，并在无需用户操作的情况下回到了 -21 dBm 的 AP。

AIC8800 固件无法做到无缝切换。一次手动的 `wpa_cli roam` 用时约 0.7 秒，100 次网关 ping 中丢失了两次。
其他切换报告了本地断开（`reason=0`），有时随后出现 `ASSOC-REJECT status_code=1`，并在载波丢失 0.5 到 14 秒后于
较强的 AP 上恢复。

载波丢失还会清除动态邻居表项。如果 Linux 恰好在切换期间解析网关地址，首次探测可能无法到达 AP，
排队的数据需要等到下一次重试。新 AP 的受控端口通过授权后，AIC8800 客户端驱动会为关联时已有数据排队、
地址仍未解析的邻居额外发起一次 ARP 或 IPv6 邻居请求，最多处理八个邻居。内核保留原有的重试定时器和探测次数限制。
这一机制适用于没有 802.11r 的 WPA2-PSK 网络，无法缩短无线关联本身的耗时，也无法避免弱信号下的丢包。

在 Linux 5.10 上，驱动扫描特定 BSSID 时保留请求指定的信道和 SSID。
由于 D80 芯片固件直接按单播地址过滤时可能漏掉目标，BSSID 匹配由主机驱动完成。
驱动分别上报 AP 时间戳和本地接收时间。提交扫描失败后会清除忙碌状态，允许后续扫描。
每次扫描前，驱动会用实时信号刷新当前 AP 的条目。cfg80211 不会淘汰该条目，而弱信号下扫描经常漏掉当前 AP。
否则旧的信号值可能一直排在所有候选之前，使设备停留在已不可用的连接上。
芯片固件发出连接丢失通知时，驱动会将其作为 CQM 信标丢失事件上报，并按每次关联分别计数。
计数为零也不能保证数据链路可用。

如需检查恢复效果，请在漫游期间分别在不同终端运行以下命令。
比较载波丢失前最后一次网关回复与恢复后首次回复的时间。内核日志会记录驱动额外请求的探测次数。

```bash
sudo ping -I wlan0 -D -O -i 0.05 -c 400 <wifi-gateway>
sudo journalctl -kf -o short-precise -g 'neighbour probes after association|directed scan:|firmware reported connection loss|scan submission failed|scan aborted by firmware'
ip -ts monitor neigh dev wlan0
```

`20-wlan0.network` 设置了 `IgnoreCarrierLoss=5min`，使 systemd-networkd 在同一网络内漫游或短时间深睡时
可以保留有效的 DHCP 租约。五分钟从 `wlan0` 丢失载波时开始计算，包含深睡时间。
如果中断超过这个时限，networkd 会移除旧配置，在载波恢复后重新进行 DHCP。
该设置不会延长租约有效期，也不保证唤醒后能立即访问网关。

如需观察漫游决策，可以临时提高 supplicant 的日志级别：

```bash
sudo wpa_cli -i wlan0 log_level DEBUG
sudo grep -E 'RSSI (low|high)|bgscan simple|within-ESS|Trying to associate' \
  /var/log/wpa_supplicant/wlan0.log
sudo wpa_cli -i wlan0 status | grep -E '^(freq|pmf|mgmt_group_cipher|wpa_state)='
sudo grep -E 'WNM: BSS Transition|MBO: Disable|No suitable network|Setting scan request' \
    /var/log/wpa_supplicant/wlan0.log
sudo wpa_cli -i wlan0 log_level INFO
```

#### 候选 AP 检查

`wpa_supplicant@wlan0` 自动启动 `aico-wifi-roam-guard.service`。
原生选网可能因预估吞吐量较高而选择另一频段上信号较弱的 AP。
服务每两秒查询一次符合条件的连接。如果辅助脚本提供了原生后备策略，服务会临时将阈值调低到 -86 dBm。
它会跳过固定 BSSID 或指定了 `scan_freq`、`freq_list`、`bgscan` 的网络。
在主配置中明确指定全局 `bgscan`，或在 `/etc/aico/wifi-roaming.conf` 中改用其他后台扫描策略，
即可停用候选检查。外部扫描不受 supplicant 扫描限制的约束，因此主配置指定全局 `freq_list`
或启用 `passive_scan`、`scan_cur_freq` 时，守护服务也会停用。
每次外部扫描前，服务都会重新检查当前生效的 `passive_scan` 和 `scan_cur_freq`。
Debian 的 wpa_supplicant 2.10 无法通过控制套接字返回全局 `freq_list`，因此服务会检查当前选用的主配置文件。
请在该文件中设置频率限制，再用 `wpa_cli reconfigure` 重新加载。此版本下，服务无法感知仅通过
`SET freq_list` 在运行时设置的限制。

间隔 400 毫秒的两次信号读数都不高于 -75 dBm 时，服务会通过 `iw dev wlan0 scan trigger` 发起扫描。
supplicant 会用这次外部扫描的结果更新 AP 缓存，不会自动选网，也不会替换已安排的重连扫描。
它会记住当前网络的信道，在信号持续较弱时定期扫描所有信道。
连续找不到更好的 AP 时会降低扫描频率。如果信号骤降 6 dB，可以提前扫描。扫描会占用无线信道时间。

服务仅在近期发现同一 SSID 下的候选 AP、信号至少为 -75 dBm 且比当前连接的实时信号强至少 8 dB 时，
才请求在候选信道上重扫。如果当前频段内符合条件的 AP 与最强候选相差不超过 3 dB，则优先选择当前频段。
漫游后 15 秒内，如果要切回刚离开的 AP，会在约两秒后再扫描确认一次。
实时信号已降至 -86 dBm 或以下，或对已验证网关的 ICMP 和 ARP 探测都超时时，服务会跳过这次复核。
supplicant 保留最终选择权，负责认证、AP 引导和断线重连。
其他扫描仍可能触发切换。

对于符合条件的 IPv4 连接，服务会先确认 Wi-Fi 网关能响应 ICMP 或 ARP。
确认后，信号降至 -80 dBm 或以下时，服务约每两秒探测一次。
每次漫游后也会探测，直到确认新 AP 能传输数据，与信号强弱无关。
如果检测到断连后 30 秒内接入了另一个 AP，且网络 ID、SSID、IPv4 地址和网关均未改变，服务也会执行这项漫游后检查。
如果两种探测都超时，服务会再次核对路由、
IP 地址、AP、网络配置和信号，确认仍然异常才请求 supplicant 重新关联。
请求前会先把当前 AP 加入 supplicant 的临时忽略列表，至少持续十秒，避免扫描后再次选中它。
没有其他可用 AP 时，supplicant 会清空该列表。
每分钟最多请求一次，且下次请求前必须重新收到网关响应。没有已验证的网关时，
常规扫描和重连仍然有效。断线重连由 supplicant 负责。服务在为待机暂停 Wi-Fi 和断网期间会跳过扫描，
包括用户主动断网的情况。Wi-Fi 重连后，即使 MCU 的清理工作尚未完成，服务也会恢复监测。
服务不会重置网卡或修改已保存的网络。

```bash
sudo systemctl status aico-wifi-roam-guard
sudo journalctl -fu aico-wifi-roam-guard
sudo /usr/lib/aico/aico-wifi-roam-guard --observe
```

最后一条命令仅探测已知信道，不请求切换。日志中的 `accepted=True` 表示 supplicant 已接受复扫请求。
实际切换结果请查看连接事件。分别测量网关、局域网客户端和上游连接的回包间隔。
网关可达时，局域网连接仍可能停顿。

执行 `sudo systemctl stop aico-wifi-roam-guard` 可暂停候选检查。
仅当辅助脚本提供了原生后备策略时，停止钩子才会恢复该策略。
服务会在 supplicant 重启时重新启动，也可通过 `sudo systemctl start aico-wifi-roam-guard` 启动。

### DNS 缓存

某些 DNS 过滤器在收到 IPv6（`AAAA`）查询时会返回 `NXDOMAIN`，即使该域名有有效的
IPv4（`A`）记录。`NXDOMAIN` 表示整个域名不存在，缓存这条答复后，后续的 IPv4 查询
可能无法到达 DNS 服务器。

`/etc/systemd/resolved.conf.d/60-aico.conf` 为 `systemd-resolved` 设置了
`Cache=no-negative`。开发板仍会缓存成功的解析结果，并使用网络下发的 DNS 服务器。
重复查询不存在的域名或缺失的记录类型会增加 DNS 流量。

## Wi-Fi 代理

`aico-wifi-proxy.service` 在 Agent 之前于 `127.0.0.1:18080` 上启动 `agent wifi-proxy`。
受管理的服务和登录 shell 默认使用该回环地址。设置 `AICO_WIFI_PROXY_ENABLED=0` 后，在受影响的服务或 shell 重启之后，
会恢复为直接使用原始环境变量中的代理。该代理每两秒重新加载一次 `/userdata/system/wifi-proxies.json` 和当前 `wlan0` 的 SSID。
每个已保存的网络可以使用 `/userdata/system/env` 中的系统上游、直接连接，或使用其自己的 HTTP、HTTPS 或 SOCKS5 代理。
切换 Wi-Fi 不需要重启 Agent，除非生成的代理环境变量发生变化，包括所选代理协议或该网络的 `NO_PROXY` 值发生变化。

## OTA

`aico-ota-health-marker.service` 会等待必需的本地服务和 Config Web 恢复门户就绪，然后写入一个与事务绑定的健康结果。
Agent 在恢复期间允许失败；它的失败不会阻塞门户，也不会把 OTA 槽位标记为不健康。随后 `aico-ota-health.service` 执行：

```bash
/usr/lib/aico/ota --config /userdata/debian/ota/config.json health
```

待定的 OTA 验证始终会检查 Config Web 是否处于活动状态并能通过 HTTP 响应。未设置或禁用 `ENABLE_CONFIG_WEB`
不会跳过这些检查；没有恢复门户，槽位就无法被标记为健康。

持久化的 OTA 分区挂载在 `/userdata/ota/`，包含状态、下载内容、待定启动数据和健康标记。不可变的出厂仓库和分区基线
单独保存在 `/userdata/debian/ota/config.json`。

完整的状态机参见 [OTA 概览](../09-ota/README.md)。

## Config Web

systemd 单元执行：

```bash
/usr/lib/aico/agent config-web --bind=0.0.0.0 --port=80 --config=/userdata/agent/agent.toml --wifi-config=/userdata/debian/wifi/wpa_supplicant-wlan0.conf --wifi-interface=wlan0 --wifi-backend=systemd-networkd --system-env=/userdata/system/env --web-root=/usr/share/aico/config-web
```

Config Web 使用 Debian 控制辅助脚本重启 Agent。它从不调用 SysV 服务脚本。

## 系统环境变量

`/userdata/system/env` 是由用户管理的持久化来源。`aico-environment.service` 会验证它并写入 `/run/aico/system.env`。
产品单元通过 `EnvironmentFile=` 使用这个生成的文件；无效的外部设置无法替换对服务至关重要的固定值，例如受管理的 Python userbase。
持久化来源中的代理变量定义了 Wi-Fi 代理所使用的系统/默认上游；受管理的程序收到的是其稳定的回环代理地址。
登录 shell 通过 `/etc/profile.d/aico-env.sh` 加载同一份经过验证的运行时环境变量。

## 开发与调试

- 只有在停止其所属单元之后才能替换二进制文件。
- 使用 `journalctl -u <unit>` 查看单元和辅助脚本的失败。
- 使用各服务专属的持久化日志查看应用输出。
- 直接打开 `/dev/video0` 之前，先停止 `aico-frame.service`。
- rootfs 辅助脚本或单元文件发生变化时，重新构建完整镜像。
