# Direct iOS Device Bridge

Connect a real iPhone to the native Agent over USB or Wi-Fi using
[pymobiledevice3](https://github.com/doronz88/pymobiledevice3) and
[WebDriverAgent](https://github.com/appium/WebDriverAgent) (WDA/XCTest).
This path captures the phone directly, supports Unicode input, and can select
system permission dialogs that iPhone Mirroring cannot reliably control.
It does not require macOS Accessibility or Screen Recording permission.

Start with [Local Agent with a Real Phone](../../docs/01-getting-started/local-agent-real-phone.md)
for the Agent and Config Web setup. Use a separate Agent data directory for
this target, especially its `quick_actions.json`.

## Aico Link with wireless WDA

The board runs the Agent and a loopback Python bridge. The iPhone runs a
development-signed Appium WDA test target. The computer is used for building,
installing and renewing the app. It is outside the capture and input path.
The experiment follows [Poki's runner approach](https://github.com/JosssphZhou/poki/tree/977f749/native/ios-runner)
and [Appium's preinstalled background launch](https://appium.github.io/appium-xcuitest-driver/latest/guides/run-preinstalled-wda/).
The existing USB Launcher setup remains independent.

### Build and install once

On a Mac with Xcode, select the unlocked device already paired with Xcode.
Use its UDID and a team with a matching local development certificate and
profile. From `benchmark/`, with the Python environment described below:

```bash
git clone --depth 1 --branch v16.15.3 https://github.com/appium/WebDriverAgent.git "$HOME/aico-wda-src"
"$AICO_IOS_ENV/bin/python" -m ios_device.setup --wireless-runner --local-signing \
  --team-id "$TEAM_ID" --udid "$UDID" --wda-source "$HOME/aico-wda-src" \
  --output "$HOME/aico-wda-build-$(date +%s)" --install
```

Xcode can install over Wi-Fi when the device is reachable over the network.
`--local-signing` omits both developer portal update flags. The build helper
adds a channel to a **copy** of the test target. The default app ID is
`io.aiden.aico.WirelessWDARunner.xctrunner`. Use this exact signed runner for
the wireless commands. Stock USB runners lack the channel. Rebuild and install
again with the same team and bundle when signing expires.

### Pair the board and start control

Keep the board and iPhone on the same trusted Wi-Fi with multicast DNS.
Enable Developer Mode and **Settings > Developer > Enable UI Automation**.
Keep the phone unlocked and confirm any automation prompt on the phone.
Use Linux with Python 3.13,
`ios_device/requirements.txt`, a private persistent home for the service user,
and a usable `/dev/net/tun`. For Debian armhf, plan for native dependencies
including Pillow, cryptography, lzfse, pylzss and zstd. Use a separately
staged Python runtime. These packages are not part of the firmware image.
Run from the board's `benchmark/` directory.

```bash
umask 077
python3 -m ios_device --pair-wifi
```

On iOS 27, open **Settings > Privacy & Security > Developer Mode > Pair with
Aico Link**. Enter the displayed code on the phone within five minutes.
Keep the printed device ID in `UDID`. Protect the pairing record in this
user's home and use the same account and home on subsequent runs. Pairing
does not require copying a computer's credentials. Keep the phone unlocked.
The following example grants the tunnel capability to the bridge alone:

```bash
sudo systemd-run --pipe --wait --collect --quiet \
  -p "User=$(id -un)" -p "WorkingDirectory=$PWD" --setenv="HOME=$HOME" \
  -p AmbientCapabilities=CAP_NET_ADMIN -p CapabilityBoundingSet=CAP_NET_ADMIN \
  "$(command -v python3)" -m ios_device --wifi --udid "$UDID" \
  --xctrunner io.aiden.aico.WirelessWDARunner.xctrunner --probe
```

A successful probe reports the dimensions and JPEG byte count without saving
an image or sending input. To serve the regular Aico Link Agent, repeat that
command with **`--link-control` in place of `--probe`**. Keep it running in
the foreground or supervise the command as the same service user. The bridge
listens on `127.0.0.1:8896` on the board. Keep the LAN guard enabled on the
Agent and never forward the bridge port. The bridge has no LAN authentication.
The dedicated `/link` routes reject the benchmark task ID and expose only
alert, read-only page source and input operations. Automatic permission
policies are disabled.
The existing USB workflow can also use `--link-control` with a running USB
WDA session.

### Enable WDA in Aico Link

In Config Web, open **Basic Settings** and select iOS, then choose
**Input backend > iOS · WebDriverAgent**,
or set the following field in the existing section of the Agent configuration.

```toml
[advanced_settings.hardware.hid]
input_backend = "wda"
```

Keep environment bridge mode off. Reload the diagnostic pages after applying
the configuration. Select `hid` to return to Bluetooth HID. Android and the
default Bluetooth path do not use WDA. HDMI, ScreenCaptureKit, ReplayKit
and AirPlay keep their existing video paths. Wi-Fi pairing grants developer
access independently of screen sharing. Verify that the paired runner and the
video source belong to the same iPhone before enabling input. The video does
not identify the paired device.

* The Agent receives localized alert text and button labels alongside its
  screen observations. WDA checks for an alert before dispatching ordinary
  input and rejects input if the check fails or a prompt is present. A
  prompt that opens after that check can still race an action.
* Open **Coordinate Debug** (`/debug#coordinate`) or wireless **Video Preview**
  (`/video-preview`). A separate alert panel works even when the shared
  picture omits the prompt. Choose **Enable control · WDA** and select one
  exact button or respond on the phone. Ambiguous buttons are disabled.
  Selection rechecks the fingerprint and button before dispatch. A new
  runner session requires fresh approval. WDA can only report prompts exposed
  through XCTest. Check the phone when a prompt is missing or unverified.
* Wireless preview supports taps, holds, swipes, Home, the app switcher,
  Enter, Tab, Backspace and native text insertion. Use the text box or paste
  for Unicode (up to 512 UTF-16 units). Use Coordinate Debug for double taps
  and the phone for pinch gestures. Keep the phone upright for preview input.
* WDA input is never replayed through HID. If the phone locks or disconnects,
  check the last action on the phone, unlock it and restart the bridge.
  The developer image may require internet access. Avoid concurrent Xcode
  or other WDA controllers.

### Checking a protected prompt

Rebuild and install the wireless runner after upgrading the bridge to use
single-request alert inspection. A compatible runner advertises
`aicoAlertSnapshot` when it creates the WDA session. The bridge then calls
the session's read-only `GET /aico/alert` route. It checks the lock state
and reads the text and button labels from one fresh FBAlert snapshot.
The runner collapses duplicate button aliases with the same label, identifier
and nonempty frame. The bridge still checks a fresh alert fingerprint and
requires a unique button label before selection. Older runners use the
original separate queries, including the accessibility tree for duplicate
labels. A failed snapshot request never implies permission to send input.

Open an app that requests location and leave the system prompt open.
Check the preview panel against the phone, including the precision control.
Repeat with a simultaneous Agent observation. For a timing comparison,
measure the board Agent's `GET /api/debug/coordinate/ios-alert` response
while leaving the same prompt open. Compare its fingerprint and buttons
before and after upgrading the runner. Exclude browser polling delays.

On an iPhone 12 running iOS 27.2.1, three reads of a location prompt had a
median of 9.18 seconds with the original runner and 2.41 seconds with the
single-request runner. Ten subsequent reads had a median of 1.65 seconds.
All returned the same fingerprint, precision toggle and three permission
choices. This is one board and network, with no button selection.

### On-demand page source

The board can request the complete WDA `/source` XML without running an
extra XCTest controller. The Link bridge exposes this read on loopback only.
The request requires an unlocked phone. The task header identifies the
board caller and is not an authentication secret. Never relay this endpoint
to a browser or an untrusted network. XML may contain personal data.

Run this example on the board to verify the tree without displaying or
saving its contents.

```bash
curl -fsS --max-time 55 -H 'benchmark-task-id: aico-link-wda' \
  http://127.0.0.1:8896/link/api/ios/source |
  python3 -c 'import json,sys,xml.etree.ElementTree as ET
root = ET.fromstring(json.load(sys.stdin)["data"]["xml"])
print(sum(1 for _ in root.iter()), "nodes")'
```

This returns the current accessibility hierarchy exposed by XCTest, which
can omit inaccessible or offscreen views. The bridge keeps the complete XML
separate from routine alert polling. Request it only when needed. A source
read shares the serialized WDA channel with input and alert requests.

### Wireless transport

The board verifies the paired device ID, installed signing profile and
developer services. It launches the runner in the background via Instruments.
Both WDA listeners bind to the phone's loopback. On the test device, binding
the WDA HTTP server to the developer tunnel address succeeded but connections
to port 8100 timed out. The wireless build therefore exchanges JSON through a
per-launch directory under the runner's own temporary container using Apple's
paired House Arrest/AFC service. The runner forwards requests to local WDA.
The wireless build only serves when launched with the channel and loopback
address. For full-resolution screenshots it preserves the JPEG produced by
XCTest. A requested quality of 50 or less uses WDA's low preset (25%),
otherwise its high preset (80%).

When both sides support framed transfers, the host opens a pair of files
once per launch. Each message carries a big-endian 32-bit sequence number
and 32-bit payload length. The runner clears the request before dispatch.
The bridge validates the response number and length, then clears the reply.
The runner also expires unread replies after 60 seconds while running.
Requests are limited to 1 MiB and responses to 32 MiB. Large XML and JPEG
responses use the same channel. Older hosts or runners continue to exchange
single-use files. The protocol is selected before sending the first command.

Startup looks up the requested runner bundle directly and checks its signing
profile. When both developer services are already present, the bridge skips
loading the developer image mounting tools.

An interrupted transfer invalidates that channel. Inspect the phone before
restarting, as a tap or text command may already have taken effect. Temporary
request or response data can remain on the phone after an abrupt shutdown.

## Prerequisites and Installation

The Launcher supports first-time setup on Windows and macOS. A phone does not
need WDA installed beforehand. Windows USB setup requires iOS 17.4 or later and
[Apple Devices](https://apps.microsoft.com/detail/9np83lwlpz9k). Open Apple Devices
and check that it recognizes the USB phone. Depending on its version, USB support
runs through Apple Mobile Device Service or `AppleMobileDeviceProcess.exe`;
the absence of a service with that name alone does not indicate a driver failure.
Keep the phone unlocked and connected by USB. Use the
[Windows PowerShell checkout and startup commands](../launcher/README.md#start-the-launcher)
to avoid Windows-incompatible BSP paths.

1. Start [Aico Launcher](../launcher/README.md) and select **iOS device**.
2. Click **Prepare / renew iPhone**. It installs the isolated Python dependencies
   and opens a local setup console. This action opens setup; it does not report
   the phone as ready until setup and the subsequent **Check** succeed.
3. Tap **Trust This Computer** on the phone. Setup reveals Developer Mode when
   needed. Enable it under **Settings > Privacy & Security > Developer Mode**,
   restart and confirm it on the phone, then run the action again.
4. Sign in with your own Apple ID and complete 2FA in the local console. Select
   the intended development team if more than one is available. The first build
   needs [Rust 1.97.1](https://rustup.rs/) and, on Windows, the MSVC C++ Build Tools
   with the **Desktop development with C++** workload and a Windows SDK.
   Alternatively set `AICO_WDA_SIGNER` to a built `aico-wda-sign` executable.
   Neither a Mac nor Xcode is needed on the Windows installation path.
5. Setup downloads the pinned Appium WDA device build, checks its SHA-256,
   registers this device, obtains a development certificate and provisioning
   profile, signs the runner and its nested code, and installs it. It never
   revokes other certificates or uninstalls an existing runner to fix a failure.
6. If iOS asks, trust your developer under **Settings > General > VPN & Device
   Management**, enable **UI Automation**, and enter the passcode on the phone.
   Press Enter in setup. It prepares the developer disk image (DDI), starts
   XCTest, creates a WDA session, and captures a screenshot without sending input.
7. Return to Launcher and click **Check**, then save and start the instance.

Passwords and verification codes are read only in the local console, never
through the Launcher API, configuration, command arguments, or logs. The signing
key and anisette identity use the OS credential store. The anisette v3 service
(default: `https://ani.iloader.app`) supplies machine-identity data; Apple receives
the sign-in requests. CLI users can choose another HTTPS v3 service with
`--anisette-url`. Setup does not save the Apple password for unattended renewal.

Free Personal Team profiles usually last seven days and remain subject to
Apple's sideloaded-app and App ID limits. **Check** reports the actual matching
profile expiry and reminds you to renew within two days of expiry. Stop the
instance and run **Prepare / renew iPhone** with the same Apple account/team to
renew; the runner ID stays stable and an expired profile does not prevent renewal.
Existing custom runners can still be selected with an explicit bundle ID. The
new setup flow manages only Aico runners and does not replace custom signing.
The legacy unsuffixed `io.aiden.aico.WebDriverAgentRunner.xctrunner` remains
usable by selecting its explicit bundle ID, including with a valid wildcard
development profile. This helper cannot establish its original signing team,
so preparation stops before Apple sign-in. Renew it with the original signing
tool, or remove only that runner on the phone yourself and run preparation to
install a team-specific runner. After migration, set **WebDriverAgent runner**
to `auto` in Launcher before clicking **Check** so it discovers the new ID.
Setup never removes the legacy runner automatically.
Signing expiry is matched to the installed runner's App ID prefix and team
where available; a legacy App ID prefix may differ from its Team ID. If the
device does not expose the signed identity and several prefixes match, Check
stops with an ambiguity error instead of using another app's profile expiry.

The bridge checks DDI services each time it starts and downloads/personalizes
and mounts the image when needed, including after a phone restart. Initial DDI
preparation needs internet access. Blocking DDI downloads run in a separate
process, which is stopped and reaped if the preparation deadline expires or the
operation is cancelled; USB/RSD operations stay on their owning event loop.
An interrupted cache is marked for download again on the next attempt.
Setup, probes and controllers hold one device
lease, so concurrent Aico processes cannot renew or drive the same phone. Stop
other XCTest controllers such as Xcode or Appium yourself.

The pinned artifacts are Appium WebDriverAgent `16.15.3` (BSD-3-Clause), device
archive SHA-256 `2176793538d902f6b1e61291e9997f68d306541f222ea715d256a7c6ce9d4fc5`,
and `pymobiledevice3==11.52.1`. The cross-platform signing helper uses the pinned
MIT-licensed isideload protocol library and LGPL-licensed apple-codesign-quick; see
[signer/README.md](signer/README.md).

### Windows physical-device validation

On November 30, 2026, a first installation was exercised on Windows 11 build
26100 with Docker Desktop 4.100.1, an `iPhone13,2` running iOS 27.2.1, and the
pinned WDA/pymobiledevice3 versions above. Apple sign-in and developer trust were
completed in the local console/on the phone. Launcher Check reported WDA
connected, the phone unlocked, input available, and a seven-day signing profile.
The PC instance started and both Config Web and Agent Web responded. A screenshot
requested through the Agent returned a fresh 1170 x 2532 JPEG from the USB bridge.

This verifies initial installation and capture, not gesture/text execution.
Renewal with the same Apple team, recovery after restarting the phone, Home/swipe
gestures, and Unicode input still require physical-device acceptance testing.
The automated tests exercise profile matching, early legacy-runner rejection,
DDI download cancellation and bridge lifecycle without an Apple account or phone.

### Manual setup

From `benchmark/`, create a separate Python environment:

```bash
export AICO_IOS_ENV="$HOME/.cache/aico-ios/venv"
uv venv --python 3.12 "$AICO_IOS_ENV"
uv pip install --python "$AICO_IOS_ENV/bin/python" -r ios_device/requirements.txt
```

For the optional Xcode build path on a Mac, obtain an upstream
WDA checkout and record the revision used. The implementation was exercised
with WDA revision `3d6a4e03cdd673e540289c610f7e189f8ffea434` and
pymobiledevice3 `11.52.1` on iOS 27.2.1. The helper copies the checkout before
changing its runner bundle ID; it does not modify the original source:

```bash
"$AICO_IOS_ENV/bin/python" -m ios_device.setup \
  --team-id YOUR_TEAM_ID --udid YOUR_DEVICE_ID \
  --wda-source /path/to/WebDriverAgent \
  --output /path/to/new-wda-build --install
```

The default runner ID is `io.aiden.aico.WebDriverAgentRunner.xctrunner`.
Use `--bundle-id YOUR_UNIQUE_RUNNER_ID` if your team needs another app ID;
append `.xctrunner` when starting the installed runner. Signing/provisioning
errors must be resolved in Xcode with your own account. No signing keys or
account credentials belong in this repository.

CLI setup using a prepared Python environment (use `Scripts\python.exe` on
Windows):

```powershell
cd benchmark
uv venv --python 3.12 .venv-ios
uv pip install --python .venv-ios\Scripts\python.exe -r ios_device/requirements.txt
.venv-ios\Scripts\python.exe -m ios_device.prepare --state-dir ..\.cache\launcher
```

## Start the Bridge and Agent

On Windows, use Launcher with Docker Desktop. `scripts/local_agent.py` is the
separate native-host workflow and still requires macOS for iPhone targets.
Leave **WebDriverAgent runner** at `auto` to discover the Aico runner's actual
team-specific installed bundle ID. For manual bridge startup, use
`--xctrunner auto` or an explicit runner ID.

On macOS, after installing a signed runner, start the complete local workflow from
the repository root with `python3 scripts/local_agent.py ios --xctrunner auto`. It builds the
Agent, prepares dependencies, opens Config Web, and starts this bridge with
the correct quick actions and task route. The manual commands below are for
debugging the bridge separately.

Keep the phone unlocked. Run only one XCTest/WDA controller for the device:

```bash
"$AICO_IOS_ENV/bin/python" -m ios_device \
  --xctrunner io.aiden.aico.WebDriverAgentRunner.xctrunner \
  --port 8896 --task-id ios-device
```

The bridge starts and owns that runner, then stops it on exit. Omit
`--xctrunner` to attach to a WDA instance already running through Xcode or
pymobiledevice3. Add `--udid` when multiple USB devices are attached.
`--probe` checks connectivity and lock state without sending touch/text input
or applying permission rules. With `--xctrunner`, probing also starts/stops WDA.

Copy the direct-device quick actions into this target's Agent data directory
before its first run. These bindings use native Home navigation and touch
gestures. The override replaces the embedded quick-action catalog:

```bash
cp ios_device/quick_actions.json "$AICO_AGENT_DATA/quick_actions.json"
"$AICO_LAB/agent" \
  -dir "$AICO_AGENT_DATA" -addr 127.0.0.1:8080 \
  --device-type iOS --environment-bridge-mode \
  --environment-bridge-endpoint http://127.0.0.1:8896 \
  --benchmark-task-id ios-device
```

The bridge claims its exclusive task lease at startup. Its `/health` response
reports `bridge_type: ios_device`, backend `ios-device`, and `input_available`.
A locked phone remains connected but rejects input. After a USB disconnection
or WDA exit, restore the connection and restart the bridge; requests are never
automatically replayed. Keep the existing Agent endpoint and task ID when
restarting. A timeout may mean input already reached iOS; inspect before retrying.

## Inspect and Select Permission Dialogs

The standalone bridge (without `--link-control`) exposes alerts through WDA, including
notification, location, and camera prompts. Read the exact localized text and
button labels first:

```bash
curl --fail http://127.0.0.1:8896/api/ios/alert \
  -H 'benchmark-task-id: ios-device'
```

The result is `{"ok":true,"data":{"present":false}}` when no alert is open,
or includes `alert_id`, `text`, and `buttons` when one is present. Select a
previously inspected alert using its fingerprint and one exact button label:

```bash
curl --fail http://127.0.0.1:8896/api/ios/alert \
  -H 'benchmark-task-id: ios-device' -H 'Content-Type: application/json' \
  -d '{"alert_id":"FINGERPRINT_FROM_INSPECTION","button":"Allow Once"}'
```

A changed alert returns HTTP 409. A button must appear exactly once. Nested
accessibility aliases are collapsed only when their label, identifier, and
screen bounds match; genuinely ambiguous labels remain unselectable. After
sending a selection, the bridge checks that the alert disappeared or changed.
An unverified selection is an error and is not repeated automatically.
The endpoints require the active task lease, as do screenshot and input calls.
They are bridge extensions; the Agent retains its own normal tool catalog.

## Opt-in Automatic Permission Rules

Without a policy, permission dialogs stay visible for the Agent/user to
inspect and select. To automate known prompts, save an explicit policy and
start the bridge with `--permission-policy /path/to/permissions.json`:

```json
{
  "rules": [
    {
      "text_contains": "“Aico Permission Probe” Would Like to Send You Notifications",
      "buttons": ["Don’t Allow", "Allow"],
      "button": "Allow"
    }
  ]
}
```

Use the actual text and labels returned by your phone, including punctuation
and locale. Include the app name and permission purpose in `text_contains`;
avoid generic fragments such as `Allow`. The entire button list must match,
including duplicate labels (location precision toggles may appear twice).
Order does not matter. Only one matching rule may apply, and the selected label
must be unique. Unknown or ambiguous prompts are left visible.

Policies run before a screenshot is returned, so the normal Agent observation
loop can continue after a known dialog. The bridge records an attempt before
sending input, verifies dismissal, and never retries an uncertain selection.
It permits a fresh occurrence after observing an interval with no alert.
Rules apply to WDA alerts generally; scope them to the intended app and prompt.
There is no blanket auto-accept or real-device entitlement bypass.

## Optional Permission Test App

Build and install the included **Aico Permission Probe** to test notifications,
location, camera, and text input without changing another app's permissions:

```bash
"$AICO_IOS_ENV/bin/python" -m ios_device.setup \
  --team-id YOUR_TEAM_ID --udid YOUR_DEVICE_ID \
  --probe-app --output /path/to/new-probe-build --install
```

The app requests authorization and displays its current states. It does not
capture images, read location, or send notifications. iOS persists permission
choices. Use the app's Settings page to change permissions. Settings changes do
not restore the first-use notification prompt; use a fresh test bundle ID to
repeat first-use permission tests. The bridge does not reset other
applications' permissions.

## Input and Capture Limits

- Screenshots are JPEG at the device's actual pixel dimensions. Normalized
  coordinates map to WDA's logical screen size, including display rotation.
- Taps, double taps, holds, two-point swipes/drags, vertical scrolling, and
  complete single-contact atomic touch programs are supported. Atomic programs
  are limited to 128 actions and 10 seconds; partial drag contacts and
  multi-finger gestures are not supported.
- Native `insert_text` uses WDA Unicode keys after identifying a focused
  accessible text field. Replacement clears that field before typing.
  `keyboard_text` retains the bridge's ASCII contract. Enter, Tab, and
  Backspace/Delete are supported; desktop modifier
  chords and arbitrary physical keys are not.
  Direct iOS text input accepts at most 512 UTF-16 units per request (256
  supplementary-plane emoji or 512 BMP characters). Oversized input is rejected
  before clearing or typing. WDA types at an explicit 60 keys/s, leaving time
  for keyboard synchronization within the 25s WDA and 30s Agent deadlines.
  Mirroring and other backends retain their existing text limits.
- The bridge's `/api/tools/enter_text` requires `text` and a normalized
  `focus: {"x": ..., "y": ...}`. It validates the entire request before tapping,
  inserts the original Unicode once, and reads the same accessible field
  before and after typing. It returns `{"ok": true}` only when the value shows
  the exact insertion or selection replacement, preserving case, emoji,
  literal `%s`, and whitespace. Existing text and placeholder labels alone
  cannot verify delivery. WDA does not expose the caret/selection range, so
  verification requires the changed span between the unchanged prefix and
  suffix to match the entire requested text. Repeated text that makes this
  range ambiguous remains unverified even if the input was delivered.
  A timeout, mismatch, or unavailable readback returns
  `{"ok": false, "suggestion": "..."}` without clearing or replaying input;
  inspect the field before retrying. No additional Enter key is sent.
  Secure fields cannot be verified this way; native `insert_text` remains
  available with independent verification. The Agent's own `enter_text` uses
  native insertion followed by screenshot verification.
- This target's Home binding uses WDA's native `/wda/pressButton` command
  with `name: home`, which also dismisses Spotlight;
  Spotlight first uses the same command, then swipes down on Home. App Switcher
  still uses gesture navigation. Synthetic bottom-edge swipes may scroll an app
  instead of returning Home. Only this target's `quick_actions.json` opts into
  native system navigation; Mirroring, Android, and HID mappings are unchanged.
  The Agent's search/launch flow selects native insertion before clipboard,
  physical-key clearing, or quick pinyin entry. It locates the visible search
  field, including layouts above the keyboard, and replaces its query with the
  original app name. Field lookup, input, or verification failures stop the
  search without replaying the query through physical keys;
  public `enter_text` inserts at the current caret/selection. Direct bridge
  clients may use `insert_text` with `replace: true` to clear old field text.
- WDA can control permission alerts but cannot bypass locked-device security,
  protected authentication surfaces, signing, USB trust, or Developer Mode.
  Unsupported secure surfaces may not expose usable screenshots or elements.

See [Environment Bridge Protocol](../environment_bridge.md) for shared
setup/release, screenshot, and MNK request formats. The optional dependency is
host-only; normal Docker unit tests use a fake WDA transport and do not need
Apple hardware, signing credentials, or pymobiledevice3 installed.
