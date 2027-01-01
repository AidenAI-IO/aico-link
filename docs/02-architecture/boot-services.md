---
sidebar_position: 3
---

# Boot Services and Runtime Layout

Debian uses systemd as PID 1. Product services are grouped by `aico.target`;
ordering, restart policy, and failure propagation are declared in unit
relationships rather than filename order.

## Core Units

| Unit | Purpose |
| --- | --- |
| `aico-slot-resolve.service` | Resolve A/B partition devices from the active slot |
| `userdata.mount`, `userdata-ota.mount` | Mount product data partitions |
| `aico-rootfs-grow.service` | Grow first-boot ext4 filesystems to their partition size |
| `aico-userdata-migrate.service` | Validate and migrate persistent Debian userdata |
| `aico-machine-id.service` | Provision a stable machine identity |
| `aico-platform-ldconfig.service` | Register platform libraries from the active rootfs slot |
| `aico-environment.service` | Generate the strict runtime environment |
| `aico-media-modules.service` | Load media modules and prepare video device access |
| `aico-audio-mixer.service` | Initialize RV1106 microphone controls before audio capture |
| `aico-wifi-driver.service` | Load AIC8800 Wi-Fi and Bluetooth firmware |
| `aico-bluetooth-attach.service` | Attach the AIC8800 UART transport |
| `aico-usb-gadget.service` | Create keyboard, pointer, Consumer Control, and ECM functions |
| `aico-usb-dnsmasq.service` | Serve DHCP only on `usb0` |
| `aico-usb-ecm-watchdog.service` | Recover confirmed stalled ECM sessions |
| `aico-wlan-guard.service` | Apply bounded Wi-Fi recovery (disabled by default) |
| `aico-frame.service` | Run the HDMI frame service |
| `aico-audio.service` | Run audio capture and playback |
| `aico-ble.service` | Run BLE Wake and ANCS integration |
| `aico-mcu-event.service` | Run MCU UART, wake events, hardware queries and shutdown coordination |
| `aico-wifi-proxy.service` | Run the fixed loopback proxy and select a per-Wi-Fi upstream |
| `aico-agent.service` | Run the Go Agent |
| `aico-config-web.service` | Serve the local configuration portal |
| `aico-ttyd.service` | Serve the ttyd browser terminal on the USB network |
| `aico-ota-health-marker.service` | Aggregate required local health |
| `aico-ota-health.service` | Process pending A/B OTA state |

Use systemd to inspect the current dependency graph and failures:

```bash
systemctl list-dependencies aico.target
systemctl --failed
```

The Rockchip boot arguments do not pass `rw` and there is no matching fstab
entry, so `/` starts read-only. `aico-rootfs-grow.service` runs
`mount -o remount,rw /` on every boot before growing the rootfs and mounting
userdata and the OTA workspace, which is why it is ordered ahead of `aico-platform-ldconfig`,
`systemd-timesyncd`, and the media services. If those units fail with
`Read-only file system`, check that `aico-rootfs-grow.service` ran.

On the first boot of a rootfs slot, the helper grows the mounted rootfs and
compares the userdata and OTA ext4 block counts with their partition capacities.
It skips data filesystems that already fill their partitions. Only an unmounted
data filesystem that actually needs growth is checked with `e2fsck -f -p` before
`resize2fs`; fsck statuses 0 and 1 permit growth, while other statuses stop
preparation without writing the completion marker. Mounted filesystems use
online growth without an offline fsck. The data mounts require preparation to
succeed, so a failed check cannot be bypassed by a later retry against a mounted
filesystem. Successful preparation remains active for the current boot.
The growth service refuses manual stop and restart requests, preventing those
requests from stopping live data mounts through their `Requires=` dependencies.
After correcting a preparation failure, retry it with
`systemctl start aico-rootfs-grow.service`.

The ext4 regression suite uses image files and simulated mount discovery. Its
mounted cases verify that neither userdata nor OTA receives an offline fsck;
actual online growth still requires validation with mounted filesystems on a
board.

This matters when OTA replaces a rootfs slot while preserving previously used
userdata: `resize2fs` can require fsck on an unmounted filesystem even when it is
clean and already full. Such a failure cancels dependent service start jobs.
On older firmware, the data mounts could still start and the log retention
timer could later retry preparation, without restarting the canceled device
services. Check both the boot journal and the service group, since such a retry
could leave `systemctl --failed` empty while device services were inactive:

```bash
journalctl -b -u aico-rootfs-grow.service
systemctl status aico.target aico-agent.service aico-usb-gadget.service ssh.service
```

## USB HID and ECM

`aico-usb-gadget.service` exposes a composite gadget (`1d6b:0104`) with a
keyboard, pointer, Consumer Control, and an ECM network interface. Two
invariants keep it enumerating reliably:

- **HID report descriptors use POSIX octal escapes.** `/bin/sh` on Debian is
  `dash`, which does not interpret `\xNN`; the descriptors would be written as
  ASCII text and the host would log `unknown main item tag`,
  `item fetching failed`, or `hid-generic ... error -22`. The declared lengths
  are 45 (keyboard), 58 (pointer), and 47 (Consumer Control) bytes.
- **`usb0` is owned by systemd-networkd with no-carrier configuration.** The
  `30-usb0.network` unit sets `RequiredForOnline=no` and
  `ConfigureWithoutCarrier=yes`, so the static `192.168.42.1/24` address is not
  removed before the USB link finishes enumerating. Gadget, ECM watchdog, and
  wait helpers must not call `networkctl reconfigure` in a way that drops the
  freshly-set address.

The Android, iOS, Windows, macOS and Linux profiles share USB networking.
On kernels with bridge support, Windows can use RNDIS alongside the ECM
function. Set `AICO_RNDIS_HOST_MAC` independently in `/etc/aico_boot.conf`
using the same address rules as ECM. Give each interface its own allocation.
An absent, invalid or duplicate RNDIS address uses `02:aa:bb:cc:dd:03`.
Kernels without the bridge expose ECM only.

On some Huawei phones, Android tracks only `ethN` interfaces. If ECM appears
as an unmanaged `usbN`, set `AICO_ECM_HOST_MAC` in `/etc/aico_boot.conf` to a
unique, globally administered unicast MAC allocated for this board's ECM host
interface (six colon-separated octets). Reboot the board and check
`adb shell ip -br addr` and `adb shell dumpsys ethernet`. Missing, empty or
invalid values retain the default `02:aa:bb:cc:dd:01`. This setting does not
change Android's route selection when Wi-Fi is connected.

The Agent refreshes the composite gadget through the configurable
`AICO_USB_COMPOSITE_REFRESH_COMMAND`; the Debian default is the
`/usr/lib/aico/aico-usb-ecm-watchdog` helper.

A bare `error -71` (`device not accepting address`, `unable to enumerate USB
device`) is a lower-level control-transfer failure. Investigate cable, power,
and host port; it is not explained by the descriptor fix.

## Frame Service

Configuration: `/etc/aico_frame_service.conf`

The unit starts `/usr/lib/aico/aico-frame-start`, which passes the HDMI
settings to `/usr/lib/aico/frame_service` without programming the bridge.
The capture worker prepares EDID before `STREAMON` and clears it after `STREAMOFF`.
User Agent sessions and video subscriptions control continuous capture over UDS.

```bash
systemctl start aico-frame.service
systemctl stop aico-frame.service
systemctl restart aico-frame.service
systemctl status aico-frame.service --no-pager
```

RK628 input defaults to 1080p60. Use `sudo aico-hdmi-mode 1080p30` for
compatibility mode, `sudo aico-hdmi-mode 1080p60` to switch back, and
`aico-hdmi-mode status` to read the saved selection. The command restarts
capture and preserves the choice in userdata across reboots. See
[RK628 input modes](../03-hardware/rk628f-adaptation.md#persistent-input-mode).


The service retries HDMI only while capture is requested, never while idle. Its persistent output
is `/var/log/frame_service/frame_service.log`.

## Audio Service

Configuration: `/etc/aico_audio_service.conf`

`aico-audio.service` executes `/usr/lib/aico/audio_service` in the foreground
and lets systemd own restart and stop behavior.

Before capture starts, `aico-audio-mixer.service` waits for all microphone
controls on the `rv1106acodec` ALSA card and restores the microphone gain,
bias, ADC mode and ALC settings. It selects the card by its ID, independent
of the default card and boot-time enumeration order. Missing controls, a
missing mixer helper or failed control writes prevent the audio service
from starting; inspect `journalctl -u aico-audio-mixer.service` for details.

```bash
systemctl restart aico-audio.service
systemctl status aico-audio.service --no-pager
```

## Agent

The Agent unit executes:

```bash
/usr/lib/aico/agent -dir /userdata/agent -addr 0.0.0.0:8080
```

Before startup, `aico-python-prepare` validates and prepares the persistent
Python userbase. The unit loads `/run/aico/system.env` and then fixes the pip
environment to `/userdata/agent/python`.

```text
/userdata/agent/
├── agent.toml
├── python/
├── skills/
├── log/
└── memory/
```

Agent output is persisted at `/userdata/agent/log/agent.log`.

## Wi-Fi Connectivity and Recovery

`aico-wifi-driver.service` loads `aic8800_fdrv.ko` with
`he_on=${AICO_WIFI_HE:-1}`. The board's Wi-Fi module is an AIC8800D80
(SDIO `c8a1:0082`, function 2 `c8a1:0182`): a dual-band, single-stream
802.11ax chip that supports HE on both 2.4 GHz and 5 GHz at up to 80 MHz
(HE-MCS 0-11). The image enables Wi-Fi 6 HE by default. The firmware directory
keeps its SDK name, `aic8800dc_fw`, and also contains the AIC8800D80 firmware
(`fmacfw_8800d80_u02.bin`).

Earlier images defaulted to `he_on=0`. Commit
[`2b08d9a9`](https://github.com/AidenAI-IO/aico-link/commit/2b08d9a945846252c3e0d9760187663176cfff57)
(2026-06-11, #177) added that override after HE-mode IPv4 stalls on the
previous hardware design, and #682 carried it into the Debian loader. The
current AIC8800D80 design does not need this workaround.

On 2026-10-27, an AIC8800D80 board loaded with `he_on=1` reported
`HE supp 1`, advertised HE capabilities on both bands in `iw phy`, and
associated with a 5 GHz AP (channel 64, 80 MHz) at up to `HE-MCS 11`
(600 Mbit/s TX). Over four minutes, 480 gateway and 240 internet ICMP probes
had no loss, and eight consecutive 16 MB HTTPS downloads succeeded.

Set `AICO_WIFI_HE=0` in `/etc/aico_boot.conf` to fall back to HT/VHT for an
incompatible AP. The parameter applies on module load, so reboot to apply it;
restarting the driver service alone does not reload an already loaded module.

The Aico Link image sets `AICO_WIFI_LOW_POWER=1`. The matching AIC8800D80 driver
receives `lp_on=1` and requests firmware low-power level 1 when a station
interface opens, after firmware startup. Normal packet delivery stays enabled;
this does not enable the vendor's suspend packet filter, cut module power, or
configure Wi-Fi as a system wake source. The ordinary `ps_on` parameter remains
enabled independently. This setting requires the updated driver module and
loader together. Reboot after changing `AICO_WIFI_LOW_POWER`; set it to `0` to
remove the automatic request. Reloading only `aic8800_fdrv` is unsupported with
the current retained BSP binding and can leave Wi-Fi unavailable.

For a temporary comparison on the RV1106, use the vendor command over serial:

```bash
# Request low-power level 1, keeping packet filtering disabled.
iw dev wlan0 vendor send 0x001a11 0x1018 \
    0x08 0x00 0x06 0x00 0x00 0x00 0x00 0x00

# Request level 0 again, keeping packet filtering disabled.
iw dev wlan0 vendor send 0x001a11 0x1018 \
    0x08 0x00 0x06 0x00 0x01 0x00 0x00 0x00
```

The payload is one little-endian netlink attribute: length 8, type 6, and a
32-bit latency-mode value. Value 0 requests low-power operation; value 1 requests
level 0. The command requires an open station interface. Its return code reports
submission errors; check the kernel log for the separate firmware confirmation.
`/sys/module/aic8800_fdrv/parameters/lp_on` reports the startup policy, not live
sleep residency or a later runtime override. Measure board power separately,
with the same traffic, services, and suspend state for both readings. This
Wi-Fi control does not enable Bluetooth's separate vendor low-power mode.

`aico-wlan-guard.service` is disabled by default: `ENABLE_WLAN_GUARD=0` in
`/etc/aico_boot.conf` makes its `ExecCondition` skip startup. Set it to `1` to
enable the guard, then run `sudo systemctl start aico-wlan-guard.service` or
reboot, because a guard skipped at boot does not start on its own. When enabled, it checks the Wi-Fi gateway every 10 seconds. It accepts
either an ICMP response or a fresh ARP reply, so an AP filtering ping does not
trigger repeated disconnects. After five failed checks it reassociates, then
cycles the interface and restarts supplicant if needed. DHCP remains owned by
systemd-networkd. The guard uses `Wants=` for supplicant so restarting supplicant
does not terminate its own recovery sequence.

Recovery is limited to three attempts until six consecutive healthy checks
restore the budget. Once exhausted, the guard keeps monitoring without
disconnecting the interface. `WLAN_GUARD_MAX_RECOVERIES` and
`WLAN_GUARD_HEALTHY_THRESHOLD` in `/etc/aico_boot.conf` override those defaults;
restart the guard after changing them. Restarting the guard also resets its
budget. `iw ... set power_save off` is not used as a fix: that operation is a
no-op in the bundled driver's `rwnx_cfg80211_set_power_mgmt` implementation.

The driver, supplicant, and guard also keep bounded persistent diagnostics:

| Component | Path | Contents |
| --- | --- | --- |
| Driver loader | `/var/log/wifi_driver/wifi_driver.log` | Module path, load result, parameters, and `wlan0` creation; trimmed to the newest 1,000 lines when it exceeds 2,000 |
| Supplicant | `/var/log/wpa_supplicant/wlan0.log` | Configuration parsing, association, authentication, and restart errors; trimmed to the newest 1,000 lines when it exceeds 2,000 |
| Recovery guard | `/var/log/wlan_guard/wlan_guard.log` | Link state transitions, gateway failures, recovery attempts, and budget exhaustion |

These files complement, rather than replace, journald. The driver and
supplicant logs are trimmed at service start and once per guard monitoring
interval to the newest 1,000 lines after exceeding 2,000 lines; the guard log
is bounded to the newest 1,000 lines after it exceeds 2,000 lines. No Wi-Fi
configuration contents or PSK are written. This avoids adding a continuously
running diagnostic service while preserving evidence across reboot.

Use the USB connection while investigating wireless connectivity:

```bash
ssh aico@192.168.42.1
sudo journalctl -u aico-wlan-guard -u wpa_supplicant@wlan0 --since '-10 min'
sudo ip neigh show dev wlan0
sudo ping -c 10 -W 1 -I wlan0 <wifi-gateway>
sudo arping -c 3 -w 4 -I wlan0 <wifi-gateway>
```

Validate the wireless path with repeated SSH connections from a LAN client,
including after an idle period; successful DHCP and `wpa_state=COMPLETED` alone
do not establish that unicast traffic works.

If unicast traffic stalls while the link stays associated, compare against
`AICO_WIFI_HE=0` after a reboot. The previous hardware design reproduced this
failure in HE mode on a 2.4 GHz AP; disabling HE restored gateway traffic
there.

### Roaming

Before each start of `wpa_supplicant@wlan0`, `aico-wifi-roaming` reads
`/etc/aico/wifi-roaming.conf` and the selected primary configuration
(normally `/userdata/debian/wifi/wpa_supplicant-wlan0.conf`). It prepares
`/run/aico/wifi-roaming.conf`, which the supplicant reads last with `-I`.

Config Web sets `update_config=1`. With writes enabled, `wpa_cli save_config`
saves both the supplemental options and any live `SET bgscan` value to the
primary file. To keep that file free of temporary settings, the helper
passes no scan options to the supplicant and the guard leaves `bgscan`
alone. Candidate and gateway checks still run on eligible connections.
Set any desired native scan options directly in the primary file.

With `update_config=0` or the option omitted, the helper supplies the
following defaults for global options missing from the primary file.
A per-network `bgscan` applies only to that profile. Restart
`wpa_supplicant@wlan0` after changing `update_config`. A plain `reconfigure`
reuses the supplemental file and keeps writes disabled while defaults
are loaded.

- `bgscan="simple:30:-70:3600"` is the native fallback. The supplicant
  scans every 30 seconds below -70 dBm and once an hour otherwise. After
  121 short scans it backs off until another low-signal event or a long
  scan. The AIC8800 driver reports threshold crossings with
  `NL80211_CMD_NOTIFY_CQM`. The default candidate checks described below
  temporarily lower this threshold on eligible connections.
- Optional protected management frames (PMF) stay at the supplicant default
  (off). An AP that still holds a protected association rejects the board
  with status 30 when it returns. On a two-AP mesh this delayed 5 of 14 roams
  by about 1.5 seconds with `pmf=1` and none of 14 without it. Without PMF,
  wpa_supplicant 2.10 can ignore 802.11v BSS transition requests on
  multi-band operation (MBO) networks. A `pmf` or `ieee80211w` setting in
  the primary file still applies.
- `bss_expiration_scan_count=4` keeps a candidate until four scans covering
  its channel miss it. The normal age limit still applies. The first scan
  after a disconnect can use cached channels of the same network.
- `autoscan=exponential:2:5` requests disconnected scan retries at intervals
  of 2, 4 and then 5 seconds when no network matches. These intervals
  exclude scan and association time. Other saved networks remain eligible.

To change the fallback threshold when writes are disabled, edit
`/etc/aico/wifi-roaming.conf` and restart `wpa_supplicant@wlan0` during a
maintenance window. Restarting interrupts Wi-Fi. A missing policy file
prevents startup.

On 2026-10-29, a board on a two-AP mesh (5 GHz, channel 64) ran `bgscan simple`
with a test threshold of -30 dBm. After being moved to the weaker AP (-38 to
-46 dBm), it received the CQM low-signal event, scanned, and returned to the
-21 dBm AP without user action.

The AIC8800 firmware does not hand over seamlessly. A manual `wpa_cli roam`
completed in about 0.7 seconds and lost two of 100 gateway pings. Other
transitions reported a local disconnect (`reason=0`), sometimes followed by
`ASSOC-REJECT status_code=1`, and recovered on the stronger AP after 0.5 to 14
seconds of carrier loss.

Carrier loss also clears dynamic neighbour entries. If Linux tries to resolve
the gateway during a handover, the first probe can miss the AP and leave
traffic queued until the next retry. When the new AP's controlled port is
authorized, the AIC8800 station driver sends an extra ARP or IPv6 neighbour
solicitation for up to eight unresolved neighbours with traffic already queued
at association. The kernel keeps its regular retry timers and probe limits.
This works with WPA2-PSK without 802.11r. It does not shorten radio association
or prevent packet loss on a weak link.

On Linux 5.10 the driver keeps the requested channels and SSID when
scanning for one BSSID. It matches the BSSID in the host driver because
the D80 firmware can miss the target with its own unicast filter. The AP
timestamp and local reception time are reported separately. A rejected
scan submission releases the busy state so a later scan can run.
Before each scan the driver refreshes the connected AP's entry with its live
signal. cfg80211 never expires that entry, and a scan often misses the AP
on a weak link. The old level could otherwise outrank every candidate and
keep the board on a dead link.
The driver forwards firmware connection loss indications as CQM beacon
loss events and counts them per association. A zero count does not
guarantee that the data path works.

To check recovery, run these commands in separate terminals during a roam.
Compare the last gateway reply before carrier loss with the first one after
recovery. The kernel log records how many extra probes the driver requested.

```bash
sudo ping -I wlan0 -D -O -i 0.05 -c 400 <wifi-gateway>
sudo journalctl -kf -o short-precise -g 'neighbour probes after association|directed scan:|firmware reported connection loss|scan submission failed|scan aborted by firmware'
ip -ts monitor neigh dev wlan0
```

`20-wlan0.network` sets `IgnoreCarrierLoss=5min` so systemd-networkd can
keep a valid DHCP lease across roaming and short deep sleeps on the same
network. The five minutes start when `wlan0` loses carrier and include
time asleep. If the gap exceeds that window, networkd drops the old
configuration and runs DHCP again when carrier returns. The setting does
not extend the lease lifetime or guarantee immediate gateway reachability.

To observe roaming decisions, raise the supplicant log level temporarily:

```bash
sudo wpa_cli -i wlan0 log_level DEBUG
sudo grep -E 'RSSI (low|high)|bgscan simple|within-ESS|Trying to associate' \
  /var/log/wpa_supplicant/wlan0.log
sudo wpa_cli -i wlan0 status | grep -E '^(freq|pmf|mgmt_group_cipher|wpa_state)='
sudo grep -E 'WNM: BSS Transition|MBO: Disable|No suitable network|Setting scan request' \
    /var/log/wpa_supplicant/wlan0.log
sudo wpa_cli -i wlan0 log_level INFO
```

#### Candidate checks

`wpa_supplicant@wlan0` starts `aico-wifi-roam-guard.service` automatically.
Native selection can prefer a weaker signal on another band because of
higher estimated throughput. The guard polls eligible connections every
two seconds. When the helper supplies the native fallback, the guard
temporarily lowers its threshold to -86 dBm. It skips profiles with a
fixed BSSID, `scan_freq`, `freq_list` or `bgscan`. A global `bgscan` in
the primary file or a different background scan policy in
`/etc/aico/wifi-roaming.conf` opts out. The guard also stays off when
the primary file sets a global `freq_list` or enables `passive_scan`
or `scan_cur_freq`, since external surveys bypass those restrictions.
Before each survey the guard rechecks the live `passive_scan` and
`scan_cur_freq` settings. Debian's wpa_supplicant 2.10 cannot report a
global `freq_list` over its control socket, so the guard checks the
selected primary file for it. Set frequency limits in that file and
reload it with `wpa_cli reconfigure`. A runtime-only `SET freq_list` is
invisible to the guard on this version.

Two readings at or below -75 dBm, 400 ms apart, trigger a survey with
`iw dev wlan0 scan trigger`. The supplicant updates its AP cache from
this external scan without selecting a network or replacing a pending
reconnect scan. The guard remembers channels for the current
network and periodically checks all channels while the signal stays weak.
It backs off repeated surveys when no better AP appears. A drop of 6 dB
can bring the next survey forward. Scans cost airtime.

The guard requests a rescan on a candidate's channel only if the AP was
recently seen on the same SSID, at -75 dBm or better and at least 8 dB
stronger than the live signal. It prefers the current band when a qualifying
AP is within 3 dB of the strongest candidate. For 15 seconds after a roam,
returning to the previous AP requires a second survey about two seconds
later. The guard skips this confirmation if the live signal is at or below
-86 dBm or both ICMP and ARP probes to the verified gateway time out.
The supplicant makes the final choice and handles authentication, AP
steering and reconnection. Other scans can still trigger a roam.

On an eligible IPv4 connection the guard checks whether the Wi-Fi gateway
responds to ICMP or ARP. Once verified, it probes about every two seconds
at or below -80 dBm. After a roam it probes at any signal level until
the new AP passes data. This includes a move to a different AP within
30 seconds of detecting a disconnect, provided the network ID, SSID,
IPv4 address and gateway still match. If both protocols time out, it
checks the route, IP address, AP, profile and signal again before asking
the supplicant to reassociate.
It first adds the current AP to the supplicant's temporary ignore list for
at least ten seconds, so the scan cannot select the same AP again. The
supplicant clears the list when no other AP is available.
It can request this recovery at most once per minute and must first see
the gateway respond again before another attempt. Without a verified
gateway the normal scan and reconnect paths still operate. The guard
leaves reconnection to the supplicant. It skips surveys while Wi-Fi is
quiesced for suspend and while disconnected, including after a manual
disconnect. Once Wi-Fi reconnects, pending MCU cleanup alone does not
block monitoring.
It never cycles the interface or changes the saved networks.

```bash
sudo systemctl status aico-wifi-roam-guard
sudo journalctl -fu aico-wifi-roam-guard
sudo /usr/lib/aico/aico-wifi-roam-guard --observe
```

The last command surveys known channels without requesting a move.
`accepted=True` in the journal means the supplicant accepted a rescan.
Check its connection events to verify an actual change. Compare gateway,
LAN client and upstream connection gaps separately. A reachable gateway
can coexist with a stalled LAN connection.

To pause the checks, run `sudo systemctl stop aico-wifi-roam-guard`.
The stop hook restores the native fallback only when the helper supplied it.
The guard restarts with the supplicant or with
`sudo systemctl start aico-wifi-roam-guard`.

### DNS caching

Some DNS filters return `NXDOMAIN` for an IPv6 (`AAAA`) lookup even when
the name has a valid IPv4 (`A`) record. `NXDOMAIN` applies to the whole
name, so caching that reply can prevent a later IPv4 lookup from reaching
the DNS server.

`/etc/systemd/resolved.conf.d/60-aico.conf` sets `Cache=no-negative` in
`systemd-resolved`. The board still caches positive answers and uses the
DNS servers supplied by the network. Repeated lookups of missing names or
record types generate additional DNS traffic.

## Wi-Fi Proxy

`aico-wifi-proxy.service` starts `agent wifi-proxy` on `127.0.0.1:18080`
before the Agent.
Managed services and login shells use that loopback address by default. Setting
`AICO_WIFI_PROXY_ENABLED=0` restores direct use of the raw environment proxy
after the affected services or shell restart. The proxy reloads
`/userdata/system/wifi-proxies.json` and the current `wlan0` SSID every two
seconds. Each saved network can use the system upstream from
`/userdata/system/env`, connect directly, or use its own HTTP, HTTPS, or SOCKS5
proxy. Switching Wi-Fi does not require restarting the Agent unless the
generated proxy environment changes, including a change to the selected proxy
protocol or the per-network `NO_PROXY` value.

## OTA

`aico-ota-health-marker.service` waits for the required local services and the
Config Web recovery portal, then writes a transaction-bound health result. The
Agent is allowed to fail during recovery; its failure does not block the portal
or mark the OTA slot unhealthy. `aico-ota-health.service` then executes:

```bash
/usr/lib/aico/ota --config /userdata/debian/ota/config.json health
```

Pending OTA validation always checks that Config Web is active and responds over
HTTP. An unset or disabled `ENABLE_CONFIG_WEB` does not skip these checks; without
the recovery portal, the slot cannot be marked healthy.

The persistent OTA partition is mounted at `/userdata/ota/` and contains state,
downloads, pending-boot data, and health markers. The immutable factory
repository and partition baseline live separately at
`/userdata/debian/ota/config.json`.

See [OTA Overview](../09-ota/README.md) for the full state machine.

## Config Web

The systemd unit executes:

```bash
/usr/lib/aico/agent config-web --bind=0.0.0.0 --port=80 --config=/userdata/agent/agent.toml --wifi-config=/userdata/debian/wifi/wpa_supplicant-wlan0.conf --wifi-interface=wlan0 --wifi-backend=systemd-networkd --system-env=/userdata/system/env --web-root=/usr/share/aico/config-web
```

Config Web uses a Debian control helper for Agent restarts.
It never invokes a SysV service script.

## System Environment

`/userdata/system/env` is the persistent user-managed source.
`aico-environment.service` validates it and writes `/run/aico/system.env`.
Product units consume that generated file with `EnvironmentFile=`; invalid
external settings cannot replace fixed service-critical values such as the
managed Python userbase. Proxy variables in the persistent source define the
system/default upstream used by the Wi-Fi proxy; managed programs receive its
stable loopback proxy address. Login shells load the same validated runtime
environment through `/etc/profile.d/aico-env.sh`.

## Development and Debugging

- Replace a binary only after stopping its owning unit.
- Use `journalctl -u <unit>` for unit and helper failures.
- Use the service-specific persistent log for application output.
- Stop `aico-frame.service` before opening `/dev/video0` directly.
- Rebuild the complete image when rootfs helpers or unit files change.
