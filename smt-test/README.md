# Aico Link SMT test station

A host program for checking freshly assembled Aico Link boards. Double-click
`start-smt-test.command` (macOS) and a page opens in the browser: choose the
MCU SWD port and the RV1106 debug UART, press 开始检测, and the station runs the
MCU and RV1106 checks one after another, shows the current check and the
progress live, and ends with a PASS/FAIL summary. Each board gets a report
folder under `reports/`.

See [SMT test station](../docs/03-hardware/smt-test.md) for what is checked,
the board preparation and the report format.

## Start

- macOS: double-click `start-smt-test.command`. The first start creates
  `.venv` with Python 3.10 or newer and installs `requirements.txt` (needs
  network access once).
- Linux: run `./start-smt-test.command`.
- Windows: double-click `start-smt-test.bat` (not yet tried on Windows).

The 固件烧录 tab flashes the MCU, GX8002 and RV1106 images of a firmware
bundle in one run; see [Wiring](../docs/03-hardware/smt-test.md#wiring) for
the connections and [Flashing](../docs/03-hardware/smt-test.md#flashing) for
the bundle layout. GX8002 flashing needs Docker Desktop.

Or start it by hand from this folder:

```bash
.venv/bin/python -m smt_test --port 8765
```

The page is served on `127.0.0.1` only. Closing the terminal window or the
退出程序 button stops the station.

## Layout

| Path | Content |
| --- | --- |
| `smt_test/` | Station: web server, run engine, MCU (pyOCD) and RV1106 (serial console) checks, flashing (`flash.py`), sleep-check wake driver (`wake.py`), page |
| `tests/test_smt_test.py` | Host tests (standard library only), also run by the `smt-test` manifest suite |
| `firmware/mcu/aico-power-hub.bin` | Optional reference MCU image (not committed); when present it is compared with the MCU flash |
| `reports/` | One folder per board (not committed) |

The RV1106 suites are the board scripts in `../scripts/board/`; the station
uploads them over the debug UART at the start of every run, so they always
match this checkout.
