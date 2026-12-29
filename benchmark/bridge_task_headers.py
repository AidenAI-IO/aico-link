"""Task routing headers shared by the environment bridges."""

from typing import Any


BENCHMARK_TASK_ID_HEADER = "benchmark-task-id"


def benchmark_task_id_from_headers(headers: Any) -> str:
    if headers is None:
        return ""
    for name in (BENCHMARK_TASK_ID_HEADER, "x-benchmark-task-id"):
        try:
            value = headers.get(name)
        except AttributeError:
            value = None
        if value:
            return str(value).strip()
    return ""
