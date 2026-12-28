"""Input rules shared by the MobileGym, ADB Android and VPhone tools APIs."""

import json
import math
from typing import Any


MAX_SWIPE_HOLD_MS = 10_000
MAX_SWIPE_STEPS = 1_000

_SWIPE_DIRECTIONS = {
    "up": ("y", -1),
    "down": ("y", 1),
    "left": ("x", -1),
    "right": ("x", 1),
}

_ALLOWED_FIELDS = {
    "touch_gesture": {
        "type", "point", "start", "end", "x", "y", "start_x", "start_y",
        "end_x", "end_y", "direction", "speed", "duration_ms", "hold_before_ms", "hold_after_ms",
        "hold_ms", "pause_ms", "steps", "button",
    },
    "mouse_move": {"x", "y"},
    "quick_action": {"action", "list", "alternative", "alternative_index"},
}


def decode_tool_input(request_body: dict[str, Any]) -> str:
    """Preserve explicit raw input and unwrap one layer of quoted JSON strings."""
    raw = request_body.get("raw_input")
    if raw is not None:
        return str(raw)
    value = request_body.get("input")
    if value is None:
        return ""
    if not isinstance(value, str):
        return json.dumps(value)

    trimmed = value.strip()
    if trimmed in ("", "null"):
        return ""
    if trimmed.startswith('"') and trimmed.endswith('"'):
        try:
            return json.loads(trimmed)
        except json.JSONDecodeError:
            pass
    return trimmed


def parse_tool_input(raw_input: str, tool_name: str) -> dict[str, Any]:
    """Parse decoded tool input as a JSON object with the keyboard_text fallback."""
    if raw_input.strip() in {"", "null", "{}"}:
        return {}
    try:
        parsed = json.loads(raw_input)
    except json.JSONDecodeError as exc:
        if tool_name == "keyboard_text":
            return {"text": raw_input.strip()}
        raise ValueError(f"tool input must be valid JSON: {raw_input}") from exc
    if isinstance(parsed, str) and tool_name == "keyboard_text":
        return {"text": parsed}
    if not isinstance(parsed, dict):
        raise ValueError("tool input must be a JSON object")
    return parsed


def unknown_tool_fields(tool_name: str, tool_input: dict[str, Any]) -> list[str]:
    allowed = _ALLOWED_FIELDS.get(tool_name)
    return [] if allowed is None else sorted(set(tool_input) - allowed)


def _coordinate(value: Any, name: str, nonfinite_error: str) -> float:
    try:
        parsed = float(value)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"{name} must be a number") from exc
    if not math.isfinite(parsed):
        raise ValueError(f"{name} {nonfinite_error}")
    return parsed


def normalized_point_arg(
    tool_input: dict[str, Any],
    *,
    field: str = "point",
    x_key: str = "x",
    y_key: str = "y",
    nonfinite_error: str = "must be a finite number",
) -> dict[str, float]:
    """Read a normalized point from an object, a pair, or separate coordinates."""
    point = tool_input.get(field)
    if isinstance(point, dict):
        unknown = sorted(set(point) - {"x", "y"})
        if unknown:
            raise ValueError(f"unknown {field} fields: {unknown!r}")
        if "x" not in point or "y" not in point:
            raise ValueError(f"{field}.x and {field}.y are required")
        x, y = point["x"], point["y"]
        x_key, y_key = f"{field}.x", f"{field}.y"
    elif isinstance(point, (list, tuple)):
        if len(point) != 2:
            raise ValueError(f"{field} must contain [x, y]")
        x, y = point
        x_key, y_key = f"{field}[0]", f"{field}[1]"
    elif x_key in tool_input and y_key in tool_input:
        x, y = tool_input[x_key], tool_input[y_key]
    else:
        raise ValueError(f"{field} is required")

    x = _coordinate(x, x_key, nonfinite_error)
    y = _coordinate(y, y_key, nonfinite_error)
    if not 0 <= x <= 1000 or not 0 <= y <= 1000:
        raise ValueError("coordinates must use the normalized 0-1000 scale")
    return {"x": x, "y": y}


def directional_swipe_end(
    start: dict[str, float], direction: str, speed: float, duration_ms: int | None
) -> dict[str, float]:
    """Move to the screen edge unless the caller specified a duration."""
    if not direction:
        raise ValueError("end or direction is required for swipe")
    if direction not in _SWIPE_DIRECTIONS:
        raise ValueError(f"unsupported swipe direction: {direction!r}; use up, down, left, or right")

    axis, sign = _SWIPE_DIRECTIONS[direction]
    end = dict(start)
    if duration_ms is None:
        end[axis] = 0.0 if sign < 0 else 1000.0
    else:
        end[axis] += sign * speed * duration_ms / 1000
    if not 0 <= end["x"] <= 1000 or not 0 <= end["y"] <= 1000:
        raise ValueError("speed and duration_ms move the swipe past the screen edge")
    return end


def swipe_timing_options(tool_input: dict[str, Any]) -> dict[str, int]:
    options: dict[str, int] = {}
    for name, minimum, maximum in (
        ("hold_before_ms", 0, MAX_SWIPE_HOLD_MS),
        ("hold_after_ms", 0, MAX_SWIPE_HOLD_MS),
        ("steps", 1, MAX_SWIPE_STEPS),
    ):
        value = tool_input.get(name)
        if value is None:
            continue
        if isinstance(value, bool) or not isinstance(value, int) or not minimum <= value <= maximum:
            raise ValueError(f"{name} must be an integer in range [{minimum}, {maximum}]")
        options[name] = value
    return options
