"""RV1106 checks over its debug UART.

The console is reached the way an operator would: wait for the login prompt
(watching for restarts while the board boots), log in, become root with sudo,
then upload the board-side test scripts from scripts/board and run their
suites non-interactively, turning their [PASS]/[WARN]/[FAIL]/[SKIP] lines and
"== section ==" headers into live results.
"""
import base64
import hashlib
import io
import os
import re
import tarfile
import time

from .console import Console, ConsoleClosed, SerialTransport

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
BOARD_SCRIPTS = os.path.join(REPO_ROOT, "scripts", "board")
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
}
SUITE_ORDER = ["lowlevel", "audio", "hdmi", "mcu", "peripherals"]
RESULT_LINE = re.compile(r"^\[(PASS|WARN|FAIL|SKIP)\] (.*)$")
SECTION_LINE = re.compile(r"^== (.+) ==$")
SILENCE_NOTICE_S = 20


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
    """scripts/board as a gzip tarball: (bytes, sha256)."""
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode="w:gz") as archive:
        for name in sorted(os.listdir(BOARD_SCRIPTS)):
            path = os.path.join(BOARD_SCRIPTS, name)
            if os.path.isfile(path) and not name.endswith(".pyc"):
                info = archive.gettarinfo(path, arcname=f"board/{name}")
                info.uid = info.gid = 0
                info.uname = info.gname = "root"
                with open(path, "rb") as handle:
                    archive.addfile(info, handle)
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


def suite_line(rep, line, state):
    """Route one line of suite output to the reporter."""
    section = SECTION_LINE.match(line)
    if section:
        state["sections"] += 1
        state["section"] = section.group(1)
        rep.detail(section.group(1))
        rep.progress(min(0.97, state["sections"] / state["expected"]))
        return
    result = RESULT_LINE.match(line)
    if result:
        message = result.group(2)
        if state.get("section") and state["section"] not in ("summary", "overall summary"):
            message = f"{state['section']}：{message}"
        rep.item(result.group(1), message)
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
        rep.fail(f"无法打开 RV1106 调试串口 {port}：{exc}")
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
    since = console.mark()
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
        console.write("\r")
        try:
            console.wait_for(r"login:[ \t]*$", console.mark(), 10)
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
            rep.fail(f"{user} 登录失败：用户名或密码不对。新镜像在设置设备密码之前 aico 账户是锁定的，"
                     "需要用设置过密码的镜像或先设置设备密码")
            return
        if console.wait_quiet(1.0, 1.2) and classify_tail(console.tail(200)) == "shell":
            break
        if time.monotonic() > deadline:
            rep.fail("登录后没有出现 shell 提示符")
            return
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

    def logout():
        try:
            if ctx.get("printk_level", "").isdigit():
                console.run(f"dmesg -n {ctx['printk_level']}", timeout=10)
            console.write("stty echo; exit\r")
            console.wait_quiet(1.0, 5)
            console.write("stty echo; exit\r")
            console.wait_quiet(1.0, 5)
        except Exception:
            pass

    ctx.setdefault("cleanup", []).append(logout)


INFO_SCRIPT = (
    "printf 'model=%s\\n' \"$(tr -d '\\000' </proc/device-tree/model)\"; "
    "printf 'kernel=%s\\n' \"$(uname -r)\"; "
    "printf 'os=%s\\n' \"$(. /etc/os-release; echo \"$PRETTY_NAME\")\"; "
    "printf 'release=%s\\n' \"$(head -n 1 /etc/aico-release 2>/dev/null)\"; "
    "printf 'serial=%s\\n' \"$(awk '/^Serial/{print $3}' /proc/cpuinfo)\"; "
    "printf 'mem_kb=%s\\n' \"$(awk '/MemTotal/{print $2}' /proc/meminfo)\"; "
    "printf 'emmc_sectors=%s\\n' \"$(cat /sys/block/mmcblk0/size 2>/dev/null)\"; "
    "printf 'uptime=%s\\n' \"$(cut -d' ' -f1 /proc/uptime)\"; "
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


def step_upload(ctx, rep):
    console = _console(ctx)
    data, digest = board_archive()
    encoded = base64.b64encode(data).decode("ascii")
    rep.detail(f"上传板端检测脚本（{len(data) // 1024} KiB）")
    rc, _ = console.run(f"rm -rf {REMOTE_DIR} && mkdir -p {REMOTE_DIR}", timeout=15)
    if rc != 0:
        rep.fail(f"无法创建 {REMOTE_DIR}")
        return
    chunks = [encoded[i:i + UPLOAD_CHUNK] for i in range(0, len(encoded), UPLOAD_CHUNK)]
    for index, chunk in enumerate(chunks):
        if rep.cancelled():
            return
        rc, _ = console.run(f"printf %s '{chunk}' >>{REMOTE_DIR}/board.b64", timeout=15)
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
        run_id = f"{ctx['run_id']}-{suite}"
        # Without --interactive the suites never read the terminal; stdin is
        # closed anyway so nothing can wait for an operator.
        command = (f"cd {REMOTE_DIR}/board && sh board_hw_test.sh --only {suite} "
                   f"--artifact-dir {REMOTE_DIR}/evidence --run-id {run_id} </dev/null 2>&1")
        inactivity_s = ctx.get("suite_inactivity_s", 300)
        last_line = {"text": ""}

        def on_line(line):
            if line.strip():
                last_line["text"] = line.strip()
            if last_line.get("silent"):
                last_line["silent"] = False
                rep.detail(state["section"] or "启动")
            suite_line(rep, line, state)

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
                                       rep.cancelled, on_silence)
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
