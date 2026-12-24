---
sidebar_position: 4
---

# Device CLI

The backend Agent uses `device-cli` through a foreground `shell` call.
The CLI forwards actions to the existing [Tools HTTP API](tools-http-api.md).
In realtime sessions a Worker runs the command and receives the screenshot,
not the voice model.

For a single literal foreground command such as `device-cli tap 500 650`
or `device-cli wait 800`,
the Agent can invoke the same scoped controller in process, without launching
a shell, exporting the previous JPEG/PPM or opening a loopback listener.
Device permissions, orientation checks and final observation still apply.
Commands with quoting, expansion, redirection, pipes, a working directory,
PTYs or multiple steps keep the normal shell path. The Agent logs
`shell_timing` (setup, run and finish) and `observation_timing` (stability,
capture, preparation, grounding and compression within finish).

```sh
device-cli tap 500 650
device-cli swipe 500 800 500 300
device-cli type --at 500 650 'Hello'  # tap the field, wait for it to settle, then type
```

If an iPhone in landscape needs its touchpad direction confirmed, choose an
off-center target whose mirror `(1000-x, 1000-y)` is also safe to touch. Add
`--mirror-ok` to `tap`, `double-tap` or `long-press`. For example, run
`device-cli tap 200 500 --mirror-ok` in its own foreground shell. The Agent
skips the stability wait to capture brief visual feedback.

- If the screen reacts at the red ring, run `device-cli orientation-set expected`.
- If it reacts at the blue ring, run `device-cli orientation-set mirror` and retry the intended touch.
- If there is no visible response, try another safe target. The center of the screen is its own mirror and cannot establish direction.

For automatic detection, run `device-cli orientation-probe X Y` on a control
that highlights while pressed. Setting the direction or probing an already
confirmed direction sends no touch and does not count toward `device_no_effect_limit`.

Coordinates are normalized to 0–1000 on both axes. The CLI checks the range
before rounding decimals to the nearest integer (ties up): `493 766.5` becomes
`493 767`. Durations still require integer milliseconds. A foreground shell can
run up to 64 device operations and attaches one final screenshot, without a
collage. Outside a direction check, when UI Grounding is enabled and the detector is
available, that screenshot carries numbered UI boxes and normalized coordinates.

For ordinary UI actions, the Agent checks screen stability
once, just before taking the final screenshot. It uses the same frame comparison
as `wait_for_stable_screen`: by default the screen must stay quiet for 250 ms,
with a 2-second polling timeout. If the screen keeps moving, the Agent still
returns a screenshot and warns that it may show motion. If polling is unavailable,
it takes a normal screenshot. Stability does not prove the target app opened.
A shell that only observes the screen (`look` or plain `wait`) skips this check.
`wait --change` has its own polling budget and does not add a second stability wait at shell exit.
The separate 50 ms pause after a successful `tap` still paces chained input.

On local boards, the Agent can wait up to 10 seconds for HDMI lock before
starting the stability window. For `type --at` it does so before tapping,
so HDMI negotiation does not consume the one-second focus wait.

The backend Agent [loop guard](configuration.md#conversation_settingstermination_policy)
checks for a visible effect once per shell. It compares the unmarked final
screenshot with the first action's existing baseline, falling back to the
previous unmarked frame in this run. On supported DMA captures Frame Service
provides color sums and tap feedback samples from the unmarked crop. If those
are absent or incompatible, the Agent compares the original JPEGs. It takes no extra screenshots. The
caption includes `screen_changed` when comparable. The guard ignores status
bar and pointer movement, but counts even a single changed grid block or
feedback around a tap as progress. Missing images, an unsettled final screen
and a held drag do not count as ineffective input. A visible change alone
does not confirm task completion.

A shell command that runs `device-cli` defaults to a 120-second timeout instead
of 30 seconds, so app launch and URL fallbacks can finish.
Split calls when the next step depends on the current layout. If a chain fails
or times out, inspect the final screen before retrying:
earlier operations may already have run. The orientation check can still reject
an input before dispatch if the display has turned since the Agent saw it.

- `device-cli type --at X Y TEXT` taps the editable field at X Y, waits until
  the screen is stable (at most 1 second), and enters the text. `device-cli type
  TEXT` uses the field that is already focused. Both choose the route like
  `enter_text` without `route`: native insertion when the environment provides
  it, otherwise the Phone Bridge clipboard when it is usable, otherwise HID/IME.
  Native insertion and the clipboard route verify the field. When the previous
  action was a tap, verification uses that point as the field location without
  tapping it again. Another UI action, an App data command, or 30 seconds
  clears that point. Only the tap of the same `type --at` is repeated, after an
  iOS Bridge flow switches apps and back.
- `device-cli app type TEXT` forces the Phone Bridge clipboard route. It
  writes the requested text or confirms the prepared clipboard before sending the paste shortcut to the focused
  field, then verifies the field. It does not fall back to device typing. The foreground
  shell still attaches its normal final screenshot. If the paste fails or cannot
  be verified and the text may already be present, inspect the screen before
  retrying. On iOS
  without PiP, this command needs a recently prepared matching clipboard and a usable direct clipboard read route.

Use `device-cli type` for text entry. Use `device-cli app type` only when a
task requires the companion App paste route. For multiline text, use one
single-quoted shell argument with literal line breaks. In the shell tool's JSON,
for example: `{"command":"device-cli type --at 500 600 'First line\nSecond line'"}`.
Do not use Bash-style `$'...'` quoting or send literal `\n` as part of the text.

App data commands also support BLE Wake or the return entry where the
underlying Bridge action supports it.
Without an active shell scope, the executable accepts `--url` to target a
daemon directly (default `http://127.0.0.1:8080`).

`drag` runs both phases on the controller. A failed or canceled shell that
started but did not release a contact attempts to release it at its origin.
A successful `drag-start` intentionally leaves it held for a later
`drag-release`. Direct HTTP drag retains its existing verification behavior.

## Command help

Run `device-cli --help` to list commands. Add `--help` immediately after a
command, group, or action for focused usage, for example
`device-cli app contacts --help` or `device-cli app calendar create --help`.
Help prints to stdout and does not contact the daemon. A rejected command
also prints the closest matching usage on stderr, so the Agent can correct it
without a separate `--help` call. To pass `--help` as literal text, use
`device-cli type -- --help`, `device-cli type --at X Y -- --help`,
`device-cli app type -- --help`, or `device-cli app clipboard write -- --help`.

## Exit status and stdout

If foreground shell output contains a NUL byte, the Agent keeps complete,
valid UTF-8 lines before the first line containing NUL and replaces the rest
with a notice.
Use `file` to identify the file type and `hexdump -C` to inspect the contents
in hexadecimal and ASCII.

Background shells apply this filter only to unread output. An earlier poll
may already have returned part of a line before the process writes a NUL on
that line. The notice appears once. Later polls still report process status
but return no further output from that session.

Polls keep UTF-8 characters intact. If the first character exceeds the
requested byte limit, the poll returns that whole character.

Exit status `0` means the command succeeded. Failures exit nonzero and report
an error on stderr. A successful action may still need visual verification.
Stdout carries the result, not the success status:

| Result | Stdout |
| --- | --- |
| No data, only an acknowledgement | Nothing (for example `wait`, successful taps, typing, and clipboard writes). |
| One string field | The string itself, without JSON quotes or an added newline (for example clipboard text or a newly created event ID). |
| One non-string field | The JSON value alone (for example the array from `app calendar query` or `app contacts query`, including `[]` for no matches). |
| Multiple data fields | A JSON object (for example the route and action details from `quick`). |

The CLI omits `ok` and the internal `restored_from_return_entry` flag from
structured results. `look --save` prints the saved JPEG path on its own line. The
Tools HTTP API retains its existing response format.

## Companion app data

These commands check the available transport and permissions for the requested
operation and do not attach a screenshot.

```sh
device-cli app clipboard read
device-cli app clipboard write 'Hello'
device-cli app calendar query --from 2026-11-23T00:00:00+08:00 --to 2026-11-24T00:00:00+08:00
device-cli app calendar create --title 'Team sync' --start-at 2026-11-23T09:00:00+08:00 --end-at 2026-11-23T09:30:00+08:00
device-cli app calendar delete --event-id EVENT_ID
device-cli app contacts query --query Alice --limit 5
device-cli app contacts create --name Alice --phone-number '+15550100'
device-cli app contacts update --contact-id CONTACT_ID --organization 'Example'
device-cli app notification send --title Reminder --body 'Check the calendar' --sound=false
device-cli app location get --accuracy coarse
device-cli app health query --metric steps --metric sleep --from 2026-11-17T00:00:00+08:00 --to 2026-11-24T00:00:00+08:00
```

Clipboard reads write only the clipboard text to stdout, without adding a
newline. An empty clipboard produces no output and exits successfully. A failed
read exits nonzero and reports the error on stderr. To capture the result in a
shell variable, check the assignment's exit status before using it, and pass
the value back as a quoted argument. Shell command substitution itself removes
trailing newlines, even though the CLI preserves them in stdout.

Calendar, contacts, and notification sending use named flags, not JSON.
For calendar queries, `--start` aliases `--from` and `--end` aliases `--to`.
Specify each bound once.
Repeat `--phone-number` or `--email` to supply multiple contact values.
Calendar times and notification `--schedule-at` use RFC3339 with a timezone.
Omit `--schedule-at` to send immediately. Confirm event details before creating
or deleting events.
The model uses these commands instead of direct clipboard, calendar, contacts,
and notification-send tools in Device CLI mode. The underlying Bridge handlers
remain available to the CLI, Tools HTTP API, and legacy mode. Notification
queries still use `bridge_notification` with
`action=query` to read the board's notification ring. Top-level `open` and `url`
keep their existing routing and UI fallbacks.

## Keyboard shortcuts

`device-cli key meta+a` and `device-cli key meta a` both press Meta and A
simultaneously: all keys of one `key` command form a single chord. Use separate
`key` commands for a sequence. Multiple modifiers are supported, for example `key ctrl+shift+tab`.
For platform-specific actions such as Select All, prefer `device-cli quick select_all`.
An unknown key or malformed chord makes the CLI exit nonzero. In an Agent shell,
a failed `key` request also marks the tool result as failed, even if a pipe or a
later successful command masks the CLI exit status. Use `&&` without a masking
pipe when the next action must not run after a failure.

## Viewing and saving screenshots

```sh
device-cli wait 0                                      # Attach the final shell screenshot without a delay
device-cli wait --change 1500                          # Wait up to 1.5 s for a screen change to settle
device-cli look --region 100 200 900 800               # Also attach a detail crop of that region
device-cli look --save                                 # Save a JPEG in /tmp instead
device-cli look --dir /tmp --region 100 200 900 800     # Save a cropped JPEG
```

In a foreground Agent shell, `look` attaches the final shell screenshot, like
`wait 0`. With `--region X1 Y1 X2 Y2`, the result also carries a crop of that
region from the full-resolution capture, so the Agent can read small text
without a second tool call. The corners use normalized coordinates
(0–1000), and tap coordinates still come from the full screenshot.
`--save` (or `--dir DIRECTORY`) saves a JPEG instead and prints its absolute
path; the directory must already exist and be writable, and `/tmp` is the
default. The Agent can inspect a saved JPEG with `read_image`. Outside an Agent
shell, `look` always saves a file.
`wait N` pauses for a fixed duration in milliseconds (0–30000; default 2000).
It does not poll for screen stability or capture intermediate frames. In a
foreground Agent shell, the usual final screenshot is captured at shell exit.
Standalone plain `wait` only sleeps and does not contact the Agent.

Use `wait --change [milliseconds]` on its own if the last screenshot still
shows a transition or a pending load. If the target is ready, proceed without
waiting. For a fresh image without waiting, use `look`. Reserve plain `wait`
for an intentional fixed delay.

`--change` uses the same range and default as `wait`, but the duration is a
maximum polling budget, including settling. The Agent compares fresh compact
brightness grids against the previous unmarked observation, including changes
that occurred while the model was thinking. Standalone `--change` contacts
the daemon and uses its first fresh sample, as does an Agent without a usable
reference. The comparison skips the status bar, known pointer positions and
small persistent animations. More than 1% of blocks must differ, and the
screen must then remain quiet for the configured stability interval.

The command prints JSON, for example
`{"changed":true,"stable":true,"timed_out":false,"elapsed_ms":360,"samples":5}`.
`changed` describes the last sample relative to the reference, not whether
the preceding action succeeded. A quiet but unchanged screen times out with
`changed=false`. `samples` counts usable fresh frames in this wait. If a
positive budget expires with no usable frames, `samples` is `0` and `reason`
is `capture_unavailable`. In that case `changed=false` means **unknown**, not
unchanged. A zero budget skips polling. A timeout is not an error. The Agent shell still attaches
one final screenshot, with grounding if enabled; that capture is outside
`elapsed_ms`. Standalone `--change` prints the result without saving an image.

## ConAct and Skill-UTG

ConAct and Skill-UTG are always enabled for backend Device CLI runs with a
device, including environment-bridge runs such as MobileGym. The standalone CLI
and headless or scripted benchmarks run without ConAct
and Skill-UTG.

- **`fold_subtask`** records verbatim facts and the next goal at an explicit
  subtask boundary. It replaces the active subtask with those facts and one
  new device screenshot, while keeping the original conversation revision on
  disk. It preserves user messages and attachments. At least one dispatched UI
  action is required since the last boundary. When ConAct is enabled, the
  system prompt directs the Agent to fold after a verified visual subtask is
  complete when another goal remains; no action-count reminder is used. A
  separate fallback retains the newest six screenshot observations when the
  count reaches fourteen. Existing provider-overflow and hard input-budget
  safeguards still apply.
- **`utg_search` and `utg_goto`** return lookup results and route guidance, not
  device actions. The graph separates `nav`, `create`, `edit`, `commit`,
  `cancel`, and `delete` edges. A default route uses only navigation edges;
  non-navigation guidance requires an explicit final-hop intent. App launches,
  Home actions, and taps can establish navigation edges. For taps, reflection
  must identify a change of screen without another effect such as saving or
  deleting data. The Agent must verify landmarks on the live screen before
  acting. When landmarks
  are available, the Agent includes a short list in the initial state message
  when a conversation starts. It is not repeated in later turn-state messages.
  Successful memory
  calls use a separate bounded allowance, not the normal action-iteration limit.

After a run produces its final answer, UTG can make one best-effort background
reflection request with a 30-second timeout. The task can finish while reflection
runs. Overlapping reflections on the same Agent are skipped. Reflection uses a
snapshot of the finished transcript and a bounded ledger of individually
attributable controller transitions. A first action can be learned when the
current user request or steering update includes a device screenshot and the
action produces a new observation. A missing initial screenshot is not
replaced with an earlier turn's screenshot. Chained UI actions are not
learned as individual edges.

Skill-UTG can learn landmarks for any app without prior registration. Labels
combine a stable app identifier with a screen category, for example
`zhihu_main` and `zhihu_detail`. Screen categories and guidance still use a
fixed vocabulary. Labels, guidance and coarse screenshot fingerprints are
stored under `<config-dir>/memory/skill-utg/<platform>.json`, scoped to the
local Agent profile and target platform. It does not store raw screenshots or command
arguments in the graph. The local graph is available in environment-bridge
runs as well as native runs; use separate Agent profiles for unrelated targets
or sensitive work. This
implementation does not automatically return to a home screen or execute a
suggested graph route.

The Agent web UI's debug link opens `/debug`. Use **Coordinate** to inspect a
screenshot or send a normalized tap, and **UTG** (`/debug#utg`) to inspect the
saved landmarks, transitions, and tips. The UTG tab is read-only and matches
against an existing recent screenshot, if available; refreshing it does not
capture the screen or send a device action.
