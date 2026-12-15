#!/bin/sh
# mcu_touch_test.sh - Capacitive touch-key test for the Aico board.
#
# Counts WAKEUP events (0x07) with source TOUCH_KEY (0x03) in the MCU service
# log. The current service logs the raw payload, older ones the source name.
#
# Designed to run ON THE BOARD, as root (journalctl of a system service):
#   scp scripts/board/mcu_touch_test.sh aico@192.168.42.1:/tmp/
#   ssh aico@192.168.42.1 'sudo sh /tmp/mcu_touch_test.sh --seconds 60'
#   # then double-tap the capacitive key (two presses within 400 ms)
set -eu

SERVICE="${MCU_SERVICE:-aico-mcu-event.service}"
SECONDS=0          # capture window; 0 = run until interrupted (Ctrl-C)
SHOW_ALL=0         # 1 = also print non-touch MCU events for context

usage() {
    cat <<'USAGE'
Usage: mcu_touch_test.sh [options]

Options:
  --seconds N   capture window in seconds; 0 runs until Ctrl-C (default: 0)
  --all         also show other MCU events (not just TOUCH_KEY)
  --service N   systemd unit of the MCU event service
                (default: aico-mcu-event.service)
  -h, --help    show this help

Run as root; reading a system service journal needs privileges.
Double-tap the capacitive key (two presses within 400 ms). Each TOUCH_KEY
event prints a highlighted [TOUCH #n] line. The summary counts events.
USAGE
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --seconds) [ "$#" -ge 2 ] || { echo "--seconds needs an argument" >&2; exit 2; }; SECONDS="$2"; shift 2 ;;
        --all)     SHOW_ALL=1; shift ;;
        --service) [ "$#" -ge 2 ] || { echo "--service needs an argument" >&2; exit 2; }; SERVICE="$2"; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *)         echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
    esac
done

case "$SECONDS" in ''|*[!0-9]*) echo "--seconds must be numeric" >&2; exit 2 ;; esac

if ! command -v journalctl >/dev/null 2>&1; then
    echo "journalctl not found; this script must run on the board" >&2
    exit 1
fi

if [ "$SECONDS" -gt 0 ]; then
    echo "Watching $SERVICE for TOUCH_KEY events for ${SECONDS}s."
else
    echo "Watching $SERVICE for TOUCH_KEY events (Ctrl-C to stop)."
fi
echo "Double-tap the capacitive key (two presses within 400 ms)."

# Stream the live log (since now) and, when a window is set, stop after it.
stream() {
    if [ "$SECONDS" -gt 0 ]; then
        timeout "$SECONDS" journalctl -u "$SERVICE" --since now -f -o cat 2>/dev/null
    else
        journalctl -u "$SERVICE" --since now -f -o cat 2>/dev/null
    fi
}

# Highlight + count TOUCH_KEY; optionally echo other events; summarize at end.
stream | awk -v show_all="$SHOW_ALL" '
    /wake_source_name=TOUCH_KEY/ || /MCU EVENT cmd=0x07 seq=[0-9]+ payload=03000000([[:space:]]|$)/ {
        touch++
        printf "\033[32m[TOUCH #%d]\033[0m %s\n", touch, $0
        fflush()
        next
    }
    /EVENT cmd/ {
        other++
        if (show_all) { printf "  (other) %s\n", $0; fflush() }
        next
    }
    END {
        printf "\n== summary ==\n"
        printf "TOUCH_KEY touches: %d\n", touch + 0
        printf "other MCU events:  %d\n", other + 0
        if ((touch + 0) == 0) {
            printf "No TOUCH_KEY events detected. Keep the maintained switch ON and press the key twice within 400 ms.\n"
        }
    }
'
