"""Factory flashing of the three images in a firmware bundle.

- Power MCU (GD32L235KB): over SWD with pyOCD and GigaDevice's official
  flash algorithm, the same procedure as aico-mcu scripts/flash.py: two
  matching full-flash backups, sector programming of the image only, a full
  readback and an option-byte check, then a reset.
- GX8002 voice chip: over its UART0 (FPC J17-9/J17-10, board J2-13/J2-14, MODE high) with
  NationalChip's bootx. bootx exists only for Linux x86-64, so it runs in a
  linux/amd64 container (Docker Desktop on macOS and Windows) and its serial
  port is relayed over TCP to the host adapter, baud-rate changes included. The station power-cycles the GX8002 through
  the MCU's rail GPIOs over SWD so that its ROM answers bootx. The whole
  flash is backed up and the oscillator trim record at 0xFF000 is checked
  before anything is written; only the image is written.
- RV1106: the full update.img over USB with Rockchip's upgrade_tool (the
  SDK's upgrade_tool.exe on Windows), once the board shows up in Maskrom or
  Loader mode. This erases userdata. The
  bundle may hold two: the production image and the factory test image
  (scripts/debian-system/build.sh factory-test), whose aico account has the
  station's default password. Boards are tested on the factory test image
  and get the production image before they ship.
"""
import hashlib
import os
import platform
import queue
import re
import shutil
import socket
import struct
import subprocess
import threading
import time

from . import mcu

TOOL_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
REPO_DIR = os.path.dirname(TOOL_DIR)

MCU_IMAGE = "mcu/aico-power-hub.bin"
GX_IMAGE = "gx8002/mcu_nor.bin"
RV_IMAGE = "rv1106/update.img"
RV_FACTORY_IMAGE = "rv1106/update-factory-test.img"
RV_IMAGES = {"production": RV_IMAGE, "factory": RV_FACTORY_IMAGE}
TARGETS = ("mcu", "gx8002", "rv1106")
IMAGES = {"mcu": MCU_IMAGE, "gx8002": GX_IMAGE, "rv1106": RV_IMAGE}


def image_of(target, rv_image="production"):
    """Bundle-relative path of the image flashed to target."""
    return RV_IMAGES[rv_image] if target == "rv1106" else IMAGES[target]

PACK_NAME = "GigaDevice.GD32L23x_DFP.2.3.0.pack"
PACK_SHA256 = "6b78b378091286d076f4c7d08351b8d6238aee103e55f815f188b8cc97acd5bd"
BOOTX_SHA256 = "db8f84171c1dcab32777719e5fbe1b3de8c311c9537d025754921d87c5d567e7"
BOOTX_IMAGE = os.environ.get("AICO_SMT_BOOTX_IMAGE", "python:3.12-slim")

MCU_TARGET = "gd32l235kb"
MCU_PRODUCT_ID = 0x51426B35
MCU_FLASH_SIZE = mcu.FLASH_KIB * 1024

GX_FLASH_SIZE = 0x100000
GX_TRIM_OFFSET = 0xFF000
GX_TRIM_MAGIC = b"SURG"  # "GRUS" as a little-endian word
GX_IMAGE_LIMIT = 512 * 1024  # app/aico_wakeup/tools/check_image.py
GX_ERASE_BLOCK = 0x10000  # bootx download may erase whole 64 KiB blocks
GX_LOG_BAUD = 115200
GPIOA, GPIOB = 0x48000000, 0x48000400
GPIO_CTL, GPIO_OCTL, GPIO_BOP, GPIO_BC = 0x00, 0x14, 0x18, 0x28
PA1_ASR_IO, PB0_ASR_CORE = 1 << 1, 1 << 0  # GX8002 3.3 V I/O and 1.2 V core enables

RV_WAIT_S = 300
WINDOWS_UPGRADE_TOOL = os.path.join(REPO_DIR, "pico-sdk", "tools", "windows", "SocToolKit", "bin", "windows",
                                    "upgrade_tool.exe")
UPGRADE_TOOL_CONFIG = os.path.join(REPO_DIR, "upgrade_tool", "config.ini")
STATION_TOOL_DIR = os.path.join(TOOL_DIR, ".upgrade_tool")
# Windows has no pty: tool output comes through a pipe there.
USE_PTY = os.name != "nt"


# ---------------------------------------------------------------- bundle

def parse_sha256sums(text):
    sums = {}
    for line in text.splitlines():
        match = re.match(r"^([0-9a-fA-F]{64})\s+\*?(.+?)\s*$", line)
        if match:
            sums[match.group(2).lstrip("./")] = match.group(1).lower()
    return sums


def sha256_file(path):
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def find_file(bundle, name, folders):
    for folder in folders:
        path = os.path.join(bundle, folder, name)
        if os.path.isfile(path):
            return path
    path = os.path.join(TOOL_DIR, "firmware", "tools", name)
    return path if os.path.isfile(path) else None


def bundle_overview(bundle):
    """Which images of the three targets a bundle folder holds, for the page."""
    exists = os.path.isdir(bundle)
    return {
        "path": bundle,
        "exists": exists,
        "images": {target: exists and os.path.isfile(os.path.join(bundle, relative))
                   for target, relative in {**IMAGES, "rv1106_factory": RV_FACTORY_IMAGE}.items()},
        "sums": exists and os.path.isfile(os.path.join(bundle, "SHA256SUMS")),
    }


def upgrade_tool_path():
    system, machine = platform.system(), platform.machine()
    if system == "Darwin":
        return os.path.join(REPO_DIR, "upgrade_tool", "upgrade_tool")
    if system == "Linux" and machine in ("x86_64", "AMD64"):
        return os.path.join(REPO_DIR, "pico-sdk", "tools", "linux", "Linux_Upgrade_Tool", "upgrade_tool")
    if system == "Windows":
        return windows_upgrade_tool()
    return None


def windows_upgrade_tool():
    """The SDK's upgrade_tool.exe, copied into the station folder next to a
    config.ini: the tool reads config.ini from its own folder and writes its
    logs there, and the SDK copy has none."""
    if not (os.path.isfile(WINDOWS_UPGRADE_TOOL) and os.path.isfile(UPGRADE_TOOL_CONFIG)):
        return None
    os.makedirs(STATION_TOOL_DIR, exist_ok=True)
    for source in (WINDOWS_UPGRADE_TOOL, UPGRADE_TOOL_CONFIG):
        copy = os.path.join(STATION_TOOL_DIR, os.path.basename(source))
        if not os.path.isfile(copy) or sha256_file(copy) != sha256_file(source):
            shutil.copyfile(source, copy)
    return os.path.join(STATION_TOOL_DIR, "upgrade_tool.exe")


def mcu_image_problem(data):
    """None when data looks like a GD32L235KB image (aico-mcu check_image.py)."""
    if not 352 <= len(data) <= MCU_FLASH_SIZE:
        return f"大小 {len(data)} 字节，不在 352..{MCU_FLASH_SIZE} 之间"
    sp, reset = struct.unpack_from("<II", data)
    sram_end = mcu.SRAM_BASE + mcu.SRAM_KIB * 1024
    if sp % 8 or not mcu.SRAM_BASE < sp <= sram_end:
        return f"初始栈指针 {sp:#010x} 不在 SRAM 内或未 8 字节对齐"
    if not reset & 1 or not mcu.FLASH_BASE <= (reset & ~1) < mcu.FLASH_BASE + len(data):
        return f"复位向量 {reset:#010x} 不是镜像内的 Thumb 代码"
    return None


def step_bundle(ctx, rep):
    bundle = ctx["bundle_dir"]
    targets = ctx["targets"]
    if not os.path.isdir(bundle):
        rep.fail(f"固件目录不存在：{bundle}")
        return
    sums = {}
    sums_path = os.path.join(bundle, "SHA256SUMS")
    if os.path.isfile(sums_path):
        with open(sums_path, encoding="utf-8") as handle:
            sums = parse_sha256sums(handle.read())
    else:
        rep.warn("固件目录没有 SHA256SUMS，无法校验固件完整性")
    files = {}
    for index, target in enumerate(targets):
        rep.progress(index / len(targets))
        relative = image_of(target, ctx.get("rv_image", "production"))
        path = os.path.join(bundle, relative)
        if not os.path.isfile(path):
            rep.fail(f"缺少 {relative}")
            continue
        rep.detail(f"校验 {relative}")
        digest = sha256_file(path)
        expected = sums.get(relative)
        if expected and expected != digest:
            rep.fail(f"{relative} 的 SHA-256 与 SHA256SUMS 不符（{digest[:12]}…）")
            continue
        size = os.path.getsize(path)
        note = "，与 SHA256SUMS 一致" if expected else "（SHA256SUMS 中没有这一项）"
        (rep.passed if expected or not sums else rep.warn)(f"{relative}：{size} 字节，SHA-256 {digest[:12]}…{note}")
        files[target] = path

    if "mcu" in files:
        with open(files["mcu"], "rb") as handle:
            problem = mcu_image_problem(handle.read())
        if problem:
            rep.fail(f"MCU 固件无效：{problem}")
            files.pop("mcu")
        pack = find_file(bundle, PACK_NAME, ("mcu", "tools"))
        if pack is None:
            rep.fail(f"缺少 GD32 官方器件包 {PACK_NAME}（放在固件目录的 mcu/ 或 tools/ 下）")
        elif sha256_file(pack) != PACK_SHA256:
            rep.fail(f"{PACK_NAME} 的 SHA-256 不对（不是官方 2.3.0 版本）")
        else:
            ctx["mcu_pack"] = pack
            rep.passed(f"GD32 官方 Flash 算法：{os.path.relpath(pack, bundle)}")

    if "gx8002" in files:
        size = os.path.getsize(files["gx8002"])
        if not 0 < size <= GX_IMAGE_LIMIT:
            rep.fail(f"GX8002 固件 {size} 字节，不在 1..{GX_IMAGE_LIMIT} 之间")
            files.pop("gx8002")
        bootx = find_file(bundle, "bootx", ("gx8002", "tools"))
        if bootx is None:
            rep.fail("缺少 NationalChip bootx（gx8002-lvp-tws 的 tools/bootx/bootx，放在固件目录的 gx8002/ 或 tools/ 下）")
        elif sha256_file(bootx) != BOOTX_SHA256:
            rep.fail("bootx 的 SHA-256 与已验证的 v1.12.15 版本不符")
        else:
            ctx["bootx"] = bootx
            rep.passed("NationalChip bootx v1.12.15")
        docker_ok(ctx, rep)

    if "rv1106" in files:
        if ctx.get("rv_image") == "factory":
            rep.warn("RV1106 将烧录工厂测试镜像（aico 有已知密码）：检测完成后、出货之前必须烧录正式 update.img")
        tool = upgrade_tool_path()
        if tool is None or not os.access(tool, os.X_OK):
            rep.fail(f"找不到可在本机运行的 upgrade_tool（{platform.system()} {platform.machine()}）")
        else:
            ctx["upgrade_tool"] = tool
            rep.passed(f"Rockchip upgrade_tool：{os.path.relpath(tool, REPO_DIR)}")
    ctx["files"] = files


def docker_ok(ctx, rep):
    if shutil.which("docker") is None:
        rep.fail("GX8002 烧录需要 Docker（用来运行仅有 Linux 版本的 bootx），本机没有安装")
        return False
    if subprocess.run(["docker", "info"], capture_output=True, timeout=30).returncode != 0:
        rep.fail("Docker 没有运行：请先启动 Docker Desktop")
        return False
    # Start the linux/amd64 variant that run_bootx uses, without pulling: inspecting the
    # tag alone would accept a cached variant for the host's architecture.
    probe = ["docker", "run", "--rm", "--pull", "never", "--platform", "linux/amd64", BOOTX_IMAGE,
             "python3", "-c", ""]
    if subprocess.run(probe, capture_output=True, timeout=120).returncode != 0:
        rep.detail(f"下载 bootx 运行环境 {BOOTX_IMAGE}（仅首次，需要联网）")
        pulled = subprocess.run(["docker", "pull", "--platform", "linux/amd64", BOOTX_IMAGE],
                                capture_output=True, text=True, timeout=900)
        if pulled.returncode != 0:
            rep.fail(f"无法下载 {BOOTX_IMAGE}：{pulled.stderr.strip()[-200:]}")
            return False
        checked = subprocess.run(probe, capture_output=True, text=True, timeout=120)
        if checked.returncode != 0:
            rep.fail(f"无法以 linux/amd64 运行 {BOOTX_IMAGE}：{checked.stderr.strip()[-200:]}")
            return False
    ctx["docker"] = True
    rep.passed(f"Docker 可用（bootx 运行在 {BOOTX_IMAGE} linux/amd64）")
    return True


# ---------------------------------------------------------------- MCU

def prepare_for_programming(target):
    """Reset-halt and silence application interrupts (aico-mcu scripts/flash.py)."""
    from pyocd.core.target import Target

    target.reset_and_halt(Target.ResetType.SYSRESETREQ)
    if target.get_state() != Target.State.HALTED:
        target.halt()
        raise RuntimeError("MCU 复位后没有停住，已中止烧录")
    if target.read_core_register("ipsr") != 0:
        raise RuntimeError("MCU 复位后仍处于异常状态，已中止烧录")
    target.write32(0xE000E010, 0)  # SysTick off
    for word in range(3):  # IRQs 0..71
        target.write32(0xE000E180 + 4 * word, 0xFFFFFFFF)  # ICER
        target.write32(0xE000E280 + 4 * word, 0xFFFFFFFF)  # ICPR
    target.write32(0xE000ED04, (1 << 25) | (1 << 27))
    ram_top = mcu.SRAM_BASE + mcu.SRAM_KIB * 1024
    target.write_core_registers_raw(["control", "msp", "primask", "xpsr"], [0, ram_top, 1, 0x01000000])
    if (target.get_state() != Target.State.HALTED or target.read_core_register("ipsr") != 0
            or target.read_core_register("primask") != 1 or target.read_core_register("msp") != ram_top):
        target.halt()
        raise RuntimeError("MCU 烧录前状态校验失败，已中止烧录")


def read_mcu_flash(target, rep=None, start=0.0, span=0.0):
    data = bytearray()
    for offset in range(0, MCU_FLASH_SIZE, 4096):
        data += bytes(target.read_memory_block8(mcu.FLASH_BASE + offset, 4096))  # pyOCD returns a list
        if rep is not None:
            rep.progress(start + span * (offset + 4096) / MCU_FLASH_SIZE)
    return bytes(data)


def open_pack_session(probe, pack, frequency):
    from pyocd.core.session import Session
    from pyocd.target.pack.pack_target import PackTargets

    PackTargets.populate_targets_from_pack(pack)
    session = Session(probe, options={
        "target_override": MCU_TARGET, "frequency": frequency, "connect_mode": "attach",
        "auto_unlock": False, "resume_on_disconnect": False, "reset_type": "sysresetreq",
        "pack": pack, "no_config": True,
    })
    return mcu.open_or_release(session)


def step_mcu_flash(ctx, rep):
    from pyocd.core.target import Target
    from pyocd.flash.loader import MemoryLoader

    port = ctx["mcu_port"]
    mcu.quiet_pyocd(rep.log)
    with open(ctx["files"]["mcu"], "rb") as handle:
        image = handle.read()
    probe, probes = mcu.probe_for_port(port.get("serial_number"))
    if probe is None:
        found = "、".join(p.unique_id for p in probes) or "无"
        rep.fail(f"所选串口 {port['device']} 不属于任何 CMSIS-DAP 调试器（已连接：{found}）")
        return
    session, error = None, None
    for frequency in mcu.SWD_FREQUENCIES:
        rep.detail(f"以 {frequency // 1000} kHz 连接 MCU")
        try:
            session = open_pack_session(probe, ctx["mcu_pack"], frequency)
            break
        except Exception as exc:
            error = exc
    if session is None:
        rep.fail(f"无法通过 SWD 连接 MCU：{error}")
        return
    # Halted with its flash unchanged: resume on the way out, also on a failed backup.
    # Once programming starts, a failure leaves the MCU halted.
    resume_on_exit = False
    try:
        target = session.target
        cpuid, product = target.read32(0xE000ED00), target.read32(0x40022100)
        if cpuid != mcu.CPUID_CORTEX_M23 or product != MCU_PRODUCT_ID:
            rep.fail(f"不是 GD32L235KB：CPUID={cpuid:#x}，产品 ID={product:#x}")
            return
        if target.read32(0x4002201C) & 2:
            rep.fail("MCU 已开启读保护：不会自动解锁或整片擦除，请人工处理")
            return
        rep.passed(f"GD32L235KB 已连接（SWD {frequency // 1000} kHz）")

        rep.detail("备份当前 Flash（读取两遍并比对）")
        target.halt()
        resume_on_exit = True
        original = read_mcu_flash(target, rep, 0.0, 0.15)
        if read_mcu_flash(target, rep, 0.15, 0.15) != original:
            rep.fail("两次读取的 Flash 内容不一致，已中止烧录")
            return
        options = bytes(target.read_memory_block8(0x1FFFF800, 16))
        backup = os.path.join(ctx["report_dir"], "mcu-backup")
        os.makedirs(backup, exist_ok=True)
        with open(os.path.join(backup, "flash.bin"), "wb") as handle:
            handle.write(original)
        with open(os.path.join(backup, "option-bytes.bin"), "wb") as handle:
            handle.write(options)
        rep.passed(f"烧录前 Flash 已备份（SHA-256 {hashlib.sha256(original).hexdigest()[:12]}…）")

        expected = image + original[len(image):]
        if original == expected:
            rep.passed("MCU 已是该固件，未重新烧录")
            return
        if rep.cancelled():
            rep.skip("已停止：MCU Flash 未改动")
            return
        rep.detail("写入固件")
        resume_on_exit = False
        prepare_for_programming(target)
        loader = MemoryLoader(session, progress=lambda f: rep.progress(0.3 + 0.4 * f), chip_erase="sector",
                              smart_flash=True, trust_crc=False, keep_unwritten=True, no_reset=True)
        loader.add_data(mcu.FLASH_BASE, image)
        loader.commit()
        target.halt()
        rep.detail("回读校验整片 Flash")
        if read_mcu_flash(target, rep, 0.7, 0.25) != expected:
            rep.fail("回读校验失败：Flash 内容与固件不一致，MCU 保持停止状态（备份见报告目录 mcu-backup/）")
            return
        if bytes(target.read_memory_block8(0x1FFFF800, 16)) != options:
            rep.fail("选项字节在烧录后发生变化，MCU 保持停止状态")
            return
        rep.passed(f"固件已写入并回读校验一致（{len(image)} 字节）")
        target.reset(Target.ResetType.SYSRESETREQ)
    finally:
        if resume_on_exit:
            try:
                session.target.resume()
            except Exception:
                pass
        try:
            session.close()
        except Exception:
            pass

    rep.detail("确认新固件启动")
    time.sleep(1.5)
    attach = mcu.MCUContext()
    try:
        attach.session = mcu.open_session(probe, mcu.SWD_FREQUENCIES[-1])
        state = getattr(attach.target.get_state(), "name", "?")
    except Exception as exc:
        attach.close()
        rep.warn(f"复位后无法重新连接 MCU 确认运行状态：{exc}")
        return
    if state in ("RUNNING", "SLEEPING"):
        rep.passed(f"MCU 已复位并运行新固件（{state.lower()}）")
        ctx["mcu"] = attach
        ctx.setdefault("cleanup", []).append(attach.close)
    else:
        attach.close()
        rep.fail(f"MCU 复位后内核状态为 {state}")


# ---------------------------------------------------------------- GX8002

# Runs inside the container: bootx on a pty, relayed over TCP with its baud
# rate. Frames: kind (0 data, 1 baud, 2 exit status), u32 length, payload.
BRIDGE = r'''
import os, pty, select, socket, struct, subprocess, sys, termios
SPEEDS = {getattr(termios, n): int(n[1:]) for n in dir(termios) if n.startswith("B") and n[1:].isdigit()}
master, slave = pty.openpty()
name = os.ttyname(slave)
out_master, out_slave = pty.openpty()  # bootx output stays line-buffered on a tty
srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("0.0.0.0", 9000)); srv.listen(1)
print("bridge ready", flush=True)
conn, _ = srv.accept(); conn.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
os.close(slave)  # bootx refuses a tty that another process holds open
argv = [a.replace("@TTY@", name) for a in sys.argv[1:]]
proc = subprocess.Popen(argv, cwd="/w", stdin=subprocess.DEVNULL, stdout=out_slave, stderr=out_slave)
os.close(out_slave)
def send(kind, data): conn.sendall(struct.pack("<BI", kind, len(data)) + data)
speed, buf = None, b""
while True:
    try:
        sp = SPEEDS.get(termios.tcgetattr(master)[5])
    except termios.error:
        sp = speed
    if sp and sp != speed:
        speed = sp; send(1, struct.pack("<I", sp))
    r, _, _ = select.select([master, conn, out_master], [], [], 0.002)
    if out_master in r:
        try: text = os.read(out_master, 65536)
        except OSError: text = b""
        if text: sys.stdout.buffer.write(text); sys.stdout.flush()
        elif proc.poll() is not None: break
    if master in r:
        try: data = os.read(master, 65536)
        except OSError: data = b""
        if data: send(0, data)
    if conn in r:
        data = conn.recv(65536)
        if not data: break
        buf += data
        while len(buf) >= 5:
            kind, n = struct.unpack("<BI", buf[:5])
            if len(buf) < 5 + n: break
            os.write(master, buf[5:5 + n]); buf = buf[5 + n:]
    if proc.poll() is not None and out_master not in r:
        break
code = proc.wait()
send(2, struct.pack("<i", code))
sys.exit(code & 0xFF)
'''


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


class Relay:
    """Host side of the bridge: TCP frames <-> the serial adapter."""

    def __init__(self, device, tcp_port, log):
        import serial

        self.log = log
        self.serial = serial.Serial()
        self.serial.port, self.serial.baudrate, self.serial.timeout = device, 115200, 0
        self.serial.dtr = self.serial.rts = False
        self.serial.open()
        self.sock = None
        self.tcp_port = tcp_port
        self.closed = False
        self.exit_code = None
        self.baud = None
        self.tx_bytes = self.rx_bytes = 0
        self.rom_wait = threading.Event()  # bootx is calling the ROM (0xEF at 230400)
        self.answered = threading.Event()  # the GX8002 sent something other than 0x00
        self.finished = threading.Event()
        self.error = None

    def connect(self, deadline, proc):
        while time.monotonic() < deadline and proc.poll() is None:
            try:
                sock = socket.create_connection(("127.0.0.1", self.tcp_port), timeout=2)
                sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
                sock.settimeout(None)
                # Docker accepts on the published port before the container listens;
                # the bridge greets nothing, so a refused peer shows up as an EOF.
                self.sock = sock
                threading.Thread(target=self._from_device, daemon=True).start()
                threading.Thread(target=self._from_bridge, daemon=True).start()
                return True
            except OSError:
                time.sleep(0.3)
        return False

    def _from_device(self):
        while not self.closed:
            try:
                data = self.serial.read(65536)
            except Exception:
                break
            if data:
                self.rx_bytes += len(data)
                if data.strip(b"\x00"):  # the rails switching reads as a 0x00
                    self.answered.set()
                try:
                    self.sock.sendall(struct.pack("<BI", 0, len(data)) + data)
                except OSError:
                    break
            else:
                time.sleep(0.0005)

    def _from_bridge(self):
        buf = b""
        while not self.closed:
            try:
                data = self.sock.recv(65536)
            except OSError:
                break
            if not data:
                break
            buf += data
            while len(buf) >= 5:
                kind, length = struct.unpack("<BI", buf[:5])
                if len(buf) < 5 + length:
                    break
                payload, buf = buf[5:5 + length], buf[5 + length:]
                if kind == 0:
                    if self.baud == 230400 and payload == b"\xef":
                        self.rom_wait.set()
                    self.serial.write(payload)
                    self.tx_bytes += len(payload)
                elif kind == 1:
                    self.baud = struct.unpack("<I", payload)[0]
                    try:
                        self.serial.baudrate = self.baud
                    except Exception as exc:  # e.g. an adapter without this rate
                        self.error = f"串口 {self.serial.port} 不支持 {self.baud} 波特率（{exc}）"
                        break
                    self.log("gx", f"(bridge) baud {self.baud}")
                elif kind == 2:
                    self.exit_code = struct.unpack("<i", payload)[0]
        self.finished.set()

    def close(self):
        self.closed = True
        for closer in (lambda: self.sock and self.sock.close(), self.serial.close):
            try:
                closer()
            except Exception:
                pass


def gx_swd(ctx, action, *args):
    """Run action(target, *args) over SWD; a failure names what the link is for."""
    try:
        return action(ctx["mcu"].target, *args)
    except Exception as exc:
        raise RuntimeError(f"无法通过 MCU SWD 控制 GX8002 供电：{exc}") from exc


def gx_rails(target):
    a_ctl, a_out = target.read32(GPIOA + GPIO_CTL), target.read32(GPIOA + GPIO_OCTL)
    b_ctl, b_out = target.read32(GPIOB + GPIO_CTL), target.read32(GPIOB + GPIO_OCTL)
    return {"a_ctl": a_ctl, "a_out": a_out, "b_ctl": b_ctl, "b_out": b_out}


def gx_power_cycle(target, off_s=0.6):
    """Core off, I/O off, wait, I/O on, core on; PA1 and PB0 end as outputs high."""
    target.write32(GPIOB + GPIO_BC, PB0_ASR_CORE)
    target.write32(GPIOB + GPIO_CTL, (target.read32(GPIOB + GPIO_CTL) & ~3) | 1)
    target.write32(GPIOA + GPIO_BC, PA1_ASR_IO)
    target.write32(GPIOA + GPIO_CTL, (target.read32(GPIOA + GPIO_CTL) & ~(3 << 2)) | (1 << 2))
    # pyOCD buffers SWD writes. Start each delay after the rail change reaches the MCU.
    target.flush()
    time.sleep(off_s)
    target.write32(GPIOA + GPIO_BOP, PA1_ASR_IO)
    target.flush()
    time.sleep(0.005)
    target.write32(GPIOB + GPIO_BOP, PB0_ASR_CORE)
    target.flush()


def gx_restore(target, saved):
    """Put PA1/PB0 back as the MCU firmware had them."""
    for base, ctl, out, bit, shift in ((GPIOB, "b_ctl", "b_out", PB0_ASR_CORE, 0),
                                        (GPIOA, "a_ctl", "a_out", PA1_ASR_IO, 2)):
        target.write32(base + (GPIO_BOP if saved[out] & bit else GPIO_BC), bit)
        current = target.read32(base + GPIO_CTL)
        target.write32(base + GPIO_CTL, (current & ~(3 << shift)) | (saved[ctl] & (3 << shift)))


def run_bootx(ctx, rep, commands, workdir, timeout_s, progress=(0.0, 1.0)):
    """Run bootx once; power-cycle the GX8002 when bootx waits for the ROM."""
    with open(os.path.join(workdir, "bridge.py"), "w", encoding="utf-8", newline="\n") as handle:
        handle.write(BRIDGE)
    tcp_port = free_port()
    name = f"aico-smt-bootx-{os.getpid()}-{int(time.time() * 1000) % 100000}"
    # Even in serial mode bootx initializes libusb and crashes on exit without a USB bus.
    # An empty bus directory is sufficient; the bridge needs no host USB devices.
    argv = ["docker", "run", "--rm", "--init", "--platform", "linux/amd64", "--name", name,
            "--tmpfs", "/dev/bus/usb/001:ro",
            "-p", f"127.0.0.1:{tcp_port}:9000", "-v", f"{workdir}:/w", "-v", f"{ctx['bootx']}:/opt/bootx:ro",
            BOOTX_IMAGE, "python3", "-u", "/w/bridge.py",
            "/opt/bootx", "-m", "grus", "-c", commands, "-d", "@TTY@"]
    rep.log("host", "bootx -m grus -c " + commands)
    proc = subprocess.Popen(argv, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    output = []
    ready = threading.Event()
    start, span = progress

    def read_output():
        pending = b""
        for chunk in iter(lambda: proc.stdout.read1(4096), b""):
            pending += chunk
            parts = re.split(rb"[\r\n]", pending)
            pending = parts.pop()
            for raw in parts:
                line = raw.decode("utf-8", "replace").strip()
                if not line:
                    continue
                if line == "bridge ready":
                    ready.set()
                    continue
                output.append(line)
                rep.log("gx", line)
                percent = re.search(r"(\d{1,3})\s*%", line)
                if percent:
                    rep.progress(start + span * min(100, int(percent.group(1))) / 100)
        if pending.strip():
            output.append(pending.decode("utf-8", "replace").strip())

    reader = threading.Thread(target=read_output, daemon=True)
    reader.start()
    relay = None
    try:
        if not ready.wait(60) or proc.poll() is not None:
            raise RuntimeError("bootx 运行环境没有启动：" + " / ".join(output[-3:]))
        relay = Relay(ctx["gx_port"]["device"], tcp_port, rep.log)
        if not relay.connect(time.monotonic() + 20, proc):
            raise RuntimeError("无法连接 bootx 运行环境")
        if not relay.rom_wait.wait(20):
            raise RuntimeError("bootx 没有开始呼叫 GX8002 ROM：" + " / ".join(output[-3:]))
        for attempt in range(1, 4):
            rep.detail(f"给 GX8002 重新上电，进入 ROM 下载模式（第 {attempt} 次）")
            gx_swd(ctx, gx_power_cycle)
            if relay.answered.wait(6) or relay.finished.is_set():
                break
        else:
            raise RuntimeError(f"GX8002 没有应答 ROM 握手（所选串口 {ctx['gx_port']['device']}）："
                               "检查 FPC J17-9（GX8002 RX）/J17-10（GX8002 TX）接线、MODE（J17-8）是否接 3.3 V、GX8002 供电")
        rep.detail("bootx 运行中")
        deadline = time.monotonic() + timeout_s
        while not relay.finished.is_set() or relay.error:
            if relay.error:
                raise RuntimeError(relay.error)
            if rep.cancelled():
                raise RuntimeError("已停止")
            if time.monotonic() > deadline:
                raise RuntimeError(f"bootx 在 {timeout_s} 秒内没有完成")
            relay.finished.wait(0.5)
        proc.wait(30)
        reader.join(5)
        code = relay.exit_code if relay.exit_code is not None else proc.returncode
        return code, output
    finally:
        if relay is not None:
            relay.close()
        if proc.poll() is None:
            subprocess.run(["docker", "rm", "-f", name], capture_output=True, timeout=30)
            proc.wait(30)


def bootx_failed(code, output):
    return code != 0 or any(line.startswith("[ERROR]") for line in output)


def find_trim(flash):
    for offset in (GX_TRIM_OFFSET, GX_TRIM_OFFSET - 0x80000):
        if flash[offset:offset + 4] == GX_TRIM_MAGIC:
            return offset
    return None


def read_gx_boot_log(device, seconds):
    import serial

    port = serial.Serial()
    port.port, port.baudrate, port.timeout = device, GX_LOG_BAUD, 0.2
    port.dtr = port.rts = False
    port.open()
    data = b""
    deadline = time.monotonic() + seconds
    try:
        while time.monotonic() < deadline and b"osc_trim=" not in data:
            data += port.read(4096)
        data += port.read(4096)
    finally:
        port.close()
    return data.decode("utf-8", "replace")


def ensure_mcu_attach(ctx, rep):
    if ctx.get("mcu") is not None:
        return True
    probe, _ = mcu.probe_for_port(ctx["mcu_port"].get("serial_number"))
    if probe is None:
        rep.fail("GX8002 烧录要通过 MCU SWD 控制 GX8002 供电，但找不到所选的 SWD 调试器")
        return False
    attach = mcu.MCUContext()
    try:
        attach.session = mcu.open_session(probe, mcu.SWD_FREQUENCIES[-1])
    except Exception as exc:
        rep.fail(f"无法通过 SWD 连接 MCU（用来控制 GX8002 供电）：{exc}")
        return False
    ctx["mcu"] = attach
    ctx.setdefault("cleanup", []).append(attach.close)
    return True


def step_gx_flash(ctx, rep):
    mcu.quiet_pyocd(rep.log)
    if not ensure_mcu_attach(ctx, rep):
        return
    with open(ctx["files"]["gx8002"], "rb") as handle:
        image = handle.read()
    workdir = os.path.join(ctx["report_dir"], "gx8002")
    os.makedirs(workdir, exist_ok=True)
    with open(os.path.join(workdir, "mcu_nor.bin"), "wb") as handle:
        handle.write(image)  # bootx writes the same bytes that the checks compare against
    try:
        saved = gx_swd(ctx, gx_rails)
    except RuntimeError as exc:
        rep.fail(str(exc))
        return
    try:
        rep.detail("备份 GX8002 整片 Flash")
        code, output = run_bootx(ctx, rep, f"dump 0x0 {GX_FLASH_SIZE:#x} /w/backup.bin", workdir, 240, (0.0, 0.4))
        backup_path = os.path.join(workdir, "backup.bin")
        if bootx_failed(code, output) or not os.path.isfile(backup_path):
            rep.fail(f"读取 GX8002 Flash 失败（bootx 退出码 {code}）：{' / '.join(output[-2:])}")
            return
        with open(backup_path, "rb") as handle:
            backup = handle.read()
        if len(backup) != GX_FLASH_SIZE:
            rep.fail(f"GX8002 Flash 备份大小 {len(backup)} 字节，应为 {GX_FLASH_SIZE}")
            return
        rep.passed(f"GX8002 整片 Flash 已备份（SHA-256 {hashlib.sha256(backup).hexdigest()[:12]}…）")
        trim = find_trim(backup)
        if trim is None:
            rep.fail("GX8002 Flash 中没有振荡器校准记录（0xFF000 处应为 GRUS）：已停止，不写入。"
                     "V2 板上 GX8002 没有接 32K 晶振，丢失校准记录的芯片无法在板上恢复")
            return
        rep.passed(f"振荡器校准记录存在（{trim:#x}：{backup[trim:trim + 16].hex(' ')}）")
        if backup[:len(image)] == image:
            rep.passed("GX8002 已是该固件，未重新烧录")
            return
        erase_end = -(-len(image) // GX_ERASE_BLOCK) * GX_ERASE_BLOCK
        if trim < erase_end:
            rep.fail(f"GX8002 固件（{len(image)} 字节）的擦写范围 0x0..{erase_end:#x} 覆盖校准记录 {trim:#x}：已停止，不写入")
            return

        rep.detail("写入 GX8002 固件")
        commands = (f"download 0x0 /w/mcu_nor.bin; dump 0x0 {len(image):#x} /w/readback.bin; "
                    f"dump {trim:#x} 0x1000 /w/trim-after.bin; reboot")
        code, output = run_bootx(ctx, rep, commands, workdir, 300, (0.4, 0.5))
        if bootx_failed(code, output):
            rep.fail(f"GX8002 烧录失败（bootx 退出码 {code}）：{' / '.join(output[-2:])}")
            return
        with open(os.path.join(workdir, "readback.bin"), "rb") as handle:
            readback = handle.read()
        if readback != image:
            rep.fail("GX8002 回读校验失败：Flash 内容与固件不一致（备份见报告目录 gx8002/backup.bin）")
            return
        rep.passed(f"GX8002 固件已写入并回读校验一致（{len(image)} 字节）")
        with open(os.path.join(workdir, "trim-after.bin"), "rb") as handle:
            if handle.read() != backup[trim:trim + 0x1000]:
                rep.fail("烧录后振荡器校准记录发生变化！请用报告目录 gx8002/backup.bin 恢复")
                return
        rep.passed("振荡器校准记录未被改动")

        rep.detail("读取 GX8002 启动日志")
        log = read_gx_boot_log(ctx["gx_port"]["device"], 6)
        with open(os.path.join(workdir, "boot.log"), "w", encoding="utf-8") as handle:
            handle.write(log)
        for line in log.splitlines():
            if line.strip():
                rep.log("gx", line.strip())
        if "osc_trim=1" in log:
            rep.passed("GX8002 新固件已启动，校准记录已加载（osc_trim=1）")
        elif "osc_trim=0" in log:
            rep.fail("GX8002 启动日志报告 osc_trim=0：校准记录没有加载")
        else:
            rep.warn("6 秒内没有读到 GX8002 启动日志（[AICO][CLOCK] osc_trim=…）")
    except RuntimeError as exc:
        rep.fail(str(exc))
    finally:
        try:
            gx_swd(ctx, gx_restore, saved)
        except RuntimeError as exc:
            rep.warn(f"没有恢复 GX8002 供电引脚原状态：{exc}")


# ---------------------------------------------------------------- RV1106

RV_USB_ID = ("0x2207", "0x110c")  # Rockchip RV1106, in Maskrom and in Loader mode
RV_DEVICE = re.compile(r"DevNo=\d+\s+Vid=(0x[0-9a-fA-F]+),Pid=(0x[0-9a-fA-F]+).*?Mode=(\w+)")


def parse_rockusb_list(text):
    return [{"vid": m.group(1), "pid": m.group(2), "mode": m.group(3)} for m in RV_DEVICE.finditer(text)]


def run_tool(argv, cwd, on_line, cancelled, timeout_s):
    """Run a command, passing each output line to on_line; return (rc, lines).

    On macOS and Linux the command writes to a pty so that its progress output
    is not block-buffered; on Windows it writes to a pipe.
    """
    if USE_PTY:
        source, slave = os.openpty()
        proc = subprocess.Popen(argv, cwd=cwd, stdin=subprocess.DEVNULL, stdout=slave, stderr=slave)
        os.close(slave)
    else:
        proc = subprocess.Popen(argv, cwd=cwd, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT)
        source = proc.stdout.fileno()
    chunks = queue.Queue()

    def pump():
        while True:
            try:
                chunk = os.read(source, 65536)
            except OSError:  # a pty reports EIO once the command has exited
                chunk = b""
            chunks.put(chunk)
            if not chunk:
                return

    reader = threading.Thread(target=pump, daemon=True)
    reader.start()
    lines, pending = [], ""
    deadline = time.monotonic() + timeout_s
    try:
        while True:
            if cancelled():
                raise RuntimeError("已停止")
            if time.monotonic() > deadline:
                raise RuntimeError(f"{os.path.basename(argv[0])} 在 {timeout_s} 秒内没有完成")
            try:
                chunk = chunks.get(timeout=0.5)
            except queue.Empty:
                if proc.poll() is not None:  # exited, and no EOF on the pty
                    break
                continue
            if not chunk:
                break
            pending += chunk.decode("utf-8", "replace")
            parts = re.split(r"[\r\n]", pending)
            pending = parts.pop()
            for part in parts:
                if part.strip():
                    lines.append(part.strip())
                    on_line(part.strip())
        if pending.strip():
            lines.append(pending.strip())
            on_line(pending.strip())
        return proc.wait(30), lines
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(30)
        reader.join(2)  # the pump must not read a reused descriptor
        if USE_PTY:
            os.close(source)
        else:
            proc.stdout.close()


def list_rockusb(tool):
    done = subprocess.run([tool, "ld"], cwd=os.path.dirname(tool), capture_output=True, text=True,
                          errors="replace", timeout=30)
    return parse_rockusb_list(done.stdout)


def step_rv_flash(ctx, rep):
    tool = ctx["upgrade_tool"]
    started = time.monotonic()
    wait_s = ctx.get("rv_wait_s", RV_WAIT_S)
    devices = []
    while True:
        if rep.cancelled():
            return
        devices = list_rockusb(tool)
        if devices:
            break
        waited = time.monotonic() - started
        if waited > wait_s:
            driver = "；Windows 需先安装 DriverAssitant 中的 Rockusb 驱动" if os.name == "nt" else ""
            rep.fail(f"{wait_s} 秒内没有检测到 Maskrom/Loader 模式的 RV1106：检查 USB-C 连接，"
                     f"或按住 BOOT 键重新插入 USB-C{driver}")
            return
        rep.detail(f"等待 RV1106 进入 Maskrom/Loader 模式（已等 {waited:.0f} 秒）："
                   "全新板接上 USB-C 会自动进入 Maskrom；已有系统的板请按住 BOOT 键再插入 USB-C")
        rep.progress(min(0.05, waited / wait_s * 0.05))
        time.sleep(2)
    if len(devices) > 1:
        rep.fail(f"检测到 {len(devices)} 个 Rockchip USB 设备，一次只能烧录一块板")
        return
    device = devices[0]
    if (device["vid"].lower(), device["pid"].lower()) != RV_USB_ID or device["mode"] not in ("Maskrom", "Loader"):
        rep.fail(f"检测到的 USB 设备不是 Maskrom/Loader 模式的 RV1106"
                 f"（{device['vid']}:{device['pid']}，{device['mode']} 模式），未烧录")
        return
    rep.passed(f"RV1106 已进入 {devices[0]['mode']} 模式（{devices[0]['vid']}:{devices[0]['pid']}）")

    state = {"stage": ""}

    def on_line(line):
        rep.log("rv", line)
        percent = re.search(r"\((\d{1,3})%\)|(\d{1,3})%", line)
        if percent:
            value = int(percent.group(1) or percent.group(2))
            stage = line.split("(")[0].strip() or state["stage"]
            state["stage"] = stage
            rep.detail(f"{stage} {value}%")
            if "download" in stage.lower():
                rep.progress(0.05 + 0.75 * value / 100)
            elif "check" in stage.lower():
                rep.progress(0.8 + 0.18 * value / 100)
        elif line and not line.startswith("Using "):
            rep.detail(line[:80])

    name = os.path.basename(ctx["files"]["rv1106"])
    rep.detail(f"全量烧录 {name}（会清空 userdata）")
    try:
        rc, lines = run_tool([tool, "uf", ctx["files"]["rv1106"]], os.path.dirname(tool), on_line,
                             rep.cancelled, 1800)
    except RuntimeError as exc:
        rep.fail(f"RV1106 烧录中断：{exc}")
        return
    text = "\n".join(lines)
    if rc == 0 and re.search(r"Upgrade firmware ok", text, re.I):
        rep.passed(f"RV1106 {name} 烧录完成，板子将自动重启")
    else:
        last = next((line for line in reversed(lines) if "fail" in line.lower()), lines[-1] if lines else "")
        rep.fail(f"RV1106 烧录失败（upgrade_tool 退出码 {rc}）：{last}")
