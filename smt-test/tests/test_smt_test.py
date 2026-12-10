"""Host tests for the SMT station logic; stdlib only, no probe or serial port."""
import base64
import hashlib
import io
import os
import queue
import re
import shlex
import struct
import sys
import tarfile
import tempfile
import threading
import time
import unittest
from unittest import mock

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))

from smt_test import console, flash, mcu, rv, wake  # noqa: E402
from smt_test.runner import EventBus, Reporter, Run, Step  # noqa: E402


class ScriptedTransport:
    """Serial transport fake: plays queued output; a shell answers commands."""

    def __init__(self, chunks=(), shell=None, echo=True):
        self.incoming = queue.Queue()
        for chunk in chunks:
            self.incoming.put(chunk)
        self.shell = shell
        self.echo = echo  # False: the shell after stty -echo
        self.typed = b""
        self.closed = False

    def read(self, size):
        if self.closed:
            return b""
        try:
            return self.incoming.get(timeout=0.05)
        except queue.Empty:
            return b""

    def write(self, data):
        self.typed += data
        while b"\r" in self.typed:
            line, self.typed = self.typed.split(b"\r", 1)
            if self.echo:
                self.incoming.put(line + b"\r\n")  # the terminal echoes the command
            if self.shell:
                self.incoming.put(self.shell(line.decode()))

    def close(self):
        self.closed = True


def fake_shell(output, status):
    def answer(command):
        number = re.search(r"SMTB (\d+);", command).group(1)
        body = "".join(f"\x1b[1m{line}\x1b[0m\r\n" for line in output)
        return f"SMTB_{number}\r\n{body}\r\nSMTE_{number}_{status}\r\n$ ".encode()
    return answer


class FakeReporter:
    def __init__(self, answers=()):
        self.items, self.details, self.fractions = [], [], []
        self.answers, self.asked, self.notices = list(answers), [], []

    def ask(self, kind, text):
        self.asked.append((kind, text))
        time.sleep(0.6)  # longer than the test's inactivity limit
        return self.answers.pop(0)

    def notice(self, text):
        self.notices.append(text)

    def clear_notice(self):
        self.notices.append(None)

    def item(self, result, message, detail=None):
        self.items.append((result, message))

    def passed(self, message, detail=None):
        self.item("PASS", message)

    def warn(self, message, detail=None):
        self.item("WARN", message)

    def fail(self, message, detail=None):
        self.item("FAIL", message)

    def skip(self, message, detail=None):
        self.item("SKIP", message)

    def detail(self, text):
        self.details.append(text)

    def progress(self, fraction):
        self.fractions.append(fraction)

    def log(self, stream, line):
        pass

    def cancelled(self):
        return False


class ConsoleTest(unittest.TestCase):
    def test_escape_sequences_split_across_reads_are_removed(self):
        lines = []
        con = console.Console(ScriptedTransport(), on_line=lines.append)
        try:
            con.feed(b"\x1b[3")
            con.feed(b"2mred\x1b[0m\r\nsecond\r")
            con.feed(b"\n")
        finally:
            con.close()
        self.assertEqual(lines, ["red", "second"])

    def test_command_output_is_framed_by_markers_not_by_the_echo(self):
        transport = ScriptedTransport(shell=fake_shell(["first", "second"], 3))
        con = console.Console(transport)
        try:
            streamed = []
            rc, lines = con.run_stream("do-something", streamed.append, 5, 5)
        finally:
            con.close()
        self.assertEqual(rc, 3)
        self.assertEqual(lines, ["first", "second"])
        self.assertEqual(streamed, ["first", "second"])

    def test_silent_shell_times_out(self):
        con = console.Console(ScriptedTransport())
        try:
            with self.assertRaises(TimeoutError):
                con.run_stream("true", None, 0.3, 0.3)
        finally:
            con.close()


def sram_with_log(text, count=None, offset=0x100, magic=0x4149434F):
    """A synthetic SRAM image holding the firmware's RAM debug log."""
    data = text.encode()
    count = len(data) if count is None else count
    ring = bytearray(mcu.LOG_CAPACITY)
    for index, byte in enumerate(data):
        ring[(count - len(data) + index) % mcu.LOG_CAPACITY] = byte
    sram = bytearray(mcu.SRAM_KIB * 1024)
    header = struct.pack("<IIIII", magic, mcu.LOG_VERSION, mcu.LOG_CAPACITY, count, 0)
    sram[offset:offset + mcu.LOG_HEADER] = header
    sram[offset + mcu.LOG_HEADER:offset + mcu.LOG_HEADER + mcu.LOG_CAPACITY] = ring
    return bytes(sram)


class MCUTest(unittest.TestCase):
    def test_vector_table(self):
        self.assertFalse(mcu.vector_table_ok(b"\xff" * 8)[0])
        self.assertTrue(mcu.vector_table_ok(struct.pack("<II", 0x20006000, 0x08000165))[0])
        self.assertFalse(mcu.vector_table_ok(struct.pack("<II", 0x20006000, 0x08000164))[0])  # not Thumb
        self.assertFalse(mcu.vector_table_ok(struct.pack("<II", 0x30000000, 0x08000165))[0])

    def test_log_is_found_and_unwrapped(self):
        lines = "".join(f"line {i}\n" for i in range(800))
        sram = sram_with_log(lines, count=len(lines) + 7, magic=0x4149444E)
        offset, name, count = mcu.find_log(sram)
        self.assertEqual((offset, name, count), (0x100, "AIDN", len(lines) + 7))
        text = mcu.log_text(sram, offset)
        self.assertTrue(text.endswith("line 799\n"))
        self.assertTrue(re.match(r"line \d+\n", text))  # the cut-off oldest line is dropped
        self.assertIsNone(mcu.find_log(bytes(mcu.SRAM_KIB * 1024)))

    def test_battery_results(self):
        cases = [
            ("battery: mV=3900 %=80 c=1 f=0\n", [("PASS", "3900 mV")]),
            ("battery: I2C refresh failed\nbattery mask/attempts/failures a=0 b=3\n",
             [("FAIL", "充电芯片无 I2C 应答"), ("WARN", "电量计")]),
            ("battery: I2C refresh failed\nbattery mask/attempts/failures a=3 b=3\n",
             [("PASS", "充电芯片 I2C 应答正常"), ("WARN", "电量计")]),
            ("battery: I2C refresh failed\nbattery: mV=4000 %=90 c=0 f=1\n",
             [("PASS", "4000 mV"), ("WARN", "f=1")]),
            ("board: no charger\n", [("FAIL", "没有充电芯片"), ("WARN", "没有电池刷新记录")]),
        ]
        for text, expected in cases:
            with self.subTest(text=text):
                items = mcu.analyse_log(text)
                self.assertEqual([result for result, _ in items], [result for result, _ in expected])
                for (_, message), (_, fragment) in zip(items, expected):
                    self.assertIn(fragment, message)


class ReadMCUFlashTest(unittest.TestCase):
    def test_reads_the_whole_flash_from_list_blocks(self):
        class Target:  # pyOCD returns a list of ints, not bytes
            def read_memory_block8(self, address, size):
                return [(address >> 12) & 0xFF] * size

        data = flash.read_mcu_flash(Target())
        self.assertEqual(len(data), flash.MCU_FLASH_SIZE)
        self.assertEqual(data[4096], 1)


class OpenSessionTest(unittest.TestCase):
    def test_a_failed_open_releases_the_probe(self):
        class Session:
            closed = False

            def open(self):
                raise RuntimeError("SWD/JTAG communication failure (No ACK)")

            def close(self):
                self.closed = True

        session = Session()
        with self.assertRaises(RuntimeError):
            mcu.open_or_release(session)
        self.assertTrue(session.closed)


class RVTest(unittest.TestCase):
    def test_console_state(self):
        self.assertEqual(rv.classify_tail("Debian GNU/Linux 13\naico login: "), "login")
        self.assertEqual(rv.classify_tail("Password: "), "password")
        self.assertEqual(rv.classify_tail("aico@aico:~$ "), "shell")
        self.assertEqual(rv.classify_tail("[    1.2] Booting\n"), "other")

    def test_suite_output_becomes_items_and_progress(self):
        rep = FakeReporter()
        state = {"sections": 0, "expected": 4}
        for line in ["== services ==", "[PASS] agent running", "[FAIL] /dev/hidg0 missing",
                     "== summary ==", "[WARN] 1 warning", "bundle sha256 abc"]:
            rv.suite_line(rep, line, state)
        self.assertEqual(rep.items, [("PASS", "services：agent running"),
                                     ("FAIL", "services：/dev/hidg0 missing"), ("WARN", "1 warning")])
        self.assertEqual(rep.fractions, [0.25, 0.5])
        self.assertEqual(state["bundle_sha256"], "abc")

    def test_a_stuck_suite_names_its_section(self):
        def shell(command):
            number = re.search(r"SMTB (\d+);", command).group(1)
            if "board_hw_test.sh --only" in command:  # hangs after the first result
                return f"SMTB_{number}\r\n== Bluetooth ==\r\n[PASS] hci0 present\r\n".encode()
            return f"SMTB_{number}\r\nSMTE_{number}_0\r\n$ ".encode()

        con = console.Console(ScriptedTransport(shell=shell))
        rep = FakeReporter()
        original = rv.SILENCE_NOTICE_S
        rv.SILENCE_NOTICE_S = 1
        try:
            rv.make_suite_step("peripherals")({"rv_console": con, "run_id": "t", "suite_inactivity_s": 2.5}, rep)
        finally:
            rv.SILENCE_NOTICE_S = original
            con.close()
        self.assertEqual(rep.items[0], ("PASS", "Bluetooth：hci0 present"))
        self.assertEqual(rep.items[-1][0], "FAIL")
        self.assertIn("Bluetooth", rep.items[-1][1])
        self.assertIn("hci0 present", rep.items[-1][1])
        self.assertTrue(any("无输出" in detail for detail in rep.details))

    def test_interactive_prompts_are_answered_from_the_page(self):
        commands = []

        def shell(command):
            commands.append(command)
            if "board_hw_test.sh --only" in command:
                number = re.search(r"SMTB (\d+);", command).group(1)
                shell.number = number
                return (f"SMTB_{number}\r\n== LEDs ==\r\n>>> Look at the red LED\r\n"
                        "??? Is the red LED on? [y/n] ").encode()
            if command == "y":  # not echoed: the result follows the prompt on its line
                return f"[PASS] red LED on (confirmed by operator)\r\nSMTE_{shell.number}_0\r\n$ ".encode()
            return b""

        transport = ScriptedTransport(shell=shell, echo=False)
        con = console.Console(transport)
        rep = FakeReporter(answers=["y"])
        try:
            rv.make_suite_step("mcu")({"rv_console": con, "run_id": "t", "interactive": True,
                                       "suite_inactivity_s": 0.5}, rep)
        finally:
            con.close()
        self.assertIn("--interactive", commands[0])
        self.assertEqual(rep.notices, ["Look at the red LED"])
        self.assertEqual(rep.asked, [("yesno", "Is the red LED on?")])
        self.assertEqual(rep.items, [("PASS", "LEDs：red LED on (confirmed by operator)")])

    def run_console_step(self, chunks, boot_timeout=30):
        transport = ScriptedTransport(chunks)
        original = rv.SerialTransport
        rv.SerialTransport = lambda port: transport
        rep = FakeReporter()
        with tempfile.TemporaryDirectory() as report_dir:
            ctx = {"rv_port": {"device": "fake"}, "report_dir": report_dir, "log": lambda *a: None,
                   "boot_timeout": boot_timeout}
            try:
                rv.step_console(ctx, rep)
            finally:
                rv.SerialTransport = original
                for cleanup in ctx.get("cleanup", []):
                    cleanup()
        return rep.items

    def test_boot_reaching_login_passes(self):
        items = self.run_console_step([b"[ 0.0] Booting Linux on physical CPU 0x0\r\n", b"aico login: "])
        self.assertEqual({result for result, _ in items}, {"PASS"})

    def test_reboot_loop_fails_with_the_voltage_hint(self):
        boot = b"[ 0.0] Booting Linux on physical CPU 0x0\r\n[ 3.1] voltage jitter detected\r\n"
        items = self.run_console_step([boot, boot])
        self.assertEqual(items[0][0], "FAIL")
        self.assertIn("2 次", items[0][1])
        self.assertIn("电压抖动", items[0][1])


class UploadTest(unittest.TestCase):
    """The RV1106 FIQ debugger takes the console on the bytes "fiq"."""

    def test_console_refuses_to_type_the_fiq_debugger_magic(self):
        transport = ScriptedTransport()
        con = console.Console(transport)
        try:
            with self.assertRaises(ValueError):
                con.write("printf %s 'xfiqx'\r")
        finally:
            con.close()
        self.assertNotIn(b"fiq", transport.typed)

    def test_upload_splits_fiq_and_the_shell_rebuilds_the_archive(self):
        data = b"\x00" * 5 + base64.b64decode("AAfiqAfiqA==") * 3  # base64 holds "fiq" several times
        encoded = base64.b64encode(data).decode()
        self.assertIn("fiq", encoded)
        appended, commands = [], []

        class Shell:
            def run(self, command, timeout=30, cancelled=None):
                commands.append(command)
                if command.startswith("printf %s "):
                    appended.append(shlex.split(command)[2])  # the word the shell passes to printf
                    return 0, ""
                if command.startswith("base64 -d"):
                    return 0, hashlib.sha256(base64.b64decode("".join(appended))).hexdigest()
                return 0, "3"

        rep = FakeReporter()
        with mock.patch.object(rv, "board_archive", return_value=(data, hashlib.sha256(data).hexdigest())), \
                mock.patch.object(rv, "UPLOAD_CHUNK", 7):
            rv.step_upload({"rv_console": Shell()}, rep)
        self.assertEqual(rep.items[-1][0], "PASS", rep.items)
        self.assertEqual("".join(appended), encoded)
        self.assertFalse([c for c in commands if "fiq" in c])


class BoardArchiveTest(unittest.TestCase):
    def test_a_windows_checkout_still_uploads_lf_executable_scripts(self):
        with tempfile.TemporaryDirectory() as checkout:
            os.makedirs(os.path.join(checkout, "board"))
            with open(os.path.join(checkout, "board", "suite.sh"), "wb") as handle:
                handle.write(b"echo one\r\necho two\r\n")
            with open(os.path.join(checkout, "board", "blob.bin"), "wb") as handle:
                handle.write(b"\0\r\n")
            with open(os.path.join(checkout, "aico-power"), "wb") as handle:
                handle.write(b"#!/usr/bin/env python3\r\nprint()\r\n")
            for path in os.listdir(os.path.join(checkout, "board")):
                os.chmod(os.path.join(checkout, "board", path), 0o644)
            saved = rv.BOARD_SCRIPTS, rv.AICO_POWER
            rv.BOARD_SCRIPTS, rv.AICO_POWER = os.path.join(checkout, "board"), os.path.join(checkout, "aico-power")
            try:
                data, _ = rv.board_archive()
            finally:
                rv.BOARD_SCRIPTS, rv.AICO_POWER = saved
        with tarfile.open(fileobj=io.BytesIO(data)) as archive:
            members = {member.name: member for member in archive.getmembers()}
            self.assertEqual(archive.extractfile("board/suite.sh").read(), b"echo one\necho two\n")
            self.assertEqual(archive.extractfile("board/blob.bin").read(), b"\0\r\n")
            self.assertEqual(archive.extractfile("board/aico-power").read(), b"#!/usr/bin/env python3\nprint()\n")
        self.assertEqual({name: member.mode for name, member in members.items()},
                         {"board/suite.sh": 0o755, "board/blob.bin": 0o644, "board/aico-power": 0o755})


class RunTest(unittest.TestCase):
    def test_dependents_are_skipped_and_cleanup_runs(self):
        cleaned = []

        def broken(ctx, rep):
            ctx.setdefault("cleanup", []).append(lambda: cleaned.append(True))
            rep.fail("no answer")

        steps = [
            Step("a", "A", "g", 1, broken),
            Step("b", "B", "g", 1, lambda ctx, rep: rep.passed("unreachable"), ["a"]),
            Step("c", "C", "g", 1, lambda ctx, rep: rep.warn("loose"), []),
        ]
        bus = EventBus()
        with tempfile.TemporaryDirectory() as report_dir:
            run = Run(steps, {}, bus, report_dir)
            run.execute()
            self.assertTrue(os.path.isfile(os.path.join(report_dir, "report.json")))
        self.assertEqual([step.status for step in steps], ["fail", "skip", "warn"])
        self.assertEqual(run.verdict, "FAIL")
        self.assertEqual(cleaned, [True])
        _, events = bus.after(bus_generation(bus), 0, 0)
        self.assertEqual(events[-1]["type"], "done")

    def test_stop_aborts_the_remaining_steps(self):
        holder = {}

        def stop(ctx, rep):
            holder["run"].cancel_requested.set()
            rep.passed("done")

        steps = [Step("a", "A", "g", 1, stop), Step("b", "B", "g", 1, lambda ctx, rep: rep.passed("x"))]
        with tempfile.TemporaryDirectory() as report_dir:
            holder["run"] = Run(steps, {}, EventBus(), report_dir)
            holder["run"].execute()
        self.assertEqual(steps[1].status, "skip")
        self.assertEqual(holder["run"].verdict, "ABORTED")


    def test_operator_answer_reaches_the_waiting_step(self):
        bus = EventBus()
        step = Step("a", "A", "g", 1, None)
        with tempfile.TemporaryDirectory() as report_dir:
            run = Run([step], {}, bus, report_dir)
            answers = []
            asker = threading.Thread(target=lambda: answers.append(Reporter(run, step).ask("yesno", "LED on?")))
            asker.start()
            deadline = time.monotonic() + 5
            prompt = None
            while prompt is None and time.monotonic() < deadline:
                _, events = bus.after(bus_generation(bus), 0, 0.1)
                prompt = next((e for e in events if e["type"] == "prompt" and e["kind"] == "yesno"), None)
            self.assertTrue(run.answer(prompt["id"], "n"))
            self.assertFalse(run.answer(prompt["id"], "y"))  # the first answer counts
            asker.join(5)
            self.assertFalse(run.answer(prompt["id"], "y"))  # answered already
            asker = threading.Thread(target=lambda: answers.append(Reporter(run, step).ask("enter", "go")))
            asker.start()
            run.cancel_requested.set()
            asker.join(5)
        self.assertEqual(answers, ["n", None])
        _, events = bus.after(bus_generation(bus), 0, 0)
        self.assertEqual([e["kind"] for e in events if e["type"] == "prompt"][-1], "none")


class FakeGPIOTarget:
    """GD32 GPIOA registers; the "firmware" pulses PA12 while PA8 is driven high."""

    def __init__(self, on_pulse=None, deaf=0):
        self.ctl, self.octl, self.on_pulse = 0x2800_0000, 0, on_pulse
        self.deaf = deaf  # how many PA8 highs the firmware misses
        self.highs = 0

    def read32(self, address):
        if address == wake.GPIOA + wake.GPIO_CTL:
            return self.ctl
        if address == wake.GPIOA + wake.GPIO_ISTAT:
            driven = (self.ctl >> 16) & 3 == 1 and self.octl & (1 << 8) and self.highs > self.deaf
            if driven and self.on_pulse:
                self.on_pulse()
                self.on_pulse = None
            return self.octl | ((1 << 12) if driven else 0)
        raise AssertionError(hex(address))

    def write32(self, address, value):
        if address == wake.GPIOA + wake.GPIO_CTL:
            if (value >> 16) & 3 == 1 and (self.ctl >> 16) & 3 != 1:
                self.highs += 1
            self.ctl = value
        elif address == wake.GPIOA + wake.GPIO_BOP:
            self.octl |= value
        elif address == wake.GPIOA + wake.GPIO_BC:
            self.octl &= ~value
        else:
            raise AssertionError(hex(address))


class WakeTest(unittest.TestCase):
    # As rv1106_pm prints it on the debug UART.
    WAKE_REPORT = (b"4321dcba0-wake up status:0x00000002\r\nwake up information:\r\n"
                   b"GPIO0 interrupt wakeup:0x00000010\r\nrv1106 exit sleep\r\n")

    def test_deep_sleep_is_woken_through_ext_wake_in(self):
        for deaf, results in ((0, ["PASS", "PASS", "PASS"]), (1, ["PASS", "WARN", "PASS"])):
            with self.subTest(deaf=deaf):
                self.wake_deep_sleep(deaf, results)

    def wake_deep_sleep(self, deaf, results):
        con = console.Console(ScriptedTransport())
        target = FakeGPIOTarget(on_pulse=lambda: con.feed(self.WAKE_REPORT), deaf=deaf)

        class Session:
            pass

        session = Session()
        session.target = target
        probe = mcu.MCUContext()
        probe.session = session
        ctx = {"mcu": probe}
        # An MCU that failed its identity checks never drives EXT_WAKE_IN.
        self.assertNotIn("external", rv.suite_command("sleep", ctx, "t"))
        probe.validated = True
        self.assertIn("deep:external", rv.suite_command("sleep", ctx, "t"))
        self.assertNotIn("external", rv.suite_command("sleep", {}, "t"))
        rep = FakeReporter()
        threading.Timer(0.3, lambda: con.feed(b"rv1106 enter sleep\r\n-01234-WFI-")).start()
        original = wake.DEEP_SETTLE_S
        wake.DEEP_SETTLE_S = 0.2
        try:
            handled = wake.handle_marker(ctx, rep, con, "AICO-SLEEP-ARMED mode=deep wake=external hold_s=1 "
                                         "fallback_s=46", "deep：")
        finally:
            wake.DEEP_SETTLE_S = original
            con.close()
        self.assertTrue(handled)
        self.assertEqual([result for result, _ in rep.items], results)
        self.assertIn("GPIO0_A4", rep.items[-1][1])
        self.assertEqual((target.ctl, target.octl), (0x2800_0000, 0))  # PA8 is an input again
        self.assertEqual(wake.deep_wake_items("wake up status:0x00000002\n"
                                              "GPIO0 interrupt wakeup:0x00000004\n")[0][0], "FAIL")


FAKE_UPGRADE_TOOL = """#!/bin/sh
echo "Using $(pwd)/config.ini"
case "$1" in
ld) echo "List of rockusb connected(1)"
    echo "DevNo=1	Vid=0x2207,Pid=0x110c,LocationID=101	Mode=Maskrom	SerialNo=" ;;
uf) printf 'Loading firmware...\nDownload Image... (10%%)\rDownload Image... (100%%)\nCheck Image... (100%%)\n'
    [ -n "$FAKE_FAIL" ] && { echo "Download Image Fail!"; exit 1; }
    echo "Upgrade firmware ok." ;;
esac
"""


class FlashTest(unittest.TestCase):
    def test_bundle_helpers(self):
        sums = flash.parse_sha256sums("%s  rv1106/update.img\n%s *./mcu/a.bin\njunk\n" % ("a" * 64, "B" * 64))
        self.assertEqual(sums, {"rv1106/update.img": "a" * 64, "mcu/a.bin": "b" * 64})
        self.assertIsNone(flash.mcu_image_problem(struct.pack("<II", 0x20006000, 0x08000165) + bytes(400)))
        self.assertIsNotNone(flash.mcu_image_problem(struct.pack("<II", 0x20006004, 0x08000165) + bytes(400)))
        flash_image = bytearray(b"\xff" * flash.GX_FLASH_SIZE)
        self.assertIsNone(flash.find_trim(bytes(flash_image)))
        flash_image[flash.GX_TRIM_OFFSET:flash.GX_TRIM_OFFSET + 4] = b"SURG"
        self.assertEqual(flash.find_trim(bytes(flash_image)), 0xFF000)

    def test_a_changed_image_fails_the_bundle_check(self):
        with tempfile.TemporaryDirectory() as bundle:
            os.makedirs(os.path.join(bundle, "mcu"))
            with open(os.path.join(bundle, flash.MCU_IMAGE), "wb") as handle:
                handle.write(struct.pack("<II", 0x20006000, 0x08000165) + bytes(400))
            with open(os.path.join(bundle, "SHA256SUMS"), "w") as handle:
                handle.write("0" * 64 + "  mcu/aico-power-hub.bin\n")
            rep = FakeReporter()
            flash.step_bundle({"bundle_dir": bundle, "targets": ["mcu"]}, rep)
        self.assertEqual(rep.items[0][0], "FAIL")
        self.assertIn("SHA256SUMS", rep.items[0][1])

    def run_rv_step(self, fail=False):
        if os.name == "nt":
            rep = FakeReporter()
            device = [{"vid": "0x2207", "pid": "0x110c", "mode": "Maskrom"}]
            lines = ["Loading firmware...", "Download Image... (10%)",
                     "Download Image... (100%)", "Check Image... (100%)"]
            if fail:
                lines.append("Download Image Fail!")
            else:
                lines.append("Upgrade firmware ok.")

            def fake_run_tool(argv, cwd, on_line, cancelled, timeout_s):
                for line in lines:
                    on_line(line)
                return (1 if fail else 0), lines

            with mock.patch.object(flash, "list_rockusb", return_value=device), \
                    mock.patch.object(flash, "run_tool", side_effect=fake_run_tool):
                flash.step_rv_flash(
                    {"upgrade_tool": r"C:\fake\upgrade_tool.exe",
                     "files": {"rv1106": r"C:\fake\update.img"}}, rep)
            return rep

        with tempfile.TemporaryDirectory() as tools:
            tool = os.path.join(tools, "upgrade_tool")
            with open(tool, "w") as handle:
                handle.write(FAKE_UPGRADE_TOOL)
            os.chmod(tool, 0o755)
            rep = FakeReporter()
            os.environ.pop("FAKE_FAIL", None)
            if fail:
                os.environ["FAKE_FAIL"] = "1"
            try:
                flash.step_rv_flash({"upgrade_tool": tool, "files": {"rv1106": "/dev/null"}}, rep)
            finally:
                os.environ.pop("FAKE_FAIL", None)
        return rep

    def test_rv_flash_follows_upgrade_tool(self):
        original = flash.USE_PTY
        try:
            modes = (False,) if os.name == "nt" else (True, False)
            for use_pty in modes:  # PTY on macOS/Linux; pipe on every platform
                flash.USE_PTY = use_pty
                with self.subTest(use_pty=use_pty):
                    rep = self.run_rv_step()
                    self.assertEqual([result for result, _ in rep.items], ["PASS", "PASS"])
                    self.assertIn("Maskrom", rep.items[0][1])
                    self.assertTrue(any("100%" in detail for detail in rep.details))
                    self.assertGreater(max(rep.fractions), 0.9)
                    failed = self.run_rv_step(fail=True)
                    self.assertEqual(failed.items[-1][0], "FAIL")
                    self.assertIn("Download Image Fail", failed.items[-1][1])
        finally:
            flash.USE_PTY = original


class ServerOriginTest(unittest.TestCase):
    def test_only_this_loopback_endpoint_is_served(self):
        import http.client
        from http.server import ThreadingHTTPServer

        from smt_test import server as station_server

        httpd = ThreadingHTTPServer(("127.0.0.1", 0), station_server.make_handler(None, lambda: None))
        threading.Thread(target=httpd.serve_forever, daemon=True).start()
        port = httpd.server_address[1]
        local = f"127.0.0.1:{port}"
        rebound = f"attacker.example:{port}"  # DNS rebinding: Origin matches Host

        def status(method, host, origin=None):
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
            try:
                conn.putrequest(method, "/api/missing", skip_host=True)
                conn.putheader("Host", host)
                if origin:
                    conn.putheader("Origin", origin)
                conn.putheader("Content-Length", "0")
                conn.endheaders()
                return conn.getresponse().status
            finally:
                conn.close()

        try:
            self.assertEqual(status("GET", local), 404)
            self.assertEqual(status("POST", local, f"http://{local}"), 404)
            self.assertEqual(status("GET", rebound), 403)
            self.assertEqual(status("POST", rebound, f"http://{rebound}"), 403)
            self.assertEqual(status("POST", local, "http://attacker.example"), 403)
        finally:
            httpd.shutdown()
            httpd.server_close()


def bus_generation(bus):
    generation, _ = bus.after(-1, 0, 0)
    return generation


if __name__ == "__main__":
    unittest.main()
