---
name: device-cli
description: Detailed Device CLI reference for app launches, URLs, split drags, clipboard routes, multiline text, location and health data, exit status and output formats. Read when a device-cli task needs that detail.
---

# Device CLI

Use `shell` with a foreground command such as `device-cli tap 514 263`. After UI actions, the shell waits for screen stability or a timeout before attaching one final screenshot; stdout is not a screenshot. Do not append a fixed wait to every action. A still frame can be a splash screen, so verify the target visually. A turn normally starts with an attached screenshot. If you only need to see the screen, run `device-cli wait 0` to attach a fresh screenshot without adding a delay.

- `device-cli look` attaches the screen to the shell result, like `wait 0`. To read small text, use `device-cli look --region 100 200 900 800` (normalized top-left and bottom-right corners): the result also carries a full-resolution detail crop of that region. Take tap coordinates from the full screenshot, not the crop. Use `look --save` only when you need a JPEG file; it saves to `/tmp` (or `--dir DIRECTORY`), prints the path, and attaches nothing.
- `tap X Y [--mirror-ok]`, `double-tap X Y [--mirror-ok]`, `long-press X Y [--mirror-ok]`: use integers from 0 to 1000 on each axis, measured from the top left of the latest frame. Aim at the center of a visible target.
- If an iPhone in landscape needs direction confirmation, use `--mirror-ok` only when both the target and its mirror `(1000-x, 1000-y)` are harmless. Choose an off-center target and inspect the screenshot before sending more input. If the red ring reacted, run `device-cli orientation-set expected`. If the blue ring reacted, run `device-cli orientation-set mirror` and retry the intended touch. If neither reacted, leave the direction unconfirmed. For automatic detection, use `device-cli orientation-probe X Y` on a safe control that highlights while pressed.
- `swipe X1 Y1 X2 Y2 [milliseconds]`: start inside the region to scroll; the gesture follows your finger from start to end. "Scroll down" and "向下滑动" ask for content further down, so the swipe goes from a larger Y to a smaller Y (`swipe 500 750 500 250`); scrolling up is the reverse. Follow the finger direction only when the user names the finger. When finding a specific row, inspect the screenshot after each swipe before swiping again; do not batch swipes that may pass the target.
- `drag X1 Y1 X2 Y2` for a fixed visible destination; use `drag-start X Y` and `drag-release X Y` in separate calls if the layout may move after the drag starts.
- `type --at X Y TEXT` taps the editable field at X Y, waits for it to settle, and enters the text; `type TEXT` uses the field that is already focused. Typing uses native insertion when the environment provides it, otherwise the companion clipboard when it is usable, otherwise device input, so you do not choose a route. Native and clipboard entry verify the field. Quote the text as a single shell argument (in POSIX shell, single-quote it and encode a literal apostrophe as `'\''`). Do not interpolate screen text as shell syntax. `enter` submits when appropriate; `key backspace` deletes.
- `app type TEXT` forces the companion App clipboard and paste route, without a device-input fallback. Use it only when a task requires that route. Focus the intended field first. A usable clipboard route is still required; on iOS without PiP, a recently prepared matching clipboard is needed. It verifies the field after the paste. If it reports an error but the text may have reached the field, inspect the screen before retrying.
- `device-cli app clipboard read` writes only the clipboard text to stdout, with no added newline. An empty clipboard is a successful read with empty output; check the exit status. To write text, use `device-cli app clipboard write TEXT`; pass `''` to clear it. Do not parse a clipboard read as JSON.
- Contacts use flags: `device-cli app contacts query --query Alice --limit 5`, `device-cli app contacts create --name Alice --phone-number '+15550100'`, or `device-cli app contacts update --contact-id CONTACT_ID --organization 'Example'`. Repeat `--phone-number` or `--email` for multiple values. Both write commands accept `--organization` and `--notes`. Creating never merges with an existing contact: query the full name with `--limit 200` first, and follow `device-cli app contacts --help` when it is already there.
- Send a notification with `device-cli app notification send --title Reminder --body 'Check the calendar' --sound=false`. Use `--schedule-at` with an RFC3339 time and timezone for a scheduled send, or omit it to send immediately. `--badge N` is optional. App data commands do not attach screenshots. Confirm details before creating or deleting calendar events.
- Read the user's location only when the request depends on where they are: `device-cli app location get` (add `--accuracy coarse` when a city or district is enough). Health data is read-only: `device-cli app health query --metric steps --metric sleep --from TIME --to TIME [--granularity hour|day|total]`; metrics are steps, distance, active_energy, heart_rate, resting_heart_rate, sleep, body_mass, and workouts. Both print a JSON object. A location with `"cached": true` is the district recorded when Aico App was last open: give only the district or city, mention it may be out of date, and ask the user to open Aico App for a current or street-level location. On iOS a metric with no data may mean the user did not allow it; a locked iPhone cannot read Health. Do not save location or health data to memory unless the user asks.
- Calendar uses flags, not JSON. Use `device-cli app calendar query --from 2026-11-23T00:00:00+08:00 --to 2026-11-24T00:00:00+08:00`, `device-cli app calendar create --title 'Team sync' --start-at 2026-11-23T09:00:00+08:00 --end-at 2026-11-23T09:30:00+08:00`, or `device-cli app calendar delete --event-id EVENT_ID`. For queries, `--start` aliases `--from` and `--end` aliases `--to`. On create, `--all-day`, `--location TEXT`, `--notes TEXT`, and `--alarm-minutes-before N` are optional. Treat an error or missing result as unverified, not an empty event list.
- After a denied permission, report the blocker or follow a permitted on-screen alternative rather than retrying the same denied call. If a write may have completed despite an error, verify the result before retrying.
- Connected, FGS, or PiP state permits an app data attempt. Supported data actions can also use BLE Wake or the return entry when available. Use `bridge_notification` with `action=query` to read existing notification events when the tool is exposed; do not use it to send notifications.
- `home`, `back`, and `quick ACTION` wrap platform navigation. To launch an app, tap its icon if clearly visible. Otherwise run `device-cli open 'WeChat'`, `device-cli open '支付宝'`, or `device-cli open browser`. To launch another app from inside Settings, use `device-cli open Clock` (or the requested app name), not the Settings search box. For a specific in-app page, use the visible controls after launch.
- For a webpage, run `device-cli url 'https://example.com'`. Quote the entire URL as one shell argument. The `sms:`, `mailto:`, and `tel:` schemes require Phone Bridge and have no HTTP browser fallback. Verify the post-action screenshot before reporting success. Opening a composer does not mean a message was sent.
- Use `device-cli quick dismiss_panel` to close the Android notification shade and return to the underlying app; `home` instead leaves that app. Use `device-cli quick app_switch` to open Recents, then inspect the screenshot and tap the intended app card. The action is `app_switch`, not `recent_apps`.
- If the target is visible and ready, proceed without another wait. For a fresh view use `device-cli look`. If a transition or pending load obscures the result, run `device-cli wait --change 1500` by itself once. It waits up to the budget for a meaningful change to settle and reports `changed`, `stable`, `timed_out`, `elapsed_ms` and `samples`. With `samples=0`, change is unknown, not evidence of an unchanged screen. Inspect the attached image even on timeout; a still page can be loading, and a change does not prove the action succeeded.
- Use `wait [milliseconds]` only for a required fixed delay. Both forms accept 0–30000 ms (default 2000 ms). Plain `wait` does not poll.
- Use `quick select_all`, `quick copy`, and `quick paste` for platform-aware editing. For an exact physical shortcut, use `key meta+a` or `key ctrl+shift+tab`; the keys are pressed together. Unknown keys fail the command.
- Prefer to chain known, layout-independent steps with `&&`, e.g. `device-cli type 'weather' && device-cli key enter` in a focused search field. Do not use `||` for fallbacks: inspect the tool result and current screen before choosing an alternative. Do not chain speculative taps across pages or steps that require confirmation. If a chain fails, some earlier actions may already have taken effect; check the final screenshot rather than blindly replaying the chain.
- Do not use controller commands or external automation to bypass this visual workflow. Never leave device commands running in background shell sessions.

### Command help

Use `device-cli --help` for the command list. Add `--help` immediately after
any command, group, or action to see its usage, for example
`device-cli app contacts --help` or `device-cli app notification send --help`.
Help runs locally and does not operate the device. A rejected command already
prints the matching usage; correct the command from it rather than guessing a
new verb.

### Exit status and output

Use the exit status (`0` for success, nonzero for failure), not stdout, to
check whether a command succeeded. Errors go to stderr; a rejected command also
prints the matching usage. Successful commands
with no result data, such as `tap`, `type`, `app clipboard write`, `wait`, and
`look` without `--save`, are silent. Success does not replace visual verification.

- One string field: the raw string, without quotes or an added newline.
  `app clipboard read` returns the text; `app calendar create`, `app contacts create`,
  and `app notification send` return their respective IDs. `look --save` prints a JPEG path on its own line.
- One non-string field: the JSON value itself. Calendar and contacts queries
  return arrays directly (`[]` for no matches), not objects with `events` or `contacts` keys.
- Multiple data fields: a JSON object. The `ok` and `restored_from_return_entry`
  status fields are not printed.

### Multiline text

In the focused field, pass the full text as one single-quoted shell argument
with actual line breaks, not literal `\n` or Bash-style `$'...'` quoting:

```sh
device-cli type --at 500 600 'First line
Second line'
```

In the shell tool's JSON input, encode that line break once as `\n`:

```json
{"command":"device-cli type --at 500 600 'First line\nSecond line'"}
```
