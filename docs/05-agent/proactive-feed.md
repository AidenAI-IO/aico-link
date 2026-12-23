---
sidebar_position: 20
---

# Proactive Feed

The proactive feed is a background task that looks for things the Agent can move forward for the user, mostly by putting information together, and publishes them as feed items. Each item can also be sent to the phone as a notification. The companion App lists the feed through the [HTTP API](#http-api).

The implementation is in `internal/feed` (the store, the notification frequency policy and the run state) and `internal/agent/proactive_feed*.go` (material, evaluation, scheduling and delivery).

## When an evaluation runs

Evaluation runs on a schedule. It does not depend on the idle memory worker.

- A regular check runs every 4 hours.
- During an evaluation the model may ask for an earlier recheck with `feed_recheck`. The recheck is kept between 30 minutes and 4 hours from now. A follow-up the evaluation scheduled itself, for items over the cap or records over the limit, is not postponed by a later `feed_recheck`. When the model asks more than once, the earliest time counts.
- At least once every 24 hours a **full evaluation** runs. It also reads health data, and it calls the model even when there is no new material.
- A regular check calls the model only when there is new material or a recheck is due. Otherwise it records the check and waits for the next one.

Only one evaluation runs at a time. If a foreground run or a Realtime voice session is active, the evaluation waits for it to end. If foreground work starts during an evaluation, the evaluation is cancelled, waits, and starts again. This cancellation does not count as a failure.

An evaluation commits only when the model ends with `DONE`. A run that is not confirmed publishes nothing. If the same material fails definitively three times in a row, that material is dropped. A definitive failure or a drop also uses up a due recheck, so the next try waits for the next regular check. An outage does not count as a failure; it schedules a recheck in 30 minutes. If an item fails to be stored for a reason other than a deleted `dedupe_key`, the items stored so far stay, the material is not marked as evaluated, and a recheck runs in 30 minutes.

If the Agent cannot save evaluation progress, it keeps the progress and next deadline in memory until the next successful write. A restart before then restores the last saved state.

The next check is armed in two ways:

- While the board is awake, a timer runs. It is capped at 5 minutes so that a wall-clock jump is noticed.
- While the board sleeps, the hidden `feed` system routine sets the MCU wakeup countdown (see [Schedules and Routines](schedules-and-routines.md#system-routines)). While an evaluation runs or waits, a wake-up 30 minutes ahead is kept in case the board is suspended before it finishes.

After waking, every step re-checks against the wall clock. If the clock was set back and the last check or full evaluation now lies in the future, it is due at once.

## Material

Each evaluation sees the following:

| Material | Scope | Counts as new |
| --- | --- | --- |
| Conversation | The conversation after the feed's own cursor, in order: the user's messages and the assistant's text replies, each reply shortened to 300 characters. Tool calls are left out. It keeps the latest 40 user messages with the replies between them. This is the voice conversation in Realtime mode. Messages that context compaction removed since the last evaluation are read from the earlier session revisions. Compaction summaries, scheduled-task prompts and the replies to them are skipped. The replies show what was already answered or done, and let the evaluation reuse what the assistant found. | Only a new user message |
| `user.md`, `now.md` | Full text | When either changed |
| Saved memories | Records added or revised since the last evaluation, at most 30. Records over the limit stay new and are shown by a follow-up evaluation 30 minutes later. | Yes |
| Notification facts | Facts written by [Notification Memory](notification-context-memory.md) that are new, or that expire within 48 hours. At most 30, new facts first; the same follow-up applies. | When new or revised |
| Calendar | Events in the next 48 hours (`calendar_query`), reduced to id, title, start, end, all-day and location | When the events changed |
| Location | A coarse fix (`location_get`), reduced to city and district | When the city changed |
| Health | Full evaluation only: 7 days of daily sleep, steps, workouts and resting heart rate, plus the latest weight and its 30-day change (`health_query`, two calls) | Never |
| Schedules | The user's reminders and scheduled tasks still to run, at most 20, with their real times. They show what is really set, whatever the assistant said in the conversation. | Never |
| Existing items | The newest 20 live feed items, with their full body | — |

The board reads phone data itself; the model has no phone tools. A phone source is read only when both of these hold:

- The App reports it in `connected_apps`.
- Its toggle in `[memory_settings.proactive_feed.sources]` is on.

The instructions for the model describe only the phone sources this evaluation has. When the user disconnects a source in the App or turns off its toggle, items that cite it stay in the feed. The board skips system notifications for those items. If the App is already in the foreground when delivery is due, it displays the feed as usual and the item counts as `in_app`.

When an evaluation would read a phone source and the phone is not reachable, as right after a wake-up or an Agent restart, it first waits up to 60 seconds for Wi-Fi and the App to reconnect and for the App to report `connected_apps`. Without that report, no phone source is read. All phone reads share a 40-second budget. They never bring the App to the foreground. A source that cannot be read over a background route, or that fails, is marked `unavailable` for this evaluation. Raw phone data is never stored: the run state keeps only hashes, used to detect changes.

The App's `connected_apps` and time zone are persisted in `<config_dir>/phone-bridge/companion.json`. After an Agent restart the feed still knows which sources the user connected, before the App reports again.

## Evaluation tools

The evaluation runs as a silent recap task. It can use these board-side read tools when they are registered: `recall_memory`, `recall_session_chunks`, `web_search`, `web_scraper`, `weather`. It also has three feed tools:

| Tool | Effect |
| --- | --- |
| `feed_list` | Lists live items and the items staged in this run |
| `feed_publish` | Stages an item. An item with an existing `dedupe_key` replaces it. Zero items is normal. A run stages at most 10 items, as a guard against a runaway model; an item over the cap is rejected and a follow-up evaluation is scheduled 30 minutes later for the rest. The capped run stores its items but leaves the material unevaluated, so the follow-up sees it again; a capped full evaluation is followed by another full one, so the follow-up also reads health data. A second capped run on the same material commits it. |
| `feed_recheck` | Requests the next evaluation, clamped to 30 minutes–4 hours |

`feed_publish` rejects the following:

- A citation of `calendar`, `location` or `health` when that source was not read in this run.
- A `web` source without a URL, or with a URL that did not appear in the material or the lookups of this run.
- A discovery outside the limits below (see [Discoveries](#discoveries)).
- A missing `dedupe_key`. Every item needs one, so that a retry of the same material updates the item instead of adding a copy.
- A malformed time, or a matter whose notification would not come before `expires_at`.
- A title or body with a relative day such as "tomorrow", once per item. The same words can be part of a name, so the item is accepted when it is published again.
- An item over the limits: title 80 characters, body 2000, 1–10 sources.
- A `dedupe_key` the user deleted (see [Items](#items)).

### What the evaluation publishes

- **Calendar events and dated plans.** Every event in the calendar snapshot, and every dated plan in memory (trip, appointment, meeting, deadline), gets an item unless the feed already has one or the user deleted it.
- **One item per matter.** Two matters that affect each other, such as two plans at the same time, share one item.
- **Reminders that are set.** A matter that only needed a reminder, and has one at the right time, gets no item. A reminder set for another time than the user asked for gets an item that names both times.
- **Other material.** Items from conversation, notifications and health data are published only when they save the user real work or keep them from missing something.

The model prepares each item before writing it. It recalls what the user said about the matter. For a task or procedure, it searches the web for what it involves: steps, documents, where or how to do it, the deadline. When the user goes out or travels, it checks the weather. It takes facts from the result pages, not from the summary a search engine generates, and opens the page when a snippet does not settle a fact the user will act on. For a task or procedure, the item states the cost, the time it takes, the deadline or latest day to start, the place and what to bring, as far as they were found. When nothing is announced yet, the item may say how it went in earlier years, naming the year; having found nothing is not published. If a lookup fails, it falls back on well-established general knowledge and leaves out uncertain specifics such as amounts, dates or local rules. The body leads with when, where and the main action, because a notification shows only its start. Filler without a concrete fact is not allowed. Details the user needs to act, such as pickup codes, booking numbers, amounts and addresses, are copied exactly from the source. Items name the weekday and date instead of relative days such as "tomorrow", because a notification can arrive later than planned.

The model gives the facts of the matter: its kind (`timing`: `event`, `deadline` or `now`), when it happens (`happens_at`, a time or only a date), how many days the user needs to prepare (`prepare_days`), and how long before it the user has to act (`lead_minutes`). The board derives the notification time from them:

| Matter | Notification |
| --- | --- |
| `now`, such as a conflict to resolve, or no `happens_at` | Now |
| Needs days of preparation | 20:00 on the day the preparation starts |
| A deadline, or an all-day matter | 20:00 the evening before. If that has passed, 08:00 on the day, unless the item was already delivered |
| An event before noon | 20:00 the evening before |
| An event later in the day | 2 hours before, or `lead_minutes` when that is longer |

A time that has passed means now. Without `expires_at`, a deadline with a time expires then, and any other item at the end of that day.

### Discoveries

A full evaluation may also publish one **discovery** (`kind: "discovery"`): something the user did not ask about but may like, such as an event nearby, something in season or news about an interest. It has no switch of its own. The board enforces these limits:

- At most one per full evaluation, so about one a day, even when the user deletes it. Other evaluations can only update an existing one.
- It cites a web page, and it has an end (`happens_at` or `expires_at`).
- It notifies between 10:00 and 20:00 local time; outside these hours it waits until 10:00, also when the frequency or an unreachable phone delayed it.
- It waits for the notification frequency like any item, but a notification with only a discovery does not count toward it. A discovery therefore never holds back a reminder, and `low` can send one reminder and one discovery on the same day.

The model is told to rest a discovery on an interest the user expressed or a plain fact about their life, never on health data or past whereabouts, and to publish none when there is no such basis.

An evaluation may run up to 24 model iterations within 5 minutes.

## Items

```json
{
  "id": "feed_…",
  "created_at": "2026-12-21T10:00:00Z",
  "updated_at": "2026-12-21T10:00:00Z",
  "title": "Tue 12/22 09:40 CA925 to Tokyo",
  "body": "CA925 departs 09:40 from PVG T2…",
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

`kind` is `discovery` for a [discovery](#discoveries) and is omitted for other items. `trigger` is one of the following: `scheduled`, `recheck` or `daily` (a full evaluation).

Items are stored in `<config_dir>/feed/items.json`, and the evaluation progress in `<config_dir>/feed/run-state.json`. These retention limits are code constants, not settings:

- An item is removed when it expires.
- An item without `expires_at` is removed 30 days after its last update.

Reads apply these limits too, so an item past them is not served even while the feed is disabled and no prune runs.
- The feed keeps at most 200 items.

When the user deletes an item, or clears the feed, the feed remembers each deleted item (its `dedupe_key` and title) until the item would have expired, or for 30 days when it had no `expires_at`. At most 50 are kept. Evaluations see them as `dismissed_items` and are told not to publish the same matter again, and `feed_publish` rejects a deleted `dedupe_key`.

Clearing the conversation history (`/api/clear`) clears the feed, the deleted-item records and the run state. So do clearing all memory (`/api/clear-all`, the Config Web memory reset), the handoff reset and the configuration reset. Each also moves the `feed` routine to the next regular check, or cancels it when the feed is disabled.

## Notifications

Every item is queued for a notification; the delivery outcomes below decide whether the phone shows one. `notify_at` is derived from the matter (see [What the evaluation publishes](#what-the-evaluation-publishes)):

- It cannot be earlier than publication, and it must be before `expires_at`.
- Without it, the item is notified right away.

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
| The App is in the foreground, also when it was opened while a notification was being prepared | No system notification. The item is marked `in_app` and clients receive `feed.updated`. This counts toward the frequency. |
| A notification route is available | `notification_send` is sent, and the item is marked `sent`. Just before sending, the feed re-reads the items: one deleted or cleared, or postponed to a later `notify_at`, is left out, and nothing is sent if the feed was disabled meanwhile. If the notification frequency was lowered meanwhile, the notification waits for the next allowed time. An evaluation that publishes during a send waits for it to finish. |
| No route, or the send fails on the board's side | The item stays `pending`. After an MCU wake, the feed waits up to 60 seconds for Wi-Fi and the App. It retries when the bridge connects, or the App state or its background route changes, until the item expires. Items that become due later still wake the board. |
| The item cites phone data the user no longer shares | The item is marked `skipped`. |
| The item cites phone data, and the App has not reported `connected_apps` yet, or not since it reconnected | The item stays `pending` until the report arrives. Other items are sent. |
| The App answers and rejects the notification | The item is marked `failed` and is not retried. |

A single item is sent as its title and the first 200 characters of its body. Several items become one digest, such as "3 new updates: …" ("3 条新动态：…" for a Chinese locale). An item citing health data shows only its title, so health details never appear on a lock screen; the evaluation keeps such titles neutral, with no conditions, figures or trends. The payload carries the item ids in `feed_ids` (see [`notification_send`](phone-bridge-protocol.md#10-notification_send)).

When an item has `refresh_before_notify`, a single-item refresh runs before sending:

- It re-reads the calendar and location the item cites.
- It may revise the title and body. If an evaluation updated the item meanwhile, the revision is discarded and the newer version is sent.
- It is limited to 2 minutes.
- It retries an outage for up to 60 seconds.

If the refresh fails, the original content is sent.

The feed has no quiet-hours setting; it relies on the phone's Do Not Disturb.

## HTTP API

| Request | Result |
| --- | --- |
| `GET /api/feed?limit=20&before=<id>` | `{"items": [...], "next_before": "<id>"}`, newest first, without expired items. `limit` is 1–100. `next_before` is omitted on the last page. |
| `GET /api/feed/{id}` | The item, or `404` |
| `DELETE /api/feed/{id}` | `204`, or `404`. This removes the item and its pending notification. While its deletion record is kept, `feed_publish` rejects its `dedupe_key` (see [Items](#items)). |
| `DELETE /api/feed` | `204`. This removes every item. While their deletion records are kept, `feed_publish` rejects their `dedupe_key`s (see [Items](#items)). Evaluation progress is kept. |

The endpoints return `503` before the feed starts. Every change publishes the semantic event `feed.updated` with an empty payload; clients reload the feed.

`GET /api/phone-bridge/status` includes `companion: {"known": bool, "connected_apps": [...]}`. Config Web reads it through `GET /api/proactive-feed/sources`, and clears the feed through `POST /api/proactive-feed/clear`.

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

Setting `enabled = false` stops evaluations and wake-ups, and keeps existing items. Changes apply without a restart. Changing a phone source switch cancels an evaluation in progress and restarts it with the new settings while the feed is enabled.

In Config Web, Memory settings show these controls:

- The feed switch.
- The notification frequency, shown only when the feed is enabled.
- A toggle for each phone source the user connected in the App. The source section is hidden when none is connected.
- A button to clear the feed.

On a PC agent, only the switch and the clear button are available.

## Companion App requirements

- A feed page that lists the items through the HTTP API and reloads on `feed.updated`.
- `notification_send` accepting `feed_ids`, and opening the item when the notification is tapped.
- The phone's Do Not Disturb applied to these notifications.
- `connected_apps` reported again soon after the user connects or disconnects data.
