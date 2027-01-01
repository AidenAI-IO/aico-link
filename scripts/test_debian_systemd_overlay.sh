#!/usr/bin/env bash
set -euo pipefail

readonly REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly OVERLAY=${REPO_ROOT}/overlay-debian
readonly UNIT_DIR=${OVERLAY}/etc/systemd/system
readonly TMPFILES=${OVERLAY}/etc/tmpfiles.d/aico.conf
readonly TEST_ROOT=$(mktemp -d)
trap 'rm -rf "${TEST_ROOT}"' EXIT

fail() {
    echo "Debian systemd overlay test failure: $*" >&2
    exit 1
}

[ -d "${UNIT_DIR}" ] || fail "overlay-debian systemd unit directory is missing"

# Run the real preparation commands against a disposable filesystem and check
# that crash cleanup removes only old upload temporaries at the shared root.
python3 - "${UNIT_DIR}/aico-share-prepare.service" "${TEST_ROOT}" <<'PY'
from pathlib import Path
import os
import shlex
import subprocess
import sys
import time

root = Path(sys.argv[2])
share = root / "userdata-share"
share.mkdir()
old = time.time() - 7200
for name in [".upload-stale", ".upload-published", ".upload-recent", "report.csv", ".other"]:
    file = share / name
    file.write_text("keep these bytes")
    if name != ".upload-recent":
        os.utime(file, (old, old))
os.link(share / ".upload-published", share / "published.csv")
(share / ".upload-directory").mkdir()
nested = share / ".upload-directory" / ".upload-nested"
nested.write_text("nested")
os.utime(nested, (old, old))
outside = root / "outside"
outside.write_text("outside")
os.utime(outside, (old, old))
(share / ".upload-link").symlink_to(outside)
os.utime(share / ".upload-link", (old, old), follow_symlinks=False)
os.mkfifo(share / ".upload-fifo")
os.utime(share / ".upload-fifo", (old, old))

paths = {"/userdata/share": str(share), "/share": str(root / "mount-point")}
for line in Path(sys.argv[1]).read_text().splitlines():
    if line.startswith("ExecStart="):
        command = [paths.get(arg, arg) for arg in shlex.split(line.split("=", 1)[1])]
        subprocess.run(command, check=True, timeout=10)
assert not (share / ".upload-stale").exists()
assert not (share / ".upload-published").exists()
for name in [".upload-recent", "report.csv", ".other", "published.csv"]:
    assert (share / name).read_text() == "keep these bytes", name
assert nested.read_text() == "nested"
assert (share / ".upload-link").is_symlink()
assert outside.read_text() == "outside"
assert (share / ".upload-fifo").is_fifo()
PY

# The stable unit must have exactly one UART owner, and final power removal
# must use the post-unmount hook rather than a normal service ExecStop.
grep -Fqx 'ExecStart=/usr/lib/aico/mcu_service --port /dev/ttyS5' "${UNIT_DIR}/aico-mcu-event.service"
grep -Fqx 'Group=aico' "${UNIT_DIR}/aico-mcu-event.service"
grep -Fqx 'RuntimeDirectoryMode=0750' "${UNIT_DIR}/aico-mcu-event.service"
test ! -e "${OVERLAY}/usr/lib/aico/aico-mcu-event" || fail "retired MCU logger remains installed"
shutdown_hook=${OVERLAY}/usr/lib/systemd/system-shutdown/aico-mcu-shutdown
test -x "${shutdown_hook}" || fail "MCU shutdown hook is not executable"
sh -n "${shutdown_hook}"
grep -Fqx 'exec /usr/lib/aico/mcu_service shutdown-hook "$1"' "${shutdown_hook}"
python3 - "${REPO_ROOT}" <<'PY'
from pathlib import Path
import sys
sys.path.insert(0, str(Path(sys.argv[1]) / "scripts/debian-package"))
import system_config
files = system_config.inventory()
assert "usr/lib/systemd/system-shutdown/aico-mcu-shutdown" in files
assert "usr/lib/aico/aico-mcu-event" not in files
PY

grep -qx 'JobRunningTimeoutSec=5s' \
    "${UNIT_DIR}/dev-rtc0.device.d/20-aico-optional.conf"
grep -qx 'JobRunningTimeoutSec=30s' \
    "${UNIT_DIR}/sys-subsystem-net-devices-wlan0.device.d/20-aico-optional.conf"
grep -qx 'RuntimeDirectory=sshd' \
    "${UNIT_DIR}/aico-ssh-identity.service"
grep -qx 'RuntimeDirectoryMode=0755' \
    "${UNIT_DIR}/aico-ssh-identity.service"
grep -qx 'TimeoutStartSec=180s' \
    "${UNIT_DIR}/aico-ssh-identity.service"
grep -qx 'for type in ed25519 ecdsa rsa; do' \
    "${OVERLAY}/usr/lib/aico/aico-ssh-identity"
grep -q 'runtime_dir=/run/sshd' \
    "${OVERLAY}/usr/lib/aico/aico-ssh-identity"
grep -q 'mkdir -p .*"${runtime_dir}"' \
    "${OVERLAY}/usr/lib/aico/aico-ssh-identity"
grep -q 'chmod 0755 "${runtime_dir}"' \
    "${OVERLAY}/usr/lib/aico/aico-ssh-identity"
grep -qx 'ConditionPathExists=/dev/rtc0' \
    "${UNIT_DIR}/aico-rtc.service"
if grep -Eq '^(Wants|Requires|After)=.*dev-rtc0\.device' \
    "${UNIT_DIR}/aico-rtc.service"; then
    fail "optional RTC service still waits for dev-rtc0.device"
fi

while IFS= read -r script; do
    [ "${script##*/}" = aico-log.sh ] || [ -x "${script}" ] || fail "helper is not executable: ${script#${REPO_ROOT}/}"
    IFS= read -r shebang <"${script}"
    case "${shebang}" in
        *python3*) python3 -c 'import pathlib, sys; p = pathlib.Path(sys.argv[1]); compile(p.read_bytes(), str(p), "exec")' "${script}" ;;
        *) sh -n "${script}" ;;
    esac
done < <(find "${OVERLAY}/usr/lib/aico" -maxdepth 1 -type f | LC_ALL=C sort)

# Debian units that consume the sanitized environment. This list replaces the
# retired Buildroot init-script map now that overlay/etc/init.d is gone.
environment_consumers='
aico-ble.service
aico-wifi-proxy.service
aico-frame.service
aico-adb-host.service
aico-agent.service
aico-audio.service
aico-ota-health.service
aico-hybrid-update.service
aico-config-web.service
aico-ttyd.service
'
environment_file=/run/aico/system.env
for unit in ${environment_consumers}; do
    unit_path=${UNIT_DIR}/${unit}
    [ -f "${unit_path}" ] || fail "environment consumer unit is missing: ${unit}"
    grep -q 'aico-environment.service' "${unit_path}" \
        || fail "${unit} does not depend on aico-environment.service"
    grep -qx "EnvironmentFile=${environment_file}" "${unit_path}" \
        || fail "${unit} does not consume ${environment_file}"
done

if rg -n 'aico-env-run|/etc/init\.d/' "${UNIT_DIR}"; then
    fail "Debian units must not use the Buildroot environment wrapper or SysV scripts"
fi
if rg -n '\b(ifconfig|dhcpcd|dhclient|udhcpc|killall)\b' \
    "${OVERLAY}/usr" "${UNIT_DIR}"; then
    fail "Debian runtime helpers contain a retired network control command"
fi
if rg -n '(^|[[:space:]])\.[[:space:]]+/userdata|source[[:space:]]+/userdata' \
    "${OVERLAY}/usr" "${UNIT_DIR}"; then
    fail "Debian runtime directly sources untrusted userdata"
fi
grep -q '/run/aico/system.env' "${OVERLAY}/etc/profile.d/aico-env.sh"
grep -q '/run/wifi_proxy/proxy-env' "${OVERLAY}/etc/profile.d/aico-env.sh"
sh -n "${OVERLAY}/etc/profile.d/aico-env.sh"

managed_env_run=${OVERLAY}/usr/lib/aico/aico-managed-env-run
proxy_environment=${TEST_ROOT}/proxy-env
printf '%s\n' \
    'HTTP_PROXY="socks5h://127.0.0.1:18080"' \
    'HTTPS_PROXY="socks5h://127.0.0.1:18080"' \
    'ALL_PROXY="socks5h://127.0.0.1:18080"' \
    'NO_PROXY="localhost,127.0.0.1,::1"' \
    >"${proxy_environment}"
managed_output=$(env -i AICO_WIFI_PROXY_ENVIRONMENT="${proxy_environment}" \
    HTTP_PROXY=http://upstream.example:8080 "${managed_env_run}" /usr/bin/env)
printf '%s\n' "${managed_output}" \
    | grep -qx 'HTTP_PROXY=socks5h://127.0.0.1:18080'
for proxy_key in http_proxy https_proxy all_proxy; do
    printf '%s\n' "${managed_output}" | grep -qx "${proxy_key}=socks5h://127.0.0.1:18080"
done
printf '%s\n' "${managed_output}" | grep -qx 'no_proxy=localhost,127.0.0.1,::1'
login_output=$(env -i PATH="$PATH" \
    AICO_SYSTEM_ENVIRONMENT="${TEST_ROOT}/missing-system-env" \
    AICO_WIFI_PROXY_ENVIRONMENT="${proxy_environment}" \
    http_proxy=http://stale.example:8080 \
    sh -c '. "$1"; /usr/bin/env' sh "${OVERLAY}/etc/profile.d/aico-env.sh")
for proxy_key in HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
    printf '%s\n' "${login_output}" | grep -qx "${proxy_key}=socks5h://127.0.0.1:18080"
done
for proxy_key in NO_PROXY no_proxy; do
    printf '%s\n' "${login_output}" | grep -qx "${proxy_key}=localhost,127.0.0.1,::1"
done
login_disabled_output=$(env -i PATH="$PATH" AICO_WIFI_PROXY_ENABLED=0 \
    AICO_SYSTEM_ENVIRONMENT="${TEST_ROOT}/missing-system-env" \
    AICO_WIFI_PROXY_ENVIRONMENT="${proxy_environment}" \
    http_proxy=http://explicit.example:8080 \
    sh -c '. "$1"; /usr/bin/env' sh "${OVERLAY}/etc/profile.d/aico-env.sh")
printf '%s\n' "${login_disabled_output}" | grep -qx 'http_proxy=http://explicit.example:8080'
if printf '%s\n' "${login_disabled_output}" | grep -q '^HTTP_PROXY='; then
    fail "disabled login proxy must preserve the explicit environment"
fi
if command -v visudo >/dev/null 2>&1; then
    visudo -cf "${OVERLAY}/etc/sudoers.d/20-aico-proxy"
fi
bypass_output=$(env -i AICO_WIFI_PROXY_ENABLED=0 \
    AICO_WIFI_PROXY_ENVIRONMENT="${proxy_environment}" \
    HTTP_PROXY=http://upstream.example:8080 "${managed_env_run}" /usr/bin/env)
printf '%s\n' "${bypass_output}" \
    | grep -qx 'HTTP_PROXY=http://upstream.example:8080'

test ! -e "${UNIT_DIR}/oem.mount"
grep -qx 'What=/dev/mmcblk0p9' "${UNIT_DIR}/userdata.mount"
grep -qx 'What=/dev/mmcblk0p10' "${UNIT_DIR}/userdata-ota.mount"
for unit in userdata.mount userdata-ota.mount; do
    grep -q '^Requires=.*aico-rootfs-grow.service' "${UNIT_DIR}/${unit}" \
        || fail "${unit} can mount after failed filesystem preparation"
done
grep -q 'aico.slot_suffix' "${OVERLAY}/usr/lib/aico/aico-slot-resolve"
grep -q 'Root slot.*disagrees' "${OVERLAY}/usr/lib/aico/aico-slot-resolve"
grep -q 'rootfs${AICO_SLOT_SUFFIX}' "${OVERLAY}/usr/lib/aico/aico-rootfs-grow"
grep -q '^mount -o remount,rw /$' "${OVERLAY}/usr/lib/aico/aico-rootfs-grow"
grep -q 'if \[ ! -e "${marker}" \]; then' \
    "${OVERLAY}/usr/lib/aico/aico-rootfs-grow"
if grep -q '^ConditionPathExists=!/var/lib/aico/rootfs-grown$' \
    "${UNIT_DIR}/aico-rootfs-grow.service"; then
    fail "rootfs-grow must remount the root filesystem on every boot"
fi
grep -q 'systemd-timesyncd.service' \
    "${UNIT_DIR}/aico-rootfs-grow.service"
grep -qx 'RemainAfterExit=yes' "${UNIT_DIR}/aico-rootfs-grow.service"
grep -qx 'RefuseManualStop=yes' "${UNIT_DIR}/aico-rootfs-grow.service" \
    || fail "manual growth-service restarts can stop live data mounts"
grep -q 'mkdir -p /userdata/agent/log' \
    "${OVERLAY}/usr/lib/aico/aico-userdata-migrate"

grep -qx 'DHCP=yes' "${OVERLAY}/etc/systemd/network/20-wlan0.network"
grep -qx 'IgnoreCarrierLoss=5min' "${OVERLAY}/etc/systemd/network/20-wlan0.network" \
    || fail "wlan0 must allow five minutes of carrier loss for roaming and deep sleep"
grep -qx 'Address=192.168.42.1/24' "${OVERLAY}/etc/systemd/network/30-usb0.network"
grep -qx 'ConfigureWithoutCarrier=yes' "${OVERLAY}/etc/systemd/network/30-usb0.network"
grep -qx 'RequiredForOnline=no' "${OVERLAY}/etc/systemd/network/30-usb0.network"
if rg -n 'networkctl reconfigure (usb0|"?\$\{?interface\}?")' \
    "${OVERLAY}/usr/lib/aico/aico-usb-gadget" \
    "${OVERLAY}/usr/lib/aico/aico-usb-ecm-watchdog" \
    "${OVERLAY}/usr/lib/aico/aico-wait-interface-ip" \
    "${OVERLAY}/usr/lib/aico/aico-dynamic-keyboard"; then
    fail "USB helpers must not ask networkd to replace an address they just configured"
fi
grep -q '/userdata/debian/wifi/wpa_supplicant-wlan0.conf' \
    "${UNIT_DIR}/wpa_supplicant@wlan0.service.d/20-aico.conf"
grep -Fqx 'EnvironmentFile=-/run/aico/wpa_supplicant-config.env' \
    "${UNIT_DIR}/wpa_supplicant@wlan0.service.d/20-aico.conf"
grep -Fqx 'Environment=AICO_WPA_SUPPLICANT_CONFIG=/userdata/debian/wifi/wpa_supplicant-wlan0.conf' \
    "${UNIT_DIR}/wpa_supplicant@wlan0.service.d/20-aico.conf"
# Run the unit's policy preparation with both an empty and a populated
# primary file. A late -I setting must never replace the user's own value.
python3 - "${OVERLAY}" "${TEST_ROOT}" <<'PY'
from pathlib import Path
import shlex
import subprocess
import sys

overlay, root = map(Path, sys.argv[1:])
unit = overlay / "etc/systemd/system/wpa_supplicant@wlan0.service.d/20-aico.conf"
primary = root / "selected.conf"
for line in unit.read_text().splitlines():
    if line.startswith("ExecStartPre=") and "wifi-roaming" in line:
        prepare = shlex.split(line.split("=", 1)[1])
    if line.startswith("ExecStart=/"):
        start = shlex.split(line.split("=", 1)[1])
assert prepare[1] == start[start.index("-c") + 1] == "${AICO_WPA_SUPPLICANT_CONFIG}"
assert prepare[3] == start[start.index("-I") + 1]
runtime = root / Path(prepare[3]).name
command = [overlay / prepare[0].lstrip("/"), primary, overlay / prepare[2].lstrip("/"), runtime]

def render(config):
    primary.write_text(config)
    subprocess.run(command, check=True)
    assert primary.read_text() == config
    return [line for line in runtime.read_text().splitlines() if line and not line.startswith("#")]

defaults = render("")
# Keep disconnected scans on the normal retry path, including on first boot.
assert not any(line.startswith("autoscan=") for line in defaults)
profile = 'network={\n    ssid="private"\n    bgscan=""\n    scan_freq=2412\n}\n'
assert render("update_config=0\n" + profile) == defaults

# Use a site policy to exercise precedence independently of the image defaults.
command[2] = root / "indented.conf"
background = '\tbgscan="simple:15:-65:600"'
freshness = "  ignore_old_scan_res=1"
command[2].write_text(f"    autoscan=periodic:30\n{background}\n{freshness}\nbss_expiration_scan_count=3\n")
writable = "update_config=1 # Config Web\n" + profile
assert render(writable) == [background, freshness]
assert render(writable + 'bgscan=""\n') == [freshness]
assert render(writable + "passive_scan=0\nscan_cur_freq=0\n") == [background, freshness]
for restriction in ("freq_list=2412", "passive_scan=1", "scan_cur_freq=1"):
    assert render(writable + "  " + restriction + "\n") == [freshness]
readonly = "autoscan=periodic:8\nbss_expiration_scan_count=2\n" + profile
assert render(readonly) == [background, freshness, "update_config=0"]
for value in (0, 1):
    override = f"  ignore_old_scan_res={value} # explicit\n"
    assert render(writable + override) == [background]
    assert render(readonly + override) == [background, "update_config=0"]
    assert not render(readonly + override + 'bgscan="simple:20:-70:600"\n')
PY
grep -q -- '/usr/lib/aico/agent config-web' \
    "${UNIT_DIR}/aico-config-web.service"
grep -q -- '--wifi-config-environment=/run/aico/wpa_supplicant-config.env' \
    "${UNIT_DIR}/aico-config-web.service"
# Use disposable configfs stand-ins and check the actual host_addr writes.
sed -n '/^host_mac() {/,/^}/p; /^configure_host_macs() {/,/^}/p' \
    "${OVERLAY}/usr/lib/aico/aico-usb-gadget" > "${TEST_ROOT}/host-macs.sh"
(
    . "${TEST_ROOT}/host-macs.sh"
    GADGET_DIR="${TEST_ROOT}/gadget"
    ecm="$GADGET_DIR/functions/ecm.usb0"
    rndis="$GADGET_DIR/functions/rndis.usb0"
    mkdir -p "$ecm" "$rndis"
    bridged=true
    check_host_macs() {
        rm -f "$ecm/host_addr" "$rndis/host_addr"
        configure_host_macs || fail "Could not configure USB host addresses"
        [ "$(cat "$ecm/host_addr")" = "$1" ] || fail "Unexpected ECM address for $3"
        [ "$(cat "$rndis/host_addr")" = "$2" ] || fail "Unexpected RNDIS address for $3"
    }
    default_ecm=02:aa:bb:cc:dd:01
    default_rndis=02:aa:bb:cc:dd:03
    unset AICO_ECM_HOST_MAC AICO_RNDIS_HOST_MAC
    check_host_macs "$default_ecm" "$default_rndis" unset
    for invalid in '' malformed 00:00:5e:00:53:zz 00:00:00:00:00:00 01:00:5e:00:53:01 02:00:5e:00:53:01; do
        AICO_ECM_HOST_MAC=$invalid
        AICO_RNDIS_HOST_MAC=$invalid
        check_host_macs "$default_ecm" "$default_rndis" "${invalid:-empty}"
    done
    AICO_ECM_HOST_MAC=00:00:5e:00:53:ab
    AICO_RNDIS_HOST_MAC=00:00:5E:00:53:CD
    check_host_macs 00:00:5e:00:53:ab 00:00:5e:00:53:cd distinct
    AICO_RNDIS_HOST_MAC=00:00:5E:00:53:AB
    check_host_macs 00:00:5e:00:53:ab "$default_rndis" duplicate
    bridged=false
    rm -f "$ecm/host_addr" "$rndis/host_addr"
    rmdir "$rndis"
    configure_host_macs || fail "ECM-only setup must not require RNDIS"
    [ "$(cat "$ecm/host_addr")" = "$AICO_ECM_HOST_MAC" ] || fail "Missing standalone ECM address"
)
# The gadget must pick the same pointer mode as the Agent: device_type from
# [basic_settings.device] (a trailing comment allowed), iOS when absent, and
# no stray pointer_mode line.
sed -n '/^read_pointer_mode() {/,/^}/p' "${OVERLAY}/usr/lib/aico/aico-usb-gadget" \
    > "${TEST_ROOT}/read_pointer_mode.sh"
gadget_pointer_mode() {
    printf '%b' "$1" > "${TEST_ROOT}/pointer-mode.toml"
    (
        AGENT_TOML="${TEST_ROOT}/pointer-mode.toml"
        . "${TEST_ROOT}/read_pointer_mode.sh"
        read_pointer_mode
        printf '%s' "${POINTER_MODE}"
    )
}
[ "$(gadget_pointer_mode '[basic_settings.device] # desktop\ndevice_type = "macOS"\n')" = absolute ] \
    || fail "Debian USB gadget must read device_type from the grouped config path"
[ "$(gadget_pointer_mode '[basic_settings.device]\ndevice_type = "Android"\n')" = touchscreen ] \
    || fail "Debian USB gadget must map Android to the touchscreen"
[ "$(gadget_pointer_mode '[hid]\npointer_mode = "absolute"\n')" = touchpad ] \
    || fail "Debian USB gadget must default to the iOS touchpad and ignore pointer_mode"
for desktop in Windows Linux; do
    [ "$(gadget_pointer_mode "[basic_settings.device]\ndevice_type = \"$desktop\"\n")" = absolute ] \
        || fail "$desktop must use the desktop pointer"
done
[ "$(gadget_pointer_mode '[basic_settings.device]\ndevice_type = "iOS"\n')" = touchpad ] \
    || fail "iOS must use the touchpad"
grep -Fq "Unsupported top-level [device] table" \
    "${OVERLAY}/usr/lib/aico/aico-usb-gadget" \
    || fail "Debian USB gadget must reject the retired top-level device table"
grep -Eq '^[[:space:]]*reject_legacy_device_config \|\| return 1$' \
    "${OVERLAY}/usr/lib/aico/aico-usb-gadget" \
    || fail "Debian USB gadget must reject invalid config before setup"
legacy_agent_config=${TEST_ROOT}/legacy-agent.toml
printf '[device]\ndevice_type = "Android"\n' >"${legacy_agent_config}"
set +e
legacy_gadget_output=$(AGENT_TOML="${legacy_agent_config}" \
    "${OVERLAY}/usr/lib/aico/aico-usb-gadget" start 2>&1)
legacy_gadget_status=$?
set -e
[ "${legacy_gadget_status}" -ne 0 ] \
    || fail "Debian USB gadget accepted the retired top-level device table"
printf '%s\n' "${legacy_gadget_output}" \
    | grep -Fq "Unsupported top-level [device] table" \
    || fail "Debian USB gadget did not report the retired device table"
if printf '%s\n' "${legacy_gadget_output}" | grep -Fq "Setting up Aico Link USB composite gadget"; then
    fail "Debian USB gadget began setup before rejecting invalid config"
fi
if grep -Eq '^Requires=.*aico-wifi-proxy\.service' \
    "${UNIT_DIR}/aico-config-web.service"; then
    fail "Config Web must remain available when the Wi-Fi proxy fails"
fi
grep -Eq '^Wants=.*aico-wifi-proxy\.service' \
    "${UNIT_DIR}/aico-config-web.service"
if grep -Eq '(^Wants=|^After=).*aico-agent\.service' \
    "${UNIT_DIR}/aico-config-web.service"; then
    fail "Config Web must not wait for the Agent to start"
fi
if grep -Eq '^Requires=.*aico-agent\.service' \
    "${UNIT_DIR}/aico-config-web.service"; then
    fail "Config Web must not require the Agent"
fi
if grep -Eq '(^Wants=|^After=).*aico-agent\.service' \
    "${UNIT_DIR}/aico-ota-health-marker.service"; then
    fail "OTA health marker must not wait for the Agent to start"
fi
if grep -Eq '^Requires=.*aico-agent\.service' \
    "${UNIT_DIR}/aico-ota-health-marker.service"; then
    fail "OTA health marker must not require the Agent"
fi
while IFS= read -r log_path; do
    log_directory=${log_path%/*}
    grep -Fqx "d ${log_directory} 0755 root root -" "${TMPFILES}" \
        || fail "tmpfiles does not create ${log_directory}"
done < <(sed -n 's|^StandardOutput=append:\(/var/log/[^[:space:]]*\)$|\1|p' \
    "${UNIT_DIR}"/*.service | LC_ALL=C sort -u)
grep -q -- '--wifi-interface=wlan0' \
    "${UNIT_DIR}/aico-config-web.service"
grep -q -- '--wifi-backend=systemd-networkd' \
    "${UNIT_DIR}/aico-config-web.service"
if grep -q -- '--wifi-iface' "${UNIT_DIR}/aico-config-web.service"; then
    fail "Config Web still uses the retired --wifi-iface flag"
fi
grep -qx 'ConditionPathExists=/usr/lib/aico/agent' \
    "${UNIT_DIR}/aico-config-web.service"
grep -q '/usr/lib/aico/agent wifi-proxy' \
    "${UNIT_DIR}/aico-wifi-proxy.service"
grep -q 'aico-wifi-proxy.service' "${UNIT_DIR}/aico-agent.service"
grep -q 'aico-wifi-proxy-agent-restart.path' "${UNIT_DIR}/aico.target"
proxy_watch_path=${UNIT_DIR}/aico-wifi-proxy-agent-restart.path
for directive in DefaultDependencies=no After=aico-wifi-proxy.service Before=shutdown.target Conflicts=shutdown.target; do
    grep -Fqx "${directive}" "${proxy_watch_path}" \
        || fail "Wi-Fi proxy path unit is missing safe ordering: ${directive}"
done
grep -Eq '^After=.*aico-wifi-proxy\.service' \
    "${UNIT_DIR}/aico-wifi-proxy-agent-restart.service" \
    || fail "Wi-Fi proxy restart service must wait for the proxy"
grep -q 'AICO_WIFI_PROXY_INIT_SCRIPT=/usr/lib/aico/aico-wifi-proxy-control' \
    "${UNIT_DIR}/aico-config-web.service"
grep -q 'aico-managed-env-run /usr/lib/aico/agent' \
    "${UNIT_DIR}/aico-agent.service"
grep -q 'AICO_USB_COMPOSITE_REFRESH_COMMAND=/usr/lib/aico/aico-usb-ecm-watchdog' \
    "${UNIT_DIR}/aico-agent.service"
grep -q 'watchdog=running pid=\$pid supervisor=systemd' \
    "${OVERLAY}/usr/lib/aico/aico-agent-control"
grep -q 'systemctl show aico-agent.service -p MainPID --value' \
    "${OVERLAY}/usr/lib/aico/aico-agent-control"
grep -q 'aico-boot-timeline-init.service' "${UNIT_DIR}/aico-agent.service"
grep -q 'aico-userdata-migrate.service' "${UNIT_DIR}/aico-frame.service"
grep -qx 'StartLimitIntervalSec=0' "${UNIT_DIR}/aico-frame.service"
grep -qx 'Restart=on-failure' "${UNIT_DIR}/aico-frame.service"
grep -qx 'RestartSec=2s' "${UNIT_DIR}/aico-frame.service"
grep -qx 'OnFailure=aico-service-incident@%p.service' "${UNIT_DIR}/aico-agent.service"
grep -qx 'OnFailure=aico-service-incident@%p.service' "${UNIT_DIR}/aico-frame.service"
grep -qx 'OnFailure=aico-service-incident@%p.service' "${UNIT_DIR}/aico-audio.service"
grep -qx 'OnFailure=aico-service-incident@%p.service' "${UNIT_DIR}/aico-ble.service"
grep -qx 'OnFailure=aico-service-incident@%p.service' "${UNIT_DIR}/aico-config-web.service"
grep -qx 'OnFailure=aico-service-incident@%p.service' "${UNIT_DIR}/aico-mcu-event.service"
grep -qx 'OnFailure=aico-service-incident@%p.service' "${UNIT_DIR}/aico-wifi-proxy.service"
grep -qx 'OnFailure=aico-service-incident@%p.service' "${UNIT_DIR}/aico-ttyd.service"
grep -qx 'ExecStart=/usr/lib/aico/aico-service-incident %i' \
    "${UNIT_DIR}/aico-service-incident@.service"
[ -x "${OVERLAY}/usr/lib/aico/aico-service-incident" ] || fail "aico-service-incident missing"
grep -qx 'Group=aico' "${UNIT_DIR}/aico-frame.service"
grep -qx 'SupplementaryGroups=audio video' "${UNIT_DIR}/aico-frame.service"
grep -qx 'Group=aico' "${UNIT_DIR}/aico-audio.service"
grep -qx 'SupplementaryGroups=audio video' "${UNIT_DIR}/aico-audio.service"
grep -Fqx 'Requires=aico-environment.service aico-media-modules.service aico-audio-mixer.service' \
    "${UNIT_DIR}/aico-audio.service"
grep -Fqx 'After=aico-environment.service aico-media-modules.service aico-audio-mixer.service sound.target' \
    "${UNIT_DIR}/aico-audio.service"
grep -Fqx 'Requires=aico-media-modules.service' \
    "${UNIT_DIR}/aico-audio-mixer.service"
grep -Fqx 'After=aico-media-modules.service sound.target' \
    "${UNIT_DIR}/aico-audio-mixer.service"
grep -Fqx 'Before=aico-audio.service' \
    "${UNIT_DIR}/aico-audio-mixer.service"
grep -Fqx 'PartOf=aico-audio.service' \
    "${UNIT_DIR}/aico-audio-mixer.service"
grep -Fqx 'ExecStart=/usr/lib/aico/aico-audio-mixer' \
    "${UNIT_DIR}/aico-audio-mixer.service"
bash "${REPO_ROOT}/scripts/test_debian_audio_mixer.sh"
grep -qx 'ExecStart=/usr/lib/aico/aico-boot-timeline init-systemd' \
    "${UNIT_DIR}/aico-boot-timeline-init.service"
grep -qx 'ExecStart=/usr/lib/aico/aico-boot-timeline finalize-systemd' \
    "${UNIT_DIR}/aico-boot-timeline.service"
grep -q 'networkctl reconfigure' "${OVERLAY}/usr/lib/aico/aico-wlan-guard"
if grep -qE 'dhcpcd|dhclient' "${OVERLAY}/usr/lib/aico/aico-wlan-guard"; then
    fail "Wi-Fi guard takes DHCP ownership from networkd"
fi
grep -Fqx 'insert_if_present aic8800_fdrv.ko he_on="${he_on}" custregd=1 lp_on="${lp_on}"' \
    "${OVERLAY}/usr/lib/aico/aico-wifi-driver"
grep -Fqx 'he_on=${AICO_WIFI_HE:-1}' "${OVERLAY}/usr/lib/aico/aico-wifi-driver"
grep -Fq 'stage=begin he_on=${he_on}' "${OVERLAY}/usr/lib/aico/aico-wifi-driver"
grep -Fq 'result=failed reason=wlan0-missing' "${OVERLAY}/usr/lib/aico/aico-wifi-driver"
grep -Fq 'mark "begin he_on=${he_on}"' "${OVERLAY}/usr/lib/aico/aico-wifi-driver"
grep -Fq 'invalid-he_on' "${OVERLAY}/usr/lib/aico/aico-wifi-driver"
grep -Fq 'StandardOutput=append:/var/log/wifi_driver/wifi_driver.log' \
    "${UNIT_DIR}/aico-wifi-driver.service"
grep -Fq 'StandardError=append:/var/log/wifi_driver/wifi_driver.log' \
    "${UNIT_DIR}/aico-wifi-driver.service"
grep -Fqx 'ExecStartPre=/usr/lib/aico/aico-wifi-log-retention' \
    "${UNIT_DIR}/aico-wifi-driver.service"
grep -Fqx 'ExecStartPre=/usr/lib/aico/aico-wifi-log-retention' \
    "${UNIT_DIR}/wpa_supplicant@wlan0.service.d/20-aico.conf"
grep -Fq 'StandardOutput=append:/var/log/wpa_supplicant/wlan0.log' \
    "${UNIT_DIR}/wpa_supplicant@wlan0.service.d/20-aico.conf"
grep -Fq 'StandardError=append:/var/log/wpa_supplicant/wlan0.log' \
    "${UNIT_DIR}/wpa_supplicant@wlan0.service.d/20-aico.conf"
for log_directory in /var/log/wifi_driver /var/log/wpa_supplicant /var/log/wlan_guard; do
    grep -Fqx "d ${log_directory} 0755 root root -" "${TMPFILES}" \
        || fail "tmpfiles does not create ${log_directory}"
done
grep -Fq 'link-not-ready wpa_state=' \
    "${OVERLAY}/usr/lib/aico/aico-wlan-guard"
grep -Fq 'recovery-end attempt=' \
    "${OVERLAY}/usr/lib/aico/aico-wlan-guard"
grep -Fq 'mark "gateway-failure count=${failures}"' \
    "${OVERLAY}/usr/lib/aico/aico-wlan-guard"
grep -Fq 'cat "${log_file}.tmp.$$" >"${log_file}"' \
    "${OVERLAY}/usr/lib/aico/aico-wlan-guard"
# Exercise the same direct execution used by ExecStartPre without touching logs.
AICO_WIFI_LOG_MAX_LINES=invalid \
    "${OVERLAY}/usr/lib/aico/aico-wifi-log-retention"
grep -Fq '/usr/lib/aico/aico-wifi-log-retention 2>/dev/null || true' \
    "${OVERLAY}/usr/lib/aico/aico-wlan-guard"
grep -Fq 'log_file=${WLAN_GUARD_LOG_FILE:-/var/log/wlan_guard/wlan_guard.log}' \
    "${OVERLAY}/usr/lib/aico/aico-wlan-guard"
grep -Fq 'StandardOutput=append:/var/log/wlan_guard/wlan_guard.log' \
    "${UNIT_DIR}/aico-wlan-guard.service"
grep -Fq 'StandardError=append:/var/log/wlan_guard/wlan_guard.log' \
    "${UNIT_DIR}/aico-wlan-guard.service"
grep -Fqx 'AICO_WIFI_HE=1' "${OVERLAY}/etc/aico_boot.conf"
grep -Fqx 'ENABLE_WIFIDRV=1' "${OVERLAY}/etc/aico_boot.conf"
grep -Fqx 'ENABLE_WLAN_GUARD=0' "${OVERLAY}/etc/aico_boot.conf"
grep -Fqx 'ENABLE_BLUETOOTH_HCI=1' "${OVERLAY}/etc/aico_boot.conf"
grep -Fqx 'ENABLE_BLE_SERVICE=1' "${OVERLAY}/etc/aico_boot.conf"
grep -Fqx 'ExecStartPre=/usr/lib/aico/aico-bluetooth-clear-adv' \
    "${UNIT_DIR}/aico-ble.service" \
    || fail "BLE service does not clear stale controller advertising sets"
[ -x "${OVERLAY}/usr/lib/aico/aico-bluetooth-clear-adv" ] \
    || fail "Bluetooth advertising cleanup helper is not executable"
grep -Fqx 'After=aico-wifi-driver.service dev-ttyS0.device' \
    "${UNIT_DIR}/aico-bluetooth-attach.service" \
    || fail "Bluetooth attach service does not wait for the Aico Link UART0 device"
grep -Fqx 'ConditionPathExists=/dev/ttyS0' \
    "${UNIT_DIR}/aico-bluetooth-attach.service" \
    || fail "Bluetooth attach service does not target the Aico Link UART0 device"
grep -Fqx 'ExecStart=/usr/bin/hciattach -n -s 1500000 /dev/ttyS0 any 1500000 flow nosleep' \
    "${UNIT_DIR}/aico-bluetooth-attach.service" \
    || fail "Bluetooth attach command does not use the Aico Link UART0 transport"
grep -Fq '[ -c /dev/ttyS0 ]' \
    "${OVERLAY}/usr/lib/aico/aico-bluetooth-prepare" \
    || fail "Bluetooth preparation does not validate the Aico Link UART0 device"
if grep -Rq '/dev/ttyS1' \
    "${UNIT_DIR}/aico-bluetooth-attach.service" \
    "${OVERLAY}/usr/lib/aico/aico-bluetooth-prepare"; then
    fail "Bluetooth runtime still targets the legacy Pico UART1 transport"
fi
grep -Fqx 'Wants=wpa_supplicant@wlan0.service' "${UNIT_DIR}/aico-wlan-guard.service"
if grep -Eq '^Requires=.*wpa_supplicant@wlan0' "${UNIT_DIR}/aico-wlan-guard.service"; then
    fail "Wi-Fi guard must survive restarting supplicant during recovery"
fi

grep -Fqx 'SUBSYSTEM=="misc", KERNEL=="rknpu", GROUP="video", MODE="0660"' \
    "${OVERLAY}/etc/udev/rules.d/70-aico-rknpu.rules"
grep -Fqx 'SUBSYSTEM=="mpi", GROUP="video", MODE="0660"' \
    "${OVERLAY}/etc/udev/rules.d/70-aico-rknpu.rules"
grep -Fqx 'SUBSYSTEM=="rk_dma_heap", KERNEL=="rk-dma-heap-cma", GROUP="video", MODE="0660", SYMLINK+="dma_heap/system"' \
    "${OVERLAY}/etc/udev/rules.d/70-aico-rknpu.rules"
grep -Fq 'set_video_access /dev/rknpu' \
    "${OVERLAY}/usr/lib/aico/aico-media-modules"
grep -Fq 'for node in /dev/mpi/*' \
    "${OVERLAY}/usr/lib/aico/aico-media-modules"
grep -Fq 'rk_heap_node=/dev/rk_dma_heap/rk-dma-heap-cma' \
    "${OVERLAY}/usr/lib/aico/aico-media-modules"
grep -Fq 'ln -s ../rk_dma_heap/rk-dma-heap-cma /dev/dma_heap/system' \
    "${OVERLAY}/usr/lib/aico/aico-media-modules"

watchdog=${OVERLAY}/usr/lib/aico/aico-usb-ecm-watchdog
watchdog_root=${TEST_ROOT}/usb-watchdog
mkdir -p "${watchdog_root}"
printf '%s\n' ffb00000.usb >"${watchdog_root}/UDC"
printf '%s\n' configured >"${watchdog_root}/state"
AICO_USB_UDC_FILE="${watchdog_root}/UDC" \
AICO_USB_UDC_STATE_FILE="${watchdog_root}/state" \
AICO_USB_NET_CLASS_PATH="${watchdog_root}/no-usb0" \
AICO_USB_LOCK_DIR="${watchdog_root}/lock" \
AICO_USB_GRACE_FILE="${watchdog_root}/grace" \
AICO_USB_REFRESH_STATE_FILE="${watchdog_root}/refresh.state" \
    "${watchdog}" refresh
grep -qx 'last_refresh_reason=manual refresh' "${watchdog_root}/refresh.state"
grep -qx 'last_refresh_result=ok' "${watchdog_root}/refresh.state"
grep -qx 'ffb00000.usb' "${watchdog_root}/UDC"

# A composite reset drops the HID session together with ECM, so an unanswered
# ARP burst alone must never be enough to tear a working session down.
grep -Fq 'command -v arping >/dev/null 2>&1 || return 2' "${watchdog}" \
    || fail "a missing arping must not be able to justify a composite reset"
grep -Fq 'carrier_up()' "${watchdog}" \
    || fail "watchdog must treat a carrier-less usb0 as idle rather than stalled"
grep -Fq 'read_rx_packets()' "${watchdog}" \
    || fail "watchdog must sample usb0 RX counters as a positive liveness signal"
if grep -Eq '^threshold=\$\{USB_ECM_FAIL_THRESHOLD:-[1-5]\}$' "${watchdog}"; then
    fail "ECM stall confirmation must span more than a few probe intervals"
fi

# Drive the real watch loop against a fake sysfs to prove the liveness guard:
# ARP goes unanswered throughout, so only the RX counter decides the outcome.
run_ecm_watchdog() {
    local root=$1 seconds=$2
    mkdir -p "${root}/bin" "${root}/net/statistics"
    printf '%s\n' ffb00000.usb >"${root}/UDC"
    printf '%s\n' configured >"${root}/state"
    printf '%s\n' 1 >"${root}/net/carrier"
    printf '%s\n' '0 aa:bb:cc:dd:ee:ff 192.168.42.99 host *' >"${root}/leases"
    printf '#!/bin/sh\nexit 1\n' >"${root}/bin/arping"
    # The host logger may be unable to reach /dev/log in a container. Logging
    # is not under test here, so keep that environmental failure out of the
    # watchdog liveness fixture.
    printf '#!/bin/sh\nexit 0\n' >"${root}/bin/logger"
    chmod 0755 "${root}/bin/arping" "${root}/bin/logger"
    PATH="${root}/bin:${PATH}" \
    AICO_USB_UDC_FILE="${root}/UDC" \
    AICO_USB_UDC_STATE_FILE="${root}/state" \
    AICO_USB_NET_CLASS_PATH="${root}/net" \
    AICO_USB_CARRIER_FILE="${root}/net/carrier" \
    AICO_USB_RX_PACKETS_FILE="${root}/net/statistics/rx_packets" \
    AICO_USB_LEASE_FILE="${root}/leases" \
    AICO_USB_LOCK_DIR="${root}/lock" \
    AICO_USB_GRACE_FILE="${root}/grace" \
    AICO_USB_REFRESH_STATE_FILE="${root}/refresh.state" \
    USB_ECM_PROBE_INTERVAL=1 USB_ECM_FAIL_THRESHOLD=2 USB_ECM_COOLDOWN=1 \
        "${watchdog}" watch >/dev/null 2>&1 &
    watchdog_pid=$!
    sleep "${seconds}"
    if ! kill -0 "${watchdog_pid}" 2>/dev/null; then
        wait "${watchdog_pid}" 2>/dev/null || true
        fail "ECM watchdog exited before the liveness interval"
    fi
    kill "${watchdog_pid}" 2>/dev/null || true
    wait "${watchdog_pid}" 2>/dev/null || true
}

live_root=${TEST_ROOT}/usb-watchdog-live
mkdir -p "${live_root}/net/statistics"
printf '%s\n' 100 >"${live_root}/net/statistics/rx_packets"
(
    for i in $(seq 1 12); do
        printf '%s\n' $((100 + i)) >"${live_root}/net/statistics/rx_packets"
        sleep 1
    done
) &
rx_writer=$!
run_ecm_watchdog "${live_root}" 5
kill "${rx_writer}" 2>/dev/null || true
wait "${rx_writer}" 2>/dev/null || true
grep -qx 'ffb00000.usb' "${live_root}/UDC" \
    || fail "a session still receiving traffic must stay bound to the UDC"
[ ! -f "${live_root}/refresh.state" ] \
    || fail "a session still receiving traffic must never be reset over silent ARP"

# Negative control: with RX frozen the same unanswered probes are a real stall
# and recovery must still fire, so the guard above is not simply disabling it.
stalled_root=${TEST_ROOT}/usb-watchdog-stalled
mkdir -p "${stalled_root}/net/statistics"
printf '%s\n' 100 >"${stalled_root}/net/statistics/rx_packets"
run_ecm_watchdog "${stalled_root}" 6
[ -f "${stalled_root}/refresh.state" ] \
    || fail "a genuinely stalled ECM session must still be recovered"
grep -qx 'last_refresh_reason=ECM stall' "${stalled_root}/refresh.state" \
    || fail "a stalled ECM session must be recovered with the ECM stall reason"

grep -q '/usr/lib/aico/aico-environment' "${UNIT_DIR}/aico-environment.service"
grep -q '/run/aico/environment.invalid' "${UNIT_DIR}/aico-environment.service"
grep -q 'schema_version' "${OVERLAY}/usr/lib/aico/aico-userdata-migrate"
grep -q 'backup_root=${state_dir}/backups' \
    "${OVERLAY}/usr/lib/aico/aico-userdata-migrate"
grep -q 'mark-health' "${OVERLAY}/usr/lib/aico/aico-ota-health-aggregate"
grep -q 'provision-identity' "${OVERLAY}/usr/lib/aico/aico-machine-id-provision"
grep -q 'Requires=.*aico-machine-id.service' \
    "${UNIT_DIR}/aico-environment.service"
grep -q 'Requires=aico-ota-health-marker.service' \
    "${UNIT_DIR}/aico-ota-health.service"
grep -q '/userdata/debian/ota/config.json' \
    "${UNIT_DIR}/aico-ota-health.service"
grep -qx 'TimeoutStartSec=10min' \
    "${UNIT_DIR}/aico-ota-health.service"
if rg -n 'WriteHealthMarkerIfPending' "${REPO_ROOT}/src/agent/cmd/daemon"; then
    fail "Agent daemon still writes an early OTA health marker"
fi

grep -Fq 'Wants=aico-ttyd.service' "${UNIT_DIR}/aico.target"
grep -Fq 'ExecStart=/usr/lib/aico/aico-ttyd-start' \
    "${UNIT_DIR}/aico-ttyd.service"
grep -qx 'User=aico' "${UNIT_DIR}/aico-ttyd.service"
grep -qx 'Group=aico' "${UNIT_DIR}/aico-ttyd.service"
grep -Fxq "IFS= read -r login_user" \
    "${OVERLAY}/usr/lib/aico/aico-ttyd-login"
grep -Fxq 'SU_BIN=${AICO_TTYD_SU_BIN:-/bin/su}' \
    "${OVERLAY}/usr/lib/aico/aico-ttyd-login"
grep -Fxq 'if [ -z "${login_user}" ] || ! getent passwd "${login_user}" >/dev/null; then' \
    "${OVERLAY}/usr/lib/aico/aico-ttyd-login"
grep -Fxq 'exec "${SU_BIN}" --login -- "${login_user}"' \
    "${OVERLAY}/usr/lib/aico/aico-ttyd-login"
getent_mock=${TEST_ROOT}/getent
getent_args=${TEST_ROOT}/getent-args
cat >"${getent_mock}" <<'EOF'
#!/bin/sh
printf '%s\n' "$@" >"${GETENT_ARGS_OUTPUT}"
exit "${GETENT_RESULT:-2}"
EOF
chmod +x "${getent_mock}"
if login_output=$(printf '%s\n' 'missing$' | \
    PATH="${TEST_ROOT}:${PATH}" GETENT_ARGS_OUTPUT="${getent_args}" \
    "${OVERLAY}/usr/lib/aico/aico-ttyd-login" 2>&1); then
    fail "unknown ttyd login account unexpectedly succeeded"
else
    login_status=$?
fi
[ "${login_status}" -eq 1 ] || fail "unknown ttyd login account returned ${login_status}"
[ "$(printf '%s' "${login_output}" | tr -d '\r')" = 'login: Invalid login name' ] \
    || fail "unexpected unknown-account output: ${login_output}"
sed -n '1p' "${getent_args}" | grep -Fxq 'passwd'
sed -n '2p' "${getent_args}" | grep -Fxq 'missing$'
su_mock=${TEST_ROOT}/su
su_args=${TEST_ROOT}/su-args
cat >"${su_mock}" <<'EOF'
#!/bin/sh
printf '%s\n' "$@" >"${SU_ARGS_OUTPUT}"
EOF
chmod +x "${su_mock}"
printf '%s\n' 'build$' | \
    GETENT_RESULT=0 AICO_TTYD_SU_BIN="${su_mock}" \
    SU_ARGS_OUTPUT="${su_args}" PATH="${TEST_ROOT}:${PATH}" \
    "${OVERLAY}/usr/lib/aico/aico-ttyd-login" >/dev/null
grep -Fxq -- '--login' "${su_args}"
grep -Fxq -- '--' "${su_args}"
grep -Fxq -- 'build$' "${su_args}"
grep -Fq 'ENABLE_TTYD=1' "${OVERLAY}/etc/aico_boot.conf"
ttyd_mock=${TEST_ROOT}/ttyd-mock
ttyd_args=${TEST_ROOT}/ttyd-args
cat >"${ttyd_mock}" <<'EOF'
#!/bin/sh
printf '%s\n' "$@" >"${TTYD_ARGS_OUTPUT}"
EOF
chmod +x "${ttyd_mock}"
TTYD_BIN="${ttyd_mock}" TTYD_ARGS_OUTPUT="${ttyd_args}" \
WETTY_PORT=4000 WETTY_FONT_SIZE=20 \
    "${OVERLAY}/usr/lib/aico/aico-ttyd-start"
grep -Fxq -- '--base-path' "${ttyd_args}"
grep -Fxq -- '/webtty/' "${ttyd_args}"
grep -Fxq -- '4000' "${ttyd_args}"
grep -Fxq -- 'fontSize=20' "${ttyd_args}"
grep -Fxq -- '/usr/lib/aico/aico-ttyd-login' "${ttyd_args}"
grep -Fxq -- '--interface' "${ttyd_args}"
grep -Fxq -- 'lo' "${ttyd_args}"
TTYD_BIN="${ttyd_mock}" TTYD_ARGS_OUTPUT="${ttyd_args}" \
TTYD_INTERFACE=wlan0 WETTY_HOST=0.0.0.0 \
    "${OVERLAY}/usr/lib/aico/aico-ttyd-start"
grep -Fxq -- 'lo' "${ttyd_args}" || fail "ttyd interface must stay on loopback"
if grep -Fxq -- 'wlan0' "${ttyd_args}" || grep -Fxq -- '0.0.0.0' "${ttyd_args}"; then
    fail "ttyd interface override must be ignored"
fi

grep -Fq -- ' -lan-guard' "${UNIT_DIR}/aico-agent.service" \
    || fail "Agent does not enable the LAN guard"
grep -Fq -- '--usb-terminal-port=3000' "${UNIT_DIR}/aico-config-web.service" \
    || fail "Config Web does not serve the terminal on the USB link"
grep -Fq -- '--lan-guard' "${UNIT_DIR}/aico-config-web.service" \
    || fail "Config Web does not enable the LAN guard"
grep -qx 'enable aico-lan-access.service' \
    "${OVERLAY}/etc/systemd/system-preset/90-aico.preset"
grep -qx 'Before=ssh.service aico-ttyd.service getty-pre.target' \
    "${UNIT_DIR}/aico-lan-access.service"
grep -qx 'Requires=aico-lan-access.service' \
    "${UNIT_DIR}/ssh.service.d/20-aico.conf" \
    || fail "sshd may start without the LAN access rule"
[ "$(tail -n 1 "${OVERLAY}/etc/ssh/sshd_config.d/20-aico.conf")" = 'Include /run/aico/sshd/*.conf' ] \
    || fail "the LAN access sshd rule must be included last"
lan_sync=${OVERLAY}/usr/lib/aico/aico-lan-access-sync
lan_root=${TEST_ROOT}/lan-access
mkdir -p "${lan_root}"
usermod_mock=${lan_root}/usermod-mock
usermod_args=${lan_root}/usermod-args
systemctl_mock=${lan_root}/systemctl-mock
systemctl_log=${lan_root}/systemctl-log
printf '%s\n' '#!/bin/sh' 'printf "%s\n" "$@" >"${USERMOD_ARGS_OUTPUT}"' >"${usermod_mock}"
printf '%s\n' '#!/bin/sh' 'echo "$*" >>"${SYSTEMCTL_LOG}"' 'exit 0' >"${systemctl_mock}"
chmod +x "${usermod_mock}" "${systemctl_mock}"
run_lan_sync() {
    AICO_LAN_ACCESS_FILE="${lan_root}/enabled" AICO_DEVICE_PASSWORD_FILE="${lan_root}/device-password" \
    AICO_SSHD_RULE_DIR="${lan_root}/sshd" AICO_USERMOD_BIN="${usermod_mock}" \
    AICO_SYSTEMCTL_BIN="${systemctl_mock}" USERMOD_ARGS_OUTPUT="${usermod_args}" \
    SYSTEMCTL_LOG="${systemctl_log}" "${lan_sync}" >/dev/null 2>&1
}
lan_rule_restricted() {
    grep -Fxq 'Match Address *,!192.168.42.0/24,!127.0.0.0/8,!::1' "${lan_root}/sshd/lan.conf" \
        && grep -Fq 'DenyUsers *' "${lan_root}/sshd/lan.conf"
}
run_lan_sync
lan_rule_restricted || fail "LAN access off does not restrict SSH"
grep -Fxq 'reload ssh.service' "${systemctl_log}" || fail "sshd was not reloaded"
account_locked() {
    grep -Fxq -- '*' "${usermod_args}" && grep -Fxq -- 'aico' "${usermod_args}"
}
account_locked || fail "without a device password the aico login is not locked"
# Switch on without a password is a normal state, but SSH stays restricted.
touch "${lan_root}/enabled"
run_lan_sync || fail "LAN sync with LAN access on and no password failed"
lan_rule_restricted || fail "LAN access on without a password opened SSH"
account_locked || fail "LAN access on without a password left the aico login unlocked"
device_hash='$2a$10$abcdefghijklmnopqrstuuJ2s0yZ1k8m7Y8Y2b6Wm8kQ3xvOQyWm'
printf '%s\n' "${device_hash}" >"${lan_root}/device-password"
run_lan_sync
if grep -q 'Match' "${lan_root}/sshd/lan.conf"; then
    fail "LAN access on still restricts SSH"
fi
grep -Fxq -- '-p' "${usermod_args}"
grep -Fxq -- "${device_hash}" "${usermod_args}"
grep -Fxq -- 'aico' "${usermod_args}"
# Clearing the password locks the account again and closes SSH to the LAN.
rm -f "${lan_root}/device-password" "${usermod_args}"
run_lan_sync || fail "LAN sync after clearing the password failed"
lan_rule_restricted || fail "clearing the password left SSH open to the LAN"
account_locked || fail "clearing the password left the aico login unlocked"
# A damaged password file must close SSH again even though the switch is on.
printf '%s\n' 'plaintext' >"${lan_root}/device-password"
set +e
run_lan_sync
lan_status=$?
set -e
[ "${lan_status}" -eq 3 ] || fail "LAN sync accepted a non-bcrypt value (status ${lan_status})"
lan_rule_restricted || fail "a plaintext password file left SSH open to the LAN"
account_locked || fail "a plaintext password file left the aico login unlocked"
# A failing usermod must also leave SSH restricted.
printf '%s\n' "${device_hash}" >"${lan_root}/device-password"
run_lan_sync
printf '%s\n' '#!/bin/sh' 'exit 1' >"${usermod_mock}"
set +e
run_lan_sync
lan_status=$?
set -e
[ "${lan_status}" -eq 3 ] || fail "LAN sync ignored a usermod failure (status ${lan_status})"
lan_rule_restricted || fail "a usermod failure left SSH open to the LAN"
# sshd is reloaded on every run, and a reload that fails is retried even
# though the rule file already says "restricted".
printf '%s\n' '#!/bin/sh' 'echo "$*" >>"${SYSTEMCTL_LOG}"' \
    'case "$*" in reload*) [ -e "${SYSTEMCTL_FAIL_RELOAD:-/nonexistent}" ] && exit 1 ;; esac' \
    'exit 0' >"${systemctl_mock}"
printf '%s\n' '#!/bin/sh' 'printf "%s\n" "$@" >"${USERMOD_ARGS_OUTPUT}"' >"${usermod_mock}"
printf '%s\n' "${device_hash}" >"${lan_root}/device-password"
run_lan_sync
rm -f "${lan_root}/enabled"
: >"${systemctl_log}"
touch "${lan_root}/reload-fails"
set +e
SYSTEMCTL_FAIL_RELOAD="${lan_root}/reload-fails" run_lan_sync
lan_status=$?
set -e
[ "${lan_status}" -eq 3 ] || fail "LAN sync ignored a failed sshd reload (status ${lan_status})"
lan_rule_restricted || fail "turning LAN access off did not write the restrictive rule"
rm -f "${lan_root}/reload-fails"
: >"${systemctl_log}"
run_lan_sync
grep -Fxq 'reload ssh.service' "${systemctl_log}" \
    || fail "a retry skipped the sshd reload because the rule file was already restrictive"
if grep -Fq -- '--no-block' "${systemctl_log}"; then
    fail "a runtime sync must wait for sshd to confirm the reload"
fi
: >"${systemctl_log}"
AICO_SSHD_RELOAD=no-block run_lan_sync
grep -Fxq 'reload --no-block ssh.service' "${systemctl_log}" \
    || fail "the boot-mode sync must not block on the sshd reload"
grep -qx 'Environment=AICO_SSHD_RELOAD=no-block' "${UNIT_DIR}/aico-lan-access.service" \
    || fail "the boot unit would deadlock waiting for the sshd reload"
grep -qx 'disable dnsmasq.service' \
    "${OVERLAY}/etc/systemd/system-preset/90-aico.preset"
grep -qx 'disable wpa_supplicant.service' \
    "${OVERLAY}/etc/systemd/system-preset/90-aico.preset"
grep -qx 'enable aico-boot-timeline.service' \
    "${OVERLAY}/etc/systemd/system-preset/90-aico.preset"

timeline_helper=${OVERLAY}/usr/lib/aico/aico-boot-timeline
timeline_root=${TEST_ROOT}/boot-timeline
mkdir -p "${timeline_root}/archive"
printf '%s\n' '12.34 8.00' >"${timeline_root}/uptime"
cat >"${timeline_root}/systemctl" <<'EOF'
#!/bin/sh
[ "${1:-}" = show ] || exit 2
case "${2:-}" in
    aico-agent.service)
        cat <<'PROPS'
InactiveExitTimestampMonotonic=1000000
ActiveEnterTimestampMonotonic=3500000
ExecMainStartTimestampMonotonic=1100000
ExecMainExitTimestampMonotonic=0
ExecMainCode=exited
ExecMainStatus=0
ConditionResult=yes
AssertResult=yes
ActiveState=active
SubState=running
Result=success
PROPS
        ;;
    failed.service)
        cat <<'PROPS'
InactiveExitTimestampMonotonic=0
ActiveEnterTimestampMonotonic=0
ExecMainStartTimestampMonotonic=2000000
ExecMainExitTimestampMonotonic=2800000
ExecMainCode=exited
ExecMainStatus=1
ConditionResult=yes
AssertResult=yes
ActiveState=failed
SubState=failed
Result=exit-code
PROPS
        ;;
    *) exit 1 ;;
esac
EOF
chmod +x "${timeline_root}/systemctl"
timeline_env=(
    "BOOT_TIMELINE_LOG=${timeline_root}/timeline.log"
    "BOOT_TIMELINE_ARCHIVE_DIR=${timeline_root}/archive"
    "BOOT_TIMELINE_ARCHIVE_STATE=${timeline_root}/archive.state"
    "BOOT_TIMELINE_LOCK_FILE=${timeline_root}/timeline.lock"
    "BOOT_TIMELINE_UPTIME_PATH=${timeline_root}/uptime"
    "BOOT_TIMELINE_SYSTEMCTL_BIN=${timeline_root}/systemctl"
    "BOOT_TIMELINE_SYSTEMD_UNITS=aico-agent.service failed.service"
)
env "${timeline_env[@]}" "${timeline_helper}" init-systemd
env "${timeline_env[@]}" "${timeline_helper}" mark agent:listening
env "${timeline_env[@]}" "${timeline_helper}" finalize-systemd
grep -q 'systemd:begin$' "${timeline_root}/timeline.log"
grep -q '3.50 2.50 unit:active aico-agent.service sub=running result=success code=exited status=0 condition=yes assert=yes$' \
    "${timeline_root}/timeline.log"
grep -q '2.80 0.80 unit:failed failed.service sub=failed result=exit-code code=exited status=1 condition=yes assert=yes$' \
    "${timeline_root}/timeline.log"
grep -q 'mark agent:listening$' "${timeline_root}/timeline.log"
grep -q 'mark systemd:aico-target$' "${timeline_root}/timeline.log"
archive_path=$(cat "${timeline_root}/archive.state")
[ -f "${archive_path}" ] || fail "boot timeline archive state is dangling"
cmp "${timeline_root}/timeline.log" "${archive_path}"
env "${timeline_env[@]}" "${timeline_helper}" capture-systemd
[ "$(grep -c ' unit:' "${timeline_root}/timeline.log")" -eq 2 ] \
    || fail "systemd timeline capture is not idempotent"
awk '{ if ($1 + 0 < previous) exit 1; previous = $1 + 0 }' \
    "${timeline_root}/timeline.log" \
    || fail "systemd timeline records are not monotonic"

verify_output=${TEST_ROOT}/systemd-verify.txt
systemd-analyze verify \
    "${UNIT_DIR}"/*.service "${UNIT_DIR}"/*.timer "${UNIT_DIR}"/*.mount "${UNIT_DIR}/aico.target" \
    >"${verify_output}" 2>&1 || true
if grep -E "${UNIT_DIR}/.*(Unknown key name|Failed to parse|Missing '=')" \
    "${verify_output}"; then
    fail "systemd-analyze found an invalid overlay directive"
fi

"${REPO_ROOT}/scripts/test_debian_ota_health_aggregate.sh"
python3 "${REPO_ROOT}/scripts/test_hybrid_update.py"
"${REPO_ROOT}/scripts/test_debian_machine_id_provision.sh"
"${REPO_ROOT}/scripts/test_debian_agent_control.sh"
"${REPO_ROOT}/scripts/test_debian_agent_log_retention.sh"
"${REPO_ROOT}/scripts/test_debian_frame_control.sh"
"${REPO_ROOT}/scripts/test_debian_python_environment.sh"
python3 "${REPO_ROOT}/scripts/test_wlan_guard.py"
sh -n "${OVERLAY}/etc/ssh/sshrc"
python3 "${REPO_ROOT}/scripts/test_debian_ssh_sessions.py"

echo "Debian systemd overlay tests passed"
