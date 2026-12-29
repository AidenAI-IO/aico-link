# Persistent Python Packages

## Overview

The board uses the firmware-provided `/usr/bin/python3` and pip. The Agent may
install a missing dependency through its existing Shell tool; there is no
package-install tool, virtual environment, lock file, or second Python runtime.

Runtime-installed packages use pip's standard user base:

```text
/userdata/agent/python/
├── bin/
└── lib/python<major>.<minor>/site-packages/
```

`PYTHONUSERBASE` is fixed at `/userdata/agent/python`. pip naturally separates
import packages by Python version under `lib/`; package CLIs share `bin/`.

## Firmware and Startup

The Debian production package set installs `/usr/bin/python3` and
`/usr/bin/pip3`. Runtime code must not upgrade the rootfs copies of pip,
setuptools, or wheel.

Before `aico-agent.service` starts, `aico-python-prepare` validates and
prepares:

| Path | Mode | Purpose |
| --- | --- | --- |
| `/userdata/agent/python` | `0755` | Persistent pip user base |
| `/userdata/tmp` | `01777` | Disposable pip download and extraction data |

The Go runtime validates the same paths before enabling the Shell temporary
directory override. Symlinks are rejected when used as either managed root.

## Environment

`/etc/profile.d/aico-python.sh` exports the shared Python environment:

```text
PYTHONUSERBASE=/userdata/agent/python
PIP_USER=1
PIP_NO_CACHE_DIR=1
PIP_DISABLE_PIP_VERSION_CHECK=1
PIP_BREAK_SYSTEM_PACKAGES=1
```

Login shells source this profile normally. The systemd unit sets the same fixed
values after loading `/run/aico/system.env`, so external environment settings
cannot redirect Agent package writes. `PIP_BREAK_SYSTEM_PACKAGES=1` only bypasses
Debian's externally-managed check; `PIP_USER=1` and `PYTHONUSERBASE` still keep
writes under `/userdata/agent/python`.

`TMPDIR` is not global. The Agent Shell adds only:

```text
TMPDIR=/userdata/tmp
```

This applies to foreground, background, and PTY commands and keeps pip work out
of the small `/tmp` tmpfs without redirecting temporary files for every service.

Once a screenshot exists, the Agent Shell also names the latest screenshot the
model was shown, so a command can read the screen with the standard library:

```text
AICO_SCREENSHOT_JPEG=<dir>/screen.jpg   # the bytes the model received
AICO_SCREENSHOT_PPM=<dir>/screen.ppm    # the same image as binary PPM (P6, RGB)
AICO_SCREENSHOT_WIDTH=<width>
AICO_SCREENSHOT_HEIGHT=<height>
```

`<dir>` is a randomly named `aico-agent-screenshot-*` directory that the Agent
creates in its system temp directory (`/tmp`, a tmpfs, on the controller) on
the first export, so the export never writes to flash, two Agent processes
never share it, and no other user can create it in advance. The directory
(`0700`) and files (`0600`) are readable only by the Agent's user, because
screenshots can show private content. The directory is kept for the life of
the process. The files are rewritten, each by a single rename, only when a newer
screenshot was captured before a command or background session starts. A
background session keeps the variables of its start, so each new screenshot is
read with a new one-shot command. The files are removed as soon as the capture
backend is retired (a HID or device configuration change) and the directory
when the Agent shuts down. Their pixel coordinates are the
screenshot's own: the image is already cropped to the phone screen, so a point
measured there needs no offset into the raw capture frame. It is passed in the
units the coordinate tool declares: as measured under the visual coordinate
protocol, otherwise normalized to 0-1000 with the width and height the model
was given.

## Installing and Using Packages

The bundled `python` skill holds the package guidance. The system prompt has no
separate Python rule; the skill's catalog description tells the model to read it
before installing anything. The skill prefers the standard library and installed
packages. When installation is necessary, it requires one exact top-level
version, a wheel, and a check of the resulting environment:

```bash
python3 -m pip install --only-binary=:all: 'packaging==24.2'
python3 -m pip check
```

`pip check` should use a bounded Shell timeout of at least 120 seconds. The
Agent should avoid installation while `/run/agent/storage_level` is not
`normal` or `/userdata` is visibly low on space.

Python imports use the managed user site automatically:

```bash
python3 script.py
```

Package CLIs are not added to the global `PATH`. Add the user-base `bin`
directory only for the invocation that needs it:

```bash
PATH="$PATH:$PYTHONUSERBASE/bin" package-command
```

Direct pip installation is intentionally non-transactional. Failed installs may
leave partial package files; the Agent should inspect the error and report or
retry with another exact compatible version rather than loop indefinitely.

## StorageMonitor Cleanup

StorageMonitor registers the `python_userbase` cleaner.

Normal and manual force cleanup:

- Remove direct children of `/userdata/tmp` older than 24 hours.
- Remove stale symlinks themselves without following their targets.
- Preserve recent temporary entries because they may belong to a running pip
  command.
- Preserve everything under `/userdata/agent/python`.

Emergency cleanup runs only while the effective storage level is `emergency`:

- Clear `/userdata/agent/python` and recreate it as an empty `0755` directory.
- Continue using the 24-hour rule for `/userdata/tmp`.
- Remove installed third-party packages; imports and package CLIs remain
  unavailable until the packages are reinstalled.

Manual `force=true` at a lower storage level does not clear the user base.

Manual cleanup can target the cleaner through the existing API:

```json
{
  "force": false,
  "targets": ["python_userbase"]
}
```

## Reboot and OTA

Packages persist across reboot and A/B rootfs updates because they live on
`/userdata`. If an OTA keeps the same Python major/minor version, compatible
packages remain importable. A different Python version uses a different
`lib/python<major>.<minor>/site-packages` directory under the same user base;
old files remain until Emergency cleanup.

The shared `bin/` directory is not versioned. If a package CLI becomes
incompatible after OTA, reinstall that package before using the CLI.

## Limitations

- Downloaded packages execute with the Agent's privileges; exact versions and
  wheels do not make an untrusted package safe.
- The feature does not install system libraries or build source distributions.
- A user package can shadow a firmware Python package because both Agent and
  user shells share `PYTHONUSERBASE`.
- The MVP has no package lock, installation mutex, rollback, quota, manifest,
  or separate package database.
- Concurrent Agent and manual SSH pip operations are unsupported.

## Verification

Host coverage verifies environment inheritance, directory permissions, Shell
TMPDIR propagation, cleanup levels, and symlink safety.

On a board, verify the complete path with:

1. `python3 -m pip --version`.
2. Install an exact wheel through Agent Shell and run `pip check`.
3. Import the package with `/usr/bin/python3` and invoke any CLI with scoped
   `PATH`.
4. Restart the Agent and confirm the package remains available.
5. Confirm normal/force cleanup preserves packages and Emergency cleanup clears
   them while leaving an empty user-base directory ready for reinstall.

## Related Documentation

- [Firmware Build and Flashing](../01-getting-started/firmware.md)
- [StorageManager and StorageMonitor](storage-manager.md)
- [Agent Overview](overview.md)
