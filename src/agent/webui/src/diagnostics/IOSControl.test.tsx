import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
} from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useIOSControl } from "./IOSControl";

function Viewer({
  source = "replaykit",
  portrait = true,
}: {
  source?: string;
  portrait?: boolean;
}) {
  const { peer, toggle } = useIOSControl(true, source, portrait);
  return (
    <>
      {toggle}
      <output>{peer}</output>
    </>
  );
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

it("requires fresh approval after the sharing source, connected phone or subscription changes", async () => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  const bluetooth = {
    hid_ready: true,
    trusted_device_address: "phone1",
    connected_device_address: "phone1",
  };
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => new Response(JSON.stringify({ bluetooth }))),
  );
  const view = render(<Viewer />);
  const tick = (ms = 0) => act(() => vi.advanceTimersByTimeAsync(ms));
  const checkbox = () => screen.getByRole("checkbox") as HTMLInputElement;
  await tick();
  expect(checkbox().checked).toBe(false);
  fireEvent.click(checkbox());
  expect(screen.getByText("phone1", { selector: "output" })).toBeTruthy();
  await tick(2000);
  expect(checkbox().checked).toBe(true);
  bluetooth.trusted_device_address = bluetooth.connected_device_address =
    "phone2";
  await tick(2000);
  expect(checkbox().checked).toBe(false);
  fireEvent.click(checkbox());
  view.rerender(<Viewer source="sck" />);
  await tick();
  expect(checkbox().checked).toBe(false);
  fireEvent.click(checkbox());
  bluetooth.hid_ready = false;
  await tick(2000);
  expect(checkbox().checked).toBe(false);
  expect(checkbox().disabled).toBe(true);
  bluetooth.hid_ready = true;
  await tick(2000);
  expect(checkbox().checked).toBe(false);
  view.rerender(<Viewer portrait={false} />);
  expect(checkbox().disabled).toBe(true);
});

it("shows hidden WDA alerts, blocks blind gestures and only posts a unique choice once", async () => {
  vi.useFakeTimers();
  document.body.dataset.wda = "true";
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  const snapshot = {
    peer: "wda:first",
    present: true,
    alert_id: "current",
    text: "允许使用位置？",
    buttons: ["精确", "精确", "允许一次", "不允许"],
  };
  const choices: object[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, options?: RequestInit) => {
      expect(url).toBe("/api/debug/coordinate/ios-alert");
      if (options?.method === "POST") {
        choices.push(JSON.parse(String(options.body)));
        snapshot.present = false;
        return new Response('{"ok":true}');
      }
      return new Response(JSON.stringify(snapshot));
    }),
  );
  function Panel() {
    const control = useIOSControl(true, "airplay", true);
    return (
      <>
        {control.toggle}
        {control.alert}
        <output>{control.peer}</output>
      </>
    );
  }
  try {
    const tick = (ms = 0) => act(() => vi.advanceTimersByTimeAsync(ms));
    render(<Panel />);
    await tick();
    expect(screen.getByText("允许使用位置？")).toBeTruthy();
    const action = () => screen.getByRole("button", { name: "允许一次" });
    expect(action().hasAttribute("disabled")).toBe(true);
    fireEvent.click(screen.getByRole("checkbox"));
    expect(
      screen.getByRole("button", { name: "精确" }).hasAttribute("disabled"),
    ).toBe(true);
    expect(screen.getByRole("status").textContent).toBe("");
    fireEvent.click(action());
    await tick();
    expect(choices).toEqual([
      { peer: "wda:first", alert_id: "current", button: "允许一次" },
    ]);
    expect(screen.queryByText("允许使用位置？")).toBeNull();
    fireEvent.click(screen.getByRole("checkbox"));
    expect(screen.getByRole("status").textContent).toBe("wda:first");
    snapshot.peer = "wda:second";
    await tick(2000);
    expect(screen.getByRole("status").textContent).toBe("");
  } finally {
    delete document.body.dataset.wda;
  }
});
