"""Task admission across suite processes sharing one MobileGym bridge on a CI host."""

from __future__ import annotations

import time
from collections.abc import Callable, Iterator
from contextlib import contextmanager
from pathlib import Path
from typing import TextIO


def _claim(directory: Path, count: int) -> TextIO:
    # Only the POSIX CI runner uses this path. Each open gets its own lock,
    # including when two tasks belong to threads of the same suite process.
    import fcntl

    if count < 1:
        raise ValueError("MobileGym requires at least one phone")
    # Only one waiter polls. Closing a file (including on process exit)
    # releases its lock, so a killed case cannot exhaust the pool.
    with (directory / "queue").open("a") as queue:
        fcntl.flock(queue, fcntl.LOCK_EX)
        while True:
            for index in range(count):
                slot = (directory / str(index)).open("a+", encoding="utf-8")
                try:
                    fcntl.flock(slot, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    slot.close()
                    continue
                return slot
            time.sleep(0.05)


@contextmanager
def phone_slot(
    directory: Path, count: int, route: str, release: Callable[[str], None],
) -> Iterator[None]:
    """Hold admission from before daemon startup through bridge route cleanup."""
    with _claim(directory, count) as slot:
        # The bridge owns the mapping to actual phones. A nonempty file under
        # an acquired lock means the previous worker died or release failed.
        slot.seek(0)
        previous = slot.read()
        if previous:
            release(previous)
        slot.truncate(0)
        slot.write(route)
        slot.flush()
        try:
            yield
        finally:
            release(route)
            slot.truncate(0)
