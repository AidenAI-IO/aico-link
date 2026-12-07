"""Power MCU (GD32L235KBQ6) checks over SWD.

Everything here only reads: the probe attaches without halting or resetting
the MCU and never writes target memory, so the firmware keeps running and the
RV1106 keeps its power. The firmware's RAM debug log (see aico-mcu
include/aico/debug.h) is located by scanning SRAM for its header, so no ELF
is needed.
"""
import hashlib
import logging
import re
import struct
import threading
import time

CPUID_CORTEX_M23 = 0x411CD200
FLASH_BASE, FLASH_KIB = 0x08000000, 128
SRAM_BASE, SRAM_KIB = 0x20000000, 24
SIGNATURE_ADDR = 0x1FFFF7E0  # memory density: flash KiB (low half), SRAM KiB (high half)
LOG_MAGICS = {0x4149434F: "AICO", 0x4149444E: "AIDN"}
LOG_VERSION, LOG_CAPACITY, LOG_HEADER = 1, 4096, 20
SWD_FREQUENCIES = (1_000_000, 100_000)
LIVENESS_WAIT_S = 6.5  # the firmware logs a battery refresh every 5 s


# ---------------------------------------------------------------- pure helpers

def parse_signature(word):
    return word & 0xFFFF, word >> 16


def vector_table_ok(data):
    """Initial SP inside SRAM and a Thumb reset handler inside flash."""
    if len(data) < 8:
        return False, "向量表读取不完整"
    if data[:8] == b"\xff" * 8:
        return False, "Flash 为空（未烧录 MCU 固件）"
    sp, reset = struct.unpack_from("<II", data)
    sram_end = SRAM_BASE + SRAM_KIB * 1024
    flash_end = FLASH_BASE + FLASH_KIB * 1024
    if not (SRAM_BASE < sp <= sram_end):
        return False, f"栈指针 {sp:#010x} 不在 SRAM 内（固件无效）"
    if not (FLASH_BASE <= reset < flash_end and reset & 1):
        return False, f"复位向量 {reset:#010x} 无效"
    return True, f"向量表有效（SP={sp:#010x}，复位入口={reset:#010x}）"


def find_log(sram):
    """Return (offset, magic name, write count) of the RAM debug log, or None."""
    for magic, name in LOG_MAGICS.items():
        offset = sram.find(struct.pack("<III", magic, LOG_VERSION, LOG_CAPACITY))
        if offset >= 0 and offset + LOG_HEADER + LOG_CAPACITY <= len(sram):
            count = struct.unpack_from("<I", sram, offset + 12)[0]
            return offset, name, count
    return None


def log_text(sram, offset):
    """The newest bytes of the ring buffer, oldest first."""
    count = struct.unpack_from("<I", sram, offset + 12)[0]
    data = sram[offset + LOG_HEADER: offset + LOG_HEADER + LOG_CAPACITY]
    if count < LOG_CAPACITY:
        ring = data[:count]
    else:
        start = count % LOG_CAPACITY
        ring = data[start:] + data[:start]
    text = ring.decode("utf-8", "replace")
    if count >= LOG_CAPACITY and "\n" in text:
        text = text.split("\n", 1)[1]  # the oldest line is cut off
    return text


BATTERY_OK = re.compile(r"battery: mV=(\d+) %=(\d+) c=([01]) f=([01])")
BATTERY_FAILED = "battery: I2C refresh failed"
BATTERY_MASK = re.compile(r"battery mask/attempts/failures a=(\d+)")
BOARD_LINE = re.compile(r"^board: (.+)$", re.M)


def analyse_log(text):
    """Turn the MCU log into result items: [(result, message), ...]."""
    items = []
    board = None
    for match in BOARD_LINE.finditer(text):
        board = match.group(1).strip()
    if board:
        if board.startswith("no charger"):
            items.append(("FAIL", f"MCU 板型识别：没有充电芯片应答（{board}）"))
        else:
            items.append(("PASS", f"MCU 板型识别：{board}"))

    ok = list(BATTERY_OK.finditer(text))
    failed_at = text.rfind(BATTERY_FAILED)
    last_ok_at = ok[-1].start() if ok else -1
    if ok and last_ok_at > failed_at:
        mv, percent, charging, fault = ok[-1].groups()
        message = f"充电芯片与电量计 I2C 正常：电池 {mv} mV，{percent}%"
        if charging == "1":
            message += "，充电中"
        items.append(("PASS", message))
        if fault == "1":
            items.append(("WARN", "充电芯片报告故障状态位（f=1），请检查电池与 NTC"))
    elif failed_at >= 0:
        mask_match = None
        for match in BATTERY_MASK.finditer(text, failed_at):
            mask_match = match
            break
        if mask_match is None:
            items.append(("FAIL", "MCU 读取充电芯片/电量计失败（I2C）"))
        else:
            mask = int(mask_match.group(1))
            if mask & 0x3 != 0x3:
                items.append(("FAIL", f"充电芯片无 I2C 应答（读取掩码 {mask:#x}）：检查充电芯片焊接或 MCU 固件版本"))
            else:
                items.append(("PASS", "充电芯片 I2C 应答正常"))
            if mask & 0xC != 0xC:
                items.append(("WARN", f"电量计 BQ27220 无 I2C 应答（读取掩码 {mask:#x}）：未接电池时属正常，接电池后仍如此需检查焊接"))
    else:
        items.append(("WARN", "MCU 日志中没有电池刷新记录（固件版本不同或刚启动）"))
    return items


# ---------------------------------------------------------------- probe access

# hidapi on macOS crashes when two threads enumerate USB devices at once, and
# the web server answers requests on several threads: every enumeration goes
# through this lock, and the last result is reused while a run holds the probe.
USB_LOCK = threading.Lock()
_last_probe_ids = []


def connected_probes():
    from pyocd.core.helpers import ConnectHelper

    global _last_probe_ids
    with USB_LOCK:
        probes = ConnectHelper.get_all_connected_probes(blocking=False, print_wait_message=False)
        _last_probe_ids = [probe.unique_id for probe in probes]
        return probes


def probe_for_port(port_serial_number):
    """The CMSIS-DAP probe whose USB serial number matches the selected port."""
    probes = connected_probes()
    for probe in probes:
        # Windows reports the port's serial number upper-cased.
        if port_serial_number and probe.unique_id.upper() == port_serial_number.upper():
            return probe, probes
    return None, probes


def list_probe_ids(refresh=True):
    """Probe serial numbers; refresh=False reuses the last enumeration."""
    if not refresh:
        return list(_last_probe_ids)
    try:
        return [probe.unique_id for probe in connected_probes()]
    except Exception:
        return []


def open_session(probe, frequency):
    from pyocd.core.session import Session

    session = Session(probe, options={
        "target_override": "cortex_m",  # memory reads need no device pack
        "frequency": frequency,
        "connect_mode": "attach",
        "resume_on_disconnect": False,
        "auto_unlock": False,
        "no_config": True,
    })
    return open_or_release(session)


def open_or_release(session):
    """Open a pyOCD session, releasing the probe when opening fails.

    pyOCD claims the probe before it reaches the target, and a failed open
    (no target power, SWD wiring) keeps that claim: every later session in this
    process, and so every later run, would fail with "Unable to claim
    interface" until the station restarts.
    """
    with USB_LOCK:
        try:
            session.open()
        except BaseException:
            try:
                session.close()
            except Exception:
                pass
            raise
    return session


class MCUContext:
    """Holds the SWD session shared by the MCU steps."""

    def __init__(self):
        self.session = None
        self.frequency = None
        self.validated = False  # CPUID and density match the GD32L235KB

    @property
    def target(self):
        return self.session.target

    def close(self):
        if self.session is not None:
            try:
                self.session.close()
            except Exception:
                pass
            self.session = None


def quiet_pyocd(log):
    """Send pyOCD's own log lines to the run log instead of the terminal."""
    class Forward(logging.Handler):
        def emit(self, record):
            log("mcu", f"pyocd {record.levelname.lower()}: {record.getMessage()}")

    logger = logging.getLogger("pyocd")
    logger.handlers[:] = [Forward()]
    logger.setLevel(logging.WARNING)
    logger.propagate = False


# ---------------------------------------------------------------- steps

def step_connect(ctx, rep):
    port = ctx["mcu_port"]
    rep.detail(f"查找 {port['device']} 对应的 SWD 调试器")
    try:
        quiet_pyocd(rep.log)
        probe, probes = probe_for_port(port.get("serial_number"))
    except ImportError:
        rep.fail("缺少 pyOCD：请用 start-smt-test 启动，以便自动安装依赖")
        return
    if probe is None:
        found = "、".join(p.unique_id for p in probes) or "无"
        rep.fail(f"所选串口 {port['device']} 不属于任何 CMSIS-DAP 调试器（已连接的调试器：{found}）")
        return
    rep.passed(f"SWD 调试器：{probe.description}（{probe.unique_id}）")
    mcu = MCUContext()
    ctx["mcu"] = mcu
    ctx.setdefault("cleanup", []).append(mcu.close)
    error = None
    for frequency in SWD_FREQUENCIES:
        rep.detail(f"以 {frequency // 1000} kHz 连接 MCU（不暂停、不复位）")
        try:
            mcu.session = open_session(probe, frequency)
            cpuid = mcu.target.read32(0xE000ED00)
            mcu.frequency = frequency
            break
        except Exception as exc:
            error = exc
            mcu.close()
    if mcu.session is None:
        rep.fail(f"无法通过 SWD 连接 MCU：{error}（检查 MCU 焊接、供电与 SWD 接线）")
        return
    core_ok = cpuid == CPUID_CORTEX_M23
    if core_ok:
        rep.passed(f"MCU 内核 Cortex-M23（CPUID {cpuid:#010x}），SWD {mcu.frequency // 1000} kHz")
    else:
        rep.fail(f"CPUID {cpuid:#010x} 不是 Cortex-M23（期望 {CPUID_CORTEX_M23:#010x}）")
    flash_kib, sram_kib = parse_signature(mcu.target.read32(SIGNATURE_ADDR))
    if (flash_kib, sram_kib) == (FLASH_KIB, SRAM_KIB):
        mcu.validated = core_ok
        rep.passed(f"器件容量 {flash_kib} KiB Flash / {sram_kib} KiB SRAM（GD32L235KB）")
    else:
        rep.fail(f"器件容量 {flash_kib} KiB Flash / {sram_kib} KiB SRAM，与 GD32L235KB 不符")
    state = mcu.target.get_state()
    name = getattr(state, "name", str(state))
    if name in ("RUNNING", "SLEEPING"):
        rep.passed(f"MCU 内核运行中（{name.lower()}）")
    elif name == "LOCKUP":
        rep.fail("MCU 内核处于 LOCKUP（固件崩溃）")
    else:
        rep.warn(f"MCU 内核状态 {name}（可能被其他调试器暂停）")


def step_firmware(ctx, rep):
    target = ctx["mcu"].target
    rep.detail("读取 Flash 向量表")
    ok, message = vector_table_ok(bytes(target.read_memory_block8(FLASH_BASE, 8)))
    if not ok:
        rep.fail(message)
        return
    rep.passed(message)
    reference = ctx.get("mcu_reference")
    if not reference:
        rep.skip("未指定参考 MCU 固件，跳过固件版本比对")
        return
    try:
        with open(reference, "rb") as handle:
            image = handle.read()
    except OSError as exc:
        rep.fail(f"无法读取参考固件 {reference}：{exc}")
        return
    if not 0 < len(image) <= FLASH_KIB * 1024:
        rep.fail(f"参考固件 {reference} 大小 {len(image)} 字节，不在 1..{FLASH_KIB * 1024} 之间")
        return
    rep.detail(f"比对 Flash 与参考固件（{len(image)} 字节）")
    data = bytearray()
    piece = 4096
    for start in range(0, len(image), piece):
        data += bytes(target.read_memory_block8(FLASH_BASE + start, min(piece, len(image) - start)))
        rep.progress(len(data) / len(image))
    expected = hashlib.sha256(image).hexdigest()
    actual = hashlib.sha256(bytes(data)).hexdigest()
    if bytes(data) == image:
        rep.passed(f"MCU 固件与参考一致（SHA-256 {expected[:16]}…）")
    else:
        rep.fail(f"MCU 固件与参考不一致：Flash {actual[:16]}…，参考 {expected[:16]}…")


def read_sram(target):
    return bytes(target.read_memory_block8(SRAM_BASE, SRAM_KIB * 1024))


def step_runtime(ctx, rep):
    target = ctx["mcu"].target
    rep.detail("扫描 SRAM 中的固件日志")
    sram = read_sram(target)
    found = find_log(sram)
    if found is None:
        rep.warn("SRAM 中未找到固件调试日志（固件版本不同），无法检查运行状态")
        return
    offset, name, count = found
    rep.log("mcu", f"RAM log {name} at {SRAM_BASE + offset:#x}, bytes written {count}")
    deadline = time.monotonic() + LIVENESS_WAIT_S
    while time.monotonic() < deadline:
        if rep.cancelled():
            return
        rep.detail("等待固件写日志（确认固件在运行）")
        rep.progress(1 - (deadline - time.monotonic()) / LIVENESS_WAIT_S)
        time.sleep(0.5)
    first, sram = sram, read_sram(target)
    again = find_log(sram)
    later = again[2] if again is not None and again[0] == offset else None
    if later is None or later < count:
        # The log header vanished, moved or restarted: the MCU reset while we waited.
        rep.warn("等待期间 MCU 固件日志消失、移动或被重新初始化（可能发生了复位），无法确认运行状态")
        if later is None:
            sram = first
    elif later != count:
        rep.passed(f"MCU 固件运行中（{LIVENESS_WAIT_S:.0f} 秒内日志新增 {(later - count) & 0xFFFFFFFF} 字节）")
    else:
        rep.fail(f"MCU 固件日志 {LIVENESS_WAIT_S:.0f} 秒内没有更新（固件未运行）")
    text = log_text(sram, offset)
    report_dir = ctx.get("report_dir")
    if report_dir:
        with open(f"{report_dir}/mcu-log.txt", "w", encoding="utf-8") as handle:
            handle.write(text)
    for line in text.splitlines()[-40:]:
        rep.log("mcu", line)
    for result, message in analyse_log(text):
        rep.item(result, message)
