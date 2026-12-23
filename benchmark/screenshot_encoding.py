"""Shared request and response helpers for the screenshot provider API."""

import base64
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


def encode_provider_frame(
    payload: bytes,
    *,
    width: int,
    height: int,
    seq: int,
    backend: str,
    source_width: int | None = None,
    source_height: int | None = None,
    pixel_format: str = "jpeg",
    stride: int = 0,
) -> dict[str, Any]:
    """Encode a full-frame capture, retaining source dimensions for input mapping."""
    return {
        "meta": {
            "seq": int(seq),
            "width": int(width),
            "height": int(height),
            "source_width": int(source_width or width),
            "source_height": int(source_height or height),
            "crop_x": 0,
            "crop_y": 0,
            "crop_width": int(width),
            "crop_height": int(height),
            "pixel_format": pixel_format,
            "stride": stride,
            "bytes": len(payload),
            "stale": False,
        },
        "capture_info": {"capture_backend": backend},
        "image": base64.b64encode(payload).decode("ascii"),
    }
