"""Local web server: the page, the serial port list, starting runs and live events."""
import datetime
import json
import mimetypes
import os
import platform
import shutil
import subprocess
import sys
import threading
import time
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from . import flash, mcu, plan, rv
from .runner import EventBus, Run

STATIC_DIR = os.path.join(os.path.dirname(__file__), "static")
SETTINGS_FILE = os.path.join(plan.TOOL_DIR, ".settings.json")
DEFAULT_USER = "aico"
# aico password of the factory test image (scripts/debian-system/build.sh factory-test).
DEFAULT_PASSWORD = "Aico1234"


def list_ports(refresh_probes=True):
    """Serial ports with their USB identity; SWD candidates are marked."""
    try:
        from serial.tools import list_ports as serial_ports
    except ImportError:
        return [], "缺少 pyserial：请用 start-smt-test 启动，以便自动安装依赖"
    probe_ids = {probe_id.upper() for probe_id in mcu.list_probe_ids(refresh_probes)}
    ports = []
    for port in serial_ports.comports():
        if port.vid is None:  # Bluetooth and other virtual ports
            continue
        ports.append({
            "device": port.device,
            "description": port.description if port.description != "n/a" else "",
            "serial_number": port.serial_number or "",
            "manufacturer": port.manufacturer or "",
            "location": port.location or "",
            "vid_pid": f"{port.vid:04x}:{port.pid:04x}",
            "swd_probe": bool(port.serial_number and port.serial_number.upper() in probe_ids),
        })
    ports.sort(key=lambda p: p["device"])
    return ports, None


def load_settings():
    try:
        with open(SETTINGS_FILE, encoding="utf-8") as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return {}


def save_settings(settings):
    """Merge the non-secret settings of a run into the settings file."""
    keys = ("mcu_port", "rv_port", "user", "suites", "mcu_reference", "boot_timeout",
            "flash_mcu_port", "gx_port", "bundle", "targets", "rv_image", "mode")
    keep = load_settings()
    keep.update({key: settings[key] for key in keys if key in settings and settings[key] is not None})
    try:
        with open(SETTINGS_FILE, "w", encoding="utf-8") as handle:
            json.dump(keep, handle, ensure_ascii=False, indent=2)
    except OSError:
        pass


MAC_PICKER = """on run argv
  activate
  try
    set chosen to choose folder with prompt (item 2 of argv) default location (POSIX file (item 1 of argv))
  on error number -128
    return ""
  end try
  return POSIX path of chosen
end run"""

TK_PICKER = """import sys, tkinter
from tkinter import filedialog
root = tkinter.Tk()
root.withdraw()
root.attributes("-topmost", True)
print(filedialog.askdirectory(initialdir=sys.argv[1], title=sys.argv[2], mustexist=True) or "")"""


class FolderPicker:
    """The system's folder dialog, opened on this computer for the page.

    A page cannot learn the full path of a folder the user picks in the
    browser, so the station asks the operating system instead. One dialog at
    a time; close() ends an open one when the station stops.
    """

    def __init__(self):
        self.lock = threading.Lock()
        self.process = None

    @staticmethod
    def command(start, title):
        if platform.system() == "Darwin":
            return ["osascript", "-e", MAC_PICKER, start, title]
        if platform.system() == "Linux" and shutil.which("zenity"):
            return ["zenity", "--file-selection", "--directory", "--title", title,
                    "--filename", os.path.join(start, "")]
        return [sys.executable, "-c", TK_PICKER, start, title]

    def choose(self, start, title="选择固件目录"):
        """The chosen folder, or None when the dialog was cancelled."""
        start = os.path.abspath(os.path.expanduser(start or "~"))
        while not os.path.isdir(start) and os.path.dirname(start) != start:
            start = os.path.dirname(start)
        if not self.lock.acquire(blocking=False):
            raise RuntimeError("文件夹选择窗口已经打开，请先在该窗口中选择或取消")
        try:
            env = dict(os.environ, PYTHONIOENCODING="utf-8")
            try:
                self.process = subprocess.Popen(self.command(start, title), stdout=subprocess.PIPE,
                                                stderr=subprocess.PIPE, env=env)
            except OSError as exc:
                raise RuntimeError(f"无法打开文件夹选择窗口：{exc}") from exc
            out, err = self.process.communicate()
            code = self.process.returncode
        finally:
            self.process = None
            self.lock.release()
        path = out.decode("utf-8", "replace").strip()
        if code < 0:  # ended by close()
            return None
        if code != 0 and not path:
            message = err.decode("utf-8", "replace").strip().splitlines()
            if code == 1 and not message:  # zenity: cancelled
                return None
            raise RuntimeError("无法打开文件夹选择窗口" + (f"：{message[-1]}" if message else ""))
        return os.path.normpath(path) if path else None

    def close(self):
        process = self.process
        if process is not None and process.poll() is None:
            process.terminate()


class Station:
    """One test station: at most one run at a time."""

    def __init__(self):
        self.bus = EventBus()
        self.run = None
        self.thread = None
        self.lock = threading.Lock()

    def busy(self):
        return self.thread is not None and self.thread.is_alive()

    def start(self, request):
        ports, error = list_ports()
        if error:
            raise ValueError(error)
        if request.get("mode") == "flash":
            return self._start_flash(request, {port["device"]: port for port in ports})
        by_device = {port["device"]: port for port in ports}
        mcu_port = by_device.get(request.get("mcu_port"))
        rv_port = by_device.get(request.get("rv_port"))
        if mcu_port is None or rv_port is None:
            raise ValueError("请选择已连接的 MCU SWD 串口和 RV1106 调试串口")
        suites = [s for s in request.get("suites", rv.SUITE_ORDER) if s in rv.SUITES]
        reference = (request.get("mcu_reference") or "").strip()
        try:
            boot_timeout = max(30, min(600, int(request.get("boot_timeout") or 150)))
        except ValueError:
            boot_timeout = 150
        label = (request.get("label") or "").strip()
        user = (request.get("user") or DEFAULT_USER).strip()
        password = request.get("password") if request.get("password") is not None else DEFAULT_PASSWORD
        interactive = bool(request.get("interactive"))
        public = {"mode": "test", "label": label, "mcu_port": mcu_port["device"], "rv_port": rv_port["device"],
                  "user": user, "suites": suites, "interactive": interactive, "mcu_reference": reference,
                  "boot_timeout": boot_timeout}
        context = {
            "mcu_port": mcu_port, "rv_port": rv_port, "user": user, "password": password,
            "mcu_reference": reference, "boot_timeout": boot_timeout, "interactive": interactive,
        }
        return self._launch(plan.build({"suites": suites}), context, public, label)

    def _start_flash(self, request, by_device):
        targets = [t for t in flash.TARGETS if t in (request.get("targets") or [])]
        if not targets:
            raise ValueError("请至少选择一个要烧录的固件")
        mcu_port = by_device.get(request.get("mcu_port"))
        gx_port = by_device.get(request.get("gx_port"))
        if ("mcu" in targets or "gx8002" in targets) and mcu_port is None:
            raise ValueError("烧录 MCU 或 GX8002 需要选择 MCU SWD 串口")
        if "gx8002" in targets and gx_port is None:
            raise ValueError("烧录 GX8002 需要选择 GX8002 串口")
        if "rv1106" in targets and request.get("confirm_erase") is not True:
            raise ValueError("RV1106 全量烧录会清空 userdata，请勾选确认")
        rv_image = request.get("rv_image") or "production"
        if rv_image not in flash.RV_IMAGES:
            raise ValueError(f"未知的 RV1106 镜像：{rv_image}")
        bundle = os.path.abspath(os.path.expanduser((request.get("bundle") or plan.DEFAULT_BUNDLE).strip()))
        label = (request.get("label") or "").strip()
        public = {"mode": "flash", "label": label, "flash_mcu_port": mcu_port and mcu_port["device"],
                  "gx_port": gx_port and gx_port["device"], "bundle": bundle, "targets": targets, "rv_image": rv_image}
        context = {"mcu_port": mcu_port, "gx_port": gx_port, "bundle_dir": bundle, "targets": targets,
                   "rv_image": rv_image}
        return self._launch(plan.build_flash({"targets": targets}), context, public, "flash-" + label if label else "flash")

    def _launch(self, steps, context, public, label):
        with self.lock:
            if self.busy():
                raise RuntimeError("正在运行中")
            report_dir = plan.report_dir_for(label)
            # The run thread opens its log here; fail the start request, not the thread.
            try:
                with open(os.path.join(report_dir, "run.log"), "a", encoding="utf-8"):
                    pass
            except OSError as exc:
                raise RuntimeError(f"无法创建报告目录 {report_dir}：{exc}") from None
            context["run_id"] = "smt-" + datetime.datetime.now().strftime("%Y%m%d-%H%M%S")
            context["public_settings"] = public
            self.bus.reset()
            self.run = Run(steps, context, self.bus, report_dir)
            context["log"] = self.run.log
            save_settings(public)
            self.thread = threading.Thread(target=self.run.execute, name="smt-run", daemon=True)
            self.thread.start()
        return report_dir

    def answer(self, request):
        run = self.run
        if run is None or not self.busy():
            raise ValueError("没有正在运行的检测")
        try:
            prompt_id = int(request.get("id"))
        except (TypeError, ValueError):
            raise ValueError("invalid prompt id") from None
        if not run.answer(prompt_id, request.get("answer")):
            raise ValueError("这个提示已经回答过了")

    def stop(self):
        if self.run is not None and self.busy():
            self.run.cancel_requested.set()
            self.run.log("host", "operator requested stop")


def make_handler(station, shutdown, picker=None):
    picker = picker or FolderPicker()

    class Handler(BaseHTTPRequestHandler):
        server_version = "AicoSMT/1"

        def log_message(self, fmt, *args):  # keep the terminal quiet
            pass

        def _json(self, payload, status=HTTPStatus.OK):
            body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            self.wfile.write(body)

        def _body(self):
            length = int(self.headers.get("Content-Length") or 0)
            if length > 65536:
                raise ValueError("request too large")
            return json.loads(self.rfile.read(length) or b"{}")

        def _local_host(self):
            # A Host other than this loopback endpoint means DNS rebinding or a proxy.
            port = self.server.server_address[1]
            names = ("127.0.0.1", "localhost")
            allowed = {f"{name}:{port}" for name in names}
            if port == 80:  # browsers omit the default port from Host
                allowed.update(names)
            return self.headers.get("Host", "") in allowed

        def _local_origin(self):
            # Reject requests a web page on another site could send to localhost.
            origin = self.headers.get("Origin")
            return self._local_host() and (origin is None or origin == f"http://{self.headers['Host']}")

        def do_GET(self):
            if not self._local_host():
                return self.send_error(HTTPStatus.FORBIDDEN)
            path = self.path.split("?", 1)[0]
            if path in ("/", "/index.html"):
                return self._static("index.html")
            if path.startswith("/static/"):
                return self._static(path[len("/static/"):])
            if path == "/api/state":
                ports, error = list_ports(refresh_probes=not station.busy())
                return self._json({
                    "ports": ports, "error": error, "host_system": platform.system(),
                    "settings": load_settings(),
                    "defaults": {"user": DEFAULT_USER, "password": DEFAULT_PASSWORD,
                                 "mcu_reference": plan.DEFAULT_MCU_REFERENCE
                                 if os.path.isfile(plan.DEFAULT_MCU_REFERENCE) else "",
                                 "boot_timeout": 150, "bundle": plan.DEFAULT_BUNDLE},
                    "suites": [{"id": s, "title": rv.SUITES[s][0], "description": rv.SUITES[s][1]}
                               for s in rv.SUITE_ORDER],
                    "bundle": flash.bundle_overview(load_settings().get("bundle") or plan.DEFAULT_BUNDLE),
                    "running": station.busy(),
                })
            if path == "/api/events":
                return self._events()
            self.send_error(HTTPStatus.NOT_FOUND)

        def do_POST(self):
            if not self._local_origin():
                return self.send_error(HTTPStatus.FORBIDDEN)
            path = self.path.split("?", 1)[0]
            try:
                if path == "/api/run":
                    report_dir = station.start(self._body())
                    return self._json({"ok": True, "report_dir": report_dir})
                if path == "/api/choose-folder":
                    chosen = picker.choose(self._body().get("start") or plan.DEFAULT_BUNDLE)
                    if chosen is None:
                        return self._json({"ok": True, "bundle": None})
                    save_settings({"bundle": chosen})
                    return self._json({"ok": True, "bundle": flash.bundle_overview(chosen)})
                if path == "/api/answer":
                    station.answer(self._body())
                    return self._json({"ok": True})
                if path == "/api/stop":
                    station.stop()
                    return self._json({"ok": True})
                if path == "/api/shutdown":
                    station.stop()
                    picker.close()
                    self._json({"ok": True})
                    threading.Thread(target=shutdown, daemon=True).start()
                    return None
            except (ValueError, RuntimeError) as exc:
                return self._json({"ok": False, "error": str(exc)}, HTTPStatus.BAD_REQUEST)
            self.send_error(HTTPStatus.NOT_FOUND)

        def _static(self, name):
            path = os.path.normpath(os.path.join(STATIC_DIR, name))
            if not path.startswith(STATIC_DIR + os.sep) or not os.path.isfile(path):
                return self.send_error(HTTPStatus.NOT_FOUND)
            with open(path, "rb") as handle:
                body = handle.read()
            ctype = mimetypes.guess_type(path)[0] or "application/octet-stream"
            if ctype.startswith("text/") or ctype.endswith("javascript"):
                ctype += "; charset=utf-8"
            self.send_response(HTTPStatus.OK)
            self.send_header("Content-Type", ctype)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            self.wfile.write(body)

        def _events(self):
            """Server-sent events: the history of the current run, then live events."""
            self.send_response(HTTPStatus.OK)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            generation, seq = -1, 0
            last_write = time.monotonic()
            try:
                while True:
                    current, events = station.bus.after(generation, seq, 10)
                    if current != generation:
                        generation, seq = current, 0
                        self.wfile.write(b"event: reset\ndata: {}\n\n")
                    for event in events:
                        self.wfile.write(b"data: " + json.dumps(event, ensure_ascii=False).encode() + b"\n\n")
                        seq = event["seq"] + 1
                    if events or time.monotonic() - last_write >= 10:
                        if not events:
                            self.wfile.write(b": keepalive\n\n")
                        self.wfile.flush()
                        last_write = time.monotonic()
            except (BrokenPipeError, ConnectionResetError):
                return

    return Handler


def serve(port=0):
    """Create the server; call from the main thread, which must outlive it."""
    # hidapi on macOS binds its USB device manager to the run loop of the thread
    # that first enumerates; a request thread's run loop dies with the request
    # and the next enumeration crashes. Enumerate once here, on the main thread.
    mcu.list_probe_ids()
    station = Station()
    holder = {}

    def shutdown():
        time.sleep(0.3)
        holder["server"].shutdown()

    server = ThreadingHTTPServer(("127.0.0.1", port), make_handler(station, shutdown))
    server.daemon_threads = True
    holder["server"] = server
    return server, station
