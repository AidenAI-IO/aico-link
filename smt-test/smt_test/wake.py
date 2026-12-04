"""Station side of the sleep suite: wake a sleeping RV1106 through the MCU.

The board's sleep-cycle tool (scripts/board/board_hw_tools.py) prints
"AICO-SLEEP-ARMED mode=<s2idle|deep> wake=<...> hold_s=<n> fallback_s=<n>" just
before it suspends. For an external wake the station then plays the part of a device
on the expansion connector: it waits until the RV1106 is asleep and raises
the MCU's EXT_WAKE_IN input (PA8) for a moment. The MCU firmware answers with
a 100 ms pulse on PA12, the deep-sleep wake line to RV1106 GPIO0_A4, and a
WAKEUP frame with source external_input once the RV1106 has resumed.

EXT_WAKE_IN shares J17-14 with RECOVERY behind the mode switch, and the
switch is in debug mode while the SWD probe is connected, so the pin cannot
be driven from outside. Instead the station turns PA8 into an output over SWD
(the switch leaves the PA8 side open in debug mode) and restores it after the
pulse; the MCU keeps running throughout.
"""
import re
import time

GPIOA = 0x48000000
GPIO_CTL, GPIO_ISTAT, GPIO_BOP, GPIO_BC = 0x00, 0x10, 0x18, 0x28
PA8_EXT_WAKE, PA12_RV_WAKE = 8, 12
PULSE_S = 0.2           # the firmware debounces EXT_WAKE_IN for 30 ms
WATCH_S = 1.0           # how long to look for the PA12 pulse after raising PA8
DEEP_SETTLE_S = 2.0     # wait after the deep-sleep entry marker before waking
DEEP_ENTRY_WAIT_S = 20  # extra time allowed for the deep-sleep entry marker
DEEP_EXIT_WAIT_S = 6

MARKER = re.compile(r"AICO-SLEEP-ARMED mode=(\w+) wake=(\w+) hold_s=(\d+)(?: fallback_s=(\d+))?")
# arch/arm/mach-rockchip/rv1106_pm.c prints these on the debug UART directly,
# whatever the kernel console log level.
DEEP_ENTRY = "-WFI-"
DEEP_EXIT = "rv1106 exit sleep"
WAKE_STATUS = re.compile(r"wake up status:([0-9a-fA-F]+)")
GPIO0_WAKE = re.compile(r"GPIO0 interrupt wakeup:([0-9a-fA-F]+)")
GPIO0_A4 = 1 << 4


def pulse_ext_wake(target, pulse_s=PULSE_S, watch_s=WATCH_S):
    """Drive PA8 high for pulse_s, then restore it; True when PA12 went high."""
    shift = 2 * PA8_EXT_WAKE
    saved = target.read32(GPIOA + GPIO_CTL) & (3 << shift)
    seen = False
    started = time.monotonic()
    target.write32(GPIOA + GPIO_BOP, 1 << PA8_EXT_WAKE)
    try:
        target.write32(GPIOA + GPIO_CTL, (target.read32(GPIOA + GPIO_CTL) & ~(3 << shift)) | (1 << shift))
        while time.monotonic() - started < pulse_s:
            seen = seen or bool(target.read32(GPIOA + GPIO_ISTAT) & (1 << PA12_RV_WAKE))
    finally:
        target.write32(GPIOA + GPIO_CTL, (target.read32(GPIOA + GPIO_CTL) & ~(3 << shift)) | saved)
        target.write32(GPIOA + GPIO_BC, 1 << PA8_EXT_WAKE)
    while not seen and time.monotonic() - started < pulse_s + watch_s:
        seen = bool(target.read32(GPIOA + GPIO_ISTAT) & (1 << PA12_RV_WAKE))
    return seen


def deep_wake_items(text):
    """Result items for the wake report rv1106_pm printed after deep sleep."""
    status = WAKE_STATUS.search(text)
    gpio0 = GPIO0_WAKE.search(text)
    if status is None:
        return [("FAIL", "RV1106 没有打印深度睡眠唤醒信息（wake up status）")]
    detail = f"wake up status 0x{status.group(1)}"
    if gpio0 is None:
        return [("FAIL", f"RV1106 不是由 GPIO0 中断唤醒的（{detail}）")]
    bits = int(gpio0.group(1), 16)
    detail += f"，GPIO0 0x{gpio0.group(1)}"
    if bits & GPIO0_A4:
        return [("PASS", f"RV1106 由 GPIO0_A4（MCU 唤醒线）唤醒（{detail}）")]
    return [("FAIL", f"RV1106 由 GPIO0 的其他引脚唤醒，不是 GPIO0_A4（{detail}）")]


def handle_marker(ctx, rep, console, line, prefix=""):
    """Follow one sleep cycle from its marker line; False for other lines.

    External wakes are driven from here. Every deep-sleep cycle is also
    checked for the wake report of rv1106_pm, which the board cannot see.
    """
    match = MARKER.search(line)
    if not match:
        return False
    mode, wake, hold_s = match.group(1), match.group(2), int(match.group(3))
    fallback_s = int(match.group(4) or hold_s)
    if mode != "deep" and wake != "external":
        return True
    session = getattr(ctx.get("mcu"), "session", None)
    if wake == "external" and session is None:
        rep.fail(f"{prefix}外部唤醒需要 MCU 的 SWD 连接，但 SWD 未连接；等待板端的备用定时器唤醒")
        wake = "fallback"
    since = console.mark()
    armed = time.monotonic()
    # External: wake hold_s after the marker (s2idle) or shortly after the
    # deep-sleep entry marker. Otherwise only watch, up to the fallback timer.
    give_up = armed + (hold_s if wake == "external" else fallback_s) + DEEP_ENTRY_WAIT_S
    trigger_at = armed + hold_s
    entered = None
    rep.detail(f"{prefix}等待 RV1106 进入{'深度睡眠' if mode == 'deep' else ' s2idle'}")
    while True:
        if rep.cancelled():
            return True
        now = time.monotonic()
        if mode == "deep" and entered is None and DEEP_ENTRY in console.text(since):
            entered = now
            trigger_at = now + DEEP_SETTLE_S
            if wake != "external":
                break
        if wake == "external" and now >= trigger_at and (mode != "deep" or entered is not None):
            break
        if now >= give_up:
            break
        time.sleep(0.1)
    if mode == "deep":
        if entered is None:
            rep.fail(f"{prefix}没有看到深度睡眠入口标记（{DEEP_ENTRY}）：RV1106 没有进入深度睡眠")
            if wake != "external":
                return True
        else:
            rep.passed(f"{prefix}RV1106 进入深度睡眠（{entered - armed:.1f} 秒后出现 {DEEP_ENTRY}）")
    if wake == "external":
        rep.detail(f"{prefix}通过 SWD 拉高 EXT_WAKE_IN（MCU PA8）")
        rep.log("host", f"EXT_WAKE_IN pulse {PULSE_S * 1000:.0f} ms ({mode})")
        try:
            pulsed = pulse_ext_wake(session.target)
        except Exception as exc:
            rep.fail(f"{prefix}通过 SWD 驱动 EXT_WAKE_IN 失败：{exc}")
            return True
        if pulsed:
            rep.passed(f"{prefix}MCU 收到 EXT_WAKE_IN 后在 PA12 发出唤醒脉冲")
        else:
            rep.fail(f"{prefix}MCU 收到 EXT_WAKE_IN 后 PA12 没有唤醒脉冲"
                     "（板型不是 SGM41574，或 MCU 固件不支持 EXT_WAKE_IN）")
        deadline = time.monotonic() + DEEP_EXIT_WAIT_S
    else:
        deadline = armed + fallback_s + DEEP_ENTRY_WAIT_S
    if mode == "deep":
        rep.detail(f"{prefix}等待 RV1106 唤醒")
        while DEEP_EXIT not in console.text(since) and time.monotonic() < deadline and not rep.cancelled():
            time.sleep(0.1)
        for result, message in deep_wake_items(console.text(since)):
            rep.item(result, prefix + message)
    return True
