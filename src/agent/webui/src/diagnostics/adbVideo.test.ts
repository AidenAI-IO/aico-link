import { expect, it } from "vitest";
import { adbFrame, frameTracker, receiveStats } from "./adbVideo";

const headers = {
  "x-frame-width": "588",
  "x-frame-height": "1280",
  "x-frame-source-width": "1200",
  "x-frame-source-height": "2608",
  "x-frame-snapshot": "42",
  "x-frame-seq": "2398",
};
it("binds gestures to the full-size Agent snapshot and not the video sequence", () => {
  expect(adbFrame(headers, 588, 1280, 11)).toEqual({
    source: "adb",
    width: 1200,
    height: 2608,
    frame_seq: 42,
    rendered: 11,
  });
});
it("rejects missing or stale geometry after rotation", () => {
  expect(adbFrame(undefined, 588, 1280, 11)).toBeNull();
  expect(adbFrame(headers, 1280, 588, 11)).toBeNull();
  expect(
    adbFrame({ ...headers, "x-frame-snapshot": "" }, 588, 1280, 11),
  ).toBeNull();
  expect(
    adbFrame({ ...headers, "x-frame-source-width": "3400" }, 588, 1280, 11),
  ).toBeNull();
});

it("reports cumulative losses and recent mean jitter-buffer residence time", () => {
  const before = {
    ssrc: 1,
    jitterBufferEmittedCount: 500,
    jitterBufferDelay: 15,
  } as RTCInboundRtpStreamStats;
  const now = {
    ...before,
    framesDecoded: 517,
    framesDropped: 3,
    packetsLost: 4,
    jitterBufferEmittedCount: 520,
    jitterBufferDelay: 15.4,
  };
  expect(receiveStats(now, before)).toEqual({
    decoded: 517,
    dropped: 3,
    lost: 4,
    bufferMs: 20,
  });
  expect(receiveStats(now, now)).not.toHaveProperty("bufferMs");
  expect(receiveStats(now, { ...before, ssrc: 2 })).not.toHaveProperty(
    "bufferMs",
  );
});

it("bridges late metadata briefly without extending freshness or crossing a resize", () => {
  const read = frameTracker();
  const first = read(headers, 588, 1280, 100);
  expect(first).not.toBeNull();
  expect(read(undefined, 588, 1280, 175)).toBe(first);
  expect(read(undefined, 588, 1280, 251)).toBeNull();
  read(headers, 588, 1280, 300);
  expect(read(undefined, 1280, 588, 305)).toBeNull();
  read(headers, 588, 1280, 310);
  expect(
    read({ ...headers, "x-frame-snapshot": "" }, 588, 1280, 315),
  ).toBeNull();
});
