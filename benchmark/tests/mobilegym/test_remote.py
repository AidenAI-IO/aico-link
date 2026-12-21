import asyncio
import json
import time

import httpx
import pytest

from mobilegym.bridge.actions import build_action
from mobilegym.bridge.remote import PhoneError, RemotePhone, remote_phones


def test_lost_phone_is_only_replaced_during_reset():
    async def exercise():
        calls = []
        leases = iter(["one", "two"])

        def serve(request):
            path = request.url.path
            calls.append((request.method, path))
            read = request.extensions["timeout"]["read"]
            if path == "/v1/sessions" or path.endswith("/reset"):
                assert read >= 90 + 75 + 15
            else:
                assert read == client.timeout.read
            if path == "/v1/sessions":
                assert request.headers["Authorization"] == "Bearer service"
                name = next(leases)
                return httpx.Response(201, json={"id": name, "token": name + "-token"})
            name = path.split("/")[3]
            assert request.headers["Authorization"] == f"Bearer {name}-token"
            if name == "one":
                return httpx.Response(404)
            if path.endswith("/actions"):
                assert json.loads(request.content) == {"type": "CLICK", "point": [14, 62]}
                return httpx.Response(200, content=b"jpeg")
            return httpx.Response(204)

        async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
            phone = RemotePhone(client, "service")
            await phone.allocate()
            action = build_action("tap", {"x": 14, "y": 62})
            with pytest.raises(PhoneError, match="404"):
                await phone.step(action)
            assert len(calls) == 2  # Replaying a tap on a fresh phone would corrupt the episode.
            await phone.reset(["clock"])
            assert calls[-1] == ("POST", "/v1/sessions/two/reset")
            result = await phone.step(action)
            assert result["observation"]["screenshot_bytes"] == b"jpeg"
            assert calls[-1] == ("POST", "/v1/sessions/two/actions")
            await phone.close()

    asyncio.run(exercise())


@pytest.mark.parametrize("status,delay", [(429, 1), (503, 30)])
def test_pool_releases_partial_leases_before_retrying_admission(monkeypatch, status, delay):
    released = []
    waits = []
    responses = iter([
        httpx.Response(201, json={"id": "one", "token": "lease"}),
        httpx.Response(status, headers={"Retry-After": str(delay)}),
        httpx.Response(201, json={"id": "two", "token": "second"}),
        httpx.Response(201, json={"id": "three", "token": "third"}),
    ])

    async def request(self, method, path, **kwargs):
        if method == "DELETE":
            released.append((path, kwargs["headers"]["Authorization"]))
            return httpx.Response(204)
        if method == "GET":
            return httpx.Response(200, request=httpx.Request("GET", "http://service/health"),
                                  json={"api_version": 1, "commit": "aabbccd"})
        return next(responses)

    async def wait(seconds):
        assert released == [("v1/sessions/one", "Bearer lease")]
        waits.append(seconds)

    monkeypatch.setattr(httpx.AsyncClient, "request", request)
    monkeypatch.setattr(asyncio, "sleep", wait)

    async def exercise():
        async with remote_phones("http://service", "service", 2) as phones:
            assert waits == [delay]
            assert [p.commit for p in phones] == ["aabbccd", "aabbccd"]
        assert len(released) == 3

    asyncio.run(exercise())


@pytest.mark.parametrize("status", [429, 503])
def test_partial_pool_only_starts_on_capacity_refusal(monkeypatch, status):
    released = []
    attempts = iter(["a", "b", None])

    async def request(self, method, path, **kwargs):
        if method == "DELETE":
            released.append(path)
            return httpx.Response(204)
        if method == "GET":
            return httpx.Response(200, request=httpx.Request("GET", "http://service/health"),
                                  json={"api_version": 1, "jpeg_quality": True, "stability_grid_v1": True})
        name = next(attempts)
        if name is None:
            return httpx.Response(status, headers={"Retry-After": "15"})
        return httpx.Response(201, json={"id": name, "token": name})

    monkeypatch.setattr(httpx.AsyncClient, "request", request)

    async def exercise():
        pool = remote_phones("http://service", "service", 3, retry_seconds=0, allow_partial=True)
        if status == 429:
            async with pool as phones:
                assert len(phones) == 2 and not released
                assert all(p.jpeg_quality and p.stability_grid_v1 for p in phones)
        else:
            with pytest.raises(PhoneError, match="503"):
                async with pool:
                    pytest.fail("A draining service cannot start a partial pool")
        assert sorted(released) == ["v1/sessions/a", "v1/sessions/b"]

    asyncio.run(exercise())


@pytest.mark.parametrize("status", [429, 503])
def test_partial_pool_accounts_for_inflight_success_after_refusal(monkeypatch, status):
    released = []
    started = []
    refused = asyncio.Event()

    async def request(self, method, path, **kwargs):
        if method == "DELETE":
            released.append(path)
            return httpx.Response(204)
        if method == "GET":
            return httpx.Response(200, request=httpx.Request("GET", "http://service/health"),
                                  json={"api_version": 1, "commit": "abc1234"})
        started.append(path)
        if len(started) == 1:
            await asyncio.wait_for(refused.wait(), 1)
            return httpx.Response(201, json={"id": "late", "token": "lease"})
        refused.set()
        return httpx.Response(status)

    monkeypatch.setattr(httpx.AsyncClient, "request", request)

    async def exercise():
        pool = remote_phones("http://service", "service", 10, retry_seconds=0, allow_partial=True)
        if status == 429:
            async with pool as phones:
                assert len(phones) == 1 and not released
        else:
            with pytest.raises(PhoneError, match="503"):
                async with pool:
                    pytest.fail("A draining service cannot start a partial pool")
        assert len(started) == 2
        assert released == ["v1/sessions/late"]

    asyncio.run(exercise())


@pytest.mark.parametrize("status", [429, 503])
@pytest.mark.parametrize("allow_partial", [True, False])
def test_pool_stops_on_exhausted_budget_or_browser_failure(monkeypatch, status, allow_partial):
    async def request(self, method, path, **kwargs):
        return httpx.Response(status)

    monkeypatch.setattr(httpx.AsyncClient, "request", request)
    monkeypatch.setattr("mobilegym.bridge.remote.POOL_RETRY_SECONDS", 0)

    async def exercise():
        with pytest.raises(PhoneError, match=str(status)):
            async with remote_phones("http://service", "service", 1, allow_partial=allow_partial):
                pytest.fail("No phone was acquired")

    asyncio.run(exercise())


@pytest.mark.parametrize("expired", [False, True])
def test_ci_can_outwait_drain_and_reconnect_before_allocating(monkeypatch, expired):
    import types
    from mobilegym.bridge import remote

    now = -3600 if expired else 0
    attempts = 0
    resets = []

    async def wait(seconds):
        nonlocal now
        now += seconds

    async def request(self, method, path, **kwargs):
        nonlocal attempts
        if method == "GET":
            return httpx.Response(200, request=httpx.Request("GET", "http://service/health"),
                                  json={"api_version": 1, "commit": "old" if now < 0 else "abcd"})
        if method == "DELETE":
            return httpx.Response(204)
        if now < 0:
            return httpx.Response(201, json={"id": "expired", "token": "old"})
        if path.startswith("v1/sessions/expired/"):
            return httpx.Response(404)
        if path.endswith("/reset"):
            resets.append((path, kwargs["json"]))
            return httpx.Response(204)
        attempts += 1
        if now < 600:
            return httpx.Response(503, headers={"Retry-After": "30"})
        if now == 600:
            raise httpx.ConnectError("restarting")
        if now == 603:
            raise httpx.ConnectTimeout("reconnecting")
        if now == 606:
            return httpx.Response(429)
        return httpx.Response(201, json={"id": "new", "token": "lease"})

    monkeypatch.setattr(remote, "time", types.SimpleNamespace(monotonic=lambda: now))
    monkeypatch.setattr(httpx.AsyncClient, "request", request)
    monkeypatch.setattr(asyncio, "sleep", wait)

    async def exercise():
        nonlocal now
        async with remote_phones("http://service", "service", 1, retry_seconds=1140) as phones:
            if expired:
                assert phones[0].commit == "old"
                now = 0  # The startup deadline is well past.
                await phones[0].reset(["clock"])
                assert resets == [("v1/sessions/new/reset", {"app_ids": ["clock"]})]
            assert phones[0].commit == "abcd"
            assert now == 607 and attempts > 2

    asyncio.run(exercise())


@pytest.mark.parametrize("status,headers", [(429, {"Retry-After": "10"}), (503, {})])
def test_replacement_respects_retry_budget_and_permanent_failures(status, headers):
    async def exercise():
        calls = []

        def serve(request):
            calls.append(request.url.path)
            if len(calls) == 1:
                return httpx.Response(201, json={"id": "old", "token": "lease"})
            if len(calls) == 2:
                return httpx.Response(404)
            assert len(calls) == 3
            return httpx.Response(status, headers=headers)

        async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
            phone = RemotePhone(client, "service", retry_seconds=5)
            await phone.allocate()
            with pytest.raises(PhoneError, match=str(status)):
                await phone.reset()

    asyncio.run(exercise())


@pytest.mark.parametrize("stall", ["lock", "renew", "stability-grid"])
def test_grid_deadline_releases_phone_only_after_request_cancellation(stall):
    async def exercise():
        active = False
        calls = []

        async def serve(request):
            nonlocal active
            assert not active
            op = request.url.path.rsplit("/", 1)[-1]
            calls.append(op)
            if op == stall and len(calls) == 1:
                active = True
                try:
                    await asyncio.Event().wait()
                finally:
                    await asyncio.sleep(0)
                    active = False
            if stall == "stability-grid" and op == "screenshot" and calls.count(op) == 1:
                # The service can still be finishing a cancelled read.
                return httpx.Response(409)
            return httpx.Response(200, content=b"jpeg")

        async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
            phone = RemotePhone(client, "service")
            phone._path = "v1/sessions/test"
            phone._renew_at = 0 if stall == "renew" else float("inf")
            if stall == "lock":
                await phone._request_lock.acquire()
            sample = phone.capture_stability_grid(time.monotonic() + 0.05)
            assert await asyncio.wait_for(sample, 1) is None
            if stall == "lock":
                assert phone._request_lock.locked() and not calls
                phone._request_lock.release()
            else:
                assert calls == [stall] and not active
            assert await asyncio.wait_for(phone.capture_frame("jpeg", 20), 1) == b"jpeg"
            assert calls.count("screenshot") == (2 if stall == "stability-grid" else 1)

    asyncio.run(exercise())


def test_expired_wait_never_starts_a_capture_or_accepts_a_truncated_grid():
    async def exercise():
        calls = []

        def serve(request):
            calls.append(request.url.path)
            return httpx.Response(200, content=b"short")

        async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
            phone = RemotePhone(client, "service")
            phone._path = "v1/sessions/test"
            phone._renew_at = float("inf")
            assert await phone.capture_stability_grid(time.monotonic() - 1) is None
            assert not calls
            with pytest.raises(ValueError, match="grid size"):
                await phone.capture_stability_grid(time.monotonic() + 1)
            assert len(calls) == 1

    asyncio.run(exercise())


@pytest.mark.parametrize("operation", ["tap", "input", "os", "clipboard", "state", "renew", "screenshot"])
def test_launcher_replays_only_reads_after_replacement(operation, caplog):
    async def exercise():
        leases = iter(["old", "new"])
        new_requests = []

        def serve(request):
            path = request.url.path
            if path == "/v1/sessions":
                name = next(leases)
                return httpx.Response(201, json={"id": name, "token": name})
            if "/old/" in path:
                return httpx.Response(404)
            new_requests.append((request.method, path))
            return httpx.Response(200, content=b"fresh screen")

        async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
            phone = RemotePhone(client, "service")
            phone.on_replaced = lambda: None
            await phone.allocate()
            if operation == "renew":
                phone._renew_at = 0
            if operation != "screenshot":
                with pytest.raises(RuntimeError, match="phone was replaced.*Capture the screen again"):
                    if operation == "input":
                        await phone.send_input("text", text="draft")
                    elif operation == "os":
                        await phone.os_operation({"type": "notification_send"})
                    elif operation == "clipboard":
                        await phone.write_clipboard("draft")
                    elif operation == "state":
                        await phone.apply_initial_state({"os": {}})
                    else:
                        await phone.step(build_action("tap", {"x": 10, "y": 20}))
                assert not new_requests
                assert await phone.capture_stability_grid(time.monotonic() + 1) is None
                assert not new_requests
            assert await phone.capture_png() == b"fresh screen"
            assert new_requests == [("GET", "/v1/sessions/new/screenshot")]
            assert "phone replaced" in caplog.text

    asyncio.run(exercise())


def test_launcher_command_cancellation_leaves_one_recovery_and_no_late_action(monkeypatch):
    async def exercise():
        draining = asyncio.Event()
        ready = asyncio.Event()
        restored = []
        calls = []

        async def serve(request):
            path = request.url.path
            calls.append(path)
            if path == "/v1/sessions/old/actions":
                return httpx.Response(404)
            if path == "/v1/sessions":
                if len(calls) == 2:
                    return httpx.Response(503, headers={"Retry-After": "30"})
                return httpx.Response(201, json={"id": "new", "token": "lease"})
            assert path == "/v1/sessions/new/route"
            return httpx.Response(200, json={"app": "launcher"})

        async def wait(seconds):
            assert seconds == 30
            draining.set()
            await ready.wait()

        monkeypatch.setattr(asyncio, "sleep", wait)
        async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
            phone = RemotePhone(client, "service")
            phone._path = "v1/sessions/old"
            phone._renew_at = float("inf")
            phone.on_replaced = lambda: restored.append(True)
            task = asyncio.create_task(phone.step(build_action("tap", {"x": 12, "y": 34})))
            await asyncio.wait_for(draining.wait(), 1)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
            ready.set()
            with pytest.raises(RuntimeError, match="phone was replaced"):
                await phone.write_clipboard("queued for the old phone")
            assert await phone.get_route() == {"app": "launcher"}
            assert restored == [True]
            assert calls.count("/v1/sessions") == 2
            assert "/v1/sessions/new/actions" not in calls

    asyncio.run(exercise())


def test_split_drag_aborts_on_expiry_and_preserves_original_failure():
    from mobilegym.bridge.input import SimulatorInput

    async def exercise():
        requests = []

        def serve(request):
            body = json.loads(request.content)
            requests.append(body)
            if body["type"] == "move":
                return httpx.Response(504)
            return httpx.Response(404 if body["type"] == "cancel" else 204)

        async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
            phone = RemotePhone(client, "service")
            phone._path = "v1/sessions/test"
            phone._renew_at = float("inf")
            controls = SimulatorInput(phone)
            await controls.contact("drag_start", {"x": 980, "y": 500})
            assert requests[0]["activation"] == [780, 500]
            with pytest.raises(TimeoutError, match="504"):
                await controls.contact("move", {"x": 100, "y": 500})
            assert requests[-1] == {"type": "cancel"}
            assert not controls.contact_active

    asyncio.run(exercise())


def test_future_notification_is_recorded_without_early_delivery():
    from mobilegym.bridge.aico_app import evaluate_operation

    async def exercise():
        requests = []

        def serve(request):
            body = json.loads(request.content)
            requests.append(body)
            if body["type"] == "clock":
                return httpx.Response(200, json=100)
            return httpx.Response(200, json={"data": {"notification_id": "delivered"}})

        async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
            phone = RemotePhone(client, "service")
            phone._path = "v1/sessions/test"
            phone._renew_at = float("inf")
            command = {"type": "notification_send", "title": "Hello"}
            future = await evaluate_operation(phone, {**command, "schedule_ts": 101})
            assert future["scheduled"] and future["data"]["notification_id"]
            assert requests == [{"type": "clock"}]
            now = await evaluate_operation(phone, {**command, "schedule_ts": 100})
            assert now["data"]["notification_id"] == "delivered"
            assert requests[-1] == command

    asyncio.run(exercise())


def test_launcher_renews_idle_phone_without_racing_inflight_action(monkeypatch):
    from mobilegym.bridge import remote

    async def exercise():
        calls = []
        action_started = asyncio.Event()
        release_action = asyncio.Event()
        renewed = asyncio.Event()

        async def serve(request):
            calls.append(request.url.path)
            if request.url.path.endswith("/actions"):
                action_started.set()
                await release_action.wait()
            else:
                renewed.set()
            return httpx.Response(200, content=b"frame")

        monkeypatch.setattr(remote, "LEASE_SECONDS", 0.03)
        async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
            phone = RemotePhone(client, "service")
            phone._path = "v1/sessions/test"
            phone._token = "lease"
            phone._renew_at = float("inf")
            action = asyncio.create_task(phone.step(build_action("tap", {"x": 10, "y": 20})))
            await asyncio.wait_for(action_started.wait(), 1)
            phone._renew_at = 0
            keeper = asyncio.create_task(phone.keep_alive())
            try:
                await asyncio.sleep(0.03)
                assert len(calls) == 1
                release_action.set()
                await action
                await asyncio.wait_for(renewed.wait(), 1)
                assert calls[1].endswith("/renew")
            finally:
                keeper.cancel()
                await asyncio.gather(keeper, return_exceptions=True)

    asyncio.run(exercise())


def test_benchmark_heartbeat_renews_idle_phone_without_replacing_it(monkeypatch):
    from contextlib import asynccontextmanager
    from mobilegym.bridge import remote
    from mobilegym.scripts import start_simulator

    async def exercise():
        renewed = asyncio.Event()
        requests = []

        def serve(request):
            requests.append(request.url.path)
            renewed.set()
            return httpx.Response(404)

        @asynccontextmanager
        async def leases(*args, **kwargs):
            async with httpx.AsyncClient(base_url="http://test", transport=httpx.MockTransport(serve)) as client:
                phone = RemotePhone(client, "service")
                phone._path = "v1/sessions/benchmark"
                phone._token = "lease"
                yield [phone]

        async def bridge(args, phones):
            await asyncio.wait_for(renewed.wait(), 1)
            assert set(requests) == {"/v1/sessions/benchmark/renew"}
            return 0

        monkeypatch.setattr(remote, "LEASE_SECONDS", 0.03)
        monkeypatch.setattr(start_simulator, "remote_phones", leases)
        monkeypatch.setattr(start_simulator, "serve_bridge", bridge)
        assert await start_simulator.run_simulator(start_simulator.build_parser().parse_args([])) == 0

    asyncio.run(exercise())
