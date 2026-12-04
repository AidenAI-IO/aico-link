# SMT test station

`smt-test/` is a host program for the first check of freshly assembled Aico
Link boards. It needs two USB connections to the board under test: the
CMSIS-DAP probe on the MCU SWD header and a USB-UART on the RV1106 debug UART.
No network, SSH or USB gadget connection to the board is used.

The operator double-clicks `smt-test/start-smt-test.command`, picks the two
serial ports on the page that opens, optionally scans the board label, and
presses 开始检测. The page shows the current check, the overall progress and
every result line while the run is going, and a PASS/FAIL summary with the
list of failures and warnings at the end. 下一块 resets the page for the
next board; the port choice is kept.

## Wiring

The probe and the adapters connect through the interface FPC (V2), whose
16-pin header J17 brings out the board's J2. The SWD and GX8002 pins sit
behind the board's mode switch, so MODE must be held high for both tabs:

| Connection | FPC J17 | Board J2 |
| --- | --- | --- |
| MODE high | 8 to 15 (MCU_3V3) | 12 to 20 (MCU_3V3) |
| MCU SWD | 12 SWCLK, 13 SWDIO, 16 GND | 16 SWCLK, 17 SWDIO, 21 GND |
| RV1106 debug UART | 2 RV1106 TX (adapter RX), 3 RV1106 RX (adapter TX) | 3, 4 |
| GX8002 UART0 (flashing only) | 9 GX8002 RX (adapter TX), 10 GX8002 TX (adapter RX) | 13, 14 |

The pins follow the final V2 schematic (`AIDEN_Sch_v2_FinalNew_20261201`).
Boards built from SCH V2.19 have SWDIO and SWCLK the other way round: SWDIO
on J17-12 / J2-16 and SWCLK on J17-13 / J2-17. J17-1 is the charger's system
rail (VCHG), not 3.3 V; leave it unconnected.

## Board preparation

- The MCU runs its normal firmware; the station only reads it, apart from the
  wake pin it drives in the sleep check (see [Sleep and wake](#sleep-and-wake)).
- The RV1106 has an image on eMMC and boots it. The station waits for the
  login prompt, so the board can be powered before or after the run starts.
- The station logs in on the debug UART as `aico` with the password from the
  advanced settings (default `Aico1234`) and uses `sudo`. The production
  image locks the `aico` account until the owner sets a device password, so
  boards are tested on the factory test image (see
  [Factory test image](#factory-test-image)) and get the production image
  before they ship.

### Factory test image

The factory test image is the production image with a device password
already in userdata. At boot, `aico-lan-access-sync` applies it to the `aico`
account as it does for a password set in Config Web, so console login and
`sudo` work with it. Boot, rootfs and the production `update.img` are
unchanged. Build it on the Linux build host after the `images` and `config`
actions:

```bash
AICO_FACTORY_TEST_PASSWORD=Aico1234 scripts/debian-system/build.sh factory-test
```

It writes `output/debian-system/image-factory-test/update-factory-test.img`.
`AICO_FACTORY_TEST_PASSWORD` defaults to `Aico1234` and follows the device
password rules (6 to 72 bytes); a different value must also be entered in the
station's advanced settings. The image also carries the marker
`/userdata/system/factory-test`. The production audit fails when userdata
holds a device password or the marker, and the station's 板卡信息 step warns
when it finds the marker.

The production flow is: flash the factory test image, run the checks, then
flash the production `update.img`. Flashing replaces userdata, so the known
password does not survive onto a shipped board.

## Checks

The run is a fixed sequence of steps. A step whose prerequisite failed is
reported as skipped, so one fault does not produce a cascade of failures.

| Step | Prerequisite | Checks |
| --- | --- | --- |
| 串口确认 | – | Two different ports are selected |
| MCU 连接（SWD） | ports | The port belongs to a CMSIS-DAP probe (matched by USB serial number); SWD attach at 1 MHz, then 100 kHz; Cortex-M23 CPUID; 128 KiB flash / 24 KiB SRAM from the GD32 memory density word; core running or sleeping, not in lockup |
| MCU 固件 | MCU connect | Flash holds a valid vector table; when `smt-test/firmware/mcu/aico-power-hub.bin` (or the file named in the advanced settings) exists, the flash content equals it |
| MCU 运行状态 | MCU connect | The RAM debug log (located by its header) grows within 6.5 s; board variant line; the last battery refresh: charger and BQ27220 gauge I2C answers |
| RV1106 启动 | ports | A login or shell prompt appears within the boot timeout (default 150 s); two `Booting Linux` banners mean a reboot loop and fail the step, with the count of kernel `voltage jitter detected` reports |
| RV1106 登录 | boot | Login, `sudo` to root; kernel console messages are silenced (`dmesg -n 1`) for the run and restored afterwards |
| RV1106 板卡信息 | login | Device tree model is Aico Link; OS and kernel; eMMC present; memory; `systemctl is-system-running`; a warning when the board runs the factory test image |
| 上传检测脚本 | login | `scripts/board/` of this checkout, with `overlay-debian/usr/bin/aico-power`, is uploaded over the UART (base64, verified by SHA-256) to `/tmp/aico-smt/board` |
| 基础冒烟 … 休眠唤醒 | upload | The selected suites of [Board hardware tests](board-hardware-tests.md), run with `board_hw_test.sh --only <suite>` |

The SWD connection attaches without halting or resetting the MCU, so the MCU
keeps the RV1106 powered throughout. It writes target memory only in the
休眠唤醒 step, to drive one pin. The checks flash nothing; flashing is the
separate 固件烧录 tab, described in [Flashing](#flashing).

Steps that need a person (speech, LED confirmation, touch key, cable
handling) run only when 人工参与的检测 is ticked under the suite list; it is
off by default, and those steps then report `[SKIP]`. With it ticked, the
suites run with `--interactive`: an instruction for the operator appears in a
banner above the step list, and a question the board waits on shows 继续, or
是 and 否, which the station types into the board's console. Waiting for an
answer does not count towards the stall timeout. The HDMI suite needs an HDMI
source on the input. Every `[PASS]`, `[WARN]`, `[FAIL]` and `[SKIP]` line of a
suite becomes one result on the page, prefixed with its section.

The verdict is FAIL when any result failed, PASS otherwise; warnings do not
fail a board. 停止检测 interrupts the running command, skips the remaining
steps and reports the run as aborted.

### Sleep and wake

The 休眠唤醒 step runs the [sleep suite](board-hardware-tests.md#sleep-board_hw_sleepsh)
with `--suspend` and checks that the MCU wakes a suspended RV1106. Its cycles
are s2idle and deep sleep, each woken by EXT_WAKE_IN, and deep sleep woken by
the MCU wake-up timer; with 人工参与的检测 ticked, a deep-sleep cycle woken by
the touch key follows. Without an SWD connection only the timer cycles run.
Deep sleep needs a board with the MCU-to-RV wake line (SCH V2.19 and later).

For an EXT_WAKE_IN cycle the station plays the device on the expansion
connector. J17-14 is EXT_WAKE_IN only in user mode, and MODE is high for the
SWD probe, so the station drives the MCU's PA8 itself: it waits until the
RV1106 is asleep (in deep sleep, until rv1106_pm prints `-WFI-` on the debug
UART), switches PA8 to an output driven high for 200 ms over SWD, and puts the
pin back as it found it. The MCU keeps running. The step then checks:

- the MCU pulses PA12, the wake line to the RV1106's GPIO0_A4, as read over
  SWD;
- in deep sleep, the wake report rv1106_pm prints on the debug UART names a
  GPIO0 interrupt on GPIO0_A4;
- on the board, as for every cycle: the time asleep, the `external_input`
  wake event from the MCU, the `mcu-wake` interrupt count, and the MCU link
  and suspend recovery after resume.

A board whose wake fails is woken by the fallback wake-up timer about a
minute later, so the run goes on.

## Flashing

The 固件烧录 tab flashes the three images of a firmware bundle in one run:
MCU, then GX8002, then RV1106. Each target can be deselected. It needs the
CMSIS-DAP probe on the MCU SWD pins and a USB-UART on the GX8002 UART0, both
with MODE held high (see [Wiring](#wiring)), and the board's RV1106 USB-C
port, with the RV1106 in Maskrom or Loader mode.

The operator picks the bundle folder with 选择文件夹…, which opens the system
folder dialog on the station computer; the page then marks which images the
folder holds, and the station remembers the choice. The bundle folder holds:

| File | Used for |
| --- | --- |
| `mcu/aico-power-hub.bin` | MCU image |
| `mcu/GigaDevice.GD32L23x_DFP.2.3.0.pack` | GigaDevice flash algorithm (pinned SHA-256; copy from aico-mcu `third_party/packs/`) |
| `gx8002/mcu_nor.bin` | GX8002 image |
| `gx8002/bootx` | NationalChip bootx v1.12.15 (pinned SHA-256; from gx8002-lvp-tws `tools/bootx/`) |
| `rv1106/update.img` | RV1106 production image |
| `rv1106/update-factory-test.img` | RV1106 factory test image (see [Factory test image](#factory-test-image)) |
| `SHA256SUMS` | Checksums of the images, checked before flashing |

Under RV1106 镜像 the operator picks which RV1106 image to flash: the factory
test image before the checks, or the production image before the board
ships. The choice is remembered; it starts on the production image.

The steps:

| Step | What happens |
| --- | --- |
| 固件包检查 | Image checksums against `SHA256SUMS`, the MCU image's vector table, the GX8002 image size (at most 512 KiB), the pack, bootx, Docker and `upgrade_tool` |
| MCU 固件烧录 | The procedure of aico-mcu `scripts/flash.py`: two matching full-flash reads saved as a backup, reset-halt with interrupts off, sector programming of the image only, full readback and option-byte check, reset, and a check that the core runs. An MCU that already holds the image is left alone |
| GX8002 固件烧录 | bootx dumps the whole 1 MiB flash as a backup; the run stops unless the oscillator trim record (`GRUS` at `0xFF000`) is present. bootx then writes the image at offset 0, reads it back, reads the trim record again and reboots the chip; the step finally looks for `osc_trim=1` in the GX8002 boot log |
| RV1106 固件烧录 | Waits up to 300 s for a Rockchip device in Maskrom or Loader mode, then runs `upgrade_tool uf` with the chosen image. A blank board enters Maskrom by itself; a board with a system needs BOOT held while USB-C is plugged in. This erases all data on the eMMC, userdata included, and the page asks for a confirmation |

bootx is only available for Linux x86-64, so the station runs it in a
`linux/amd64` container (`python:3.12-slim`, pulled on first use; Docker
Desktop must be running) and relays its serial port to the selected adapter,
following bootx's baud-rate changes. The adapter must support the rates
bootx selects. The GX8002 ROM answers bootx only right after power-up, so
the station switches the GX8002 supply off and on through the MCU's PA1 and
PB0 over SWD, without halting the MCU, and puts both pins back afterwards.

The backups land in the run's report folder: `mcu-backup/flash.bin` and
`option-bytes.bin`, and `gx8002/backup.bin` with `readback.bin`,
`trim-after.bin` and `boot.log`. Restoring a backup is a manual step with
the vendor tools.

## Reports

Each run writes `smt-test/reports/<date>-<time>[-<label>]/`:

| File | Content |
| --- | --- |
| `summary.txt` | Verdict, counts and every result, grouped by step |
| `report.json` | The same as structured data, with the run settings (never the password) |
| `run.log` | Everything the page showed in 实时输出 |
| `rv-console.log` | Raw bytes received on the RV1106 debug UART |
| `mcu-log.txt` | The MCU RAM debug log as read over SWD |

The suites' own evidence bundles stay on the board under
`/tmp/aico-smt/evidence`; `run.log` records their paths and SHA-256 sums.

## Requirements and limits

- Python 3.10 or newer. The launcher creates `smt-test/.venv` and installs
  `smt-test/requirements.txt` (pyserial and the pyOCD version pinned by the
  MCU project) on first start.
- The page is served on `127.0.0.1` only, and the station refuses control
  requests sent by pages from other origins.
- The station uses one board at a time.
- `start-smt-test.bat` for Windows has not been tried yet.

## Development

`smt-test/tests/test_smt_test.py` covers the console framing, log parsing,
result routing and run sequencing with fakes; the `smt-test` manifest suite
runs it. The station logic lives in `smt-test/smt_test/`: `plan.py` defines
the step sequence, `mcu.py` and `rv.py` the checks, `wake.py` the station side of
the sleep check, `runner.py` the run engine, operator prompts and report, and `server.py` with `static/` the page.
