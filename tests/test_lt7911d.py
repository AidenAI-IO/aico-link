"""Compile the Pico Zero DTB and exercise the actual LT7911D sampling code."""

from pathlib import Path
import subprocess
import tempfile


ROOT = Path(__file__).resolve().parents[1]
KERNEL = ROOT / "pico-sdk/sysdrv/source/kernel"
DTS = KERNEL / "arch/arm/boot/dts"
DRIVER = KERNEL / "drivers/media/i2c"


def board_config(board):
    config = ROOT / "scripts/debian-system/BoardConfig-EMMC-Debian13-RV1106_Luckfox_Pico_Zero-IPC.mk"
    return subprocess.check_output([
        "bash", "-ec", 'DEBIAN_SYSTEM_BOARD=$1; source "$2"; echo "$RK_KERNEL_DTS $RK_KERNEL_DEFCONFIG_FRAGMENT"',
        "_", board, config,
    ], text=True).split()


def check_board(tmp):
    default, *production = board_config("")
    assert default == "rv1106g-aico-custom.dts" and "aico-rk628.config" in production
    target, *fragments = board_config("pico-zero-lt7911d")
    assert "luckfox-lt7911d.config" in fragments and "aico-rk628.config" not in fragments
    assert "CONFIG_VIDEO_LT7911D=y" in (
        KERNEL / "arch/arm/configs/luckfox-lt7911d.config"
    ).read_text().splitlines()
    source = tmp / "board.dts"
    blob = tmp / "board.dtb"
    subprocess.run([
        "gcc", "-E", "-nostdinc", "-undef", "-D__DTS__", "-x", "assembler-with-cpp",
        "-I", KERNEL / "include", "-I", DTS,
        DTS / target, "-o", source,
    ], check=True)
    subprocess.run(["dtc", "-q", "-I", "dts", "-O", "dtb", "-o", blob, source], check=True)

    audit = ["bash", ROOT / "scripts/debian-system/audit-lt7911d-dtb.sh", blob]
    subprocess.run(audit, check=True)
    bridge = "/i2c@ff470000/lt7911d@2b"
    props = subprocess.check_output(["fdtget", "-p", blob, bridge], text=True)
    assert "clocks" not in props
    subprocess.run(["fdtput", blob, bridge, "reset-gpios", "1", "21", "1"], check=True)
    rejected = subprocess.run(audit, text=True, capture_output=True)
    assert rejected.returncode and "reset output" in rejected.stderr


def check_sampling(tmp):
    driver = (DRIVER / "lt7911d.c").read_text()
    start = driver.index("static int lt7911d_window_open(")
    end = driver.index("static inline bool tx_5v_power_present(", start)
    query = driver.index("static int lt7911d_g_dv_timings(")
    query_end = driver.index("static int lt7911d_enum_dv_timings(", query)
    stream = driver.index("static int lt7911d_s_stream(")
    stream_end = driver.index("static int lt7911d_enum_mbus_code(", stream)
    (tmp / "driver-sample.inc").write_text(
        driver[start:end] + driver[query:query_end] + driver[stream:stream_end]
    )
    exe = tmp / "lt7911d"
    subprocess.run([
        "gcc", "-std=gnu11", "-Wall", "-Wextra", "-Werror", "-I", DRIVER, "-I", tmp,
        ROOT / "tests/lt7911d_harness.c", "-o", exe,
    ], check=True)
    subprocess.run([exe], check=True)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory:
        check_board(Path(directory))
        check_sampling(Path(directory))
