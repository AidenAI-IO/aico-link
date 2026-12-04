# Unified User Agent (Staged Rollout)

The unified User Agent keeps the displayed user conversation in
`sessions/user/` across Classic and Realtime modes. A daemon-lifetime Worker
service executes delegated work in independent task conversations. This path
is opt-in; existing installations keep the legacy path by default.

## Enablement

Add the following to the existing table in `agent.toml`, then restart the Agent:

```toml
[conversation_settings.agent]
user_agent_enabled = true
```

Enable it while retaining the current input mode. After that startup completes,
change modes through the existing configuration workflow. The first adoption
uses the startup mode to select the previously displayed legacy history; a
simultaneous first-time enablement and mode change cannot reconstruct which
legacy history the user previously displayed.

Changing `user_agent_enabled` requires a restart. It is intentionally absent
from Config Web's editable fields during rollout. `input_mode = "stt"` still
selects Classic and `input_mode = "realtime"` selects Realtime. The existing
`-classic-voice=false` flag still permits Classic typed chat without voice
helpers or audio devices. A configured main model is required for Worker work.
Moss is rejected because it cannot accept the task-result text/context needed
by the unified foreground.

## Behavior

- Both modes use the same user history and focused memory, task, time, volume,
  scheduling, and conversation-ending tools. Classic delegates device actions
  through `create_agent_task`, just as Realtime does.
- A mode switch waits for foreground request admission to settle and uses the
  existing input configuration prepare/commit/rollback workflow. A candidate
  mode does not become effective before commit. Provider connection, turn
  detection, cancellation acknowledgement, media negotiation, mute, and playback
  continue to use the existing Classic/Realtime implementations. Replacing an
  idle Realtime text loop closes its provider connection without waiting for
  the provider's inactivity timeout.
- Worker ownership survives input-loop replacement. Each task retains its own
  context and model snapshot across steering and human handoff; new tasks use
  current configuration. Device-backend replacement waits for active Workers.
- Foreground cancellation does not cancel Workers. Explicit task cancellation
  retains the existing task API and partial-completion reporting semantics.
- Worker reports use a durable inbox. Text delivery completes after context
  insertion; audio delivery completes after the announcement and playback
  drain. Three unsuccessful audio attempts no longer count as delivery.
- A terminal Worker report activates Realtime from standby once per batch.
  If that session cannot deliver it, the report waits for the next activation.
  The default legacy path keeps task events pending until the user activates it.
- User-action requests remain unresolved until the task manager accepts the
  matching continuation. Changing a waiting task's goal invalidates the old
  request. Existing tools and clients retain their task-action flow.
- Workers persist a running checkpoint before device execution. A restart
  converts unfinished work, including pending confirmations, into interruption
  reports and never automatically replays potentially completed device actions.
  Failed outcome writes remain pending for retry; the device work is not rerun.
- Text reports revalidate the task revision and confirmation token after waiting
  for foreground admission, before committing history and broadcasting a notice.

The shared foreground controller lives in `internal/useragent`; the existing
engine/media loops remain adapters around it. Serialized semantic events and
binary PCM continue to use `internal/stream` and the existing media transports.
Realtime typed chat retains its text-only attachment contract; unsupported
attachments are rejected explicitly. Classic keeps its existing attachment input.

## Storage and recovery

```text
sessions/
  .user-agent-migration.json   # restartable migration/export manifest
  user/                       # canonical foreground history and artifacts
    inbox.json                # pending Worker facts and delivery receipts
  workers/<task_id>/          # isolated Worker context and artifacts
  backend/                    # legacy context / schedule compatibility anchor
  user-legacy-*/              # preserved pre-adoption realtime history, if any
  backend-legacy-*/           # preserved backend history on rollback
```

Classic adoption copies the active backend transcript and its artifacts into a
candidate user store. Realtime adoption retains the existing user store. When
both histories exist, they are not interleaved by timestamp. Absolute attachment
and tool-result paths are mapped to the installed destination. Original files
remain available for recovery. Session metadata and compaction ancestry are
retained; user and legacy chunk stores remain searchable.

Model/provider changes retain portable messages and complete tool pairs while
discarding incompatible provider continuation fields in a new transcript
revision. New Worker traces stay out of the user history. Scheduled runs share
the serialized Worker execution lane and retain an explicit conversation anchor;
cleared or replaced anchors fail rather than reviving cleared history.

To return to the legacy path, set `user_agent_enabled = false` and restart. A
Classic rollback exports the current user conversation before selecting the
legacy backend store, preserving new turns and remapping their artifacts. An
export failure prevents startup and retains the new store for recovery.
Do not delete the migration manifest or manually replace session pointers.

## Rollout boundaries

The Worker execution budget remains one. Resource-aware multi-class dispatch,
Recap producers, proactive/hidden schedules, continuous video, richer Notice and
Confirm cards, and conversion of system-monitor notification producers to the
new inbox remain subsequent work. Current monitor speech retains its existing
notification manager. The staged switch reuses existing media shutdown behavior;
provider connection failure still follows that provider's existing reconnect and
error behavior rather than a speculative live connection before config commit.

Target-board validation with Gemini confirmed typed requests, tool continuation,
cancellation and the following turn, Web PCM input/output, and Worker execution
across both mode switches. Automatic Worker announcements sometimes returned
transcription without audio. Those reports remain pending until a channel
completes delivery; a Classic typed interaction can deliver them through text.
This remains an acceptance gap for automatic Realtime voice reporting. Hardware
wakeup, speaker audibility, acoustics, and echo cancellation still need an
in-room acceptance run.

Before enabling this path by default, validate real provider cancellation/replay
and playback on the target board, compare latency/memory with the legacy path,
and complete the remaining parity gates in the
[refactor design](user-agent-refactor-design.md). Protocol mocks and host tests
do not establish live service or board compatibility.
