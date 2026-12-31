---
sidebar_position: 20
---

# Proactive Feed

The proactive feed is a background task that looks for things the Agent can move forward for the user, mostly by putting information together, and publishes them as feed items. Each item can also be sent to the phone as a notification. The companion App lists the feed through the [HTTP API](#http-api).

The implementation is in `internal/feed` (the store, the notification frequency policy and the run state) and `internal/agent/proactive_feed*.go` (material, evaluation, scheduling and delivery).

## When an evaluation runs

The board runs feed evaluations and pre-send refreshes as silent [Background tasks](foreground-background-agents.md). Memory maintenance uses `Recap` and can run alongside both. Starting a foreground task or a Realtime voice session pauses idle memory maintenance but leaves the feed running.

The board runs one evaluation at a time. If a reminder falls due during an evaluation, the board can refresh and send it while the evaluation continues. If both are due at the same check, the board handles the reminder first. Disabling the feed, changing phone source switches or clearing the feed cancels a running evaluation.

- **Regular check.** The board checks for new material 4 hours after the last check started. If nothing has changed, it records progress and skips the model.
- **Automatic retry or follow-up.** If collection fails, a temporary error interrupts evaluation, some items fail to save, or an item or record limit leaves work unfinished, the next check is due 30 minutes from the start of that run. It can call the model even without new material.
- **Full evaluation.** The first check on a fresh installation is a full evaluation. After a full evaluation succeeds, the next one is due 24 hours from the start of that run. Intermediate checks leave that deadline unchanged. When both checks fall due together, the board runs one full evaluation. It calls the model even without new material and includes health data if shared.

Full evaluations can consider [discoveries](#discoveries) whenever quota remains. Regular checks and their retries and follow-ups also require new conversation, changes to `user.md` or `now.md`, or new or revised memories. Changes to calendar, location, health or notification facts alone do not qualify. All evaluations share the same daily quotas, including manually requested full evaluations.

Saving a conversation message or editing `user.md` or `now.md` leaves the schedule unchanged. At the next check the Agent compares the conversation cursor and document contents with the last saved progress. For example, after a 10:00 check, a conversation at 10:15 and a memory update at 10:30 are reviewed together at 14:00 unless a full evaluation or automatic follow-up is due sooner. A notification due at 11:00 can still be refreshed and sent at 11:00.

The board publishes items only after the model finishes with `DONE`. After three consecutive definitive failures on the same material, the next check drops it. A definitive failure or a drop consumes a due follow-up. An outage leaves the failure count unchanged. If saving an item fails for a reason other than a deleted `dedupe_key`, the board keeps the items already saved and retries with the previous progress.

If the Agent cannot read a required conversation revision, it keeps the previous cursor and retries collection in 30 minutes. If it cannot save evaluation progress, it keeps the progress and next deadline in memory until the next successful write. A restart before then restores the last saved state.

The board uses two timers to wake for the next check.

- While the board is awake, a timer runs. It is capped at 5 minutes so that a wall-clock jump is noticed.
- While the board sleeps, the hidden `feed` system routine sets the MCU wakeup countdown (see [Schedules and Routines](schedules-and-routines.md#system-routines)). While an evaluation runs, a wake-up 30 minutes ahead is kept in case the board is suspended before it finishes.

After waking, every step re-checks against the wall clock. If the last check is more than 5 minutes ahead of the current time, a check is due immediately. If the last full evaluation is more than 5 minutes ahead, the next check runs a full evaluation.

## Material

Each evaluation sees the following:

| Material | Scope | Counts as new |
| --- | --- | --- |
| Conversation | The conversation after the feed's own cursor, in order: the user's messages and the assistant's text replies, each reply shortened to 300 characters. Tool calls are left out. It keeps the latest 40 user messages with the replies between them. This is the voice conversation in Realtime mode. Messages that context compaction removed since the last evaluation are read from the earlier session revisions. Compaction summaries, scheduled-task prompts and the replies to them are skipped. The replies show what was already answered or done, and let the evaluation reuse what the assistant found. | Only a new user message |
| `user.md`, `now.md` | Full text for context. Regular checks also receive added or revised entries in `document_changes`. | When either changed |
| Saved memories | Records added or revised since the last evaluation, at most 30. Records over the limit stay new and are shown by a follow-up evaluation 30 minutes later. | Yes |
| Notification facts | Facts written by [Notification Memory](notification-context-memory.md) that are new, or that expire within 48 hours. At most 30, new facts first; the same follow-up applies. | When new or revised |
| Calendar | Up to 30 events in the next 48 hours (`calendar_query`), reduced to id, title, start, end, all-day and location | When the events changed |
| Location | A coarse fix (`location_get`), reduced to city and district | When the city changed |
| Health | Full evaluation only: 7 days of daily sleep, steps, workouts and resting heart rate, plus the latest weight and its 30-day change (`health_query`, two calls) | Never |
| Schedules | The user's reminders and scheduled tasks still to run, at most 20, with their real times. They show what is really set, whatever the assistant said in the conversation. | Never |
| Existing items | The newest 20 live feed items with full text, topic and eligible per-item feedback | Never |
| Feed preferences | `feed_preferences` aggregates eligible feedback from the past 30 days by kind and topic across all items | Never |

The board reads phone data itself; the model has no phone tools. A phone source is read only when both of these hold:

- The App reports it in `connected_apps`.
- Its toggle in `[memory_settings.proactive_feed.sources]` is on.

The instructions for the model describe only the phone sources this evaluation has. When the user disconnects a source in the App or turns off its toggle, items that cite it stay in the feed. The board skips system notifications for those items. If the App is already in the foreground when delivery is due, it displays the feed as usual and the board marks the item `in_app`.

When an evaluation needs phone data, the board can wait up to 60 seconds for the phone and its source report. The App's last reported `connected_apps` and time zone survive an Agent restart in `<config_dir>/phone-bridge/companion.json`. While the WebSocket is disconnected, the board can use that report if the App can still receive commands in the background. After a WebSocket reconnect, the board waits for a fresh report before reading phone data. If none arrives in time, the evaluation continues without phone data.

Phone reads share a 40-second budget and never bring the App to the foreground. A failed read marks that source `unavailable` for this evaluation.

The board sends reduced phone snapshots to the configured model. The feed's run state stores only hashes of those snapshots to detect changes. Saved items can contain details from the snapshots and references to their sources. With [`log_raw_http`](configuration.md#advanced_settingslog) enabled (the default), model request logs can also contain the snapshots.

## Evaluation tools

Evaluations and refreshes can use the same read-only tools when registered on the board. These are `recall_memory`, `recall_session_chunks`, `web_search`, `web_scraper` and `weather`. The board binds the following three tools only for the current evaluation and schedules the next check itself.

| Tool | Effect |
| --- | --- |
| `feed_list` | Lists the 20 newest live items and the items staged in this run |
| `feed_publish` | Stages up to 10 items per evaluation. Reusing a `dedupe_key` updates the matching live or staged item and preserves its original `kind` and first concrete topic. |
| `feed_remove` | Stages removal of an existing item whose date has passed or whose matter is confirmed completed or cancelled, without recording a user dismissal. |

If the model tries to stage an eleventh distinct item, the board rejects it and schedules a follow-up in 30 minutes. After `DONE`, the board saves the staged items and keeps the material for that follow-up. If the original evaluation was a full evaluation, the follow-up is also a full evaluation. If the same material exceeds the cap again, the board marks it as evaluated and stops scheduling follow-ups for that item limit.

`feed_publish` also rejects the following inputs.

- A citation of `calendar`, `location` or `health` when that source was not read in this run.
- A `web` source without a URL, or with a URL that did not appear in the material or the lookups of this run.
- A discovery outside the limits below (see [Discoveries](#discoveries)).
- A missing `feedback_topic` or a topic that does not match the item kind. Use `unclassified` when no topic fits.
- A missing `dedupe_key`. Every item needs one, so that a retry of the same material updates the item instead of adding a copy.
- An invalid `timing`, or `event`/`deadline` without `happens_at`.
- A malformed time, an expired item, or an ordinary item whose notification would not come before `expires_at`.
- A title or body with a relative day such as "tomorrow", once per item. The same words can be part of a name, so the item is accepted when it is published again.
- An item over the limits: title 80 characters, body 2000, 1–10 sources.
- A `dedupe_key` the user deleted (see [Items](#items)).

### What the evaluation publishes

An evaluation can publish zero to ten items. Coverage of individual events depends on the model. Its instructions guide which items to propose.

- Cover calendar events and dated plans such as trips, appointments and deadlines. Update an existing item when needed and respect dismissals.
- Combine related matters, such as two plans that overlap.
- Check the user's actual reminders. Skip a reminder that already meets the user's request. If the times disagree, show both times.
- Use other material only when it can save the user work or help them avoid missing something.

During a **full evaluation**, the model also checks what has become actionable as time has passed. It works back from open plans and deadlines in the user's time zone, giving priority to steps that cannot wait another four hours. For example, a flight booking may be unchanged while check-in has just opened. The model should verify the timing, compare it with existing reminders and update the same item only if the facts or next action have changed. It can remove an existing item with `feed_remove` when its date has passed or it is clearly completed or cancelled. Missing information alone does not establish a cancellation. The review can end without publishing anything.

Before writing, the model is asked to recall the user's plans, look up missing details and check the weather when it affects an outing. Routine tips follow `weather_advice` preferences. Travel disruptions and actual risks always take precedence. It should verify facts the user will act on against the source page. For a procedure, useful details include steps, documents, cost, duration, location and the latest date to start. If only earlier information is available, it should name the year. If a lookup fails, it should omit uncertain figures, dates and local rules.

The writing instructions ask the model to lead with the time, place and action, preserve details such as pickup codes and booking numbers, and use dates and weekdays because delivery may be delayed.

The model gives the facts of the matter: its kind (`timing`: `event`, `deadline` or `now`), when it happens (`happens_at`, a time or only a date), how many days the user needs to prepare (`prepare_days`), and how long before it the user has to act (`lead_minutes`). The board derives the notification time from them:

| Matter | Notification |
| --- | --- |
| `now`, such as a conflict to resolve, or no `happens_at` | Now |
| Needs days of preparation | 20:00 on the day the preparation starts |
| A deadline, or an all-day matter | 20:00 the evening before. If that time has passed and the item has yet to be delivered, use 08:00 on the day for all-day items and deadlines after 08:00 |
| An event before noon | 20:00 the evening before |
| An event later in the day | 2 hours before, or `lead_minutes` when that is longer |

A new item whose planned notification time has passed is due immediately. The [notification rules](#notifications) determine when it can be sent.

### Discoveries

A **discovery** (`kind: "discovery"`) suggests something the user did not ask for but might enjoy, such as a nearby event. A full evaluation can draw on any known interest or life fact. A regular check can use only new evidence in `new_conversation`, `document_changes` or `memory_changes`. Without that evidence, the model must skip the search. The model must never infer interests from health data or past whereabouts, or repeat an answer to a question the user just asked.

The board compares line fingerprints across both documents. Deleting, reordering or moving entries between files adds no discovery evidence. If an older state has only a combined document signature, the first check establishes a baseline without treating existing entries as new.

Both quotas use the **notification day**. From 20:00 local time onward, new discoveries count toward the next day. For example, discoveries published at 23:50 and 00:10 share the next morning's quota. Only the first can notify at 10:00.

- Each evaluation can add at most one discovery. The daily limit is **3 new discoveries**, or **1** when `feed_preferences.discovery.overall` is `less`. Updates use no quota. Deleting an item restores no quota.
- If a live discovery expires at or before the next notification window, it stays in the feed with status `skipped`. It uses one publication slot and leaves the notification slot available.
- The first eligible discovery per notification day reserves the notification. Further discoveries appear in the feed with notification status `skipped` and reason `daily discovery notification limit reached`. Corrections cannot requeue either kind of skipped notification.
- `feed_publish` rejects new discoveries on an `avoid` topic. Corrections to existing discoveries remain possible.
- Each discovery must cite a web page and have an end time (`happens_at` or `expires_at`).
- Delivery runs from 10:00 until 20:00 local time. Outside these hours, even a delayed notification waits until 10:00. Discoveries respect the notification frequency, but a notification containing only discoveries does not count toward it.

The board records the notification day and both counts in `feed/run-state.json` at publication. An older file with only `last_discovery_at` counts as one discovery and one notification for the corresponding day.

An evaluation may run up to 24 model iterations within 5 minutes.

## Items

```json
{
  "id": "feed_…",
  "created_at": "2026-12-21T10:00:00Z",
  "updated_at": "2026-12-21T10:00:00Z",
  "title": "Tue 12/22 09:40 CA925 to Tokyo",
  "body": "CA925 departs 09:40 from PVG T2…",
  "emoji": "✈️",
  "kind": "ordinary",
  "feedback_topic": "travel_prep",
  "feedback": null,
  "priority": "normal",
  "dedupe_key": "trip:2026-12-22:tokyo",
  "sources": [{"type": "memory", "ref": "mem_123"}, {"type": "calendar", "ref": "e1"}],
  "expires_at": "2026-12-22T12:00:00Z",
  "notify_at": "2026-12-21T12:00:00Z",
  "refresh_before_notify": true,
  "notification": {"status": "pending"},
  "trigger": "scheduled",
  "run_id": "…"
}
```

`emoji` is one emoji the model picks for the subject of the item. The board drops a value that is not a single emoji, and an update without one keeps the previous emoji. Items without `emoji`, such as those from older firmware, show an icon for their source.

Every item includes `kind`. Its value is `ordinary` for ordinary items and `discovery` for [discoveries](#discoveries). If `feed_publish` omits the field when creating an item, it defaults to `ordinary`. The board reads older items without the field as `ordinary` and writes it on the next save.

The `trigger` field is `scheduled` for a regular check, `recheck` for an automatic retry or follow-up, or `daily` for a full evaluation.

The board stores items in `<config_dir>/feed/items.json` and evaluation progress in `<config_dir>/feed/run-state.json`. The feed keeps up to 200 items. Expiration depends on the time fields the model provides.

- An explicit `expires_at` takes precedence.
- With only `happens_at`, a deadline with a specific time expires at that time. Other items expire at the end of the specified day in the device time zone.
- With neither field, the feed retains the item for 30 days after its last update.

Reads exclude expired items immediately, even when the feed is disabled. The next cleanup removes them from storage.

When the user deletes an item, or clears the feed, the feed remembers each deleted item (its `dedupe_key` and title) until the item would have expired, or for 30 days when it had no `expires_at`. At most 50 are kept. Evaluations see them as `dismissed_items` and are told not to publish the same matter again, and `feed_publish` rejects a deleted `dedupe_key`.

Clearing the conversation history (`/api/clear`) clears the feed, feedback, deleted-item records and run state. So do clearing all memory (`/api/clear-all`, the Config Web memory reset), the handoff reset and the configuration reset. Each also moves the `feed` routine to the next regular check, or cancels it when the feed is disabled. A manual run requested from the debug page that has not started yet is dropped, and the debug page's run history is cleared.

## Feedback and preferences

In **For you** in the Agent Web UI, select Like or Dislike to react. Select the same button again to undo. The item stays visible. Older items without `feedback_topic` default to `unclassified`.

The model sees authorized feedback on the 20 newest live items, including unclassified items. Feedback on an unclassified item applies only to that item until a content update assigns a concrete topic. It can then contribute to `feed_preferences` for the rest of the original 30-day window.

Once a reaction is 30 days old, the board excludes it from model input and preference scoring. The reaction stays stored and visible while the item is live. If a discovery still has a Dislike, updating the same item ID cannot requeue its notification, even after 30 days.

The board saves reactions immediately and applies current source permissions at the next model evaluation. Feedback does not trigger an extra evaluation. Required actions, deadlines and risks take precedence. On updates, individual feedback takes priority over topic preferences. When `discovery.overall` is `less`, the model should add a discovery only for a strong match. See [Proactive Feed Feedback](proactive-feed-feedback.md).

Deleting one item removes its feedback. After list clearing, expiry, eviction or Agent removal, the board keeps up to 100 of the most recent classified reactions still within the window. **Reset feedback** clears all reactions and keeps items, dismissals and delivery history.

## Notifications

The board [calculates `notify_at`](#what-the-evaluation-publishes) for each new item. The item is due at publication or later, always before `expires_at` when set. The delivery rules below determine whether the phone shows a notification. Updating an item already marked `sent` or `in_app` only queues another notification if the new time is still in the future and later than the previous delivery.

Notification frequency limits how often the phone is notified:

| `notification_frequency` | Rule |
| --- | --- |
| `high` | At least 30 minutes between notifications |
| `medium` (default) | At least 2 hours between notifications, at most 4 per day |
| `low` | One notification per day |

The day is the local day in the device time zone. Items that become due while the frequency holds them back are merged into one notification at the next allowed time. When today's cap is reached, an item that becomes due later today waits until 08:00 local time the next day, even if the minimum gap would end shortly after midnight. The count starts again on a new local day, so an item due after midnight that was not held back by the cap is sent as soon as the minimum gap has elapsed. An item that expires before its slot is marked `skipped`.

Delivery outcomes:

| Situation | Result |
| --- | --- |
| The App is in the foreground, also when it was opened while a notification was being prepared | No system notification. The item is marked `in_app` and clients receive `feed.updated`. This counts toward the frequency unless the batch contains only discoveries. |
| The App can receive the command in the background | The board sends `notification_send` and marks the item `sent` after the App accepts it. Just before sending, the board excludes deleted, cleared or postponed items, checks that the feed is still enabled and applies the latest frequency setting. An evaluation ready to publish waits for the send to finish. |
| The App is unreachable or the board fails to send | The item stays `pending`. After an MCU wake, the board waits up to 60 seconds for Wi-Fi and the App. It retries when the phone reconnects or the App's ability to receive commands in the background changes, until the item expires or its notification window passes. The board still schedules a wake-up for items due later. |
| A pending item without `expires_at` is 24 hours or more past `notify_at` | The item is marked `skipped` and stays in the feed until its 30-day retention ends. |
| Dislike on a pending discovery | The notification becomes `skipped`. Later corrections to that item cannot requeue it, even if the user withdraws, changes or resets feedback. Ordinary notifications are unaffected. |
| The item cites phone data the user no longer shares | The item is marked `skipped`. |
| The item cites phone data, and the App has not reported `connected_apps` yet, or not since it reconnected | The item stays `pending` until the report arrives. Other items are sent. |
| The App answers and rejects the notification | The item is marked `failed` and is not retried. |

A single item is sent as its title and the first 200 characters of its body. Several items become one digest, such as "3 new updates: …" ("3 条新动态：…" for a Chinese locale). For an item citing health data, the board includes only the item's title. The model is instructed to keep the title neutral. The board does not check the title for sensitive details. The payload carries the item ids in `feed_ids` (see [`notification_send`](phone-bridge-protocol.md#10-notification_send)).

Before sending, the board rechecks changing facts such as the weather for items marked `refresh_before_notify`. It runs each refresh as a silent `background` task, so it can start while memory maintenance or an evaluation is running. The task uses the registered read tools listed above and `feed_revise`, which can change only that item's title and body. The board saves the revision after `DONE`.

Refreshes run one at a time. **The batch shares two minutes, including queue time and phone reads.** Unfinished items keep their saved text. If no item needs a refresh, sending the notification requires no model call.

- Each refresh re-reads the calendar and location sources the item cites and may revise its title and body.
- If an evaluation updates the item first, the board discards the stale refresh. If the refresh writes first, the evaluation keeps the refreshed item, saves unrelated items and retries the material in 30 minutes.
- A network outage can trigger retries for up to 60 seconds within the shared budget. If a refresh fails, the board uses the stored content.

The feed has no quiet-hours setting; it relies on the phone's Do Not Disturb.

## HTTP API

| Request | Result |
| --- | --- |
| `GET /api/feed?limit=20&before=<cursor>` | `{"items": [...], "next_before": "<cursor>"}`, newest first, without expired items. `limit` is 1–100. `next_before` is omitted on the last page. |
| `GET /api/feed/{id}` | The item, or `404` |
| `PUT /api/feed/{id}/feedback` | Submit `{"value":"like"}` or `{"value":"dislike"}` for `200` and the updated item. |
| `DELETE /api/feed/{id}/feedback` | Withdraw current or retained feedback and return `204`. |
| `GET /api/feed-preferences` | Return `200` with current preferences or `{"feed_preferences":{}}` if none apply. |
| `DELETE /api/feed-feedback` | Clear all feedback, keep items and return `204`. |
| `DELETE /api/feed/{id}` | `204`, or `404`. This removes the item, its feedback and its pending notification. While its deletion record is kept, `feed_publish` rejects its `dedupe_key` (see [Items](#items)). |
| `DELETE /api/feed` | `204`. This removes every item. While their deletion records are kept, `feed_publish` rejects their `dedupe_key`s (see [Items](#items)). Evaluation progress and eligible feedback are kept. |

Omit `before` on the first request. Pass the previous page's `next_before` unchanged as `before` to continue even if the last item expires or is deleted. Older clients can still use a live item ID.

The endpoints return `503` before the feed starts. Every change publishes the semantic event `feed.updated` with an empty payload; clients reload the feed. Repeating a vote or withdrawing an absent vote emits no event.

`GET /api/phone-bridge/status` includes `companion: {"known": bool, "connected_apps": [...]}`. Config Web reads it through `GET /api/proactive-feed/sources`, and clears the feed through `POST /api/proactive-feed/clear`.

## Debugging

Open **Debug → Proactive Feed** (`/debug#feed`) in the Agent web UI. The page refreshes every 3 seconds and shows the configuration, the next evaluation and its trigger, what is left of today's discovery quota, the run state, the notification slot, the phone status, the `feed_preferences` the next evaluation would get, live items with their topic and reaction, and dismissed matters. A reaction is marked unused if it falls outside the 30-day feedback window or requires phone data the user no longer shares. Feedback on an unclassified item can still accompany that item in an evaluation.

**Run now** starts an evaluation at once, and **Run full review** starts a full evaluation. Both are real evaluations. They call the model even without new material, or on material that scheduled checks dropped after repeated failures, commit like a scheduled check, move the next checks, and notify by the usual rules. They share the daily discovery quota, so a manual full review does not add another discovery. A manual full review that hits the item cap or fails stays a full review in its follow-up or retry until one finishes. Their items carry the usual `trigger` (`scheduled`, `recheck`, or `daily`). Only the page's run list marks a run as manual. A run waits for a notification step in progress and is refused while another evaluation runs or the feed is disabled.

The agent keeps the last 10 evaluations and the last 10 deliveries in memory, so the list is empty after a restart or after the feed is cleared. Deliveries with nothing due are not kept, and repeated deliveries that made no call and ended the same way are merged. Each run lists every tool call in order:

- Model calls: `feed_list`, `feed_publish`, `feed_remove`, `feed_revise`, and the read-only tools.
- Board calls: `calendar_query`, `location_get`, `health_query`, and `notification_send`.

Each call keeps up to 2 KB of its arguments and result, their full size, its error, and the URLs in its result. The URLs help explain why `feed_publish` rejects a web source. Only the latest evaluation keeps the material sent to the model, up to 256 KB.

| Request | Result |
| --- | --- |
| `GET /api/debug/feed` | The snapshot shown on the page, with run summaries but without their calls |
| `POST /api/debug/feed/run` | Body `{"full": bool}`, which may be empty. Returns `202` once the run is requested, or `409` while an evaluation runs or is requested, or while the feed is disabled. |
| `GET /api/debug/feed/runs/{id}` | One evaluation or delivery with its calls, or `404`. The ID of an evaluation equals the `run_id` of the items it saved. |

These endpoints also return `503` before the feed starts.

## Configuration

```toml
[memory_settings.proactive_feed]
enabled = true
notification_frequency = "medium"

[memory_settings.proactive_feed.sources]
calendar = true
location = false
health = false
```

Setting `enabled = false` stops evaluations and notifications, keeps existing items and cancels the feed's wake-up. If cancellation fails, the Agent retries after 30 seconds. Changes apply without a restart. Changing a phone source switch cancels an evaluation in progress and restarts it with the new settings while the feed is enabled.

In Config Web, Memory settings show these controls:

- The feed switch.
- The notification frequency, shown only when the feed is enabled.
- A toggle for each phone source connected in the App. While the feed is enabled and the page is visible, Config Web checks the list every 10 seconds. The source section is hidden when none is connected.
- A button to clear the feed.

On a PC agent, only the switch and the clear button are available.

## Companion App requirements

- A feed page that lists the items through the HTTP API and reloads on `feed.updated`.
- Support for `feed_ids` in `notification_send`. Tapping a single-item notification opens the item. Tapping a digest opens the feed.
- The phone's Do Not Disturb applied to these notifications.
- `connected_apps` reported again soon after the user connects or disconnects data.
