"""Response envelope helpers for the ADB Android environment bridge.

Mirrors benchmark/mobilegym/bridge/protocol.py so runner-side consumers
(capture.py, reset.py, read_environment_bridge_concurrency) see the same
shapes from both bridges.
"""

from __future__ import annotations

import base64
from typing import Any

from screenshot_encoding import encode_provider_frame as _encode_provider_frame


def bridge_ok(data: Any | None = None) -> dict[str, Any]:
    return {"ok": True, "data": {} if data is None else data}


def bridge_error(code: str, message: str, status: int = 400) -> dict[str, Any]:
    return {"ok": False, "error": {"code": code, "message": message}, "status": status}


def encode_screenshot(payload: bytes, mime_type: str, width: int, height: int) -> dict[str, Any]:
    fmt = mime_type.split("/", 1)[-1] if "/" in mime_type else mime_type
    if fmt == "jpg":
        fmt = "jpeg"
    return {
        "width": int(width),
        "height": int(height),
        "format": fmt,
        "size": len(payload),
        "data": base64.b64encode(payload).decode("ascii"),
    }


def encode_provider_frame(
    payload: bytes,
    *,
    width: int,
    height: int,
    pixel_format: str = "jpeg",
    backend: str = "adb",
    seq: int = 1,
    source_width: int | None = None,
    source_height: int | None = None,
    adb_device: dict[str, Any] | None = None,
) -> dict[str, Any]:
    frame = _encode_provider_frame(
        payload,
        width=width,
        height=height,
        seq=seq,
        backend=backend,
        source_width=source_width,
        source_height=source_height,
        pixel_format=pixel_format,
    )
    if adb_device:
        frame["capture_info"]["adb_device"] = adb_device
    return frame
