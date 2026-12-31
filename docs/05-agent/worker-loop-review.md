---
sidebar_position: 22
---

# Worker loop review

Visible background and GUI Workers automatically apply the [helper model](configuration.md#model_settingsmodel) verdict when a stall meets the review criteria. The existing [loop guard](configuration.md#conversation_settingstermination_policy) takes priority.

Review is enabled by default as part of the termination policy. Disabling the policy also disables review. Foreground conversations, silent tasks and memory recaps skip review.

## When a review runs

```mermaid
flowchart TD
    A["Tool result"] --> B{"Loop Guard"}
    B -->|Stop| C["End run"]
    B -->|Notice or warning| N["Notify Worker"]
    N --> E["Skip Helper"]
    B -->|Clear| D{"3 empty searches or<br/>4 unchanged results?"}
    D -->|No| E
    D -->|Yes| F{"Same target and operation<br/>proposed again?"}
    F -->|No| E
    F -->|Yes| G["Helper reviews before dispatch"]
    G --> I{"Verdict"}
    I -->|continue| J["Run call"]
    I -->|redirect| K["Replan"]
    I -->|finish| L["Answer without tools"]
    I -->|stop| M["Report incomplete work"]
    classDef review fill:#E2F4EF,stroke:#006F60,stroke-width:2px,color:#0F2D27
    class G review
```

A notice suppresses review for the same stall even when it appears only once. The earliest review is **before search 4** after three empty results, or **before call 5** after four identical observations. Changing keywords alone preserves the count. A new result, tool, action, or user goal starts a new streak.

The Worker compares query terms locally with its assigned task. A distinct term mentioned in the task starts a separate lookup. A fragment of the first term stays in the same lookup. This is a heuristic. The existing guard handles visual actions and device CLI feedback. Errors never count as successful empty searches.

## Decisions and limits

| Verdict | Worker behavior |
| --- | --- |
| `continue` | Allow this call within the existing budget and tool permissions. |
| `redirect` | Skip the call and prompt the Worker to change strategy. |
| `finish` | Skip the call and allow one final text answer based on existing evidence. Further tool requests stop the run as incomplete. |
| `stop` | Stop before dispatch and report incomplete work. |

Each Worker run allows two reviews of up to three seconds each, including across goal updates in that run. A cancellation or pending goal update invalidates the decision. On timeout, invalid output or exhausted review budget, ordinary calls follow local rules. The Worker stops before dispatching a sensitive phone tool that requires review.

The helper receives the trigger, tool category, task hints and query relationships for up to four prior calls and the proposed call. It has no tools and receives no raw task text, arguments, results or screenshots. The `worker_loop_review` log records the trigger, verdict and elapsed time.

## Contact privacy

After three empty searches for one name, a proposed one-letter or unfiltered `bridge_contacts` query can trigger review. Review cannot prevent an unfiltered first call or guarantee exact matching. The [phone protocol](phone-bridge-protocol.md) still uses keyword queries. Enforce access scope independently of model decisions.
