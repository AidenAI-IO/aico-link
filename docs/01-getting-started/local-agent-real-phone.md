---
sidebar_position: 1.5
title: Local Agent with a Real Phone
description: Run the native Agent on your computer and control your own Android phone or iPhone with one command.
---

# Local Agent with a Real Phone

Run Aico directly on your computer with a real phone, without an Aico Link
board or a Docker sandbox. One launcher starts Config Web, the phone bridge,
and Agent Web, and stops its own processes together on `Ctrl-C`.

This page is for controlling **your own phone** with a **native** Agent. To run
the Agent in a Docker container, or to try Aico without a phone (no device,
MobileGym simulator, emulator, host desktop, or virtual iPhone), use
[Try Aico on PC (Docker)](try-aico-on-pc.md) instead.

> **Simulator, not a product.** Running Aico on a PC simulates Aico Link in
> software so you can try Aico before the hardware ships. It is not an officially
> released product, and it does not reproduce the hardware experience: it relies
> on ADB or other software bridges instead of HDMI capture and USB HID, and has
> no board microphone or speaker.

## Prepare Once

Install Git, Go 1.26 or newer, Python 3.10 or newer, and
[`uv`](https://docs.astral.sh/uv/getting-started/installation/) for isolated
phone-bridge dependencies. Have a model provider and API key ready.

The launcher uses Docker to generate the embedded Agent Web UI before each
native Go build. Docker caches unchanged frontend layers. A supplied
`--agent-binary` already includes these assets. Config Web uses Docker and
`rsync` on first launch and when you request `--rebuild-web`.
The Agent itself runs natively.

```bash
git clone https://github.com/AidenAI-IO/aico-link.git
cd aico-link
```

The phone workflow does not require MobileGym or a board build.
Prepare the connection for the selected mode:

| Mode | Computer and phone prerequisites | Reference |
| --- | --- | --- |
| `android` | macOS/Linux, Android SDK Platform Tools (`adb`), USB debugging authorized or wireless ADB paired; `adb devices` shows `device` | [ADB Android](../../benchmark/adbandroid/README.md) |
| `ios` | macOS, compatible full Xcode, USB pairing, Developer Mode, an installed signed WDA runner, phone kept unlocked | [pymobiledevice3 / WDA setup](../../benchmark/ios_device/README.md#prerequisites-and-installation) |

For USB iOS, initial
Trust This Computer and developer/signing authorization still require you;
the launcher does not bypass them.

## Start with One Command

Run the command for your connection from the repository root:

```bash
python3 scripts/local_agent.py android
```

```bash
python3 scripts/local_agent.py ios
```

The launcher builds the native Agent using Go's build cache, prepares an
isolated Python environment when needed, installs this target's quick actions
only if absent, and opens Config Web. On first use, add the model provider/API
key and save; startup automatically continues when `agent.toml` is created.
Subsequent starts reuse that file. Config Web can still apply supported settings
to the running Agent.

Before reporting ready, the launcher checks the bridge type, claims the task
session, starts the Agent with matching device/endpoint/task arguments, and
verifies a fresh screenshot through the Agent. Android setup returns to Home
and dismisses its keyboard; it does not erase app data.

| Mode | Agent Web | Config Web | Bridge | Data directory |
| --- | --- | --- | --- | --- |
| `android` | `http://127.0.0.1:8080` | `http://127.0.0.1:8000` | `8899` | `.cache/native-phone-lab/android` |
| `ios` | `http://127.0.0.1:8082` | `http://127.0.0.1:8002` | `8896` | `.cache/native-phone-lab/ios` |

Each mode keeps its configuration, conversations, quick actions, and logs in a
separate directory. The launcher preserves existing configuration and customized
quick actions. It refuses a data directory already marked for another mode and
does not stop a process occupying one of its ports. USB/WDA needs the iPhone
unlocked while the Agent controls it.

## Existing Configurations and Device Selection

Import a configuration on first use without replacing an existing target file:

```bash
python3 scripts/local_agent.py ios --config /absolute/path/to/agent.toml
```

Reuse an existing Agent data directory (including its conversations):

```bash
python3 scripts/local_agent.py ios --data-dir /absolute/path/to/ios-agent-data
```

Android automatically selects the only authorized device. When several phones
are connected, select one explicitly:

```bash
python3 scripts/local_agent.py android --adb-serial YOUR_ADB_SERIAL
python3 scripts/local_agent.py ios --udid YOUR_DEVICE_ID
```

The default installed iOS runner is
`io.aiden.aico.WebDriverAgentRunner.xctrunner`. Select a different signed runner
or opt into app-specific permission rules as needed:

```bash
python3 scripts/local_agent.py ios --xctrunner YOUR_RUNNER_ID.xctrunner --permission-policy /absolute/path/to/permissions.json
```

Unknown or ambiguous permission prompts remain visible. See the
[direct iOS reference](../../benchmark/ios_device/README.md) for rule matching,
512-UTF-16-unit input limits, and secure-surface restrictions. Android supports
committed Unicode through the optional
[ADBKeyBoard setup](../../benchmark/adbandroid/README.md#unicode-text-with-adbkeyboard).
ADBKeyBoard is the default: the bridge temporarily selects it for Base64 input
and restores the original keyboard. To use Appium Settings' UnicodeIME instead,
start Android mode with `--unicode-input-method appium`. The bridge automatically
installs the selected IME on demand during a capability probe or Unicode text
insertion. A running bridge retains ASCII
input when the selected IME cannot be installed. The Appium path sends modified
UTF-7 through `adb input text`; it cannot send literal `%s`. The two paths are selected when
the bridge starts and do not fall back to each other. See the
[Appium UnicodeIME setup](../../benchmark/adbandroid/README.md#appium-unicodeime-alternative).

In USB/WDA mode, the Agent sends the original Unicode through native
`insert_text` and verifies the result from screenshots. Direct bridge
`/api/tools/enter_text` calls require `text` and `focus`; they verify the same
accessible field's value through WDA. Both paths avoid replaying uncertain
delivery. Inspect the field before retrying a failed text entry.

For an existing bridge, pass its loopback origin. The launcher verifies that
its type matches the mode and claims the same task route; it leaves that bridge
process running on exit:

```bash
python3 scripts/local_agent.py ios --bridge-url http://127.0.0.1:8896
```

Use `--agent-binary` to reuse a native binary, `--python` for a prepared bridge
environment, and `--no-open` to print URLs without opening a browser. Override
`--agent-port`, `--config-port`, `--bridge-port`, or `--share-port` when necessary.
In Device CLI mode, a supplied Agent needs an executable `device-cli` beside it
or on `PATH`.
Run `python3 scripts/local_agent.py --help` for all options.

## Run Config Web Manually

`scripts/local_agent.py` starts Config Web for you. To run it by hand against a
native Agent you started yourself, use Config Web's host profile. Build the native binary and the static frontend, then start the portal from the repository root:

```bash
bash scripts/build-agent-webui.sh
(cd src/agent && go build -o /absolute/path/to/agent ./cmd/daemon)
bash scripts/build-config-web.sh
```

```bash
/absolute/path/to/agent config-web --local-agent \
  --config /absolute/path/to/agent-data/agent.toml \
  --web-root "$PWD/src/config_web/dist" \
  --agent-url http://127.0.0.1:8080
```

Open [http://127.0.0.1:8000](http://127.0.0.1:8000). Use the same `agent.toml`
as the running daemon's `-dir`. `--local-agent` defaults to port 8000 and only
accepts a loopback bind. `--port` and `--agent-url` support other local ports.
The command inherits the host process environment, including explicit proxy
settings; it does not load the board's system environment or Wi-Fi proxy.

The native host serves the same PC settings as Launcher, including model
providers, conversation, search, language, time zone, Realtime and Classic voice,
memory retention and reset, and Agent logs and support-log export. API keys
remain write-only. Both the API and navigation
exclude board Wi-Fi, GPIO, voice hardware, storage maintenance, firmware, and
system-service controls. Device type and environment bridge connections remain
launch arguments; the overview reports the running Agent's actual target type.

Saves preserve other configuration sections and request a live reload. The
status bar distinguishes saved, pending, applied, and failed configuration.
When the Agent is offline, configuration can still be saved; start it with the
same data directory to load the saved values. The portal does not start or
restart the daemon. Existing board and Docker sandbox profiles are unchanged.

## Stop, Recover, or Switch Modes

Press `Ctrl-C` in the launch terminal. The Agent, Config Web, and bridge started
by that invocation stop together; configuration and conversations remain.
Switch modes by running the other one-line command after stopping the current
one. A child-process failure also stops the other owned processes and reports
its log path. Logs are `agent.log`, `config-web.log`, and `bridge.log` under the
target's data directory; credential values are never printed by the launcher.

For USB/WDA disconnection, unlock/reconnect the phone and rerun the launcher.
For ADB, restore the device to state `device`, selecting its new serial if
wireless debugging changed it. Inspect the screen after any input timeout;
startup and recovery never replay a potentially delivered text/touch request.

Phone Bridge contacts/calendar APIs and board audio, GPIO, USB HID, and firmware
services are separate capabilities. A screenshot/input connection alone does
not provide them. For a container-based Agent, see [Try Aico on PC (Docker)](try-aico-on-pc.md).
After verifying your phone, continue with [Benchmark](../10-benchmark/README.md)
for suites, scoring, and reports. The bridge-specific references retain manual
startup commands for debugging individual components.
