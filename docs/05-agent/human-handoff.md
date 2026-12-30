---
sidebar_position: 14
---

# When a task needs your help

If a Worker cannot safely continue without you, it **ends the task**. Its
final answer explains what is done, what is unfinished, and what you need
to do on the device. The device is released for other work. A completed
Worker run means it returned an answer, not that the original goal succeeded.

## Phone unlock requests

For iOS or Android, turn on **Allow phone unlock requests** in Basic Settings
(`basic_settings.device.allow_unlock_requests`, off by default). This adds
`request_phone_unlock` to interactive GUI tasks. It requires a fresh USB
connection reading and a matching Phone Bridge record for this connection.
USB alone cannot identify a phone or tell whether its screen is locked.

The request ends the run without attaching a keyboard. Unlock on the phone,
then tell Aico to continue. Aico does not need your passcode.

## Example

> Please sign in to the banking app on your phone. I reached the sign-in
> page but couldn't download the statement.

Enter passwords, verification codes and payment details only on the device,
never in chat. Check the recipient, amount and other details yourself before
approving a sensitive action.

## What Aico asks for

| Type | When | How you answer |
| --- | --- | --- |
| Your turn (`user_action`) | Only you can do it, such as signing in or paying | Do it on the device, then tell Aico to continue |
| Approval (`approval`) | A yes or no before a sensitive step | **Approve** or **Cancel**, or say so |
| Choice (`choice`) | Two to four options fit your request | Tap an option, or say it |

The request appears in the conversation and, on iPhone, in the
[Live Activity](live-activity.md). It stays until you answer it or drop it.
Payments never get a button: you always confirm them on the device.

## Continuing later

Tapping an option or **Approve** starts new work that continues from where the
last one stopped. **Cancel** starts nothing. Finishing a manual step does not
restart the Worker, so ask the assistant to continue when ready. New work must
check the current state before acting, especially before repeating a step that
may already have taken effect.

A request is settled once. If you tap a button and also answer by voice, only
the first answer counts. To drop a request, say so or press the stop button on
the Live Activity.

While a Worker can still make progress, it can send a brief
[progress report](foreground-background-agents.md) instead. These updates
do not require a reply and are not final results.

## How it works

A Worker ends with the `finish` tool. With `outcome: "takeover"` it names the
type, a reason, one short instruction and, for a choice, the options. The task
still completes and releases the device; there is no paused state.

The task manager publishes `task.finished` for the result of this Worker run
and `task.takeover` for the handoff request. Delivering the result to the
foreground assistant settles `task.finished` whether or not the assistant
speaks. `task.takeover` stays pending across restarts until the user responds
or the request is cancelled.

| Method and path | Purpose |
| --- | --- |
| `GET /api/agent-tasks` | `takeovers` lists the finished tasks still waiting, oldest first. |
| `POST /api/agent-tasks/{id}/takeover` | `{"option_id": "..."}` answers one. Approvals use `approve` and `reject`. Returns the new `task`, if any; `409` if it was already settled and `400` for an unknown option. |

`/api/conversation` holds one row of type `takeover` per request. Its `status`
moves from `waiting` to `answered` (by a button) or `closed` (by voice, or
dropped). Its `takeover` object carries `task_id`, `type`, `instruction`,
`options` and the chosen `answer`. Clients show these rows and never read the
event queue.

A button answer reaches the voice assistant as a private note, so it neither
asks again nor starts the work again. Scheduled runs cannot hand over this way;
they end with instructions in their answer.
