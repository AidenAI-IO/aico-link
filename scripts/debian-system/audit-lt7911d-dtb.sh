#!/usr/bin/env bash
set -euo pipefail

dtb=${1:?usage: audit-lt7911d-dtb.sh FILE.dtb}
fail() { echo "Pico Zero LT7911D DTB audit failure: $*" >&2; exit 1; }
expect() {
    local actual
    actual=$(fdtget -t "$1" "$dtb" "$2" "$3") || fail "missing $2/$3"
    [ "$actual" = "$4" ] || fail "$2/$3: expected '$4', got '$actual'"
}
phandle() { fdtget -t u "$dtb" "$1" phandle; }

case ${DEBIAN_SYSTEM_BOARD:-pico-zero-lt7911d} in
    pico-zero-lt7911d-fixed)
        bus=/i2c@ff460000
        mux=/pinctrl/i2c3/i2c3m2-xfer
        expect s /i2c@ff470000 status disabled
        ;;
    pico-zero-lt7911d)
        bus=/i2c@ff470000
        mux=/pinctrl/i2c4/i2c4m2-xfer
        ;;
    *) fail "unknown board" ;;
esac
bridge=$bus/lt7911d@2b
tx=$bridge/port/endpoint
rx=/csi2-dphy0/ports/port@0/endpoint@0
expect s / model 'Luckfox Pico Zero with LT7911D Type-C capture'
expect s /aliases mmc0 /mmc@ffa90000
expect s /mmc@ffa90000 status okay
expect u /mmc@ffa90000 bus-width 8
expect s /mmc@ff9a0000 status okay
expect u /mmc@ff9a0000 bus-width 4
expect s "$bus" status okay
expect u "$bus" clock-frequency 100000
expect u "$bus" pinctrl-0 "$(phandle "$mux")"
expect s "$bridge" compatible lontium,lt7911d
expect u "$bridge" reg 43
children=$(fdtget -l "$dtb" "$bus")
properties=$(fdtget -p "$dtb" "$bridge")
if [ "$bus" = /i2c@ff460000 ]; then
    grep -qx 'lontium,fixed-1080p60' <<<"$properties" || fail "missing fixed timing mode"
    if grep -Eq '^(gpio5-gpios|plugin-det-gpios|interrupts|interrupts-extended)$' <<<"$properties"; then
        fail "unexpected interrupt in fixed timing mode"
    fi
else
    expect u "$bridge" gpio5-gpios "$(phandle /pinctrl/gpio@ff550000) 21 0"
    if grep -qx 'lontium,fixed-1080p60' <<<"$properties"; then
        fail "fixed timing mode on GPIO5 board"
    fi
fi
if grep -Eq 'rk628|tc358743' <<<"$children" || grep -qx reset-gpios <<<"$properties"; then
    fail "conflicting bridge or reset output on CSI_IO1"
fi
expect s /csi2-dphy0 status okay
expect u "$tx" data-lanes '1 2 3 4'
expect u "$rx" data-lanes '1 2 3 4'
expect u "$tx" remote-endpoint "$(phandle "$rx")"
expect u "$rx" remote-endpoint "$(phandle "$tx")"
echo "Pico Zero LT7911D DTB audit passed ($mux, four CSI lanes)."
