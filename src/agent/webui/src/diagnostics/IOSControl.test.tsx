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
