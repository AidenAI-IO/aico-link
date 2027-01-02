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
failure counting, retry timing and association width, and cross-compiles
with Debian's Linux configuration.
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
  infrastructure link keeps the existing list of peer channels when other
  BSSs are available on the same network. The supplicant retains the
  per-BSSID penalty and requests a scan after 100 ms. In this case the
  link loss does not count as a failed association.
* When no peer channel is available and the lost BSSID has no prior
  penalty, the first unrestricted recovery scan can try just the last
  associated channel. The previous profile must be the only enabled
  network and the channel must match the previous BSS. With multiple
  enabled networks, normal scans preserve network selection across
  channels. A miss schedules a normal scan immediately. This costs one
  extra channel scan if the network has moved.
  The hint is consumed once and expires with the recovery window.
  Manual scans, passive scans, autoscan and explicit channel restrictions
  take precedence. The single-channel check preserves the normal failure
  count, BSSID penalties and authentication backoff.
* During the first 12 seconds after that link drops, up to four normal
  scans with no match can request the next scan after one second. This
  also works when all peers have aged out. It requires the same enabled,
  unpinned profile, old-result filtering and fewer than four consecutive
  failures. The short wait only replaces a longer idle interval. It does
  not narrow these follow-up scans or change association failure delays.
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

## Select bandwidth at association time

The experimental supplicant can request 20 MHz when it already plans to
connect, roam or reassociate to a weak 5 GHz BSS. This option is off by
default. It requires the updated AIC8800D80 SDIO driver on Linux 5.10 or
later and a single active station interface. Test it separately from the
OMN tool below. It limits both directions and can reduce throughput.

For example, set a threshold of −75 dBm on the running experimental
supplicant. Use `--` so the command accepts a negative value.

```sh
sudo wpa_cli -i wlan0 -- set assoc_20mhz_rssi -75
```

Choose a threshold based on local measurements. For startup tests, use
`assoc_20mhz_rssi=-75` in the temporary global supplement. The distribution
supplicant does not recognize this option. Disable it without saving a
profile with the following command.

```sh
sudo wpa_cli -i wlan0 -- set assoc_20mhz_rssi 0
```

* Both changes take effect at the next association. They never request a
  scan, disconnect, interface restart or mid-connection width change.
* The selected BSSID needs a valid dBm reading no more than five seconds
  old and no recorded scan miss. At or below the threshold the request
  disables HT40. Each decision uses the latest reading. The policy does
  not compare throughput, latency or loss across channel widths.
* Explicit profile limits take precedence. While the connection failure
  counter is nonzero, the policy leaves width negotiation alone. This
  includes recovery after a link loss with no cached peer to try.
* The driver advertises the HT width override to cfg80211. It translates
  a masked request to clear the HT width bit (also used by the existing
  `disable_ht40=1` network setting) into consistent HT, VHT, HE and PHY
  limits before firmware association. It restores the original capabilities
  on the next unrestricted request. A boot-time 20 MHz limit still applies.
  The firmware setting is radio-wide, so the driver restores the baseline
  before adding another interface and skips overrides during concurrency.
* Check the negotiated width with `iw dev wlan0 info`, then compare the
  per-peer `rx_rate` counters under traffic. Measure packet gaps separately.
  A successful 20 MHz association alone cannot demonstrate a faster handoff
  or rule out downstream loss. A strong signal on an existing narrow
  connection does not by itself trigger a return to wider channels.

## Evaluate recovery on natural connections

The optional `adaptive.py` monitor compares recovery on repeated visits
to the same 5 GHz BSS. Use the updated D80 SDIO driver and the standalone
supplicant above. Leave `assoc_20mhz_rssi=0`, keep a single station on
`wlan0` and stop other width experiments. The monitor needs Python 3,
iproute2, iputils-ping and access to the local supplicant control socket.
It does not install a service or save a profile.

Run a single measurement on the existing connection first. This also
works with the distribution supplicant and cannot set a width hint.

```sh
sudo python3 adaptive.py
```

For a controlled experiment, run one monitor with the standalone
supplicant. It waits for future completed connections. Stop with Ctrl+C.

```sh
sudo python3 adaptive.py --auto
```

* The monitor sends ICMP echoes to the IPv4 default gateway on
  `wlan0` at 250 ms intervals. It evaluates the first 25 sequence numbers
  even if iputils sends more. It records the first reply, longest gap
  including the start and end of the six-second send window, and missing
  sequence numbers at the seven-second deadline. Times start when the
  probe begins, after the connection event, signal poll and route lookup.
  These are round trips. Gateway load, ICMP policies, ARP and uplink
  problems can affect them. They do not identify downstream packet loss,
  the first radio frame, the AP transmit rate or maximum throughput.
* The experiment needs an existing route, at least four replies, a
  stable connection, and measured signal within 5 dB of the target scan.
  If DHCP has not established a route yet, the visit is skipped. A new
  connection during measurement cancels the old sample. Previous
  measurements are compared only within five minutes for the same
  profile, BSS cache entry, channel and gateway at similar signal levels.
* Two poor visits at the same negotiated width (40 or 80 MHz) allow
  one 20 MHz request on a future association. A gap of at least one
  second or at least six missing replies qualifies as poor. Continue
  only if the station actually negotiated 20 MHz, the longest gap is
  at most 600 ms and at most one reply is missing. After up to three
  narrow visits, return to ordinary negotiation for a fresh comparison.
  These are experimental responsiveness targets. They favor recovery
  and can sacrifice throughput. A healthy connection stays unrestricted.
* A recommendation is bound to the completed connection that produced
  it. It expires after five minutes or when the BSS leaves the cache,
  and is consumed once on the next targeted attempt. A different profile
  or channel, a signal change over 5 dB, an explicit limit, stale data
  or an outstanding failure prevents automatic narrowing. Regular exit
  clears pending hints. An abnormal exit can leave one pending hint per
  BSS until expiry. Neither exit changes an existing connection.
* This experiment sends no OMN, triggers no scan and never requests a
  disconnect or reassociation. Measurements cost airtime and power.
  Compare independent downlink traffic before drawing conclusions about
  a particular deployment. The policy does not learn across reboots.

### Check the two directions separately

Use an optional second machine on the same trusted IPv4 LAN to distinguish
an interruption toward the board from an interruption in the other
direction. A wired peer helps isolate the board's wireless hop. Use a
stable board IP and allow UDP port 42147 between the two machines.
The same Python file runs on both ends. Start the peer with the board's
Wi-Fi address (example addresses below).

```sh
python3 adaptive.py --serve 192.0.2.10
```

On the board, supply the peer's LAN address. The first command runs one
measurement with the existing connection. The second waits for future
connections and requires the experimental supplicant and driver.

```sh
sudo python3 adaptive.py --peer 192.0.2.20
sudo python3 adaptive.py --peer 192.0.2.20 --auto
```

* Peer mode replaces gateway pings. The board still checks its default
  route before and after measuring. The sockets use a fixed peer IP and
  port, a TTL of one and a random visit identifier. The identifier
  separates measurements and provides no authentication. A new visit
  supersedes an unfinished one on both ends. The peer ignores late
  probes from recent visits. Stop both processes with Ctrl+C when done.
* Each end sends 25 numbered datagrams at 250 ms intervals. The first
  uplink packet received starts the peer's independent schedule. The
  peer also sends two copies of its uplink arrival report. All gaps use
  local monotonic clocks. Downlink `first` includes the time taken to
  start the peer. The uplink clock starts at first reception, so no
  one-way latency is inferred. The board counts each sequence number
  once and freezes its downlink results after seven seconds.
* A long downlink gap can hide both reports. If downlink delivery was
  poor but the first packet arrived within 600 ms, the board requests
  the latest report once per second for up to 16 more seconds. Late
  data cannot fill gaps in the original measurement. The standalone
  supplicant still requires measurements to start within one second of
  connection and accepts results for up to 25 seconds. Rebuild it for
  this experiment. Earlier versions stop accepting results after nine
  seconds.
* Only downlink results with a healthy uplink qualify for the policy
  above. The uplink must have at most one missing packet and no gap
  over 600 ms, including any shortfall in the expected six-second span.
  No valid report, a long local scheduling pause, fewer than four packets
  in either direction, or a stalled uplink makes a visit inconclusive.
  Peer mode never falls back to gateway pings.
* A directional gap can include delays on the peer, the LAN, the mesh
  backhaul or either endpoint. The test cannot identify the AP's actual
  transmitted rate or locate losses inside the radio.

Run `python3 -B check-adaptive.py` from this directory for the monitor
checks. The native checks in `build.sh` cover the supplicant side.

## Independent D80 downlink width experiment

The standalone `aico-omn` tool uses VHT Operating Mode Notification (OMN)
to ask the associated AP to limit downlink bandwidth for this station.
It works alongside the packaged supplicant and roaming guard. It does not
install a service, change network profiles, trigger scans or initiate
reassociation. It leaves the AP channel, uplink policy and driver settings
alone. Keep a separate management connection such as USB throughout the test.

Build from the repository root on Debian 13 with armhf multiarch,
`build-essential`, `gcc-arm-linux-gnueabihf`, `libc6-dev-armhf-cross`,
`libnl-3-dev:armhf` and `libnl-genl-3-dev:armhf`. The script runs native
policy and encoding checks before cross-compiling to a new output path.

```sh
scripts/debian-system/wifi-roaming/build-omn.sh /tmp/aico-omn
```

Copy the binary to an executable directory on the board. It uses the
armhf `libnl-3-200` and `libnl-genl-3-200` runtime libraries. Run one instance
at a time. The read-only check requires an AIC8800D80 SDIO station on
`wlan0`, an 80 MHz association on 5 GHz and an AP advertising Extended
Capabilities bit 62 in the scan cache.

```sh
sudo ./aico-omn check
sudo ./aico-omn auto
```

* The monitor samples RSSI about every 250 ms. Two consecutive readings
  at or below −75 dBm request 40 MHz. Eight at or above −65 dBm request
  a return to 80 MHz. The minimum hold after an acknowledged change is
  five seconds. The D80 uses one receive stream at both widths.
* Each request allows one retry. A failed change starts a 15-second
  backoff. If the 40 MHz request remains unconfirmed, the tool attempts
  to restore 80 MHz in case only the acknowledgement was lost. It checks
  the association again before each transmission. A carrier change resets
  the policy even if the station reconnects to the same BSSID.
* Ctrl+C, SIGTERM and SIGHUP request a clean exit with a best-effort
  restore on the same association. After an abnormal exit or a failed
  restore, use `sudo ./aico-omn restore` on the affected connection.
  This sends an 80 MHz notification to the **current** AP.
* Log timestamps use monotonic milliseconds. `ack=1` means the radio
  reported an ACK, `ack=-1` means no ACK and `ack=0` means no matching
  status. Confirm actual reception under traffic with the driver's per-peer
  `rx_rate` histogram and independent packet streams in both directions.
  The interface width can still read 80 MHz during 40 MHz reception.

Keep this experiment opt-in. Polling costs power, narrower reception can
reduce throughput and weak links can still stall after a successful request.
Runtime 20 MHz notifications were followed by disconnects in three of five
trials on the test mesh, so this tool only requests 40 or 80 MHz. The
separate `AICO_WIFI_20MHZ_ONLY` driver option limits capabilities at
association time and is incompatible with this experiment's 80 MHz check.
