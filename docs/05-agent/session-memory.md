---
sidebar_position: 8
---

# Session Memory Compaction

This document describes how Aico stores conversation sessions, compacts a long
conversation into a summary, and keeps the compacted spans recallable through
`recall_session_chunks`.

Session memory is one of the memory kinds in the [Memory Plane](memory-plane.md),
alongside long-term, device, and task-episode memory. It handles the
conversation transcript that the Agent sends to the model; this page covers it
in detail. The prompt-level
view of the same mechanism is in [Context Lifecycle](context-lifecycle.md).

## Session Storage

Conversations are persisted by the `ContextManager`
(`src/agent/internal/agent/contextmanager/`). Each role has its own session
folder under the config directory:

| Folder | Used by |
| --- | --- |
| `<config>/sessions/backend/` | The backend Agent loop. Compaction chunks are written here. |
| `<config>/sessions/user/` | The user-facing context used in realtime input mode. |

On the device, `<config>` is `/userdata/agent`. A session folder contains:

```text
sessions/backend/
├── .current_session          # ID of the live session
├── .conversation_identity    # model/provider identity of the live conversation
├── <session_id>.jsonl        # append-only transcript, one message per line
├── <session_id>.meta.json    # lineage and token-usage sidecar
├── <session_id>/
│   ├── attachments/          # attachments registered in the session
│   └── tool-results/         # large tool results stored as artifacts
└── chunks/
    ├── index.yaml            # index of compacted chunks across all sessions
    └── <chunk_id>.jsonl      # messages removed from the live transcript
```

Transcripts are append-only. A change to the shape of the context, such as a
compaction or a deterministic prune, never rewrites the existing file. It
creates a new session (a *revision*) whose `.meta.json` records
`parent_session_id`, and then points `.current_session` at it. The parent
transcript stays on disk for audit and recovery.

A new root session starts when the model or provider identity changes, when a
configuration change requires a fresh conversation, or when the conversation
history is cleared. Clearing history removes all sessions in both folders,
including their chunks.

## Context Budget

Before each model request, the runtime measures the active transcript against
the usable input budget of the active model and applies two passes:

1. **Deterministic prune.** When message tokens exceed
   `context_prune_threshold` of the budget, or the number of retained
   screenshot states exceeds `context_prune_state_limit`, expired state
   snapshots are dropped and older tool results are shortened. No LLM call is
   made and no chunk is written.
2. **Conversation compaction.** When the estimated prompt exceeds
   `context_compaction_threshold` of the budget, the conversation is
   summarized by a compaction model call.

Compaction also runs inside the agent loop when the threshold is reached
between tool iterations, after the provider rejects a request for exceeding
the context window, and as a last resort when pruning cannot bring the next
request under the hard input budget. When the model uses provider-managed
compaction (Responses API), threshold compaction is disabled; the hard-budget
recovery still applies.

## Compaction

`Compactor.Compact` (`src/agent/internal/agent/compactor/`) reduces the
transcript structurally:

- The first messages (`HeadN`, default 2, normally the system prompt and the
  first user message) are kept verbatim.
- The tail (`TailN`, default 3) is kept verbatim and is extended to cover the
  whole current user turn.
- Both boundaries are adjusted so that a tool call is never separated from its
  result.
- The middle span is summarized by the model. The summary is inserted between
  head and tail as a single user message wrapped in `<summary>...</summary>`
  and marked as a compaction summary.

The new message list is written as a revision of the current session.
Provider response IDs are cleared so the next request starts a fresh provider
conversation instead of chaining onto stale server-side state. Activation is
rejected if the parent session was appended to after the snapshot was taken.

The Agent targets up to 5% of the main model's context window for summary
text. That gives a 32,000-token window a target of 1,600 tokens and a
400,000-token window a target of 20,000. The target shrinks when the middle
span is short or the protected messages, tool schemas and summary wrapper
leave less space in the usable input budget.

The summary model may be a separate helper. Each attempt reserves space
for its prompt and a safety margin and respects known output limits.
For models with a numeric thinking budget, the Agent accounts for both
explicit budgets and those derived from the selected reasoning effort.
If the model exhausts the allowance, a retry can request room for one
more summary target. A blank reply alone does not increase the allowance.

Before archiving or activating a revision, the Agent estimates both message
lists the same way. The wrapped summary must reduce the token count and
leave the request within budget.

## Session Chunks

Before the revision is created, `SessionChunkWriter`
(`session_chunk_writer.go`) writes the summarized middle span as a chunk:

- The removed messages are written to `chunks/<chunk_id>.jsonl`.
- An entry is appended to `chunks/index.yaml` with `id`, `session_id`, `file`,
  `status`, `summary`, `tags`, `entities`, `event_count`, `checksum`, and
  `created_at`.
- `tags` and `entities` are derived from the summary and the removed messages
  with the same deterministic extraction used for Episodes, so they follow the
  vocabulary in [`memory/extraction.yaml`](configuration.md#memoryextractionyaml).

The index update is serialized with a file lock on the chunks directory. When
the index entry cannot be written, the writer removes the new chunk file and
returns the error. A process stop between writing the chunk file and updating
the index can still leave a `.jsonl` file without an index entry; recall does
not find it. During hard-budget recovery the chunk is staged in memory and
persisted only after the compacted revision has been activated, so a rejected
candidate never becomes searchable history. If that later write fails, the
runtime logs the error and continues, and the removed span is not available to
`recall_session_chunks`.

All chunks share one flat directory under `sessions/backend/`, so they survive
session revisions and model changes until the history is cleared.

## Recall

`recall_session_chunks` searches chat history and archived chunks through
`MultiSessionChunkStore` (`multi_session_chunk_store.go`). It accepts:

| Argument | Meaning |
| --- | --- |
| `chunk_ids` | Return exactly these chunks. Takes precedence over the other filters. |
| `tags` | Topic keywords matched against chunk tags, entities, and summaries. |
| `entities` | Named entities matched against chunk entities, tags, and summaries. |
| `start_time`, `end_time` | Search stored user turns by their start time. Use RFC3339 timestamps with offsets. The start is inclusive and the end is exclusive. |
| `limit` | Page size, default 8 and maximum 200. |
| `offset` | Number of matches to skip, default 0. |

Foreground recall searches the chat journal (`conversation`), excluding the current request and streaming drafts. It reads older turns from activated session revisions (`user_transcript`) for history predating the journal. Date queries use the original user turn time and merge matching archived turns. Topic queries match indexed summaries and metadata and search the full conversation text before selecting an excerpt.

Results are newest first. For a whole day, pass consecutive local midnights with their UTC offsets. When `has_more` is true, repeat the filters with `next_offset` as the new `offset`. A true `partial` flag means some history was unreadable. Saved preferences, facts, and screen snapshots remain available through `recall_memory`.

## Screenshot Data Scrubbing

Screenshot and post-action screenshot tool results carry base64 image data.
The image is moved into a separate state message, and `stripScreenshotData`
removes the `data` field from the stored tool result while keeping `width`,
`height`, `format`, `size`, and `action_output`. This keeps several KB of
base64 out of the transcript text and out of token estimates. Expired state
messages are later dropped by the deterministic prune.

## Configuration

| Setting | Where | Effect |
| --- | --- | --- |
| `context_prune_threshold` | Agent configuration | Budget fraction that triggers the deterministic prune, capped at `context_compaction_threshold`. |
| `context_prune_state_limit` | Agent configuration | Maximum retained screenshot states before a prune. |
| `context_compaction_threshold` | Agent configuration | Budget fraction that triggers conversation compaction. |
| `tag_candidates`, `entity_suffixes` | `memory/extraction.yaml` | Vocabulary used to tag chunks for recall. |

See [Grouped runtime fields](configuration.md#grouped-runtime-fields) for
defaults and validation rules.
