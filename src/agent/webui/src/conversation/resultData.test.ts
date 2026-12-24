import { expect, it } from "vitest";
import {
  groupByDay,
  imageSources,
  parseResult,
  plotPoints,
  pointStamps,
  timeTicks,
  valueText,
  valueTicks,
} from "./resultData";

it.each([
  [489, "minutes", "8小时 9分", "8h 9m"],
  [420.4, "minutes", "7小时 0分", "7h 0m"],
  [45, "minutes", "45分", "45m"],
  [8432, "count", "8,432 步", "8,432 steps"],
  [5230, "m", "5.2 公里", "5.2 km"],
  [72.333, "bpm", "72.3 次/分", "72.3 bpm"],
])("formats %s %s", (value, unit, zh, en) => {
  expect(valueText(value, unit, true)).toBe(zh);
  expect(valueText(value, unit, false)).toBe(en);
});

it("keeps the gap of a day the phone left out", () => {
  const day = (d: string, value: number) => ({
    label: `2026-06-${d}T00:00:00+08:00`,
    value,
  });
  const points = [day("01", 10), day("02", 20), day("04", 5)];
  const [a, b, c] = plotPoints(points, false).coords;
  expect(c.x - b.x).toBeCloseTo(2 * (b.x - a.x));
  expect(pointStamps(points, true)).toEqual(["6月1日", "6月2日", "6月4日"]);
});

it("groups events by day and marks all-day events", () => {
  expect(
    groupByDay(
      [
        { label: "Trip", detail: "2026-06-02" },
        { label: "Review", detail: "2026-06-02T15:00:00+08:00" },
      ],
      true,
    ),
  ).toEqual([
    {
      day: "6月2日 周二",
      rows: [
        { label: "Trip", time: "全天" },
        { label: "Review", time: "15:00" },
      ],
    },
  ]);
});

it.each([
  null,
  { view: "pie", points: [{ label: "a", value: 1 }], unit: "" },
  { view: "bar", points: [{ label: "a", value: "1" }], unit: "" },
  { view: "list", items: [] },
  { view: "file", file: { name: "a", size: 1, download_url: "//evil/a" } },
])("rejects incomplete or unknown payloads: %j", (data) => {
  expect(parseResult(data)).toBeNull();
});

it.each([
  ["bars from zero", [4210, 12045], false, "count", [0, 5000, 10000, 15000]],
  ["lines near the low", [53.1, 85.4], true, "bpm", [50, 60, 70, 80, 90]],
  ["whole hours", [378, 512], false, "minutes", [0, 240, 480, 720]],
  ["a flat line", [68, 68], true, "kg", [60, 80]],
])("picks round ticks for %s", (_, values, line, unit, want) => {
  const points = values.map((value, i) => ({ label: String(i), value }));
  expect(valueTicks(points, line, unit)).toEqual(want);
});

it("labels days, not hours, once a series spans several", () => {
  const points = Array.from({ length: 72 }, (_, i) => ({
    label: `2026-12-${21 + Math.floor(i / 24)}T${String(i % 24).padStart(2, "0")}:00:00+08:00`,
    value: i,
  }));
  const ticks = (n: number) =>
    timeTicks(
      points.slice(0, n),
      points.map((_, i) => ({ x: i * 10 })),
      100,
      true,
    ).map((tick) => tick.label);
  expect(ticks(72)).toEqual(["12月21日", "12月22日", "12月23日"]);
  expect(ticks(24)).toEqual([
    "12月21日 00:00",
    "12月21日 10:00",
    "12月21日 20:00",
  ]);
});

it("rejects pictures whose source is not text", () => {
  const image = (source: unknown) => ({
    view: "images",
    images: [
      {
        file: { name: "a.png", size: 1, download_url: "/share/a.png" },
        source,
      },
    ],
  });
  expect(parseResult(image("https://example.com"))).not.toBeNull();
  expect(parseResult(image(["https://example.com"]))).toBeNull();
});

it("groups picture sources by website and skips unsafe addresses", () => {
  const file = { name: "a.png", path: "a", size: 1, download_url: "/share/a" };
  const from = (source?: string) => ({ file, source });
  expect(
    imageSources([
      from("https://www.example.com/a"),
      from("https://other.org/x"),
      from("https://example.com/b"),
      from("https://www.example.com/a"),
      from("javascript:alert(1)"),
      from(),
    ]),
  ).toEqual([
    {
      host: "example.com",
      pages: [
        { url: "https://www.example.com/a", picture: 1 },
        { url: "https://example.com/b", picture: 3 },
      ],
    },
    { host: "other.org", pages: [{ url: "https://other.org/x", picture: 2 }] },
  ]);
});
