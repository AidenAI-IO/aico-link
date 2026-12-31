from __future__ import annotations

import base64
import asyncio
import io
import json
import struct
import urllib.error
import urllib.request
from contextlib import AsyncExitStack
from types import SimpleNamespace

import pytest
from PIL import Image

from ios_device.device import IOSDevice
from ios_device.permissions import PermissionPolicy, deduplicate_alert_buttons
from ios_device.server import IOSServer, execute_ios_mnk
from ios_device.setup import main as setup_main
from ios_device.transport import IOSDeviceError, USBTransport


class FakeWDA:
    def __init__(self):
        self.calls = []
        self.alert = None
        self.locked = False
        self.fail_selection = False
        self.reorder_selection = False
        self.fail_text = False
        self.fail_home = False
        self.field = "focused-field"
        self.field_type = "XCUIElementTypeTextField"
        self.field_text = ""
        self.placeholder = None
        self.selection = None
        self.drop_text = False
        self.readback_error = False
        self.readback_text = None
        self.typed = False

    def request(self, method, path, payload=None):
        self.calls.append((method, path, payload))
        if path == "/session":
            return {"value": {"sessionId": "test-session"}}
        if path.endswith("/source"):
            return {"value": "<App><Alert/><Button/></App>"}
        if path.endswith("/wda/locked"):
            return {"value": self.locked}
        if path.endswith("/window/size"):
            return {"value": {"width": 390, "height": 844}}
        if path.endswith("/element/active"):
            return {"value": {"element-6066-11e4-a52e-4f735466cecf": self.field}}
        if "/element/" in path and path.endswith("/name"):
            return {"value": self.field_type}
        if path.endswith("/attribute/value"):
            if self.typed and self.readback_error:
                raise IOSDeviceError("stale_element", "The field disappeared")
            if self.typed and self.readback_text is not None:
                return {"value": self.readback_text}
            return {"value": self.field_text or self.placeholder}
        if path.endswith("/attribute/placeholderValue"):
            return {"value": self.placeholder}
        if path.endswith("/clear"):
            self.field_text, self.selection = "", None
            return {"value": None}
        if path.endswith("/wda/keys"):
            self.typed = True
            if not self.drop_text:
                text = "".join(payload["value"])
                start, end = self.selection or (len(self.field_text), len(self.field_text))
                self.field_text = self.field_text[:start] + text + self.field_text[end:]
                self.selection = (start + len(text), start + len(text))
            elif self.selection is not None:
                start, end = self.selection
                self.field_text = self.field_text[:start] + self.field_text[end:]
                self.selection = (start, start)
            if self.fail_text:
                raise IOSDeviceError("device_timeout", "delivery is ambiguous")
            return {"value": None}
        if path == "/session/test-session/wda/pressButton":
            if self.fail_home:
                raise IOSDeviceError("device_timeout", "delivery is ambiguous")
            return {"value": None}
        if path.endswith("/alert/text") or path.endswith("/wda/alert/buttons"):
            if self.alert is None:
                raise IOSDeviceError("no_alert", "No alert is open")
            return {"value": self.alert["text"] if path.endswith("/alert/text") else list(self.alert["buttons"])}
        if path.endswith("/alert/accept"):
            if self.fail_selection:
                raise IOSDeviceError("device_timeout", "delivery is ambiguous")
            if self.reorder_selection:
                self.alert["buttons"].reverse()
            else:
                self.alert = None
        if path.endswith("/screenshot"):
            output = io.BytesIO()
            Image.new("RGB", (117, 253)).save(output, format="PNG")
            return {"value": base64.b64encode(output.getvalue()).decode()}
        if path == "/status" or any(path.endswith(route) for route in (
                "/appium/settings", "/wda/tap", "/wda/doubleTap", "/wda/touchAndHold", "/wda/dragfromtoforduration",
                "/wda/keys", "/clear", "/alert/accept", "/actions", "/source")):
            return {"value": {}}
        raise AssertionError(f"Unsupported WDA route: {method} {path}")


@pytest.fixture
def device():
    return IOSDevice(FakeWDA())


@pytest.fixture
def tools(device):
    return IOSServer(device, port=0, action_settle_sec=0).tools_api


def signature():
    return {"text_contains": "Permission Probe", "buttons": ["Don't Allow", "Allow"], "button": "Allow"}


def test_native_coordinates_text_and_partial_delivery(device):
    device.click(250, 500)
    assert device.transport.calls[-1] == ("POST", "/session/test-session/wda/tap", {"x": 97.5, "y": 422.0})
    device.insert_text("中文🔋", replace=True)
    assert [path.rsplit("/", 1)[-1] for _, path, _ in device.transport.calls[-2:]] == ["clear", "keys"]
    assert device.transport.calls[-1][2] == {"value": ["中文🔋"], "frequency": 60}
    device.transport.fail_text = True
    before = len(device.transport.calls)
    with pytest.raises(IOSDeviceError, match="ambiguous"):
        device.insert_text("X")
    assert sum(path.endswith("/wda/keys") for _, path, _ in device.transport.calls[before:]) == 1
    device.transport.locked = True
    with pytest.raises(IOSDeviceError, match="Unlock"):
        device.click(500, 500)
    assert device.check_device()["input_available"] is False


@pytest.mark.parametrize("text", ["a" * 512, "🔋" * 256])
def test_native_text_limit_rejects_before_clearing_or_typing(device, text):
    device.insert_text(text, replace=True)
    assert device.transport.calls[-1][2]["value"] == [text]
    before = list(device.transport.calls)
    with pytest.raises(ValueError, match="at most 512 UTF-16 units"):
        device.insert_text(text + "a", replace=True)
    assert device.transport.calls == before


@pytest.mark.parametrize("payload", [
    {"operation": "insert_text", "insert_text": {"text": "\u0000"}},
    {"operation": "insert_text", "insert_text": {"text": "\ud800"}},
    {"operation": "insert_text", "insert_text": {"text": "🔋" * 2049}},
    {"operation": "insert_text", "insert_text": {"text": "a" * 513, "replace": True}},
    {"operation": "insert_text", "insert_text": {"text": "🔋" * 257}},
    {"operation": "insert_text", "insert_text": {"text": "hello", "replace": "true"}},
    {"operation": "insert_text", "insert_text": {"text": "hello", "unknown": True}},
    {"operation": "insert_text", "insert_text": None},
    {"operation": "system_action"},
    {"operation": "system_action", "system_action": {"action": "power"}},
    {"operation": "click", "click": {"x": 1001, "y": 500}},
    {"operation": "touch_actions", "touch_actions": [{"action": "touch_down", "point": {"x": 500, "y": 500}}]},
    {"operation": "touch_actions", "touch_actions": [{"action": "move_to", "point": {"x": 500, "y": 500}}]},
    {"operation": "touch_actions", "touch_actions": [{"action": "wait", "ms": 10001}]},
])
def test_invalid_requests_do_not_reach_the_device(payload):
    def unexpected(*_args):
        pytest.fail("invalid input reached WDA")
    assert execute_ios_mnk(payload, unexpected)[0] == 400


@pytest.mark.parametrize("field,kind", [
    (None, "XCUIElementTypeTextField"),
    (123, "XCUIElementTypeTextField"),
    ("focused-field", "XCUIElementTypeButton"),
])
@pytest.mark.parametrize("replace", [False, True])
def test_native_input_requires_a_focused_editable_field(device, field, kind, replace):
    device.transport.field, device.transport.field_type = field, kind
    with pytest.raises(IOSDeviceError, match="Focus an accessible"):
        device.insert_text("你好", replace)
    assert not any(path.endswith(("/clear", "/wda/keys")) for _, path, _ in device.transport.calls)


@pytest.mark.parametrize("before,selection,text", [
    ("", None, "你好，Aico 😸 %s ' & $(literal)"),
    ("prefix: ", None, "你好\n\t "),
    ("abcdef", (3, 3), "中文🔋"),
    ("abcOLDdef", (3, 6), "替换"),
    ("", None, "\n"),
    ("", None, "\t"),
])
def test_enter_text_verifies_exact_unicode_at_caret_or_selection(device, tools, before, selection, text):
    device.transport.field_text, device.transport.selection = before, selection
    result = tools.invoke("enter_text", {"text": text, "focus": {"x": 250, "y": 500}})
    assert result["is_error"] is False
    assert json.loads(result["output"]) == {"ok": True}
    sent = [(path, payload) for method, path, payload in device.transport.calls if method == "POST"][1:]
    assert sent == [
        ("/session/test-session/wda/tap", {"x": 97.5, "y": 422.0}),
        ("/session/test-session/wda/keys", {"value": [text], "frequency": 60}),
    ]


@pytest.mark.parametrize("data", [
    {"text": "你好"},
    {"text": "你好", "focus": {"x": True, "y": 500}},
    {"text": "你好", "focus": {"x": 500, "y": 1001}},
    {"text": "你好", "focus": {"x": 500, "y": 500, "extra": 1}},
    {"text": "你好", "focus": {"x": 500, "y": 500}, "replace": True},
    *({"text": text, "focus": {"x": 500, "y": 500}} for text in ("", "\x00", "\ud800", "a" * 513, "🔋" * 257)),
])
def test_enter_text_validates_before_focusing(device, tools, data):
    before = list(device.transport.calls)
    result = tools.invoke("enter_text", data)
    assert result["is_error"] is False
    assert json.loads(result["output"])["ok"] is False
    assert device.transport.calls == before


@pytest.mark.parametrize("failure", ["fail_text", "readback_error", "drop_text"])
def test_enter_text_never_replays_uncertain_or_unverified_delivery(device, tools, failure):
    setattr(device.transport, failure, True)
    result = tools.invoke("enter_text", {"text": "中文🔋", "focus": {"x": 500, "y": 500}})
    output = json.loads(result["output"])
    assert result["is_error"] is False
    assert output["ok"] is False
    assert "Text may already be present" in output["suggestion"]
    assert sum(path.endswith("/wda/keys") for _, path, _ in device.transport.calls) == 1
    assert not any(path.endswith("/clear") for _, path, _ in device.transport.calls)


@pytest.mark.parametrize("text,observed", [("Hello", "hello"), ("你好\n", "你好"), ("你好\t", "你好"), ("Hello", "Hello trailing")])
def test_enter_text_rejects_altered_readback(device, tools, text, observed):
    device.transport.readback_text = observed
    output = json.loads(tools.invoke("enter_text", {"text": text, "focus": {"x": 500, "y": 500}})["output"])
    assert output["ok"] is False


@pytest.mark.parametrize("placeholder", [False, True])
def test_enter_text_does_not_verify_existing_text_or_placeholder(device, tools, placeholder):
    if placeholder:
        device.transport.placeholder = "目标"
    else:
        device.transport.field_text = "目标"
    device.transport.drop_text = True
    output = json.loads(tools.invoke("enter_text", {"text": "目标", "focus": {"x": 500, "y": 500}})["output"])
    assert output["ok"] is False


@pytest.mark.parametrize("before,selection,text,drop,after", [
    ("abcXYZ", (3, 6), "abc", True, "abc"),
    ("XYZabc", (0, 3), "abc", True, "abc"),
    ("abcXYZdef", (3, 6), "abc", True, "abcdef"),
    ("abcXYZ", (3, 6), "abcXYZ", False, "abcabcXYZ"),
])
def test_enter_text_leaves_ambiguous_selection_replacement_unverified(device, tools, before, selection, text, drop, after):
    device.transport.field_text = before
    device.transport.selection = selection
    device.transport.drop_text = drop
    result = tools.invoke("enter_text", {"text": text, "focus": {"x": 500, "y": 500}})
    output = json.loads(result["output"])
    assert output["ok"] is False
    assert device.transport.field_text == after
    assert sum(path.endswith("/wda/keys") for _, path, _ in device.transport.calls) == 1


def test_enter_text_handles_empty_placeholder_and_masked_fields(device, tools):
    device.transport.placeholder = "Search"
    output = json.loads(tools.invoke("enter_text", {"text": "中文🔋", "focus": {"x": 500, "y": 500}})["output"])
    assert output["ok"] is True
    device.transport.calls.clear()
    device.transport.field_type = "XCUIElementTypeSecureTextField"
    output = json.loads(tools.invoke("enter_text", {"text": "secret", "focus": {"x": 500, "y": 500}})["output"])
    assert output["ok"] is False
    assert not any(path.endswith("/wda/keys") for _, path, _ in device.transport.calls)
    device.insert_text("secret")
    assert device.transport.calls[-1][1].endswith("/wda/keys")


def test_policy_requires_an_unambiguous_prompt_and_complete_button_set(device):
    rule = signature()
    device.transport.alert = {"text": '"Permission Probe" Would Like to Send Notifications', "buttons": ["Don't Allow", "Allow"]}
    alert = device.read_alert()
    assert PermissionPolicy([rule]).choose(alert) == "Allow"
    assert PermissionPolicy([rule, rule]).choose(alert) is None
    assert PermissionPolicy([{**rule, "text_contains": "Different App"}]).choose(alert) is None
    assert PermissionPolicy([{**rule, "buttons": ["Allow Once", "Allow"]}]).choose(alert) is None
    # WDA exposes the location precision toggle twice; keep its multiplicity.
    device.transport.alert["buttons"] = ["Precise", "Precise", "Allow", "Don't Allow"]
    location_alert = device.read_alert()
    assert PermissionPolicy([{**rule, "buttons": location_alert["buttons"]}]).choose(location_alert) == "Allow"
    assert PermissionPolicy([{**rule, "buttons": ["Precise", "Allow", "Don't Allow"]}]).choose(location_alert) is None
    for invalid in [{**rule, "text_contains": ""}, {**rule, "button": "Missing"}, {**rule, "buttons": ["Allow", "Allow"]}]:
        with pytest.raises(ValueError):
            PermissionPolicy([invalid])


def test_atomic_touch_keeps_one_contact_and_validates_before_delivery(device):
    actions = [{"action": "touch_down", "point": {"x": 500, "y": 1000}},
               {"action": "move_to", "point": {"x": 500, "y": 500}, "ms": 350},
               {"action": "wait", "ms": 250}, {"action": "touch_up"}]
    status, _ = execute_ios_mnk({"operation": "touch_actions", "touch_actions": actions},
                              lambda name, params: (device.touch_actions(params["actions"]) or {}))
    assert status == 200
    method, path, payload = device.transport.calls[-1]
    assert method == "POST" and path.endswith("/actions")
    program = payload["actions"][0]["actions"]
    assert [step["type"] for step in program] == ["pointerMove", "pointerDown", "pointerMove", "pause", "pointerUp"]
    assert program[0]["y"] == 843 and program[2]["duration"] == 350
    device.drag((500, 1000), (500, 200), duration=0.35)
    program = device.transport.calls[-1][2]["actions"][0]["actions"]
    assert program[2]["type"] == "pointerMove" and program[2]["duration"] == 350
    assert not any(step["type"] == "pause" for step in program)


def test_alert_aliases_require_matching_identity_and_geometry():
    source = '''<root><XCUIElementTypeAlert label="Camera?">
      <XCUIElementTypeButton label="Deny" name="deny" x="10" y="20" width="40" height="30">
        <XCUIElementTypeButton label="Deny" name="deny" x="10" y="20" width="40" height="30"/>
      </XCUIElementTypeButton><XCUIElementTypeButton label="Allow" name="allow" x="60" y="20" width="40" height="30"/>
    </XCUIElementTypeAlert></root>'''
    buttons = ["Deny", "Deny", "Allow"]
    assert deduplicate_alert_buttons("Camera?\nPurpose", buttons, source) == ["Deny", "Allow"]
    assert deduplicate_alert_buttons("Different prompt", buttons, source) == buttons
    assert deduplicate_alert_buttons("Camera?", buttons, source.replace('name="deny" x="10"', 'name="other" x="11"', 1)) == buttons


@pytest.mark.parametrize("message", ["No alert is open", "no such alert", "An attempt was made to operate on a modal dialog when one was not open"])
def test_transport_maps_absent_alert_without_hiding_other_wda_errors(message):
    class Client:
        async def _request_json(self, *_args):
            raise RuntimeError(message)
    transport = object.__new__(USBTransport)
    transport.client, transport.runner, transport.timeout = Client(), None, 1
    with pytest.raises(IOSDeviceError) as error:
        asyncio.run(transport._request("GET", "/session/test/alert/text", None))
    assert error.value.code == "no_alert"
    with pytest.raises(IOSDeviceError) as error:
        asyncio.run(transport._request("POST", "/session/test/wda/keys", {}))
    assert error.value.code == "wda_request_failed"


def test_shutdown_releases_stack_and_drains_a_slow_runner():
    async def scenario():
        release = asyncio.Event()
        events = []

        async def runner():
            try:
                await asyncio.Event().wait()
            finally:
                await release.wait()
                events.append("runner_closed")

        async def close_stack():
            events.append("stack_closed")
            release.set()

        transport = object.__new__(USBTransport)
        transport.stack = AsyncExitStack()
        transport.stack.push_async_callback(close_stack)
        transport.runner = asyncio.create_task(runner())
        await asyncio.sleep(0)
        # _close owns its event loop and drains every other task on that loop.
        await transport._close()
        assert transport.runner.done()
        assert events == ["stack_closed", "runner_closed"]

    asyncio.run(scenario())


def test_auto_policy_verifies_selection_and_does_not_replay_a_timeout(device):
    device.policy = PermissionPolicy([signature()])
    device.transport.alert = {"text": '"Permission Probe" Would Like to Send Notifications', "buttons": ["Don't Allow", "Allow"]}
    device.transport.fail_selection = True
    with pytest.raises(IOSDeviceError, match="ambiguous"):
        device.screenshot_jpeg()
    frame, width, height = device.screenshot_jpeg()
    assert frame.startswith(b"\xff\xd8") and (width, height) == (117, 253)
    assert sum(path.endswith("/alert/accept") for _, path, _ in device.transport.calls) == 1
    # A newly observed interval without a prompt permits a subsequent fresh request.
    device.transport.alert = None
    assert device.read_alert() == {"present": False}
    device.transport.alert = {"text": '"Permission Probe" Would Like to Send Notifications', "buttons": ["Don't Allow", "Allow"]}
    device.transport.fail_selection = False
    result = device.apply_permission_policy()
    assert result["dismissed"] and result["selected"] == "Allow"
    assert device.read_alert() == {"present": False}


def test_reordered_buttons_do_not_verify_dismissal_or_replay_selection(device, monkeypatch):
    device.policy = PermissionPolicy([signature()])
    device.transport.alert = {"text": '"Permission Probe" Would Like to Send Notifications', "buttons": ["Don't Allow", "Allow"]}
    before = device.read_alert()
    device.transport.reorder_selection = True
    # Expire verification after one read; avoid sleeping on an unchanged alert.
    times = iter([0, 4])
    monkeypatch.setattr("ios_device.device.time", SimpleNamespace(monotonic=lambda: next(times)))
    with pytest.raises(IOSDeviceError) as error:
        device.apply_permission_policy()
    assert error.value.code == "selection_unverified"
    after = device.read_alert()
    assert after["buttons"] == list(reversed(before["buttons"]))
    assert after["alert_id"] == before["alert_id"]
    assert device.apply_permission_policy() is None
    assert sum(path.endswith("/alert/accept") for _, path, _ in device.transport.calls) == 1
    # Multiplicity still distinguishes a changed prompt.
    device.transport.alert["buttons"].append("Don't Allow")
    assert device.read_alert()["alert_id"] != before["alert_id"]


@pytest.mark.parametrize("via_symlink", [False, True])
def test_wda_setup_rejects_recursive_output_before_creating_it(tmp_path, via_symlink):
    source = tmp_path / "wda"
    (source / "WebDriverAgent.xcodeproj").mkdir(parents=True)
    selected_source = source
    if via_symlink:
        selected_source = tmp_path / "wda-link"
        selected_source.symlink_to(source, target_is_directory=True)
    output = selected_source / "build-output"
    with pytest.raises(SystemExit) as error:
        setup_main(["--team-id", "TEST", "--udid", "test-device", "--wda-source", str(source), "--output", str(output)])
    assert error.value.code == 2
    assert not output.exists()


def test_wda_setup_copies_to_an_external_output_without_changing_source(tmp_path, monkeypatch):
    source = tmp_path / "wda"
    project = source / "WebDriverAgent.xcodeproj"
    project.mkdir(parents=True)
    original = "PRODUCT_BUNDLE_IDENTIFIER = com.facebook.WebDriverAgentRunner;"
    (project / "project.pbxproj").write_text(original)
    commands = []
    monkeypatch.setattr("ios_device.setup.subprocess.run", lambda command, **kwargs: commands.append(command))
    output = tmp_path / "external-build"
    assert setup_main(["--team-id", "TEST", "--udid", "test-device", "--wda-source", str(source), "--output", str(output)]) == 0
    assert (project / "project.pbxproj").read_text() == original
    assert "io.aiden.aico.WebDriverAgentRunner" in (output / "WebDriverAgent/WebDriverAgent.xcodeproj/project.pbxproj").read_text()
    assert commands[0][:2] == ["xcrun", "xcodebuild"]


def test_http_alert_selection_obeys_task_lease_and_rejects_stale_prompts(device):
    bridge = IOSServer(device, port=0, action_settle_sec=0)
    bridge.start()

    def request(path, payload=None, task="test"):
        req = urllib.request.Request(bridge.base_url + path,
            data=None if payload is None else json.dumps(payload).encode(),
            headers={"benchmark-task-id": task, "Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=3) as response:
                return response.status, json.load(response)
        except urllib.error.HTTPError as exc:
            return exc.code, json.load(exc)

    try:
        assert request("/api/setup", {})[0] == 200
        assert request("/api/ios/alert", task="other")[0] == 429
        device.transport.alert = {"text": "Allow camera?", "buttons": ["Don't Allow", "Allow"]}
        status, response = request("/api/ios/alert")
        assert status == 200
        selection = {"alert_id": response["data"]["alert_id"], "button": "Allow"}
        assert request("/api/ios/alert", selection, task="other")[0] == 429
        device.transport.alert["text"] = "Allow location?"
        assert request("/api/ios/alert", selection)[0] == 409
        assert not any(path.endswith("/alert/accept") for _, path, _ in device.transport.calls)
        selection["alert_id"] = request("/api/ios/alert")[1]["data"]["alert_id"]
        assert request("/api/ios/alert", selection)[1]["data"]["dismissed"]
        frame = request("/api/providers/screenshot", {})[1]["data"]
        assert (frame["meta"]["width"], frame["meta"]["height"]) == (117, 253)
        assert request("/api/providers/mnk")[1]["capabilities"]["insert_text"]
        assert request("/api/providers/mnk")[1]["capabilities"]["system_actions"] == ["home"]
        assert request("/api/providers/mnk", task="other")[0] == 429
        text = "你好，Aico 😸 %s\n第二行\t"
        insertion = {"operation": "insert_text", "insert_text": {"text": text, "replace": True}}
        assert request("/api/providers/mnk", insertion, task="other")[0] == 429
        assert request("/api/providers/mnk", insertion) == (200, {"success": True})
        assert device.transport.field_text == text
        assert device.transport.calls[-1][2] == {"value": [text], "frequency": 60}
        device.transport.fail_text = True
        before = len(device.transport.calls)
        assert request("/api/providers/mnk", insertion)[0] == 500
        assert sum(path.endswith("/wda/keys") for _, path, _ in device.transport.calls[before:]) == 1
        device.transport.fail_text = False
        status, response = request("/api/tools/enter_text", {"input": {"text": "追加", "focus": {"x": 500, "y": 500}}})
        assert status == 200 and not response["is_error"]
        assert json.loads(response["output"]) == {"ok": True}
        home = {"operation": "system_action", "system_action": {"action": "home"}}
        assert request("/api/providers/mnk", home, task="other")[0] == 429
        assert request("/api/providers/mnk", home)[1]["success"]
        assert device.transport.calls[-1] == ("POST", "/session/test-session/wda/pressButton", {"name": "home"})
        before = len(device.transport.calls)
        device.transport.fail_home = True
        assert request("/api/providers/mnk", home)[0] == 500
        sent = [(method, path) for method, path, _ in device.transport.calls[before:] if method == "POST"]
        assert sent == [("POST", "/session/test-session/wda/pressButton")]
    finally:
        bridge.stop()


def test_install_wireless_runner_with_existing_signing(tmp_path, monkeypatch):
    source = tmp_path / "wda"
    project = source / "WebDriverAgent.xcodeproj"
    project.mkdir(parents=True)
    (project / "project.pbxproj").write_text("PRODUCT_BUNDLE_IDENTIFIER = com.facebook.WebDriverAgentRunner;")
    entry = source / "WebDriverAgentRunner/UITestingUITests.m"
    entry.parent.mkdir()
    entry.write_text("  [webServer startServing];")
    capture = source / "WebDriverAgentLib/Utilities/FBScreenshot.m"
    capture.parent.mkdir(parents=True)
    capture.write_text("  return [[[FBImageProcessor alloc] init] scaledImageWithData:screenshotData")
    handlers = source / "WebDriverAgentLib/Commands"
    handlers.mkdir()
    alerts = handlers / "FBAlertViewCommands.m"
    alerts.write_text('@implementation FBAlertViewCommands\n    [[FBRoute GET:@"/wda/alert/buttons"]')
    (handlers / "FBSessionCommands.m").write_text('    @"sessionId" : [FBSession activeSession].identifier')
    commands = []
    monkeypatch.setattr("ios_device.setup.subprocess.run", lambda command, **kwargs: commands.append(command))
    output = tmp_path / "external-build"
    setup_main(["--team-id", "TEST", "--udid", "phone", "--wda-source", str(source), "--output", str(output),
                "--bundle-id", "test.Wireless", "--local-signing", "--wireless-runner", "--install"])
    assert entry.read_text() == "  [webServer startServing];"
    assert "AICO_WDA_CHANNEL" not in capture.read_text()
    assert "AICO_WDA_CHANNEL" in (output / "WebDriverAgent/WebDriverAgentLib/Utilities/FBScreenshot.m").read_text()
    assert "AicoStartWDAChannel()" in (output / "WebDriverAgent/WebDriverAgentRunner/UITestingUITests.m").read_text()
    copied = output / "WebDriverAgent/WebDriverAgentLib/Commands"
    assert (copied / "AicoAlert.h").is_file()
    assert 'GET:@"/aico/alert"' in (copied / alerts.name).read_text()
    assert "aicoAlertSnapshot" in (copied / "FBSessionCommands.m").read_text()
    assert "aicoReadAlert" not in alerts.read_text()
    assert not any(arg.startswith("-allowProvisioning") for arg in commands[0])
    assert "test.Wireless" in (output / "WebDriverAgent/WebDriverAgent.xcodeproj/project.pbxproj").read_text()
    assert commands[1][:-1] == ["xcrun", "devicectl", "device", "install", "app", "--device", "phone"]
    assert commands[1][-1].endswith("WebDriverAgentRunner-Runner.app")


@pytest.mark.parametrize("args", [
    ["--wifi"], ["--wifi", "--udid", "phone"], ["--wifi", "--xctrunner", "auto"],
    ["--link-control", "--permission-policy", "rules.json"], ["--link-control", "--task-id", "other"],
])
def test_wireless_cli_rejects_ambiguous_modes(args):
    from ios_device.__main__ import main
    with pytest.raises(SystemExit) as error:
        main(args)
    assert error.value.code == 2


def test_wifi_probe_reads_frame_without_prompt_policy(monkeypatch, capsys):
    from ios_device import __main__ as cli
    wda = FakeWDA()
    wda.runner = None
    wda.wifi = True
    closed = []
    wda.close = lambda: closed.append(True)
    def open_device(udid, runner, **kwargs):
        assert (udid, runner, kwargs["wifi"]) == ("phone", "runner", True)
        return wda
    monkeypatch.setattr(cli, "USBTransport", open_device)
    assert cli.main(["--wifi", "--udid", "phone", "--xctrunner", "runner", "--probe",
                     "--permission-policy", "nonexistent.json"]) == 0
    result = json.loads(capsys.readouterr().out)
    assert result["width"] == 117 and result["height"] == 253 and result["screenshot_bytes"] > 0
    assert not result["permission_policy_enabled"] and closed == [True]
    assert [path for method, path, _ in wda.calls if method == "POST"] == [
        "/session", "/session/test-session/appium/settings"]


def test_paired_runner_channel_serializes_and_never_replays():
    from ios_device.wifi import WirelessClient

    class Files:
        def __init__(self):
            self.sent = []
            self.fail = False

        async def set_file_contents(self, path, data):
            assert path == "tmp/isolated/pending"
            self.pending = json.loads(data)
            await asyncio.sleep(0)

        async def rename(self, old, new):
            assert (old, new) == ("tmp/isolated/pending", "tmp/isolated/request")
            self.sent.append(self.pending)

        async def stat(self, path):
            assert path == "tmp/isolated/response"
            if self.fail:
                raise TimeoutError()
            self.reply = json.dumps({"value": self.sent[-1]["path"]}).encode()
            return {"st_ifmt": "S_IFREG", "st_size": len(self.reply)}

        async def fopen(self, path):
            return path

        async def fread(self, handle, size):
            return self.reply[:size]

        async def fclose(self, handle):
            assert handle == "tmp/isolated/response"

        async def rm_single(self, path):
            assert path == "tmp/isolated/response"

    async def run():
        files = Files()
        client = WirelessClient(files, "tmp/isolated")
        replies = await asyncio.gather(client._request_json("GET", "/status"),
                                       client._request_json("GET", "/screenshot"))
        assert [item["value"] for item in replies] == ["/status", "/screenshot"]
        files.fail = True
        with pytest.raises(TimeoutError):
            await client._request_json("POST", "/tap", {"x": 1, "y": 2})
        with pytest.raises(RuntimeError, match="Restart"):
            await client._request_json("GET", "/status")
        assert len(files.sent) == 3
        assert files.sent[-1] == {"method": "POST", "path": "/tap", "body": {"x": 1, "y": 2}}

    asyncio.run(run())


class FrameFiles:
    def __init__(self):
        self.opened = []
        self.cleared = 0
        self.closed = []
        self.sent = []
        self.replies = []

    async def exists(self, path):
        return path == "tmp/runner/in.v1"

    async def fopen(self, path, mode="r"):
        assert (path, mode) in [("tmp/runner/in.v1", "w"), ("tmp/runner/out.v1", "r+")]
        self.opened.append(path)
        return path

    async def ftruncate(self, handle, size):
        assert handle == "tmp/runner/out.v1" and size == 0
        self.cleared += 1

    async def fseek(self, handle, offset):
        assert handle in self.opened and offset == 0

    async def fwrite(self, handle, frame):
        assert handle == "tmp/runner/in.v1" and len(self.opened) == 2
        number, length = struct.unpack_from(">II", frame)
        assert number == len(self.sent) + 1 and length == len(frame) - 8
        self.sent.append(json.loads(frame[8:]))

    async def fread(self, handle, size):
        assert handle == "tmp/runner/out.v1"
        body = self.replies.pop(0)
        if len(body) > size:
            self.replies.insert(0, body[size:])
        return body[:size]

    async def fclose(self, handle):
        self.closed.append(handle)


def test_framed_wireless_channel_clears_replies_and_reads_large_tree():
    from ios_device.wifi import WirelessClient

    def reply(number, value):
        raw = json.dumps({"value": value}).encode()
        return struct.pack(">II", number, len(raw)) + raw

    async def run():
        files = FrameFiles()
        tree = "<root>" + "<button/>" * 16000 + "</root>"
        old = reply(1, "first")
        files.replies = [b"", old, reply(2, tree)]
        async with WirelessClient(files, "tmp/runner").open_channel() as client:
            first, second = await asyncio.gather(client._request_json("GET", "/status"),
                                                 client._request_json("GET", "/source"))
            assert first["value"] == "first" and second["value"] == tree
            assert len(files.sent) == 2 and not files.replies
        assert sorted(files.closed) == sorted(files.opened) and files.cleared == 2

    asyncio.run(run())


@pytest.mark.parametrize("frame", [
    b"short", struct.pack(">II", 0, 2) + b"{}", struct.pack(">II", 2, 2) + b"{}",
    struct.pack(">II", 1, (32 << 20) + 1), struct.pack(">II", 1, 1) + b"{}",
    struct.pack(">II", 1, 5) + b"{}",
])
def test_bad_wireless_frame_poisoning_prevents_input_replay(frame):
    from ios_device.wifi import WirelessClient

    async def run():
        files = FrameFiles()
        files.replies = [frame, b""]
        async with WirelessClient(files, "tmp/runner").open_channel() as client:
            with pytest.raises(RuntimeError):
                await client._request_json("POST", "/tap", {"x": 10})
            with pytest.raises(RuntimeError, match="Restart"):
                await client._request_json("POST", "/tap", {"x": 10})
            assert len(files.sent) == 1

    asyncio.run(run())


def test_wifi_screenshot_preserves_jpeg_and_only_changes_quality_when_needed():
    jpeg = io.BytesIO()
    Image.new("RGB", (117, 253)).save(jpeg, format="JPEG", quality=83)

    class WirelessWDA(FakeWDA):
        wifi = True

        def request(self, method, path, payload=None):
            if path.endswith("/screenshot"):
                return {"value": base64.b64encode(jpeg.getvalue()).decode()}
            return super().request(method, path, payload)

    wda = WirelessWDA()
    device = IOSDevice(wda)
    for quality in (20, 20, 85):
        assert device.screenshot_jpeg(quality) == (jpeg.getvalue(), 117, 253)
    assert [payload["settings"]["screenshotQuality"] for _, path, payload in wda.calls
            if path.endswith("/appium/settings")] == [2, 1]


class SnapshotWDA(FakeWDA):
    def request(self, method, path, payload=None):
        if path.endswith("/aico/alert"):
            self.calls.append((method, path, payload))
            return {"value": self.snapshot}
        result = super().request(method, path, payload)
        if path == "/session":
            result["value"]["aicoAlertSnapshot"] = True
        return result


def test_wireless_snapshot_is_one_read_and_selection_rechecks():
    wda = SnapshotWDA()
    device = IOSDevice(wda)
    wda.snapshot = {"locked": False, "present": True, "text": "Location?", "buttons": ["Once", "No"]}
    before = device.read_alert(require_unlocked=True)
    assert wda.calls[1:] == [("GET", "/session/test-session/aico/alert", None)]
    legacy = FakeWDA()
    legacy.alert = wda.snapshot
    assert IOSDevice(legacy).read_alert() == before
    wda.snapshot["text"] = "Photos?"
    with pytest.raises(IOSDeviceError) as error:
        device.select_alert(before["alert_id"], "Once")
    assert error.value.code == "alert_changed"
    wda.snapshot = {"locked": False, "present": False}
    assert device.read_alert(require_unlocked=True) == {"present": False}
    assert all(method == "GET" for method, _, _ in wda.calls[1:])


@pytest.mark.parametrize("value", [
    None, {"locked": True}, {"present": False}, {"locked": False},
    {"locked": False, "present": False, "buttons": ["Once"]},
    {"locked": False, "present": True, "text": "Location?", "buttons": []},
])
def test_wireless_snapshot_rejects_unsafe_or_incomplete_reply(value):
    wda = SnapshotWDA()
    device = IOSDevice(wda)
    wda.snapshot = value
    with pytest.raises((IOSDeviceError, ValueError)):
        device.read_alert(require_unlocked=True)
    assert len(wda.calls) == 2


def test_link_control_hidden_location_prompt_and_native_input(device):
    from ios_device.server import link_handler
    bridge = IOSServer(device, port=0, action_settle_sec=0, handler_factory=link_handler)
    endpoint = bridge.start()
    agent = "aico-link-wda"

    def request(path, body=None, task=agent, status=200):
        req = urllib.request.Request(endpoint + path, data=None if body is None else json.dumps(body).encode(),
                                     headers={"benchmark-task-id": task, "Content-Type": "application/json"})
        if status != 200:
            with pytest.raises(urllib.error.HTTPError) as error:
                urllib.request.urlopen(req, timeout=3)
            assert error.value.code == status
            return
        with urllib.request.urlopen(req, timeout=3) as response:
            return json.load(response)

    alert, mnk = "/link/api/ios/alert", "/link/api/providers/mnk"
    phone = device.transport
    try:
        request("/api/tools", status=404)
        request("/api/providers/screenshot", {}, status=404)
        request(alert, task="", status=409)
        request(mnk, task="ios-device", status=409)
        assert request(mnk)["capabilities"]["insert_text"]
        phone.alert = {"text": "允许地图使用你的位置？", "buttons": ["允许一次", "使用 App 时允许", "不允许"]}
        snapshot = request(alert)["data"]
        assert snapshot["text"] == phone.alert["text"] and snapshot["buttons"] == phone.alert["buttons"]
        peer = snapshot["peer"]
        source = "/link/api/ios/source"
        assert not any(path.endswith("/source") for _, path, _ in phone.calls)
        request(source, task=peer, status=403)
        request(source, task="", status=403)
        request(source, {}, status=403)
        assert request(source)["data"]["xml"] == "<App><Alert/><Button/></App>"
        phone.locked = True
        request(source, status=503)
        phone.locked = False
        assert sum(path.endswith("/source") for _, path, _ in phone.calls) == 1
        selection = {"alert_id": snapshot["alert_id"], "button": "允许一次"}
        tap = {"operation": "click", "click": {"x": 100, "y": 300}}
        request(mnk, tap, peer, 409)
        request(mnk, tap, agent, 409)
        request(alert, selection, agent, 409)
        request(alert, selection, "wda:" + "1"*32, 409)
        request(alert, {**selection, "button": "允许"}, peer, 400)
        request(alert, {**selection, "alert_id": "stale"}, peer, 409)
        assert not any(path.endswith(("/wda/tap", "/alert/accept")) for _, path, _ in phone.calls)
        assert request(alert, selection, peer)["data"]["dismissed"]
        request(alert, selection, peer, 409)
        assert [body for _, path, body in phone.calls if path.endswith("/alert/accept")] == [{"name": "允许一次"}]
        assert not request(alert)["data"]["present"]
        assert request(mnk, tap, peer)["success"]
        assert request(mnk, {"operation": "insert_text", "insert_text": {"text": "上海📍"}})["success"]
        assert phone.field_text == "上海📍"
        phone.locked = True
        request(alert, status=503)
    finally:
        bridge.stop()


def test_wireless_startup_reports_automation_timeout():
    from ios_device.wifi import wait_for_channel

    async def messages():
        yield SimpleNamespace(pid=1, message="Timed out while enabling automation mode.")

    async def missing(_):
        await asyncio.sleep(0)
        return False

    with pytest.raises(RuntimeError, match="XCTest timed out enabling UI Automation"):
        asyncio.run(wait_for_channel(messages(), 1, SimpleNamespace(exists=missing), "tmp/test"))
