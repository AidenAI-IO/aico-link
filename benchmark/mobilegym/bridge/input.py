"""Low-level keyboard and persistent contact input for the browser simulator.

These primitives deliberately do not focus fields, fill values, or choose targets.
The Agent retains its text-input engine and observes screenshots after each action.
"""
from __future__ import annotations

from contextlib import suppress
from typing import Any


class SimulatorInput:
    def __init__(self, env: Any):
        self.env = env
        self.contact_active = False

    async def text(self, text: str) -> None:
        await self.env.send_input("text", text=text)

    async def keypress(self, keys: list[str]) -> None:
        aliases = {
            "ctrl": "Control", "control": "Control", "lctrl": "Control", "rctrl": "Control",
            "meta": "Control", "cmd": "Control", "super": "Control", "win": "Control",
            "shift": "Shift", "lshift": "Shift", "rshift": "Shift", "alt": "Alt",
            "enter": "Enter", "return": "Enter", "tab": "Tab", "space": "Space",
            "backspace": "Backspace", "delete": "Delete", "escape": "Escape", "esc": "Escape",
            "left": "ArrowLeft", "right": "ArrowRight", "up": "ArrowUp", "down": "ArrowDown",
            "home": "Home", "end": "End", "pageup": "PageUp", "pagedown": "PageDown",
        }
        chord = []
        for key in keys:
            normalized = key.strip().lower()
            if normalized in aliases:
                chord.append(aliases[normalized])
            elif len(normalized) == 1 and normalized.isascii() and normalized.isprintable():
                chord.append(normalized)
            else:
                raise ValueError(f"unsupported simulator keyboard key: {key!r}")
        await self.env.send_input("press", keys=chord)

    async def dismiss_panel(self) -> None:
        await self.env.send_input("dismiss_panel")

    async def contact(self, operation: str, point: dict[str, float]) -> None:
        if operation == "drag_start" and self.contact_active:
            raise ValueError("drag contact already active; release it first")
        if operation != "drag_start" and not self.contact_active:
            raise ValueError("no active drag contact; call drag_start first")
        try:
            x, y = point["x"], point["y"]
            params = {"point": [x, y]}
            if operation == "drag_start":
                # Match the local provider's activation toward the farthest edge.
                choices = [(1000-x, x+200, y), (1000-y, x, y+200), (x, x-200, y), (y, x, y-200)]
                _, ax, ay = max(choices, key=lambda item: item[0])
                params["activation"] = [ax, ay]
            await self.env.send_input(operation, **params)
            self.contact_active = operation != "drag_release"
        except BaseException:
            with suppress(Exception):
                await self.release()
            raise

    async def release(self) -> None:
        try:
            await self.env.send_input("cancel")
        finally:
            self.contact_active = False
