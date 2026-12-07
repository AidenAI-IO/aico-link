#!/bin/sh
# aico-hw-suite: 60 sleep - suspend support, s2idle and deep sleep with MCU wake-up
# board_hw_sleep.sh - system suspend test for an Aico board: suspend support,
# then coordinated s2idle / deep-sleep cycles, each woken by the MCU.
#
# Run ON THE BOARD as root next to board_hw_common.sh,
# board_low_level_common.sh and board_hw_tools.py. See --help.
set +e

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
. "$SCRIPT_DIR/board_hw_common.sh"
hw_start sleep "$@"

: "${MCU_SOCKET:=/run/mcu_service/mcu_service.sock}"
SUSPEND_RUN=0
SUSPEND_DEEP=0
SUSPEND_CYCLES=""
SUSPEND_HOLD_S=10
SUSPEND_TIMEOUT_S=45

usage() {
    cat <<'USAGE'
Usage:
  sudo sh board_hw_sleep.sh [options]

Checks system suspend and the MCU wake path:
  - suspend support: mem / s2idle / deep in /sys/power, the RV1106 idle
    driver, aico-power, and the mcu-wake key (GPIO0_A4) as a wakeup source
  - with --suspend: suspend cycles through aico-power. Each cycle arms the MCU
    wake-up timer (the wake itself for "timer", a fallback otherwise), suspends,
    and checks the time asleep, the wake source the MCU reported, the mcu-wake
    interrupt, and that the MCU link and the suspend recovery are back

Suspending drops the USB gadget network, SSH and Wi-Fi for the time asleep:
run it from the debug UART, or expect the session to stall until the wake.

Options:
  --suspend          Run the suspend cycles (otherwise only the support checks)
  --deep             Add deep-sleep cycles to the default list. Only on boards
                     with the MCU-to-RV wake line (SCH V2): without
                     it a board in deep sleep does not wake up again
  --cycles LIST      Comma-separated MODE:WAKE cycles instead of the default,
                     MODE s2idle or deep, WAKE timer, touch (an operator,
                     needs --interactive) or external (EXT_WAKE_IN, driven by
                     the SMT test station). Default s2idle:timer, plus
                     deep:timer with --deep, plus the touch cycles with
                     --interactive
  --hold-s N         Timer delay, or how long the station waits before the
                     external wake, default 10
  --timeout-s N      External and touch wakes: fallback timer this long after
                     --hold-s, default 45
  --interactive      Include the touch-key wake cycles
  --socket PATH      mcu_service socket, default /run/mcu_service/mcu_service.sock
  --config FILE      Settings file (see board_hw.conf.example)
  -h, --help         Show this help
USAGE
}

hw_load_config

while [ "$#" -gt 0 ]; do
    case "$1" in
        --interactive) INTERACTIVE=1; shift ;;
        --suspend) SUSPEND_RUN=1; shift ;;
        --deep) SUSPEND_DEEP=1; shift ;;
        --cycles) [ "$#" -ge 2 ] || die "$1 needs a value"; SUSPEND_CYCLES="$2"; shift 2 ;;
        --hold-s) [ "$#" -ge 2 ] || die "$1 needs a value"; SUSPEND_HOLD_S="$2"; shift 2 ;;
        --timeout-s) [ "$#" -ge 2 ] || die "$1 needs a value"; SUSPEND_TIMEOUT_S="$2"; shift 2 ;;
        --socket) [ "$#" -ge 2 ] || die "$1 needs a value"; MCU_SOCKET="$2"; shift 2 ;;
        --artifact-dir) [ "$#" -ge 2 ] || die "$1 needs a value"; AICO_LOW_LEVEL_ARTIFACT_DIR="$2"; shift 2 ;;
        --run-id) [ "$#" -ge 2 ] || die "$1 needs a value"; RUN_ID="$2"; shift 2 ;;
        --config) [ "$#" -ge 2 ] || die "$1 needs a value"; shift 2 ;;  # loaded by hw_start
        -h|--help) usage; exit 0 ;;
        *) die "unknown option: $1" ;;
    esac
done
require_uint "--hold-s" "$SUSPEND_HOLD_S"
require_uint "--timeout-s" "$SUSPEND_TIMEOUT_S"
[ "$SUSPEND_HOLD_S" -ge 3 ] || die "--hold-s must be at least 3"

if [ -z "$SUSPEND_CYCLES" ]; then
    SUSPEND_CYCLES="s2idle:timer"
    [ "$INTERACTIVE" = "1" ] && SUSPEND_CYCLES="$SUSPEND_CYCLES,s2idle:touch"
    [ "$SUSPEND_DEEP" = "1" ] && SUSPEND_CYCLES="$SUSPEND_CYCLES,deep:timer"
    [ "$SUSPEND_DEEP" = "1" ] && [ "$INTERACTIVE" = "1" ] && SUSPEND_CYCLES="$SUSPEND_CYCLES,deep:touch"
fi
# Keep the validated tokens: later checks match ",deep:" against this list.
set -f
cycles=""
for cycle in $(printf '%s' "$SUSPEND_CYCLES" | tr ',' ' '); do
    case "$cycle" in
        s2idle:timer|s2idle:touch|s2idle:external|deep:timer|deep:touch|deep:external) ;;
        *) die "unknown cycle: $cycle (MODE s2idle or deep, WAKE timer, touch or external)" ;;
    esac
    cycles="${cycles:+$cycles,}$cycle"
done
set +f
SUSPEND_CYCLES="$cycles"

section "suspend support"
warn_if_not_root
require_python || hw_finish
states="$(cat /sys/power/state 2>/dev/null)"
mem_sleep="$(cat /sys/power/mem_sleep 2>/dev/null)"
case " $states " in
    *" mem "*) pass "kernel supports suspend to memory (state: $states)" ;;
    *) fail "kernel does not offer mem suspend (state: '${states:-missing}')" ;;
esac
for mode in s2idle deep; do
    case " $(printf '%s' "$mem_sleep" | tr -d '[]') " in
        *" $mode "*) pass "mem_sleep offers $mode ($mem_sleep)" ;;
        *) fail "mem_sleep does not offer $mode ('${mem_sleep:-missing}')" ;;
    esac
done
idle_driver="$(cat /sys/devices/system/cpu/cpuidle/current_driver 2>/dev/null)"
[ "$idle_driver" = "rv1106_idle" ] && pass "cpuidle driver: $idle_driver" \
    || fail "cpuidle driver '${idle_driver:-none}' (s2idle needs rv1106_idle)"
if [ -x /usr/bin/aico-power ]; then
    pass "aico-power installed"
    if grep -q -- '--wake-line' /usr/bin/aico-power; then
        warn "installed aico-power predates plain deep-sleep; deep cycles run the uploaded copy"
    fi
else
    fail "aico-power missing: /usr/bin/aico-power"
fi
wake_irq="$(awk '$NF == "mcu-wake" {print $1}' /proc/interrupts 2>/dev/null | tr -d ':' | head -n 1)"
if [ -n "$wake_irq" ]; then
    pass "mcu-wake key (GPIO0_A4) registered as IRQ $wake_irq"
    wake_ok=0
    for wakeup in /sys/bus/platform/devices/*gpio-keys*/power/wakeup /sys/devices/platform/*gpio-keys*/power/wakeup; do
        [ "$(cat "$wakeup" 2>/dev/null)" = "enabled" ] && wake_ok=1
    done
    [ "$wake_ok" = "1" ] && pass "gpio-keys is enabled as a wakeup source" \
        || warn "gpio-keys wakeup state not found or disabled"
else
    # The MCU pulses this line to wake deep sleep; s2idle also wakes on its UART.
    case ",$SUSPEND_CYCLES," in
        *,deep:*) fail "mcu-wake key not found in /proc/interrupts (device tree without the wake line?); deep cycles cannot run" ;;
        *) warn "mcu-wake key not found in /proc/interrupts (device tree without the wake line?); deep sleep needs it" ;;
    esac
fi
check_socket "MCU service" "$MCU_SOCKET" || hw_finish

if [ "$SUSPEND_RUN" != "1" ]; then
    skip "suspend cycles (need --suspend)"
    hw_finish
fi

FALLBACK_POWER=""
[ -f "$SCRIPT_DIR/aico-power" ] && FALLBACK_POWER="$SCRIPT_DIR/aico-power"
set -f
for cycle in $(printf '%s' "$SUSPEND_CYCLES" | tr ',' ' '); do
    mode="${cycle%%:*}"
    wake="${cycle#*:}"
    section "$mode sleep, $wake wake"
    if [ "$mode" = "deep" ] && [ -z "$wake_irq" ]; then
        skip "$mode sleep, $wake wake: no mcu-wake key, the board would not wake up"
        continue
    fi
    if [ "$wake" = "touch" ] && ! interactive_or_skip "$mode sleep woken by the touch key"; then
        continue
    fi
    hw_tool sleep-cycle --socket "$MCU_SOCKET" --mode "$mode" --wake "$wake" \
        --hold-s "$SUSPEND_HOLD_S" --timeout-s "$SUSPEND_TIMEOUT_S" --fallback-power "$FALLBACK_POWER"
    # Give the services (MCU link, Wi-Fi) a moment before the next cycle.
    sleep 3
done
set +f

hw_finish
