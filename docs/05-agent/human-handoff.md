---
sidebar_position: 14
---

# When a task needs your help

If a Worker cannot safely continue without you, it **ends the task**. Its
final answer explains what is done, what is unfinished, and what you need
to do on the device. The device is released for other work. A completed
Worker run means it returned an answer, not that the original goal succeeded.

## Example

> Please sign in to the banking app on your phone. I reached the sign-in
> page but couldn't download the statement.

Enter passwords, verification codes and payment details only on the device,
never in chat. Check the recipient, amount and other details yourself before
approving a sensitive action.

## Continuing later

Finishing the manual step does not restart the Worker. Ask the assistant to
continue when ready. New work must check the current state before acting,
especially before repeating a step that may already have taken effect.

While a Worker can still make progress, it can send a brief
[progress report](foreground-background-agents.md) instead. These updates
do not require a reply and are not final results.
