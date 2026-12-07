# Aico Link SMT test station

A host program for checking freshly assembled Aico Link boards. Double-click
`start-smt-test.command` (macOS) and a page opens in the browser: choose the
MCU SWD port and the RV1106 debug UART, press 开始检测, and the station runs the
MCU and RV1106 checks one after another, shows the current check and the
progress live, and ends with a PASS/FAIL summary. Each board gets a report
folder under `reports/`.

The operator documentation (wiring, board preparation, the checks, flashing
and the report format) is kept with the test firmware bundles, outside this
repository. How to build a bundle is below, in
[Firmware bundle](#firmware-bundle).

## Start

- macOS: double-click `start-smt-test.command`. The first start creates
  `.venv` with Python 3.10 or newer and installs `requirements.txt` (needs
  network access once).
- Linux: run `./start-smt-test.command`.
- Windows: double-click `start-smt-test.bat`. It needs Python 3.10 or newer
  from python.org (the `py` launcher) and creates `.venv` the same way.

The 固件烧录 tab flashes the MCU, GX8002 and RV1106 images of a firmware
bundle in one run. GX8002 flashing needs Docker Desktop on every system
(bootx exists only for Linux x86-64). RV1106 flashing uses Rockchip's
upgrade_tool: `../upgrade_tool/` on macOS, the SDK's Linux tool on Linux, and
the SDK's `upgrade_tool.exe` on Windows, which also needs the Rockusb driver
from `../pico-sdk/tools/windows/DriverAssitant_v5.12.zip`.

## Station package

A station PC does not need a repository checkout. From the repository root:

```bash
python3 smt-test/package_station.py
```

writes `smt-test/dist/aico-smt-station-<version>.zip`. It holds this folder,
the board scripts, `aico-power`, the upgrade_tool for each system, and the
Rockusb driver installer, all under their repository paths. Unpack it and
start `aico-smt-station/smt-test/start-smt-test.*`. Firmware bundles are
separate; see [Firmware bundle](#firmware-bundle).

Or start it by hand from this folder:

```bash
.venv/bin/python -m smt_test --port 8765
```

The page is served on `127.0.0.1` only. Closing the terminal window or the
退出程序 button stops the station.

## Firmware bundle

The 固件烧录 tab flashes from a bundle folder: press 选择文件夹… next to
固件目录 and pick the folder itself (the one holding `mcu/`, `gx8002/` and
`rv1106/`). The page then marks which images it found. A bundle may hold any
subset of the three targets: tick only the targets it holds, since a ticked
target whose image is missing fails. The RV1106 镜像 choice picks the factory
test image (before the SMT checks) or the production image (before a board
ships).

| Bundle path | Content | Built in |
| --- | --- | --- |
| `mcu/aico-power-hub.bin` | GD32L235 power-hub firmware, flashed over SWD | `aico-mcu` |
| `mcu/GigaDevice.GD32L23x_DFP.2.3.0.pack` | pyOCD target pack for the GD32L235 (fixed SHA-256) | `aico-mcu`, `third_party/packs/` |
| `gx8002/mcu_nor.bin` | GX8002 wake-word firmware, at most 512 KiB | `gx8002-lvp-tws` |
| `gx8002/bootx` | NationalChip download tool, Linux x86-64, run in Docker (fixed SHA-256) | `gx8002-lvp-tws`, `tools/bootx/` |
| `rv1106/update.img` | RV1106 production Debian image | this repository |
| `rv1106/update-factory-test.img` | Same image with the station's default `aico` password, for the SMT checks | this repository |
| `SHA256SUMS` | SHA-256 of the images; the station checks each image against it | `make_bundle.py` |

The pack and `bootx` may also sit in a top-level `tools/` folder. The station
refuses a pack or `bootx` whose hash differs from the one pinned in
`smt_test/flash.py`. `make_bundle.py` also copies the `.elf`, `.hex`, `.map`
and build config next to the images, and writes a `BUILD_INFO.txt` per target
with the source repository, branch and commit; the station ignores those.

Build each target from the branch that matches the board (`hw-v2` for SCH V2):

- MCU, in `aico-mcu`: `scripts/build.sh`. Output in `build/firmware/`.
- GX8002, in `gx8002-lvp-tws`, with the C-SKY toolchain (Linux x86-64, or a
  `linux/amd64` Docker container):

  ```bash
  cp configs/aico_link_sch_v2.config .config
  make clean && make defconfig && make
  python3 app/aico_wakeup/tools/check_image.py output/mcu.elf output/mcu_nor.bin
  ```

  Output in `output/`. Use the `aico_link_sch_v2` preset: other configs, such
  as the diagnostics build, flash fine but are not the production firmware.
- RV1106, in this repository on an x86-64 Linux build host (see
  `docs/01-getting-started/firmware.md`):

  ```bash
  ./debian_build.sh
  AICO_FACTORY_TEST_PASSWORD=Aico1234 scripts/debian-system/build.sh factory-test
  ```

  Outputs `output/debian/image/update.img` and
  `output/debian-system/image-factory-test/update-factory-test.img`. The
  password must match what the station types on the debug UART (`Aico1234`,
  the default).

Then assemble the bundle; the folder must not exist yet:

```bash
python3 smt-test/make_bundle.py ~/aico-bundle-hw-v2 \
  --mcu ../aico-mcu --gx8002 ../gx8002-lvp-tws --rv1106 .
```

Each `--target` takes the checkout that built it or any folder holding the
same files, such as the images copied back from the build host. The script
finds the outputs at the paths above, runs the station's own checks on them
(MCU image header, GX8002 size, pack and `bootx` hashes), and stops without
leaving a folder if a required file is missing or would be refused. It warns
when the GX8002 `.config` differs from the `aico_link_sch_v2` preset, or
cannot be compared because the folder lacks the config or the preset. Copy
the finished folder to the station PC.

## Layout

| Path | Content |
| --- | --- |
| `smt_test/` | Station: web server, run engine, MCU (pyOCD) and RV1106 (serial console) checks, flashing (`flash.py`), sleep-check wake driver (`wake.py`), page |
| `tests/test_smt_test.py` | Host tests (standard library only), also run by the `smt-test` manifest suite |
| `package_station.py` | Builds the station package for a station PC |
| `make_bundle.py` | Assembles a firmware bundle from the build outputs |
| `firmware/mcu/aico-power-hub.bin` | Optional reference MCU image (not committed); when present it is compared with the MCU flash |
| `reports/` | One folder per board (not committed) |

The RV1106 suites are the board scripts in `../scripts/board/`; the station
uploads them over the debug UART at the start of every run, so they always
match this checkout.
