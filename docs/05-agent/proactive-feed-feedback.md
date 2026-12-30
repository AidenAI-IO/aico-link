---
sidebar_position: 21
---

# Proactive Feed Feedback

The board saves each Like or Dislike immediately. The next model evaluation uses feedback to select optional advice in ordinary items and decide which discoveries, if any, to publish.

Feedback preserves the [Proactive Feed](proactive-feed.md) evaluation schedule, commit after `DONE`, notification frequency, pre-send refresh and dismissal rules.

## What changes

| Component | Responsibility |
| --- | --- |
| `internal/feed` | Validate `feedback_topic`, store `feedback` in `items.json`, manage retention and aggregate preferences |
| `proactive_feed_http.go` | Support setting, withdrawing and resetting feedback, querying preferences and returning reactions on list and detail responses |
| `proactive_feed_material.go`, `proactive_feed_agent.go` | Build `feed_preferences` and per-item input, validate the topic in `feed_publish` and update the evaluation prompt |
| `proactive_feed.go`, `proactive_feed_notify.go` | Coordinate feedback writes, item updates and notification dispatch to prevent skipped discoveries from reentering the queue |

## Flow

```mermaid
flowchart LR
    C["App / Web UI"] -->|HTTP| A["Feedback API"]
    A -->|Write| S[("Feed Store<br/>+ feedback")]
    S -.->|feed.updated| C
    S -->|Check source permissions| P["Preference summary"]
    P -->|feed_preferences| E["Feed evaluation"]
    M["Existing material"] --> E
    E -->|Commit after DONE| S
    S -->|Pending items only| N["Notifications"]

    classDef change fill:#E2F4EF,stroke:#006F60,stroke-width:1.5px,color:#0F2D27
    classDef keep fill:#F4F6F8,stroke:#9AA8B4,stroke-dasharray:4 3,color:#556673
    class A,S,P,E,N change
    class C,M keep
```

Clients submit only the reaction value. Under the store lock, the board validates the item, reads its `kind`, `feedback_topic` and cited phone sources, and writes feedback atomically. Each committed change emits one `feed.updated` event.

```mermaid
flowchart TD
    A["Collect material on existing schedule"] --> B["Check permissions and build feed_preferences"]
    B --> C["Attach topic and feedback to existing_feed_items"]
    C --> D["Preserve required actions and filter optional content"]
    D --> E["Validate required topic in feed_publish"]
    E --> F["Commit after DONE as before"]

    classDef change fill:#E2F4EF,stroke:#006F60,stroke-width:1.5px,color:#0F2D27
    classDef keep fill:#F4F6F8,stroke:#9AA8B4,stroke-dasharray:4 3,color:#556673
    class B,C,D,E change
    class A,F keep
```

Green nodes mark new or changed behavior. Dashed gray nodes retain existing behavior. Feedback does not count as new material or trigger extra evaluations. A failed evaluation leaves saved reactions intact.

## Data model

### Topic enum

`feed.Item` includes `FeedbackTopic string` (`feedback_topic`). Every `feed_publish` call must specify `feedback_topic`. The board validates the value against `kind`.

| `kind` | Grouped by | Allowed values |
| --- | --- | --- |
| `ordinary` | Type of help | `weather_advice`, `commute_traffic`, `travel_prep`, `schedule_assist`, `errand_logistics`, `health_insight`, `info_brief`, `unclassified` |
| `discovery` | Interest area | `technology`, `live_music`, `exhibitions`, `film_stage`, `food_dining`, `outdoors_travel`, `sports_fitness`, `reading_culture`, `lifestyle_deals`, `unclassified` |

When no topic fits, pass `unclassified` explicitly. Older items missing the field also read as `unclassified`. The model can use feedback on an unclassified item when updating that item. The feedback does not contribute to `feed_preferences`.

Updating an item with the same `dedupe_key` preserves its `kind` and any concrete topic. When an unclassified item needs a content update, assign a concrete topic if one fits. Never republish solely to assign a topic. Existing feedback then counts toward that topic for the rest of its original 30-day window if all required sources are authorized.

### Feedback storage and evaluation input

In `feed/items.json`, `fileState` stores `Feedback map[string]FeedbackRecord` (`feedback`, keyed by item ID). Older files without the field read as empty. New IDs do not inherit earlier reactions.

```go
type FeedbackRecord struct {
	Value           string    `json:"value"`
	At              time.Time `json:"at"`
	Kind            string    `json:"kind"`
	Topic           string    `json:"topic"`
	RequiresSources []string  `json:"requires_sources,omitempty"`
}

type TopicHints struct {
	Overall string   `json:"overall,omitempty"`
	Prefer  []string `json:"prefer,omitempty"`
	Less    []string `json:"less,omitempty"`
	Avoid   []string `json:"avoid,omitempty"`
}

type Preferences struct {
	Ordinary  *TopicHints `json:"ordinary,omitempty"`
	Discovery *TopicHints `json:"discovery,omitempty"`
}
```

The board sets `at` in UTC and stores the sorted, deduplicated phone sources (`calendar`, `location`, `health`) in `requires_sources`. Updates add new dependencies and retain previous ones. Records exclude titles, bodies and source details.

`feedMaterial` includes `Preferences *feed.Preferences` (`feed_preferences`). The board computes this summary on demand, omits empty lists, groups and fields, and keeps it out of persistent storage and long-term memory.

`existing_feed_items` contains the 20 newest live items. Each entry (`feedItemSummary`) includes `feedback_topic`. It also includes `feedback` for a Like or Dislike recorded at or before evaluation time, less than 30 days old and authorized for all required sources. This applies even when the topic is `unclassified`.

### Source permissions

Evaluations and preference queries apply the same check. An empty `requires_sources` needs no phone authorization. Otherwise, `CompanionAppFacts().Current` must be true and every dependency must be enabled in configuration and listed in `connected_apps`. If the check fails, retain the record, suspend scoring and omit `feedback` from that item in the model input.

| State | Behavior |
| --- | --- |
| Temporary disconnect | Use the last confirmed sharing list. Suspend scoring if no report exists |
| Reconnected, awaiting a new report | Suspend scoring until the report arrives, then recheck |
| Any dependency disabled or sharing withdrawn | Stop scoring immediately. Once authorized again, count reactions still within the window |

## Preference calculation and application

### Aggregation

Apply the same time and permission checks, then count only reactions with a concrete topic valid for the item's kind. Group by `(kind, topic)` across all retained records, including those beyond the 20 newest items. Count only the current choice per item ID. The net score equals likes minus dislikes.

| Topic net score | Model input | Generation policy |
| --- | --- | --- |
| `>= +1` | `prefer` | Prioritize related topics for research |
| `0` | Omit the topic | Apply the default policy |
| `-1` | `less` | Lower priority and shorten optional suggestions |
| `<= -2` | `avoid` | Omit similar optional suggestions and skip this discovery topic |

Sort each list by absolute score descending, latest reaction time descending, then topic name ascending. Keep up to 8 topics per list.

### Overall discovery policy

Use all eligible discovery topics from the past 30 days before truncating the lists. Set `discovery.overall = "less"` only when **at least 2 topics have negative net scores and the sum across all topics is `<= -3`**. Otherwise omit the field. Positive scores count toward the total.

With `less`, the board reduces the [discovery](proactive-feed.md#discoveries) limit from 3 to 1 per notification day. Discoveries already published that day count toward the limit. The model should publish only a strong match. The limits of one new discovery per evaluation and one discovery notification per notification day still apply. Ordinary items and their notification frequency are unaffected.

```json
{
  "feed_preferences": {
    "ordinary": {
      "prefer": ["schedule_assist"],
      "less": ["errand_logistics"],
      "avoid": ["weather_advice"]
    },
    "discovery": {
      "overall": "less",
      "less": ["exhibitions"],
      "avoid": ["live_music"]
    }
  }
}
```

### Feedback precedence

Before calling `feed_publish`, the model applies these rules in order.

1. **Required information takes precedence.** Preserve required actions, deadlines and material risks. User-scheduled reminders run as planned.
2. **Updating an existing item.** For optional content on the same item ID, `existing_feed_items[].feedback` takes precedence over any conflicting topic preference.
3. **Generating a new item.** Use `feed_preferences` to select related content. New IDs do not inherit individual reactions. A reaction affects other items only through aggregation.

For example, a user who likes concert recommendations dislikes one specific show. Even if `live_music` remains in `prefer`, the model should skip that show and may still recommend other concerts.

### Effect on generation and notifications

The table describes how topic preferences affect generation. `priority` indicates urgency only. The design adds no `intent` or preference weight field.

| Case | What can change | `prefer` | `less` | `avoid` |
| --- | --- | --- | --- | --- |
| User-set reminder (routine) | Nothing | Run as scheduled | Run as scheduled | Run as scheduled |
| Ordinary item · required matter | Extra advice | Add helpful tips | Trim extra tips and keep actions, deadlines and risks | Drop extra tips and keep all actions, deadlines and risks |
| Ordinary item · optional advice | Whole suggestion | Prioritize and include | Combine or shorten to reduce standalone items | Omit the suggestion |
| [Discovery](proactive-feed.md#discoveries) | Topic and whether to publish | Prioritize and verify | Lower priority and consider another topic | Skip the topic |

`feedAgentInstructions` applies `weather_advice` to routine weather tips while preserving revised flight times and required actions after a typhoon. Discoveries must never infer interests from health data or places the user has visited. `feed_publish` rejects new discoveries on an `avoid` topic while allowing corrections to existing items.

### Discovery notification states

Reactions on ordinary items leave pending notifications intact. Pre-send refreshes ignore preferences. These rules apply only to the discovery that received the reaction.

| Event | Notification behavior |
| --- | --- |
| Dislike before dispatch | Atomically save feedback and change `pending` to `skipped`. Keep the item |
| Dislike after delivery or in-app display | Preserve `sent` or `in_app` and delivery history |
| Update to the same ID while Dislike remains active | `PublishFrom` checks the latest stored reaction and preserves the current state. Never requeue as `pending` |
| Withdraw Dislike, change to Like or reset feedback | Later corrections to the same ID update the content but keep the user-cancelled notification `skipped`, even after a restart |
| New ID | Apply the existing notification policy |

Feedback writes that affect delivery acquire `dispatchMu` before the store lock to serialize with dispatch and evaluation commits. If the reaction commits first, the final pre-send check excludes the item. If delivery already completed, preserve its outcome. A failed write leaves both the reaction and the notification state intact.

## HTTP API and data lifecycle

Collection-level preference reads and feedback resets use separate paths so they do not collide with `/api/feed/{id}`.

| Kind | Endpoint | Behavior |
| --- | --- | --- |
| New | `PUT /api/feed/{id}/feedback` | Submit `{"value":"like"}` or `{"value":"dislike"}` and return `200` with the updated item. |
| New | `DELETE /api/feed/{id}/feedback` | Withdraw feedback and keep the item. Return `204`. Succeed for a live item with no feedback and remove any retained reaction on an expired item |
| New | `GET /api/feed-preferences` | Compute `feed_preferences` under current source permissions and return `200`. Return `{"feed_preferences":{}}` if none apply |
| New | `DELETE /api/feed-feedback` | Clear all feedback (live and retained) while keeping items, dismissals and delivery history (`204`) |
| Extended | `GET /api/feed`, `GET /api/feed/{id}` | Join `feedback` (`"like"`, `"dislike"` or `null`) and `feedback_topic` by ID (`200`) |
| Changed | `DELETE /api/feed/{id}` | Delete the item and its feedback, cancel its notification and retain the [dismissal record](proactive-feed.md#items) (`204`) |
| Changed | `DELETE /api/feed` | Clear items and cancel notifications. Retain dismissals, evaluation progress and eligible reactions up to the retention limit (`204`) |

In the Agent Web UI, **For you** lets users change reactions, select the same button to undo, or use **Reset feedback**. Config Web clears the list through `POST /api/proactive-feed/clear`, which calls `DELETE /api/feed`.

- **Consistency**  Server commit order determines the final value. Repeating the same `PUT` value preserves the timestamp and emits no `feed.updated`. Feedback leaves content revision and expiration unchanged. Content updates retain feedback.
- **Display**  Dislike keeps the item in storage. Clients can collapse it locally. Calling `DELETE /api/feed/{id}` also deletes the reaction.
- **Retention**  Reactions on live items remain visible after 30 days but stop scoring. After expiry, eviction, Agent removal or `DELETE /api/feed`, discard unclassified and out-of-window records. Keep at most the 100 most recent remaining records. Full resets (`/api/clear`, `/api/clear-all`, handoff reset, configuration reset) clear all feedback.
- **Errors**  Return `400` for an invalid body, `404` when the item is missing or expired with no retained reaction to withdraw, `500` with prior state intact on disk failure and `503` before startup.

## Acceptance

1. **Persistence**  After a change and restart, only the latest choice counts. Reject late writes after deletion. Repeated identical choices and withdrawing an absent reaction emit no `feed.updated`. Retained reactions on expired items can be withdrawn.
2. **Permissions**  Continue scoring during temporary disconnection after confirmed sharing. Before the first report, while awaiting a new report after reconnect, or with any dependency disabled, suspend scoring and omit the item's feedback from model input. Resume after confirmation.
3. **Overall discovery policy**  Scores of −2 and −1 trigger `overall`. Scores of −4 and +1 have only one negative topic. Scores of −1 and −1 miss the total threshold. Neither triggers the hint. Verify list ordering and the total before truncation.
4. **Precedence**  With three likes and one dislike, the topic remains in `prefer`. Skip the disliked item while keeping other items eligible. With `weather_advice` in `avoid`, omit clothing tips and preserve revised flight times and required actions.
5. **Delivery**  Test both orders of feedback commit and completed delivery. Verify that updates to the same disliked ID never requeue it, changing or withdrawing feedback causes no resend, and write failure rolls back both states.
6. **Cleanup**  `DELETE /api/feed` retains eligible reactions. `DELETE /api/feed-feedback` and full resets clear all reactions.
