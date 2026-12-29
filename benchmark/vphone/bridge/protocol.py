"""Environment Bridge response helpers for VPhone iOS."""

from __future__ import annotations

import base64
from typing import Any

from screenshot_encoding import encode_provider_frame as _encode_provider_frame


def bridge_ok(data: Any | None = None) -> dict[str, Any]:
    return {"ok": True, "data": {} if data is None else data}


def bridge_error(code: str, message: str, status: int = 400) -> dict[str, Any]:
    return {"ok": False, "error": {"code": code, "message": message}, "status": status}


def encode_screenshot(
    payload: bytes,
    mime_type: str,
    width: int,
    height: int,
    *,
    source_width: int | None = None,
    source_height: int | None = None,
) -> dict[str, Any]:
    fmt = mime_type.split("/", 1)[-1] if "/" in mime_type else mime_type
    if fmt == "jpg":
        fmt = "jpeg"
    result: dict[str, Any] = {
        "width": int(width),
        "height": int(height),
        "format": fmt,
        "size": len(payload),
        "data": base64.b64encode(payload).decode("ascii"),
    }
    if source_width is not None and source_height is not None:
        result["source_width"] = int(source_width)
        result["source_height"] = int(source_height)
    return result


def encode_provider_frame(
    payload: bytes,
    *,
    width: int,
    height: int,
    pixel_format: str = "jpeg",
    backend: str = "vphone",
    seq: int = 1,
    source_width: int | None = None,
    source_height: int | None = None,
) -> dict[str, Any]:
    return _encode_provider_frame(
        payload,
        width=width,
        height=height,
        seq=seq,
        backend=backend,
        source_width=source_width,
        source_height=source_height,
        pixel_format=pixel_format,
    )
