"""Parse the JPEG quality requested through the screenshot provider API."""

from typing import Any


def screenshot_quality(payload: dict[str, Any]) -> int | None:
    value = payload.get("quality")
    if value is None:
        return None
    try:
        quality = int(value)
    except (TypeError, ValueError, OverflowError) as exc:
        raise ValueError("quality must be an integer") from exc
    return min(100, quality) if quality > 0 else None
