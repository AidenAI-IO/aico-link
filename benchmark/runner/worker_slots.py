"""Task admission across suite processes sharing CI Agent containers or MobileGym phones."""

from __future__ import annotations

import logging
import time
from collections.abc import Callable, Iterator
from contextlib import AbstractContextManager, contextmanager, nullcontext
from pathlib import Path
from typing import TextIO


logger = logging.getLogger(__name__)


class SlotUnavailable(RuntimeError):
    """Every candidate still has an Agent or route that could not be cleaned up."""


def claim_slot(directory: Path, count: int, blocked: set[Path] | None = None) -> TextIO:
    # Only the POSIX CI runner uses this path. Each open gets its own lock,
    # including when two tasks belong to threads of the same suite process.
    import fcntl

    if count < 1:
        raise ValueError("At least one worker slot is required")
    # Only one waiter polls. Closing a file (including on process exit)
    # releases its lock. The next owner checks the previous worker's markers.
    with (directory / "queue").open("a") as queue:
        fcntl.flock(queue, fcntl.LOCK_EX)
        while True:
            for index in range(count):
                path = directory / str(index)
                if blocked and path in blocked:
                    continue
                slot = path.open("a+", encoding="utf-8")
                try:
                    fcntl.flock(slot, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    slot.close()
                    continue
                return slot
            time.sleep(0.05)


def _cleanup(slot: TextIO, agent: Path, release: Callable[[str], None] | None) -> bool:
    # A worker can die between any two steps. Never drop the route while its
    # Agent might still be running. Both operations are safe to retry.
    try:
        slot.seek(0)
        route = slot.read()
        try:
            project = agent.read_text(encoding="utf-8")
        except FileNotFoundError:
            pass
        else:
            from runner.webui import stop_daemon_project

            if not project.startswith("aico-benchmark-agent-"):
                raise ValueError("Invalid Agent project marker")
            stop_daemon_project(project)
            agent.unlink()
        if route:
            if release is None:
                raise ValueError("Unexpected phone route in isolated pool")
            release(route)
            slot.truncate(0)
    except Exception as exc:
        logger.warning("Worker slot %s still needs cleanup: %s", slot.name, exc)
        return False
    return True


@contextmanager
def worker_slot(
    directory: Path, count: int, route: str = "", release: Callable[[str], None] | None = None,
    *, wait_lock: AbstractContextManager | None = None,
) -> Iterator[Path]:
    """Hold the slot through verified Agent shutdown and any bridge route cleanup."""
    blocked: set[Path] = set()
    while True:
        # Queue at most one waiter per suite. Release this local lock
        # immediately on admission so siblings can fill every idle slot.
        with wait_lock or nullcontext():
            slot = claim_slot(directory, count, blocked)
        with slot:
            path = Path(slot.name)
            agent = path.with_suffix(".agent")
            if not _cleanup(slot, agent, release):
                # Try each stale slot at most once per claimant. Later tasks
                # can retry it, even when this task had no usable slots.
                blocked.add(path)
                if len(blocked) == count:
                    raise SlotUnavailable("No worker slot passed cleanup")
                continue
            slot.write(route)
            slot.flush()
            try:
                yield agent
            finally:
                _cleanup(slot, agent, release)
            return
