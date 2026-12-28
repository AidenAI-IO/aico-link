"""Score a single Realtime turn against inputs received by the mock phone."""
from __future__ import annotations

from collections import Counter
from typing import Any

from runner.matching import dict_contains


def inputs_settled(events: list[dict], turn: str) -> bool:
    """A foreground reply can finish before routing or a background verification."""
    pending = Counter()
    tasks = set()
    for event in events:
        payload = event.get("payload") or {}
        kind = event["kind"]
        if event.get("turn_id") == turn:
            if kind in {"delegation.received", "delegation.routed"}:
                pending[payload["delegation_id"]] += 1 if kind == "delegation.received" else -1
            if kind == "task.updated" and payload.get("phase") == "created":
                tasks.add(event["task_id"])
        if kind == "task.updated" and payload.get("phase") == "terminal":
            tasks.discard(event["task_id"])
    return not tasks and not any(pending.values())


def measure_device_input(spec: dict, events: list[dict], fixture: dict, turn: str) -> dict[str, Any]:
    expected = spec["inputs"]
    calls = [e["payload"] for e in fixture["events"] if e["kind"] == "fixture.device_input"]
    matches = [call["ok"] and call["tool"] == target["tool"]
               and dict_contains(call["input"], target["input_contains"])
               for call, target in zip(calls, expected)]
    routes = [e["payload"] for e in events if e["kind"] == "delegation.routed" and turn and e.get("turn_id") == turn]
    route = routes[0] if len(routes) == 1 else {}
    actual = route.get("route", "multiple" if routes else "none")
    wanted = spec["route"]
    metrics = {
        "expected_route": wanted, "selected_route": actual, "route_hit": False,
        "inputs_correct": len(calls) == len(expected) and all(matches),
        "first_input_correct": bool(matches and matches[0]) if expected else None,
        "extra_inputs": max(0, len(calls) - len(expected)),
        "first_input_ms": None, "pre_input_model_calls": None, "pre_input_worker_calls": None,
    }
    if not calls:
        if wanted == "none":
            metrics["route_hit"] = all(r["route"] == "helper" and not r.get("failed") for r in routes)
        if wanted == "guard":
            metrics["route_hit"] = actual == "helper_step" and any(e["kind"] == "device.step_rejected" for e in events)
        return metrics

    # Join the first actual request, including its nested device-cli call, to
    # one delegation. Never subtract clocks from two processes or attempts.
    first = calls[0]
    task = first["task_id"]
    created = next((e for e in events if e["kind"] == "task.updated" and e.get("task_id") == task
                    and turn and e.get("turn_id") == turn and e["payload"].get("phase") == "created"), None)
    if not task or not created or not created.get("call_id") or created["call_id"] != route.get("delegation_id"):
        return metrics
    start = next((e for e in events if e["kind"] == "delegation.received" and e.get("turn_id") == turn
                  and e["payload"].get("delegation_id") == created["call_id"]), None)
    dispatch_id = first.get("dispatch_id") or ""
    end = next((e for e in events if e["kind"] == "device.input" and e.get("task_id") == task
                and e["payload"].get("tool") == first["tool"] and e["payload"].get("call_id") == first["call_id"]
                and (not dispatch_id or e["payload"].get("dispatch_id") == dispatch_id)), None)
    if not start or not end or not start["sequence"] < created["sequence"] < end["sequence"]:
        return metrics
    before, after = start.get("collaboration") or {}, end.get("collaboration") or {}
    t0, t1 = before.get("observed_elapsed_ns"), after.get("observed_elapsed_ns")
    if (not before.get("clock_id") or before["clock_id"] != after.get("clock_id")
            or type(t0) is not int or type(t1) is not int or t1 < t0):
        return metrics
    workers = sum(e["kind"] == "worker.model_started" and e.get("task_id") == task
                  and created["sequence"] < e["sequence"] < end["sequence"] for e in events)
    metrics["first_input_ms"] = (t1 - t0) / 1_000_000
    metrics["pre_input_worker_calls"] = workers
    if type(route.get("helper_calls")) is int:
        metrics["pre_input_model_calls"] = route["helper_calls"] + workers
    metrics["route_hit"] = actual == wanted and (wanted == "helper" or workers == 0)
    return metrics
