#!/bin/sh
set +e

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
. "$SCRIPT_DIR/board_low_level_common.sh"

usage() {
    cat <<'USAGE'
Usage:
  sudo sh board_low_level_hid.sh [options]

Runs read-only board-local USB HID gadget checks; it never emits keyboard or
pointer reports.

Options:
  -h, --help             Show this help

This script does not use Agent, Config Web, SSH, or HTTP APIs and must run on the board.
USAGE
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        -h|--help)
            usage
            exit 0
            ;;
        *)
            die "unknown option: $1"
            ;;
    esac
done

section "hid"
check_exists "keyboard HID" /dev/hidg0
check_exists "pointer HID" /dev/hidg1
check_exists "consumer/control HID" /dev/hidg2

if [ -r /sys/kernel/config/usb_gadget/aico_hid/UDC ]; then
    UDC="$(cat /sys/kernel/config/usb_gadget/aico_hid/UDC 2>/dev/null)"
    if [ -n "$UDC" ]; then
        pass "USB gadget bound to UDC: $UDC"
    else
        fail "USB gadget exists but UDC is empty"
    fi
else
    warn "USB gadget UDC state not readable"
fi

if command -v ip >/dev/null 2>&1; then
    ip addr show usb0 2>/dev/null | indent
    if ip -4 addr show dev usb0 2>/dev/null | grep -q '192\.168\.42\.1'; then
        pass "usb0 has 192.168.42.1"
    else
        warn "usb0 does not show 192.168.42.1"
    fi
fi

print_summary
exit $?
