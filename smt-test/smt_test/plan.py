"""The test plan: which steps run, in what order, and what they depend on."""
import datetime
import os
import re

from . import flash, mcu, rv
from .runner import Step

TOOL_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
REPORTS_DIR = os.path.join(TOOL_DIR, "reports")
DEFAULT_MCU_REFERENCE = os.path.join(TOOL_DIR, "firmware", "mcu", "aico-power-hub.bin")

# Rough durations in seconds; they only weight the overall progress bar.
SUITE_WEIGHTS = {"lowlevel": 40, "audio": 90, "hdmi": 60, "mcu": 40, "peripherals": 90, "sleep": 120}


def step_ports(ctx, rep):
    # The probe's serial port may carry the RV1106 debug UART: pyOCD drives SWD
    # through the probe's other USB interface, so both can share one port.
    mcu_port, rv_port = ctx["mcu_port"], ctx["rv_port"]
    rep.passed(f"MCU SWD 串口：{mcu_port['device']}（{mcu_port.get('description') or '?'}）")
    shared = "，与 MCU SWD 共用调试器" if rv_port["device"] == mcu_port["device"] else ""
    rep.passed(f"RV1106 调试串口：{rv_port['device']}（{rv_port.get('description') or '?'}{shared}）")


def safe_label(label):
    return re.sub(r"[^A-Za-z0-9._-]+", "_", label or "").strip("_")[:40]


def report_dir_for(label, now=None):
    """Create and return a new report directory named after the time and label."""
    now = now or datetime.datetime.now()
    name = now.strftime("%Y%m%d-%H%M%S")
    if safe_label(label):
        name += "-" + safe_label(label)
    path = os.path.join(REPORTS_DIR, name)
    try:
        os.makedirs(REPORTS_DIR, exist_ok=True)
        for number in range(2, 1000):
            try:
                os.mkdir(path)  # atomic: two runs in the same second get different directories
                return path
            except FileExistsError:
                path = os.path.join(REPORTS_DIR, f"{name}-{number}")
    except OSError as exc:
        raise RuntimeError(f"无法创建报告目录 {path}：{exc}") from exc
    raise RuntimeError(f"无法创建报告目录 {path}：同名目录过多")


def build(settings):
    """Steps for one run. settings: suites, mcu_reference, ..."""
    steps = [
        Step("ports", "串口确认", "准备", 1, step_ports,
             description="检查所选的串口"),
        Step("mcu_connect", "MCU 连接（SWD）", "MCU", 3, mcu.step_connect, ["ports"],
             "通过 SWD 连接 GD32L235，读取内核与器件信息，不暂停、不复位"),
        Step("mcu_firmware", "MCU 固件", "MCU", 4, mcu.step_firmware, ["mcu_connect"],
             "检查 Flash 中是否有有效固件，并与参考固件比对"),
        Step("mcu_runtime", "MCU 运行状态", "MCU", 8, mcu.step_runtime, ["mcu_connect"],
             "读取固件日志：运行状态、充电芯片与电量计 I2C"),
        Step("rv_console", "RV1106 启动", "RV1106", 20, rv.step_console, ["ports"],
             "等待登录提示，检查是否反复重启或电压抖动"),
        Step("rv_login", "RV1106 登录", "RV1106", 4, rv.step_login, ["rv_console"],
             "串口登录并获取 root 权限"),
        Step("rv_info", "RV1106 板卡信息", "RV1106", 2, rv.step_info, ["rv_login"],
             "型号、系统版本、eMMC、内存、systemd 状态"),
        Step("rv_upload", "上传检测脚本", "RV1106", 20, rv.step_upload, ["rv_login"],
             "通过调试串口上传 scripts/board"),
    ]
    for suite in rv.SUITE_ORDER:
        if suite not in settings["suites"]:
            continue
        title, description, _ = rv.SUITES[suite]
        steps.append(Step(f"suite_{suite}", title, "板端检测", SUITE_WEIGHTS[suite],
                          rv.make_suite_step(suite), ["rv_upload"], description))
    return steps


DEFAULT_BUNDLE = os.path.join(TOOL_DIR, "firmware")


def step_flash_ports(ctx, rep):
    # SWD and the probe's own serial port are separate USB interfaces, so the
    # GX8002 UART may be the SWD probe's serial port.
    mcu_port, gx_port = ctx.get("mcu_port"), ctx.get("gx_port")
    if mcu_port:
        rep.passed(f"MCU SWD 串口：{mcu_port['device']}（{mcu_port.get('description') or '?'}）")
    if gx_port:
        shared = "，与 MCU SWD 共用调试器" if mcu_port and gx_port["device"] == mcu_port["device"] else ""
        rep.passed(f"GX8002 串口：{gx_port['device']}（{gx_port.get('description') or '?'}{shared}）")
    if "rv1106" in ctx["targets"]:
        rep.passed("RV1106：通过 USB-C（Maskrom/Loader 模式）烧录")


def build_flash(settings):
    """Steps for flashing the selected targets of a firmware bundle."""
    targets = settings["targets"]
    steps = [
        Step("ports", "串口确认", "准备", 1, step_flash_ports, description="检查所选串口"),
        Step("bundle", "固件包检查", "准备", 3, flash.step_bundle, ["ports"],
             "校验固件文件、SHA-256 与烧录工具"),
    ]
    if "mcu" in targets:
        steps.append(Step("flash_mcu", "MCU 固件烧录", "MCU", 40, flash.step_mcu_flash, ["bundle"],
                          "SWD 备份整片 Flash，写入 aico-power-hub.bin，整片回读校验后复位"))
    if "gx8002" in targets:
        requires = ["bundle"] + (["flash_mcu"] if "mcu" in targets else [])
        steps.append(Step("flash_gx8002", "GX8002 固件烧录", "GX8002", 60, flash.step_gx_flash, requires,
                          "备份整片 Flash 并确认校准记录，写入 mcu_nor.bin，回读校验"))
    if "rv1106" in targets:
        steps.append(Step("flash_rv1106", "RV1106 固件烧录", "RV1106", 300, flash.step_rv_flash, ["bundle"],
                          "等待 Maskrom/Loader 模式，用 upgrade_tool 全量烧录 update.img（清空 userdata）"))
    return steps
