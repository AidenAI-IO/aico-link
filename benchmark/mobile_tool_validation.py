"""Input rules shared by the MobileGym, ADB Android and VPhone tools APIs."""

from typing import Any


MAX_SWIPE_HOLD_MS = 10_000
MAX_SWIPE_STEPS = 1_000

_ALLOWED_FIELDS = {
    "touch_gesture": {
        "type", "point", "start", "end", "x", "y", "start_x", "start_y",
        "end_x", "end_y", "direction", "speed", "duration_ms", "hold_before_ms", "hold_after_ms",
        "hold_ms", "pause_ms", "steps", "button",
    },
    "mouse_move": {"x", "y"},
    "quick_action": {"action", "list", "alternative", "alternative_index"},
}


def unknown_tool_fields(tool_name: str, tool_input: dict[str, Any]) -> list[str]:
    allowed = _ALLOWED_FIELDS.get(tool_name)
    return [] if allowed is None else sorted(set(tool_input) - allowed)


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
