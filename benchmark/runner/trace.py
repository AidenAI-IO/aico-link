from __future__ import annotations
import json
import math
import re
import shlex
from collections.abc import Mapping
from typing import Any
from runner.models import ToolCall, Trace


def _safe_loads(s: str) -> Any:
    try:
        return json.loads(s) if s else {}
    except (json.JSONDecodeError, TypeError):
        return None


def tool_result_failed(
    message: dict[str, Any], content: Any = None, *, tool_name: str = ""
) -> bool:
    """Return whether a history tool_result reports failure.

    Shared by trace matching and history metrics so both count the same results.
    """
    if message.get("is_error") or message.get("tool_error") is not None:
        return True
    raw = message.get("content")
    has_payload = isinstance(raw, str) and raw.strip() != ""
    if not has_payload:
        obs = message.get("observation")
        if isinstance(obs, str) and obs.strip() != "":
            raw = obs
            has_payload = True
    if content is None:
        content = _safe_loads(raw) if has_payload else {}
    if isinstance(content, dict) and (bool(content.get("is_error")) or content.get("ok") is False):
        return True
    resolved_tool = tool_name or str(message.get("tool_name") or "")
    if resolved_tool == "create_agent_task":
        # The Classic User Agent wrapper returns {"error": "..."} with a nil Go
        # error when rejecting a dispatch (e.g. empty task or unavailable worker).
        if isinstance(content, dict):
            if bool(content.get("error")):
                return True
            if (has_payload or content) and not str(content.get("id") or "").strip():
                return True
        elif has_payload:
            return True
    return False


_TOOL_EXCHANGE_TYPES = {"tool_call", "tool_result"}


def _matches_tool_event(message: dict[str, Any], event: dict[str, Any]) -> bool:
    if message.get("type") != event.get("type") or message.get("tool_name") != event.get("tool_name"):
        return False
    if event.get("type") != "tool_call":
        return True
    history_input = message.get("tool_input", "")
    episode_input = event.get("tool_input", "")
    parsed_input = _safe_loads(history_input)
    return history_input == episode_input or (parsed_input is not None and parsed_input == _safe_loads(episode_input))


def tool_execution_history(
    history: list[dict[str, Any]], episode: dict[str, Any] | None,
) -> list[dict[str, Any]]:
    """Recover recorded executions missing from the public history snapshot."""
    if isinstance(episode, dict) and episode.get("events_incomplete") is True:
        # Partial delegated episodes cannot safely reconstruct/replace the full
        # merged history (e.g. a Worker-only conact_fold would drop foreground
        # or sibling Worker calls).
        return history
    events = episode.get("events") if isinstance(episode, dict) else None
    if not isinstance(events, list):
        return history
    events = [event for event in events if isinstance(event, dict)]
    last_fold = next((i for i in reversed(range(len(events))) if events[i].get("type") == "conact_fold"), None)
    positions = [i for i, message in enumerate(history) if message.get("type") in _TOOL_EXCHANGE_TYPES]
    if last_fold is None:
        recorded = [event for event in events if event.get("type") in _TOOL_EXCHANGE_TYPES]
        missing = len(recorded) - len(positions)
        # The recorder can finish one execution while the client takes its
        # history snapshot. Require an exact prefix and a complete final pair.
        if missing in (1, 2) and len(recorded) >= 2:
            call, result = recorded[-2:]
            if (call["type"] == "tool_call" and result["type"] == "tool_result"
                    and call.get("tool_name") and call["tool_name"] == result.get("tool_name")
                    and all(_matches_tool_event(history[i], event) for i, event in zip(positions, recorded))):
                return history + recorded[-missing:]
        return history

    before_fold = [event for event in events[:last_fold] if event.get("type") in _TOOL_EXCHANGE_TYPES]
    after_fold = [event for event in events[last_fold + 1:] if event.get("type") in _TOOL_EXCHANGE_TYPES]

    # The episode records completed executions. Keep a trailing unfinished call
    # from history, but only use history's completed exchanges when they align
    # with the episode suffix. This preserves surviving screenshot observations.
    pending = None
    if positions and history[positions[-1]].get("type") == "tool_call" and (
        not after_fold or after_fold[-1].get("type") == "tool_result"
    ):
        pending = positions.pop()
    if after_fold and len(positions) >= len(after_fold):
        suffix = positions[-len(after_fold):]
        if all(_matches_tool_event(history[i], event) for i, event in zip(suffix, after_fold)):
            return before_fold + history[suffix[0]:]

    # A fold marker is bookkeeping and does not represent a normal tool exchange.
    # Keep the assistant reply and rely on the episode for recorded executions.
    reply = [message for message in history if message.get("type") == "assistant"]
    # If the suffix could not be aligned, a pending history call could be one
    # of the executions already recorded in the episode.
    unfinished = [history[pending]] if not after_fold and pending is not None else []
    return before_fold + after_fold + unfinished + reply[-1:]


def extract_trace(history: list[dict[str, Any]]) -> Trace:
    tool_calls: list[ToolCall] = []
    final_response = ""
    step = 0
    pending: dict[str, Any] | None = None
    last_result: ToolCall | None = None
    for msg in history:
        mtype = msg.get("type")
        if mtype != "state":
            last_result = None
        if mtype == "tool_call":
            if pending is not None:
                tool_calls.append(ToolCall(**pending))
            step += 1
            args = _safe_loads(msg.get("tool_input", "")) or {}
            if not isinstance(args, dict):
                args = {}
            pending = {"step": step, "tool": msg.get("tool_name", ""),
                       "input": args, "has_screenshot": False, "has_result": False}
        elif mtype == "tool_result" and pending is not None:
            raw = msg.get("content", "")
            content = _safe_loads(raw)
            pending["has_result"] = True
            pending["is_error"] = tool_result_failed(msg, content, tool_name=pending["tool"])
            if isinstance(content, dict) and content.get("data"):
                pending["has_screenshot"] = True
            elif isinstance(raw, str) and "screenshot observation" in raw.lower():
                # New agent history omits base64 image data and emits a text
                # summary instead (e.g. "... returned a screenshot observation ...").
                pending["has_screenshot"] = True
            tool_calls.append(ToolCall(**pending))
            last_result = tool_calls[-1]
            pending = None
        elif mtype == "state" and last_result is not None:
            # The daemon emits post-action images as state messages immediately
            # after the result. Initial/unrelated state images are not tool shots.
            caption = f"screenshot observation returned by the {last_result.tool} tool."
            attachments = msg.get("attachments") or []
            text = str(msg.get("content", ""))
            cli_caption = last_result.tool == "shell" and text.startswith(("Device CLI screenshot sheet.", "Device CLI screenshot."))
            if (caption in text or cli_caption) and any(
                isinstance(item, dict) and item.get("kind") == "image"
                for item in attachments
            ):
                last_result.has_screenshot = True
        elif mtype == "assistant":
            final_response = msg.get("content", "")
    if pending is not None:
        tool_calls.append(ToolCall(**pending))
    return Trace(
        tool_calls=tool_calls,
        final_response=final_response,
        total_tool_calls=len(tool_calls),
        total_duration_ms=0,
    )


def episode_device_cli_calls(event: Mapping[str, Any], step: int = 0) -> list[ToolCall]:
    metadata = event.get("metadata")
    if event.get("type") != "tool_result" or event.get("tool_name") != "shell" or not isinstance(metadata, dict):
        return []
    calls = metadata.get("device_cli_calls")
    if not isinstance(calls, list):
        return []
    parsed = []
    for item in calls:
        if not (isinstance(item, dict) and isinstance(item.get("tool"), str)
                and isinstance(item.get("input"), dict) and isinstance(item.get("is_error"), bool)):
            continue
        duration = item.get("duration_ms")
        parsed.append(ToolCall(
            step=step, tool=item["tool"], input=item["input"],
            is_error=item["is_error"] or item.get("not_dispatched") is True,
            not_dispatched=item.get("not_dispatched") is True,
            duration_ms=duration if type(duration) is int and duration >= 0 else None,
        ))
    return parsed


# Only literal device-cli commands joined by && qualify. Never parse or
# exempt arbitrary shell programs, even if they dispatched a CLI call.
_CLI_LITERAL = r"(?:[a-zA-Z0-9_./,:+@%=-]+|'[^']*'|\"[^\"$`\\]*\")"
_CLI_COMMAND = re.compile(rf"device-cli(?:[ \t]+{_CLI_LITERAL})+")
_CLI_CHAIN = re.compile(rf"{_CLI_COMMAND.pattern}(?:[ \t]+&&[ \t]+{_CLI_COMMAND.pattern})*")
_APP_DATA_VERBS = {
    "clipboard": {"read", "write"}, "calendar": {"query", "create", "delete"},
    "contacts": {"query", "create", "update"}, "notification": {"send"},
}


def is_device_cli_shell(tc: ToolCall) -> bool:
    if tc.tool != "shell" or not isinstance(tc.input, dict):
        return False
    command = tc.input.get("command")
    return (bool(tc.device_cli_calls) and isinstance(command, str)
            and not tc.input.get("background") and "action" not in tc.input
            and _CLI_CHAIN.fullmatch(command.strip()) is not None)


_CLI_TOOL_NAMES = {
    **dict.fromkeys(("tap", "double-tap", "long-press", "swipe", "drag-start", "drag-release"), "touch_gesture"),
    **dict.fromkeys(("home", "back", "quick"), "quick_action"),
    **dict.fromkeys(("key", "enter"), "keyboard_tap"),
    "type": "enter_text", "open": "open_app", "url": "open_url", "look": "screenshot",
    "scroll": "mouse_scroll", "move": "mouse_move", "wait": "device_cli_wait",
}


def _app_flag_args(domain: str, action: str, args: list[str]) -> dict[str, Any] | None:
    allowed = {
        ("calendar", "query"): {"from", "to"},
        ("calendar", "create"): {"title", "start-at", "end-at", "all-day", "location", "notes", "alarm-minutes-before"},
        ("calendar", "delete"): {"event-id"},
        ("contacts", "query"): {"query", "limit"},
        ("contacts", "create"): {"name", "phone-number", "email", "organization", "notes"},
        ("contacts", "update"): {"contact-id", "name", "phone-number", "email", "organization", "notes"},
        ("notification", "send"): {"title", "body", "schedule-at", "sound", "badge"},
    }.get((domain, action), set())
    if not allowed:
        return None
    fields: dict[str, Any] = {}
    pos = 0
    while pos < len(args):
        flag, inline, value = args[pos].partition("=")
        pos += 1
        if not flag.startswith("--"):
            return None
        name = flag.removeprefix("--")
        if (domain, action) == ("calendar", "query"):
            name = {"start": "from", "end": "to"}.get(name, name)
        key = name.replace("-", "_")
        if name not in allowed or key in fields:
            return None
        if name in {"all-day", "sound"}:
            if inline and value not in {"true", "false"}:
                return None
            fields[key] = not inline or value == "true"
            continue
        if not inline:
            if pos == len(args) or args[pos].startswith("--"):
                return None
            value = args[pos]
            pos += 1
        if name in {"alarm-minutes-before", "limit", "badge"}:
            if not re.fullmatch(r"\+?[0-9]{1,19}", value):
                return None
            n = int(value)
            if name == "limit" and n == 0:
                return None
            fields[key] = n
        elif name in {"phone-number", "email"}:
            if not value.strip():
                return None
            key = "phone_numbers" if name == "phone-number" else "emails"
            fields.setdefault(key, []).append(value)
        else:
            fields[key] = value
    return fields


# Recognize simple shell diagnostics around CLI commands for argument recovery.
# This is deliberately separate from is_device_cli_shell's transport policy.
_SHELL_TOKEN = re.compile(rf"(?P<word>(?:{_CLI_LITERAL})+)|(?P<status>\"[^\"$`\\]*\$\?[^\"$`\\]*\")|(?P<op>&&|>>|[;|<>])")
_DIAGNOSTIC_COMMANDS = {"echo", "wc", "od", "head"}


def _literal_cli_commands(command: str) -> list[list[str]]:
    commands = []
    words: list[str] = []
    redirect = False
    piped = False
    pos = 0
    command = command.strip()
    while pos < len(command):
        if command[pos] in " \t":
            pos += 1
            continue
        token = _SHELL_TOKEN.match(command, pos)
        if token is None:
            return []
        pos = token.end()
        op = token.group("op")
        if op in {"<", ">", ">>"}:
            if not words or redirect:
                return []
            redirect = True
        elif op:
            if not words or redirect:
                return []
            if words[0] == "device-cli" and not piped:
                commands.append(words[1:])
            elif words[0] not in _DIAGNOSTIC_COMMANDS:
                return []
            words = []
            piped = op == "|"
        else:
            # Reject partially tokenized words, including shell expansions.
            if pos < len(command) and command[pos] not in " \t;|<>&":
                return []
            if token.group("status") and (not words or words[0] != "echo" or redirect):
                return []
            if redirect:
                redirect = False
            else:
                words.extend(shlex.split(token[0]))
    if redirect:
        return []
    if words and words[0] == "device-cli" and not piped:
        commands.append(words[1:])
    elif words and words[0] not in _DIAGNOSTIC_COMMANDS:
        return []
    return commands


def _restore_app_data_args(tc: ToolCall) -> None:
    # Match the recorded sequence before assigning any redacted inputs. Shell
    # text cannot establish execution or success, including a short-circuited tail.
    command = tc.input.get("command")
    if (tc.tool != "shell" or not isinstance(command, str) or tc.input.get("background")
            or "action" in tc.input or not any(set(call.input) <= {"action"} for call in tc.device_cli_calls)):
        return
    parsed: list[tuple[str, dict[str, Any]]] = []
    for args in _literal_cli_commands(command):
        if not args:
            return
        if args[:2] == ["type", "--at"] and len(args) == 6 and args[4] == "--":
            # The CLI drops the separator before literal text, e.g. "--help".
            args = args[:4] + args[5:]
        if args[0] == "drag":
            parsed.extend([("touch_gesture", {}), ("touch_gesture", {})])
        elif args[:2] == ["type", "--at"] and len(args) == 5:
            # The Agent shell records the focusing tap before the text entry.
            parsed.extend([("touch_gesture", {}), ("enter_text", {})])
        elif args[:2] == ["app", "type"] and len(args) == 3:
            parsed.append(("enter_text", {"route": "app", "text": args[2]}))
        elif args[0] in _CLI_TOOL_NAMES:
            parsed.append((_CLI_TOOL_NAMES[args[0]], {}))
        elif (args[0] == "app" and len(args) >= 3 and args[1] in {"calendar", "contacts", "notification"}
              and (len(args) == 3 or args[3].startswith("--"))):
            fields = _app_flag_args(args[1], args[2], args[3:])
            if fields is None:
                return
            parsed.append(("bridge_" + args[1], {**fields, "action": args[2]}))
        elif args[0] == "app" and len(args) in (3, 4):
            domain, verb = args[1:3]
            if verb not in _APP_DATA_VERBS.get(domain, ()):
                return
            if domain == "clipboard":
                if len(args) != (3 if verb == "read" else 4):
                    return
                fields = {} if verb == "read" else {"text": args[3]}
            else:
                fields = _safe_loads(args[3]) if len(args) == 4 else None
                if not isinstance(fields, dict) or any(k.lower() == "action" for k in fields):
                    return
            parsed.append(("bridge_" + domain, {**fields, "action": verb}))
        else:
            return
    recorded = tc.device_cli_calls
    if len(parsed) != len(recorded):
        if not (0 < len(recorded) < len(parsed) and tc.is_error and recorded[-1].is_error
                and is_device_cli_shell(tc)):
            return
        parsed = parsed[:len(recorded)]
    if [name for name, _ in parsed] != [call.tool for call in recorded]:
        return
    for (_, fields), call in zip(parsed, recorded):
        if not call.input or (fields and call.input == {"action": fields.get("action")}):
            call.input = fields


def effective_tool_calls(trace: Trace) -> list[ToolCall]:
    """Keep outer calls for shell policy and expand recorded actions in order."""
    return [call for outer in trace.tool_calls for call in (outer, *outer.device_cli_calls)]


def apply_episode_tool_evidence(trace: Trace, episode: dict[str, Any] | None) -> bool:
    """Apply episode-only tool evidence to the history-derived trace.

    Public history omits error status and records the model's raw arguments.
    The episode records each result's error status and, when the model uses
    pixel coordinates, the normalized arguments the device received. A result
    whose tool_error marks action_completed means the device action succeeded
    and only post-action verification failed, so the call still counts as
    executed. Results pair with calls in order; a count or name mismatch leaves
    the trace as-is.

    Returns whether the trace now carries episode evidence for every completed
    call. False means error status and device-facing arguments are unverified.
    """
    completed = [tc for tc in trace.tool_calls if tc.has_result]
    if not completed:
        return True
    events = episode.get("events") if isinstance(episode, dict) else None
    if not isinstance(events, list):
        return False
    results: list[tuple[dict[str, Any], dict[str, Any] | None]] = []
    mapping: tuple[str, dict[str, Any]] | None = None
    for event in events:
        if not isinstance(event, dict):
            continue
        if event.get("type") == "visual_coordinate_mapping":
            # Recorded during execution, before that call's result.
            metadata = event.get("metadata") if isinstance(event.get("metadata"), dict) else {}
            normalized = metadata.get("normalized_input")
            if isinstance(normalized, str):
                normalized = _safe_loads(normalized)
            mapping = (str(metadata.get("tool") or ""), normalized) if isinstance(normalized, dict) else None
        elif event.get("type") == "tool_result":
            tool_name = str(event.get("tool_name") or "")
            results.append((event, mapping[1] if mapping and mapping[0] == tool_name else None))
            mapping = None
    # Only calls whose result reached history can pair with episode results; a
    # trailing unfinished call must not discard evidence for completed ones.
    if len(results) != len(completed):
        return False
    if any(str(r.get("tool_name") or "") != tc.tool for (r, _), tc in zip(results, completed)):
        return False
    for (result, normalized), tool_call in zip(results, completed):
        tool_call.device_cli_calls = episode_device_cli_calls(result, tool_call.step)
        metadata = result.get("metadata")
        if (isinstance(metadata, dict) and metadata.get("has_screenshot") is True
                or isinstance(result.get("screenshot_ref"), str) and result["screenshot_ref"].strip()):
            tool_call.has_screenshot = True
        tool_error = result.get("tool_error")
        details = tool_error.get("details") if isinstance(tool_error, dict) else None
        if isinstance(details, dict) and details.get("action_completed") is True:
            # The device action succeeded; only post-action verification
            # (stable-screen wait or screenshot) failed.
            tool_call.is_error = False
        elif tool_result_failed(result, tool_name=tool_call.tool):
            tool_call.is_error = True
        _restore_app_data_args(tool_call)
        if normalized is not None:
            tool_call.input = normalized
    return True


def trace_has_skill_read(trace: Trace, skill_name: str) -> bool:
    target = skill_name.strip()
    if not target:
        return False
    for tc in trace.tool_calls:
        if tc.tool != "skill_read":
            continue
        inp = tc.input if isinstance(tc.input, dict) else {}
        name = str(inp.get("name") or inp.get("skill") or "").strip()
        if name == target:
            return True
    return False


def extract_step_screenshots(history: list[dict[str, Any]]) -> list[tuple[str, str]]:
    """Returns list of (tool_name, base64_jpeg) pairs from tool_result messages."""
    result: list[tuple[str, str]] = []
    last_tool_name = ""
    for msg in history:
        if msg.get("type") == "tool_call":
            last_tool_name = msg.get("tool_name", "")
        elif msg.get("type") == "tool_result":
            content = _safe_loads(msg.get("content", ""))
            if isinstance(content, dict):
                data = content.get("data")
                if data:
                    result.append((last_tool_name or msg.get("tool_name", ""), data))
    return result


def tool_result_evidence(history: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Keep execution outcomes for judging, without duplicating inline images."""
    results = []
    last_tool_name = ""
    for msg in history:
        if msg.get("type") == "tool_call":
            last_tool_name = msg.get("tool_name", "")
        if msg.get("type") != "tool_result":
            continue
        result = dict(msg)
        content = _safe_loads(msg.get("content", ""))
        if isinstance(content, dict) and isinstance(content.get("data"), str) and (
            "width" in content or "format" in content
            or (msg.get("tool_name") or last_tool_name) in {"screenshot", "touch_gesture"}
        ):
            content = {key: value for key, value in content.items() if key != "data"}
            result["content"] = json.dumps(content, ensure_ascii=False)
        results.append(result)
    return results


def human_handoff_requested(history: list[dict[str, Any]]) -> bool:
    for msg in history:
        if msg.get("type") != "tool_result" or msg.get("tool_name") != "request_user_action":
            continue
        content = _safe_loads(msg.get("content", ""))
        if isinstance(content, dict) and content.get("status") == "HUMAN_HANDOFF_REQUESTED":
            return True
    return False


def created_agent_task_ids(history: list[dict[str, Any]]) -> list[str]:
    """Return task IDs created by successful create_agent_task calls in order."""
    task_ids: list[str] = []
    seen: set[str] = set()
    for msg in history:
        if msg.get("type") != "tool_result" or msg.get("tool_name") != "create_agent_task":
            continue
        content = _safe_loads(msg.get("content", ""))
        if tool_result_failed(msg, content) or not isinstance(content, dict):
            continue
        task_id = str(content.get("id") or "").strip()
        if task_id and task_id not in seen:
            seen.add(task_id)
            task_ids.append(task_id)
    return task_ids


def _pending_user_action_text(action: Any) -> str:
    if not isinstance(action, Mapping):
        return ""
    parts = [
        str(action.get("reason") or "").strip(),
        str(action.get("details") or "").strip(),
        str(action.get("suggested_action") or "").strip(),
    ]
    return "\n".join(part for part in parts if part)


def _completed_episode_answer(episodes: list[dict[str, Any]]) -> str:
    for ep in reversed(episodes):
        status = str(ep.get("status") or "").strip().lower()
        # Finished episodes persisted by the daemon carry status="active";
        # reject running/interrupted/failed/cancelled entries.
        if status and status not in {"active", "completed"}:
            continue
        outcome = ep.get("outcome")
        if isinstance(outcome, dict):
            if outcome.get("success") is False:
                continue
            final_answer = outcome.get("final_answer")
            if isinstance(final_answer, str) and final_answer.strip():
                return final_answer.strip()
    return ""


def _is_truncated_prefix(truncated: str, full: str) -> bool:
    if not truncated or not full or full == truncated:
        return False
    for suffix in ("…", "..."):
        if truncated.endswith(suffix):
            prefix = truncated[: -len(suffix)]
            return bool(prefix) and len(full) > len(prefix) and full.startswith(prefix)
    return len(full) > len(truncated) and full.startswith(truncated)


def delegated_task_response_text(
    task_details: list[dict[str, Any]],
    worker_episodes: list[dict[str, Any]],
) -> str:
    """Resolve the user-visible final answer produced by delegated Worker task(s)."""
    episodes_by_task: dict[str, list[dict[str, Any]]] = {}
    for ep in worker_episodes:
        if not isinstance(ep, dict):
            continue
        tid = str(ep.get("task_id") or "").strip()
        if tid:
            episodes_by_task.setdefault(tid, []).append(ep)
    parts: list[str] = []
    for detail in task_details:
        task = detail.get("task") if isinstance(detail, dict) else None
        if not isinstance(task, dict):
            continue
        tid = str(task.get("id") or "").strip()
        task_status = str(task.get("status") or "").strip().lower()
        text = str(task.get("result") or "").strip()
        task_eps = episodes_by_task.get(tid, []) if tid else []
        episode_answer = _completed_episode_answer(task_eps) if task_eps else ""
        if episode_answer and (
            not text
            or (
                task_status in {"", "completed"}
                and _is_truncated_prefix(text, episode_answer)
            )
        ):
            text = episode_answer
        if not text and task_eps:
            for ep in reversed(task_eps):
                outcome = ep.get("outcome")
                if isinstance(outcome, dict) and isinstance(outcome.get("final_answer"), str):
                    candidate = outcome["final_answer"].strip()
                    if candidate:
                        text = candidate
                        break
        if not text:
            text = _pending_user_action_text(task.get("pending_user_action"))
        if not text:
            text = str(task.get("error") or "").strip()
        if text:
            parts.append(text)
    if parts:
        return "\n\n".join(parts)
    for ep in reversed(worker_episodes):
        outcome = ep.get("outcome") if isinstance(ep, dict) else None
        if isinstance(outcome, dict) and isinstance(outcome.get("final_answer"), str):
            candidate = outcome["final_answer"].strip()
            if candidate:
                return candidate
    return ""


def episode_tool_messages(episode: Mapping[str, Any]) -> list[dict[str, Any]]:
    """Convert recorded episode tool events into history-compatible messages."""
    events = episode.get("events") if isinstance(episode, Mapping) else None
    if not isinstance(events, list):
        return []
    episode_id = str(episode.get("id") or "").strip()
    messages: list[dict[str, Any]] = []
    for event in events:
        if not isinstance(event, Mapping):
            continue
        etype = event.get("type")
        if etype == "tool_call":
            msg: dict[str, Any] = {
                "type": "tool_call",
                "tool_name": str(event.get("tool_name") or ""),
                "tool_input": str(event.get("tool_input") or ""),
            }
            if episode_id:
                msg["episode_id"] = episode_id
            messages.append(msg)
        elif etype == "tool_result":
            content = event.get("content")
            if not isinstance(content, str) or not content:
                obs = event.get("observation")
                content = obs if isinstance(obs, str) else ""
            msg = {
                "type": "tool_result",
                "tool_name": str(event.get("tool_name") or ""),
                "content": content,
            }
            if event.get("is_error"):
                msg["is_error"] = True
            if event.get("tool_error") is not None:
                msg["tool_error"] = event["tool_error"]
            if episode_id:
                msg["episode_id"] = episode_id
            messages.append(msg)
    return messages


def _timeline_tool_messages(detail: Mapping[str, Any]) -> list[dict[str, Any]]:
    timeline = detail.get("timeline")
    steps = timeline.get("steps") if isinstance(timeline, Mapping) else None
    if not isinstance(steps, list):
        return []
    messages: list[dict[str, Any]] = []
    for step in steps:
        if not isinstance(step, Mapping) or step.get("kind") != "tool":
            continue
        tool_name = str(step.get("title") or "").strip()
        if not tool_name:
            continue
        status = str(step.get("status") or "").strip().lower()
        detail_text = str(step.get("detail") or "")
        messages.append({
            "type": "tool_call",
            "tool_name": tool_name,
            "tool_input": detail_text if status == "running" else "",
        })
        if status in {"done", "failed"}:
            res: dict[str, Any] = {
                "type": "tool_result",
                "tool_name": tool_name,
                "content": detail_text,
            }
            if status == "failed" or step.get("is_error"):
                res["is_error"] = True
            messages.append(res)
    return messages


def merge_delegated_history(
    fg_history: list[dict[str, Any]],
    task_details: list[dict[str, Any]],
    worker_episodes: list[dict[str, Any]],
) -> list[dict[str, Any]]:
    """Combine foreground Classic User Agent history with delegated Worker executions."""
    merged = list(fg_history)
    episodes_by_task: dict[str, list[dict[str, Any]]] = {}
    unassigned_episodes: list[dict[str, Any]] = []
    for ep in worker_episodes:
        if not isinstance(ep, dict):
            continue
        tid = str(ep.get("task_id") or "").strip()
        if tid:
            episodes_by_task.setdefault(tid, []).append(ep)
        else:
            unassigned_episodes.append(ep)

    seen_tasks: set[str] = set()
    for detail in task_details:
        task = detail.get("task") if isinstance(detail, dict) else None
        tid = str(task.get("id") or "").strip() if isinstance(task, dict) else ""
        if tid:
            seen_tasks.add(tid)
        task_eps = episodes_by_task.get(tid, []) if tid else []
        if task_eps:
            for ep in task_eps:
                merged.extend(episode_tool_messages(ep))
        elif isinstance(detail, Mapping):
            merged.extend(_timeline_tool_messages(detail))
    for tid, eps in episodes_by_task.items():
        if tid not in seen_tasks:
            for ep in eps:
                merged.extend(episode_tool_messages(ep))
    for ep in unassigned_episodes:
        merged.extend(episode_tool_messages(ep))

    # Always append the delegated final response (even if empty) so extract_trace
    # does not mistake the foreground's interim "I'm on it." acknowledgement for
    # the task outcome.
    merged.append({
        "type": "assistant",
        "content": delegated_task_response_text(task_details, worker_episodes),
    })
    return merged


_ADDITIVE_EPISODE_EXTRA_KEYS = (
    "prompt_tokens",
    "completion_tokens",
    "total_tokens",
    "cached_prompt_tokens",
    "reasoning_tokens",
    "llm_calls",
    "llm_time_ms",
    "total_duration_ms",
)


def _finite_non_negative(value: Any) -> float | int | None:
    if isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value) and value >= 0:
        return value
    return None


def merge_delegated_episode(
    fg_episode: dict[str, Any] | None,
    task_details: list[dict[str, Any]],
    worker_episodes: list[dict[str, Any]],
    *,
    expected_task_ids: list[str] | None = None,
    incomplete_task_ids: set[str] | list[str] | None = None,
) -> dict[str, Any] | None:
    """Merge foreground and Worker episodes into one coherent episode for evaluation."""
    valid_workers = [ep for ep in worker_episodes if isinstance(ep, dict)]
    expected_ids: list[str] = []
    seen_expected: set[str] = set()
    for tid in expected_task_ids or []:
        t = str(tid or "").strip()
        if t and t not in seen_expected:
            seen_expected.add(t)
            expected_ids.append(t)
    for detail in task_details:
        task = detail.get("task") if isinstance(detail, Mapping) else None
        t = str(task.get("id") or "").strip() if isinstance(task, Mapping) else ""
        if t and t not in seen_expected:
            seen_expected.add(t)
            expected_ids.append(t)

    if not valid_workers and not isinstance(fg_episode, dict):
        return None
    if not valid_workers and not expected_ids:
        return fg_episode

    worker_task_ids = {
        str(ep.get("task_id") or "").strip()
        for ep in valid_workers
        if str(ep.get("task_id") or "").strip()
    }
    incomplete_ids = {
        str(tid or "").strip()
        for tid in (incomplete_task_ids or ())
        if str(tid or "").strip()
    }
    missing_foreground = not isinstance(fg_episode, dict)
    missing_task_ids = [tid for tid in expected_ids if tid not in worker_task_ids]
    all_participants_present = (
        not missing_foreground
        and not missing_task_ids
        and not incomplete_ids
        and bool(valid_workers)
    )

    participants = [ep for ep in (fg_episode, *valid_workers) if isinstance(ep, dict)]
    base = dict(participants[0])
    events: list[dict[str, Any]] = []
    retrieved_refs: list[str] = []
    seen_refs: set[str] = set()
    for ep in participants:
        ep_events = ep.get("events")
        if isinstance(ep_events, list):
            events.extend(ev for ev in ep_events if isinstance(ev, dict))
        refs = ep.get("retrieved_memory_refs")
        if isinstance(refs, list):
            for ref in refs:
                if isinstance(ref, str) and ref.strip() and ref not in seen_refs:
                    seen_refs.add(ref)
                    retrieved_refs.append(ref)

    merged_extra: dict[str, Any] = {}
    if all_participants_present:
        extras = [ep.get("extra") if isinstance(ep.get("extra"), Mapping) else {} for ep in participants]
        for key in _ADDITIVE_EPISODE_EXTRA_KEYS:
            vals = [_finite_non_negative(extra.get(key)) for extra in extras]
            if all(val is not None for val in vals):
                merged_extra[key] = sum(vals)

        # Preserve complete cost semantics across foreground + Worker episodes.
        cost_values: list[float] = []
        cost_sources: set[str] = set()
        cost_complete = True
        for extra in extras:
            cost = _finite_non_negative(extra.get("cost_usd"))
            billed = extra.get("cost_reported_calls")
            calls = _finite_non_negative(extra.get("llm_calls"))
            ep_complete = cost is not None and (
                billed is None
                or (
                    _finite_non_negative(billed) is not None
                    and calls is not None
                    and calls > 0
                    and float(calls).is_integer()
                    and billed == calls
                )
            )
            if not ep_complete:
                cost_complete = False
                break
            cost_values.append(float(cost))
            source = extra.get("cost_source")
            if isinstance(source, str) and source.strip():
                cost_sources.add(source.strip())
        if cost_complete and cost_values:
            merged_extra["cost_usd"] = sum(cost_values)
            merged_extra["cost_source"] = next(iter(cost_sources)) if len(cost_sources) == 1 else "episode_reported"
            if "llm_calls" in merged_extra:
                merged_extra["cost_reported_calls"] = merged_extra["llm_calls"]
    else:
        merged_extra["metrics_incomplete"] = True

    if isinstance(fg_episode, dict):
        fg_extra = fg_episode.get("extra") if isinstance(fg_episode.get("extra"), Mapping) else {}
        ttft = _finite_non_negative(fg_extra.get("first_token_time_ms"))
        if ttft is not None:
            merged_extra["first_token_time_ms"] = ttft

    last_worker = valid_workers[-1] if valid_workers else None
    outcome = (
        dict(last_worker.get("outcome"))
        if isinstance(last_worker, Mapping) and isinstance(last_worker.get("outcome"), Mapping)
        else {}
    )
    final_answer = delegated_task_response_text(task_details, valid_workers)
    if final_answer and (
        not outcome.get("final_answer")
        or _is_truncated_prefix(str(outcome.get("final_answer") or ""), final_answer)
    ):
        outcome["final_answer"] = final_answer

    base["events"] = events
    base["retrieved_memory_refs"] = retrieved_refs
    base["extra"] = merged_extra
    if not all_participants_present:
        base["events_incomplete"] = True
    else:
        base.pop("events_incomplete", None)
    # Never inherit the foreground interim acknowledgement as the task outcome.
    base.pop("outcome", None)
    if outcome:
        base["outcome"] = outcome
    if expected_ids:
        base["delegated_task_ids"] = expected_ids
    worker_ep_ids = [str(ep.get("id") or "").strip() for ep in valid_workers if str(ep.get("id") or "").strip()]
    if worker_ep_ids:
        base["delegated_episode_ids"] = worker_ep_ids
    return base
