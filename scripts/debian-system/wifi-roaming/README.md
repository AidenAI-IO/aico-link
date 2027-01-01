# AIC8800 roaming experiment

This directory builds a standalone armhf supplicant for controlled comparisons
on a development board. The Debian rootfs build continues to install the
distribution package. The script does not install software, start a service,
or read network profiles. The patch targets Debian `wpa` version
`2:2.10-24+deb13u2`. See [the upstream license](LICENSE.wpa_supplicant).

## Build

Use a Debian 13 Linux build environment with armhf multiarch enabled,
`build-essential`, `patch`, `xz-utils`, `pkg-config`, `gcc-arm-linux-gnueabihf`,
`libc6-dev-armhf-cross`, `libssl-dev:armhf`, `libnl-3-dev:armhf`,
`libnl-genl-3-dev:armhf`, `libnl-route-3-dev:armhf`, `libdbus-1-dev:armhf`
and `libpcsclite-dev:armhf`. Put the original Debian source archives
`wpa_2.10.orig.tar.xz` and `wpa_2.10-24+deb13u2.debian.tar.xz` in a local
directory. From the repository root, supply that directory and a new output
path.

```sh
scripts/debian-system/wifi-roaming/build.sh /path/to/archives /tmp/wpa-roaming
```

The script checks both SHA-256 digests, applies the Debian patch series
and the experiment, runs native checks of scanning, candidate selection,
failure counting and retry timing, and cross-compiles with Debian's Linux
configuration.
Use `JOBS` to adjust build parallelism. When updating the source version,
review the distribution patches, configuration and checksums together.

## Compare with the packaged supplicant

Use a separate management connection and a timed rollback to the original
service. Run only one supplicant on the interface. Keep the test policy in a
temporary supplemental file, avoid `SAVE_CONFIG` and leave `autoscan` unset.
Pause the external roaming guard during the experiment so it cannot force
a second reassociation after traffic recovers. Restore both original services
after the run. Use the same network, route, kernel and probe interval for
both runs.

```ini
ignore_old_scan_res=1
bgscan="simple:30:-70:3600:3"
```

* The optional fourth field adds a three-second survey during the short
  interval. It covers the current channel and up to five other channels
  seen for this SSID in the last minute. More channels trigger a regular
  scan. The normal 30-second scan remains due while the signal is weak.
  The original short-scan budget counts regular scans. An explicit BSSID,
  frequency restriction or passive scan setting disables the extra surveys.
  A falling signal notification at −85 dBm or below can shorten the
  interval to one second for four seconds, with a 15-second cooldown.
  Driver notifications may arrive late or be absent. Omit the fourth
  field for the packaged binary.
* During the short interval, the fourth field and `ignore_old_scan_res=1`
  also enable a station counter check every 500 ms on supported drivers.
  Two consecutive samples at −83 dBm or below with at least two new TX
  packets each and no RX progress can advance a pending survey of known
  channels. If the same stall persists, one more survey can move forward
  one to two seconds later. A new burst requires eight seconds from the
  first trigger. The control interface reports `CTRL-EVENT-BGSCAN-STALL`
  with `retry=0` for the first trigger and `retry=1` for the follow-up.
  The check sends no probe traffic and never requests a disconnect or
  reassociation.
  A one-way flow can trigger a survey, and unrelated incoming packets
  can hide a stalled flow. Polling the driver also costs power.
* If a known-channel survey produces no fresh BSS at all, the station
  has received traffic within the last second and the next survey is
  scheduled sooner than the ordinary retry, the survey timer handles
  the retry. This avoids queuing a second scan while traffic continues.
  Manual scans, explicit reassociation, full surveys and disconnected
  recovery keep their normal processing.
* The following selection and retry changes apply whenever this experimental
  binary runs, even with the three-field scan schedule. During automatic
  roaming within a connected profile, a fresh weak target below −70 dBm
  generally needs a 6 dB advantage. A 3–5 dB gain can qualify when the current
  AP is at or below −85 dBm and the candidate reaches −83 dBm on two
  consecutive scans of the same pair no more than eight seconds apart. Only
  the first qualifying pair in scan order is saved for confirmation. The
  ordinary supplicant decision still applies. A live signal poll can veto
  a move to a weaker AP if the link has recovered during the scan.
* If the last sample of the current AP is under eight seconds old and the
  scan missed it once, defer a weak target less than 3 dB above the live
  signal. On a second miss, defer only if the current sample is less than
  four seconds old and the target is at or below −88 dBm and at least
  3 dB weaker than the live signal. This check stops deferring on a third
  miss. A stale driver reading can delay recovery. Explicit reassociation
  and reconnection after a disconnect bypass this check.
* With `ignore_old_scan_res=1`, an initial loss of an established, unpinned
  infrastructure link does not count as a failed association when the
  supplicant has another BSS to try on the same network. It retains the
  per-BSSID penalty and requests a scan after 100 ms. Failed associations
  and handshake failures still count.
* During the first 12 seconds after that link drops, up to four normal
  scans with no match can request the next scan after one second. This
  also works when all peers have aged out. It requires the same enabled,
  unpinned profile, old-result filtering and fewer than four consecutive
  failures. The short wait only replaces a longer idle interval. It does
  not change scan coverage, manual scans or association failure delays.
  A successful connection ends the burst. Extra scans cost power while
  the station is out of range.
* After four consecutive failures, the normal no-match retry can move
  forward to the expiry of a temporary profile hold. Authentication holds
  and per-BSSID ignore lists remain in force.

Measure the gaps between actual gateway replies, along with the time from
`CONNECTED` to the next reply. Record failed attempts and returns to the
same AP. Vary one component at a time, including any driver changes.
Synthetic checks cannot establish the effect on radio association, mesh
forwarding or packet loss.
