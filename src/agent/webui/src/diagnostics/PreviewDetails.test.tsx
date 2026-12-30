import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import { PreviewHelp, StreamStatus } from "./PreviewDetails";

afterEach(cleanup);

it("opens help on request and restores focus on Escape", () => {
  render(<PreviewHelp />);
  const help = screen.getByLabelText("Preview help");
  const details = help.closest("details")!;
  expect(details.open).toBe(false);
  fireEvent.click(help);
  expect(details.open).toBe(true);
  fireEvent.pointerDown(screen.getByText("Keyboard."));
  expect(details.open).toBe(true);
  fireEvent.keyDown(document, { key: "Escape" });
  expect(details.open).toBe(false);
  expect(document.activeElement).toBe(help);
  fireEvent.click(help);
  fireEvent.pointerDown(document.body);
  expect(details.open).toBe(false);
});

it("keeps receiver counters in the open panel across frame updates", () => {
  const stats = { source: "Wireless ADB · H.264", size: "588 × 1280" };
  const view = render(<StreamStatus stats={stats} />);
  const trigger = screen.getByLabelText("Stream statistics");
  fireEvent.click(trigger);
  view.rerender(
    <StreamStatus
      stats={{
        ...stats,
        fps: "59.9",
        receiver: { decoded: 12345, dropped: 0, bufferMs: 0 },
      }}
    />,
  );
  const details = trigger.closest("details")!;
  expect(details.open).toBe(true);
  expect(
    [...details.querySelectorAll("dd")].map((cell) => cell.textContent),
  ).toEqual([stats.source, stats.size, "59.9 fps", "12345", "0", "—", "0 ms"]);
  const readout = screen.getByRole("status");
  expect(readout.textContent).toContain("59.9 fps");
  expect(readout.textContent).not.toContain("12345");
  fireEvent.focusIn(document.body);
  expect(details.open).toBe(false);
});
