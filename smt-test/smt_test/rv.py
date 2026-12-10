"""RV1106 checks over its debug UART.

The console is reached the way an operator would: wait for the login prompt
(watching for restarts while the board boots), log in, become root with sudo,
then upload the board-side test scripts from scripts/board and run their
suites, turning their [PASS]/[WARN]/[FAIL]/[SKIP] lines and "== section =="
headers into live results. With the interactive switch on, the suites' operator
prompts are shown on the page and answered from there.
"""
import base64
import hashlib
import io
import os
import re
import tarfile
import time

from . import wake
from .console import Console, ConsoleClosed, SerialTransport

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
BOARD_SCRIPTS = os.path.join(REPO_ROOT, "scripts", "board")
# Uploaded with the scripts: the sleep suite runs this copy when the image's
# aico-power predates plain deep-sleep.
AICO_POWER = os.path.join(REPO_ROOT, "overlay-debian", "usr", "bin", "aico-power")
REMOTE_DIR = "/tmp/aico-smt"
UPLOAD_CHUNK = 700  # base64 characters per command; the FIQ console buffers 1 KiB

LOGIN_PROMPT = re.compile(r"login:[ \t]*$")
PASSWORD_PROMPT = re.compile(r"Password:[ \t]*$")
SHELL_PROMPT = re.compile(r"[$#][ \t]*$")
LOGIN_FAILED = re.compile(r"Login incorrect|Authentication failure|account (?:is )?locked")
KERNEL_BOOT = "Booting Linux"
VOLTAGE_JITTER = "voltage jitter detected"
NO_OUTPUT_S = 25
ENTER_INTERVAL_S = 3.0

# Suites of scripts/board/board_hw_test.sh, in the order it runs them.
SUITES = {
    "lowlevel": ("基础冒烟", "服务、USB HID、HDMI 采集、音频、系统日志",
                 ["board_low_level_smoke.sh", "board_low_level_system.sh", "board_low_level_hid.sh",
                  "board_low_level_hdmi.sh", "board_low_level_audio.sh", "board_low_level_logs.sh"]),
    "audio": ("音频", "麦克风、喇叭到麦克风回环、音量曲线、audio_service", ["board_hw_audio.sh"]),
    "hdmi": ("HDMI 采集", "RK628 接收器、采集帧率与内容、JPEG（需接 HDMI 信号源）", ["board_hw_hdmi.sh"]),
    "mcu": ("MCU 联动", "RV 与 MCU 串口链路、电池/充电、唤醒定时器、LED", ["board_hw_mcu.sh"]),
    "peripherals": ("外设", "系统健康、Wi-Fi、蓝牙、USB gadget、存储、TF 卡、NPU、RTC", ["board_hw_peripherals.sh"]),
    "sleep": ("休眠唤醒", "s2idle 与深度睡眠，由 MCU 唤醒（外部唤醒 EXT_WAKE_IN、定时器）", ["board_hw_sleep.sh"]),
}
SUITE_ORDER = ["lowlevel", "audio", "hdmi", "mcu", "peripherals", "sleep"]
RESULT_LINE = re.compile(r"^\[(PASS|WARN|FAIL|SKIP)\] (.*)$")
SECTION_LINE = re.compile(r"^== (.+) ==$")
SILENCE_NOTICE_S = 20
# An answered prompt stays at the start of the next line: the station's shell
# does not echo the answer, so the board's next output follows the prompt.
PROMPT_PREFIX = re.compile(r"^(?:>>> Press Enter when ready\.\.\. |\?\?\? .*?\[y/n\] )+")
INSTRUCTION_LINE = re.compile(r"^>>> (.+)$")
SLEEP_HOLD_S = 10


def sleep_cycles(external, interactive):
    """The sleep suite's cycles: external wakes need the MCU SWD session."""
    cycles = ["s2idle:external", "deep:external", "deep:timer"] if external else ["s2idle:timer", "deep:timer"]
    if interactive:
        cycles.append("deep:touch")
    return ",".join(cycles)


def suite_command(suite, ctx, run_id):
    words = ["sh", "board_hw_test.sh", "--only", suite]
    if ctx.get("interactive"):
        words.append("--interactive")
    if suite == "sleep":
        # Drive EXT_WAKE_IN only through an MCU that passed its identity checks.
        external = getattr(ctx.get("mcu"), "validated", False)
        words += ["--suspend", "--sleep-cycles", sleep_cycles(external, ctx.get("interactive"))]
    words += ["--artifact-dir", f"{REMOTE_DIR}/evidence", "--run-id", run_id]
    # stdin is closed: the suites read operator answers from /dev/tty, which
    # is this console, and only with --interactive.
    return f"cd {REMOTE_DIR}/board && {' '.join(words)} </dev/null 2>&1"


def expected_sections(suite):
    """How many "== section ==" headers a suite prints, for its progress bar."""
    names = SUITES[suite][2]
    count = len(names) - 1 if len(names) > 1 else 0  # the smoke prints a header per sub-check
    for name in names:
        try:
            with open(os.path.join(BOARD_SCRIPTS, name), encoding="utf-8") as handle:
                source = handle.read()
        except OSError:
            continue
        count += len(re.findall(r'\bsection "', source))
        count += 1 if re.search(r"^\s*(hw_finish|print_summary)\b", source, re.M) else 0
    return max(count, 2)


def board_archive():
    """scripts/board as a gzip tarball: (bytes, sha256).

    Text files get LF line endings and scripts the executable bit whatever the
    checkout did with them (Git on Windows converts to CRLF by default, and
    Windows has no executable bit).
    """
    buffer = io.BytesIO()
    files = [(os.path.join(BOARD_SCRIPTS, name), name) for name in sorted(os.listdir(BOARD_SCRIPTS))]
    files.append((AICO_POWER, "aico-power"))
    with tarfile.open(fileobj=buffer, mode="w:gz") as archive:
        for path, name in files:
            if os.path.isfile(path) and not name.endswith(".pyc"):
                with open(path, "rb") as handle:
                    data = handle.read()
                if b"\0" not in data:
                    data = data.replace(b"\r\n", b"\n")
                info = tarfile.TarInfo(f"board/{name}")
                info.size = len(data)
                info.mtime = int(os.path.getmtime(path))
                info.mode = 0o755 if data.startswith(b"#!") or name.endswith(".sh") else 0o644
                info.uname = info.gname = "root"
                archive.addfile(info, io.BytesIO(data))
    data = buffer.getvalue()
    return data, hashlib.sha256(data).hexdigest()


def classify_tail(tail):
    """What the console is showing right now."""
    tail = tail.rstrip("\n") if not tail.endswith(" ") else tail
    last = tail.rsplit("\n", 1)[-1]
    if LOGIN_PROMPT.search(last):
        return "login"
    if PASSWORD_PROMPT.search(last):
        return "password"
    if SHELL_PROMPT.search(last):
        return "shell"
    return "other"


def section_prefix(state):
    if state.get("section") and state["section"] not in ("summary", "overall summary"):
        return f"{state['section']}："
    return ""


def suite_line(rep, line, state):
    """Route one line of suite output to the reporter."""
    line = PROMPT_PREFIX.sub("", line)
    instruction = INSTRUCTION_LINE.match(line)
    if instruction:
        state["instruction"] = instruction.group(1).strip()
        state["notice"] = True
        rep.notice(state["instruction"])
        return
    if state.get("notice") and (RESULT_LINE.match(line) or SECTION_LINE.match(line)):
        state["notice"] = False
        rep.clear_notice()
    section = SECTION_LINE.match(line)
    if section:
        state["sections"] += 1
        state["section"] = section.group(1)
        rep.detail(section.group(1))
        rep.progress(min(0.97, state["sections"] / state["expected"]))
        return
    result = RESULT_LINE.match(line)
    if result:
        rep.item(result.group(1), section_prefix(state) + result.group(2))
        return
    if line.startswith("bundle sha256 "):
        state["bundle_sha256"] = line.split()[-1]
    elif line.startswith("bundle "):
        state["bundle"] = line.split(None, 1)[-1]


# ---------------------------------------------------------------- steps

def _console(ctx):
    return ctx["rv_console"]


def step_console(ctx, rep):
    port = ctx["rv_port"]["device"]
    rep.detail(f"打开 {port}（115200 8N1）")
    transcript = open(os.path.join(ctx["report_dir"], "rv-console.log"), "ab")
    try:
        transport = SerialTransport(port)
    except Exception as exc:
        transcript.close()
        busy = "：串口正被其他程序占用（如 screen 或串口助手），请先关闭它" if any(word in str(exc).lower() for word in ("busy", "denied")) else ""  # macOS/Linux, Windows
        rep.fail(f"无法打开 RV1106 调试串口 {port}{busy}（{exc}）")
        return
    log = ctx["log"]
    console = Console(transport, transcript, lambda line: log("rv", line))
    ctx["rv_console"] = console

    def close():
        console.close()
        transcript.close()

    ctx.setdefault("cleanup", []).append(close)

    timeout = ctx.get("boot_timeout", 150)
    started = time.monotonic()
    since = 0  # the reader started with the console: count the boots it has already seen
    last_enter = started
    enters = 0
    state = "other"
    while True:
        if rep.cancelled():
            return
        now = time.monotonic()
        text = console.text(since)
        boots = text.count(KERNEL_BOOT)
        if boots >= 2:
            jitter = text.count(VOLTAGE_JITTER)
            rep.fail(f"RV1106 在 {now - started:.0f} 秒内启动了 {boots} 次（反复重启）"
                     + (f"，内核报告电源电压抖动 {jitter} 次：检查 RV1106 供电" if jitter else ""))
            return
        if now - console.last_rx >= 1.0:
            state = classify_tail(console.tail(300))
            if state in ("login", "shell"):
                break
            if now - last_enter >= ENTER_INTERVAL_S:
                console.write("\r")
                last_enter = now
                enters += 1
        silent = now - max(console.last_rx if console.rx_bytes else started, started)
        if silent > NO_OUTPUT_S and enters >= 3:
            rep.fail(f"RV1106 调试串口 {NO_OUTPUT_S} 秒无任何输出：检查 RV1106 是否上电（电源开关、MCU 供电）"
                     "以及调试串口接线")
            return
        if now - started > timeout:
            rep.fail(f"{timeout} 秒内没有出现登录提示（最后输出：{console.tail(120).strip()[-80:]!r}）")
            return
        if boots:
            rep.detail("RV1106 正在启动，等待登录提示")
        else:
            rep.detail("等待 RV1106 调试串口响应")
        rep.progress((now - started) / timeout)
        time.sleep(0.2)

    text = console.text(since)
    jitter = text.count(VOLTAGE_JITTER)
    if text.count(KERNEL_BOOT) == 1:
        rep.passed(f"捕获到一次完整启动，{time.monotonic() - started:.0f} 秒内到达登录提示")
    if jitter:
        rep.warn(f"启动过程中内核报告电源电压抖动 {jitter} 次（voltage jitter detected）：检查 RV1106 供电")
    rep.passed("调试串口可用（" + ("登录提示" if state == "login" else "已登录的 shell") + "）")


def _setup_shell(console, prompt):
    console.write(f"stty -echo; export PS1='{prompt} '; unset PROMPT_COMMAND; "
                  "bind 'set enable-bracketed-paste off' 2>/dev/null\r")
    console.wait_quiet(0.6, 5)
    rc, _ = console.run("true", timeout=10)
    return rc == 0


def step_login(ctx, rep):
    console = _console(ctx)
    user, password = ctx["user"], ctx["password"]
    for _ in range(4):
        if classify_tail(console.tail(300)) != "shell":
            break
        rep.detail("退出之前遗留的 shell 会话")
        console.write("exit\r")
        console.wait_quiet(1.5, 8)
    if classify_tail(console.tail(300)) != "login":
        since = console.mark()
        console.write("\r")
        try:
            console.wait_for(r"login:[ \t]*$", since, 10)
        except TimeoutError:
            rep.fail("没有得到登录提示")
            return
    rep.detail(f"以 {user} 登录")
    since = console.mark()
    console.write(user + "\r")
    try:
        console.wait_for(r"Password:[ \t]*$", since, 10)
    except TimeoutError:
        rep.fail("输入用户名后没有出现密码提示")
        return
    since = console.mark()
    console.write(password + "\r")
    deadline = time.monotonic() + 25
    while True:
        text = console.text(since)
        if LOGIN_FAILED.search(text) or LOGIN_PROMPT.search(text.rstrip("\n").rsplit("\n", 1)[-1]):
            rep.fail(f"{user} 登录失败：用户名或密码不对。正式镜像在设置设备密码之前 aico 账户是锁定的，"
                     "检测请烧录工厂测试镜像（update-factory-test.img）")
            return
        if console.wait_quiet(1.0, 1.2) and classify_tail(console.tail(200)) == "shell":
            break
        if time.monotonic() > deadline:
            rep.fail("登录后没有出现 shell 提示符")
            return
    ctx["rv_shells"] = 1  # shells to leave at the end: the login shell, then the root shell

    def logout():
        if ctx.get("printk_level", "").isdigit():
            try:
                console.run(f"dmesg -n {ctx['printk_level']}", timeout=10)
            except Exception:
                pass
        try:
            for _ in range(ctx["rv_shells"]):
                console.write("stty echo; exit\r")
                console.wait_quiet(1.0, 5)
        except Exception:
            pass

    ctx.setdefault("cleanup", []).append(logout)
    if not _setup_shell(console, "$"):
        rep.fail("无法初始化登录后的 shell")
        return
    rep.passed(f"已用 {user} 登录")

    rep.detail("获取 root 权限（sudo）")
    since = console.mark()
    console.write("sudo -S -p \"$(printf '%s_%s' SMT PW)\" -s\r")
    try:
        console.wait_for("SMT_PW", since, 10)
        console.write(password + "\r")
    except TimeoutError:
        pass  # no password asked
    time.sleep(1.0)
    if console.text(since).count("SMT_PW") > 1 or "incorrect password" in console.text(since):
        console.write("\x03")
        rep.fail("sudo 密码不对，无法获得 root 权限")
        return
    ctx["rv_shells"] = 2
    if not _setup_shell(console, "#"):
        rep.fail("无法初始化 root shell")
        return
    rc, uid = console.run("id -u", timeout=10)
    if uid.strip() != "0":
        rep.fail(f"sudo 之后不是 root（uid={uid.strip()!r}）")
        return
    rc, level = console.run("cut -f1 /proc/sys/kernel/printk; dmesg -n 1", timeout=10)
    ctx["printk_level"] = level.strip().split("\n")[0] if rc == 0 else ""
    rep.passed("已获得 root 权限，测试期间关闭内核日志刷屏")


INFO_SCRIPT = (
    "printf 'model=%s\\n' \"$(tr -d '\\000' </proc/device-tree/model)\"; "
    "printf 'kernel=%s\\n' \"$(uname -r)\"; "
    "printf 'os=%s\\n' \"$(. /etc/os-release; echo \"$PRETTY_NAME\")\"; "
    "printf 'release=%s\\n' \"$(head -n 1 /etc/aico-release 2>/dev/null)\"; "
    "printf 'serial=%s\\n' \"$(awk '/^Serial/{print $3}' /proc/cpuinfo)\"; "
    "printf 'mem_kb=%s\\n' \"$(awk '/MemTotal/{print $2}' /proc/meminfo)\"; "
    "printf 'emmc_sectors=%s\\n' \"$(cat /sys/block/mmcblk0/size 2>/dev/null)\"; "
    "printf 'uptime=%s\\n' \"$(cut -d' ' -f1 /proc/uptime)\"; "
    "printf 'factory_test=%s\\n' \"$(test -e /userdata/system/factory-test && echo yes)\"; "
    "printf 'system=%s\\n' \"$(systemctl is-system-running 2>/dev/null)\"; "
    "printf 'failed=%s\\n' \"$(systemctl --failed --no-legend --plain 2>/dev/null | awk '{print $1}' | tr '\\n' ' ')\""
)


def parse_info(text):
    info = {}
    for line in text.splitlines():
        if "=" in line:
            key, value = line.split("=", 1)
            info[key.strip()] = value.strip()
    return info


def step_info(ctx, rep):
    console = _console(ctx)
    rep.detail("读取板卡信息")
    rc, text = console.run(INFO_SCRIPT, timeout=30)
    info = parse_info(text)
    ctx["board_info"] = info
    model = info.get("model", "")
    if "Aico Link" in model:
        rep.passed(f"设备树型号：{model}")
    else:
        rep.fail(f"设备树型号不是 Aico Link：{model or '空'}")
    rep.passed(f"系统：{info.get('os') or '?'}，内核 {info.get('kernel') or '?'}"
               + (f"，固件 {info['release']}" if info.get("release") else ""))
    if info.get("serial"):
        rep.passed(f"芯片序列号：{info['serial']}")
    sectors = info.get("emmc_sectors", "")
    if sectors.isdigit() and int(sectors) > 0:
        rep.passed(f"eMMC 容量 {int(sectors) * 512 / 1e9:.1f} GB")
    else:
        rep.fail("未识别到 eMMC（mmcblk0）")
    mem = info.get("mem_kb", "")
    if mem.isdigit():
        rep.passed(f"可用内存 {int(mem) // 1024} MiB")
    system = info.get("system", "")
    failed = info.get("failed", "").strip()
    if system == "running":
        rep.passed("systemd 状态 running，没有失败的服务")
    elif failed:
        rep.warn(f"systemd 状态 {system}，失败的服务：{failed}")
    else:
        rep.warn(f"systemd 状态 {system or '未知'}")
    if info.get("factory_test") == "yes":
        rep.warn("板上是工厂测试镜像（aico 有已知密码）：检测完成后、出货之前必须烧录正式 update.img")
    else:
        rep.passed("板上是正式镜像")


def shell_quote_avoiding_fiq(text):
    """Body of a single-quoted shell word for text, with every "fiq" split as
    fi''q: the shell joins it back, but the serial line never carries the
    three bytes that switch the RV1106 console into the FIQ debugger. Base64
    produces them by chance, about once per 256 Ki encoded characters."""
    return text.replace("fiq", "fi''q")


def step_upload(ctx, rep):
    console = _console(ctx)
    data, digest = board_archive()
    encoded = base64.b64encode(data).decode("ascii")
    rep.detail(f"上传板端检测脚本（{len(data) // 1024} KiB）")
    # Without -p, mkdir fails if anything took the path after rm: the directory is ours.
    rc, _ = console.run(f"rm -rf {REMOTE_DIR} && mkdir {REMOTE_DIR}", timeout=15)
    if rc != 0:
        rep.fail(f"无法创建 {REMOTE_DIR}")
        return
    chunks = [encoded[i:i + UPLOAD_CHUNK] for i in range(0, len(encoded), UPLOAD_CHUNK)]
    for index, chunk in enumerate(chunks):
        if rep.cancelled():
            return
        rc, _ = console.run(f"printf %s '{shell_quote_avoiding_fiq(chunk)}' >>{REMOTE_DIR}/board.b64",
                            timeout=15)
        if rc != 0:
            rep.fail(f"上传第 {index + 1}/{len(chunks)} 块失败")
            return
        rep.progress((index + 1) / len(chunks))
    rc, remote = console.run(f"base64 -d {REMOTE_DIR}/board.b64 >{REMOTE_DIR}/board.tgz && "
                             f"sha256sum {REMOTE_DIR}/board.tgz | cut -d' ' -f1", timeout=30)
    if rc != 0 or remote.strip() != digest:
        rep.fail(f"上传后校验不一致（板端 {remote.strip()[:16]!r}，本机 {digest[:16]}）")
        return
    rc, out = console.run(f"tar -xzf {REMOTE_DIR}/board.tgz -C {REMOTE_DIR} && ls {REMOTE_DIR}/board | wc -l",
                          timeout=30)
    if rc != 0:
        rep.fail("解压检测脚本失败")
        return
    rep.passed(f"已上传 scripts/board（{out.strip()} 个文件，{len(data) // 1024} KiB，SHA-256 一致）")


def _stop_suites(console):
    """Stop what is left of an interrupted suite before the next command."""
    try:
        console.wait_quiet(1.0, 5)
        console.run(f"pkill -f 'board_hw_test.sh|{REMOTE_DIR}/board/'; true", timeout=15)
    except Exception:
        pass


def make_suite_step(suite):
    def step(ctx, rep):
        console = _console(ctx)
        state = {"sections": 0, "expected": expected_sections(suite), "section": ""}
        command = suite_command(suite, ctx, f"{ctx['run_id']}-{suite}")
        inactivity_s = ctx.get("suite_inactivity_s", 300)
        last_line = {"text": ""}

        def on_line(line):
            if line.strip():
                last_line["text"] = line.strip()
            if last_line.get("silent"):
                last_line["silent"] = False
                rep.detail(state["section"] or "启动")
            if suite == "sleep" and wake.handle_marker(ctx, rep, console, line, section_prefix(state)):
                rep.detail(state["section"] or "启动")
                return
            suite_line(rep, line, state)

        def on_prompt(partial):
            # The prompt line itself is unfinished, so on_line has not seen it.
            if partial.endswith("[y/n]"):
                question = partial[4:-5].strip() if partial.startswith("??? ") else partial
                answer = rep.ask("yesno", question)
            else:
                answer = rep.ask("enter", state.get("instruction") or "按板端提示操作，完成后继续")
            state["notice"] = False
            return answer

        def on_silence(seconds):
            # Long quiet stretches are normal (recordings, NPU self-tests), but
            # the operator should see that the suite is waiting, and for how long.
            if seconds >= SILENCE_NOTICE_S:
                last_line["silent"] = True
                rep.detail(f"{state['section'] or '启动'}：已 {seconds:.0f} 秒无输出"
                           f"（{inactivity_s} 秒无输出判为卡死）")

        rep.detail("启动")
        try:
            rc, _ = console.run_stream(command, on_line, inactivity_s, ctx.get("suite_timeout_s", 1500),
                                       rep.cancelled, on_silence,
                                       on_prompt if ctx.get("interactive") else None)
        except TimeoutError as exc:
            where = f"「{state['section']}」小节" if state["section"] else "检测脚本"
            after = f"，最后输出：{last_line['text'][:80]}" if last_line["text"] else ""
            rep.fail(f"{where}卡住，检测中止（{exc}{after}）；此后的小节没有执行")
            _stop_suites(console)
            return
        except ConsoleClosed as exc:
            if not rep.cancelled():
                rep.fail(f"串口中断：{exc}")
            else:
                _stop_suites(console)
            return
        if rc != 0 and not rep.count("FAIL"):
            rep.fail(f"检测脚本退出码 {rc}，但没有报告失败项")
        if state.get("bundle_sha256"):
            rep.log("rv", f"evidence bundle {state.get('bundle')} sha256 {state['bundle_sha256']}")
            ctx.setdefault("evidence", {})[suite] = {"path": state.get("bundle"),
                                                    "sha256": state["bundle_sha256"]}
    return step
