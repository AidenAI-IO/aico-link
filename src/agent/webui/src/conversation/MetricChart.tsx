import {
  useLayoutEffect,
  useRef,
  useState,
  type KeyboardEvent,
  type PointerEvent,
} from "react";
import {
  barPath,
  fullPlot,
  nearestPoint,
  PLOT,
  plotPoints,
  pointStamps,
  tickText,
  timeTicks,
  valueParts,
  valueText,
  valueTicks,
  type Point,
} from "./resultData";

/**
 * The latest value above its trend. Pointing at the plot reads other values.
 * `full` fills its container and adds value and date ticks.
 */
export function MetricChart({
  points,
  unit,
  line,
  zh,
  full = false,
}: {
  points: Point[];
  unit: string;
  line: boolean;
  zh: boolean;
  full?: boolean;
}) {
  const [active, setActive] = useState<number | null>(null);
  const [size, setSize] = useState({ width: 900, height: 420 });
  const canvas = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    if (!full) return;
    const measure = () => {
      const box = canvas.current?.getBoundingClientRect();
      if (box?.width && box.height)
        setSize({ width: box.width, height: box.height });
    };
    measure();
    window.addEventListener("resize", measure);
    return () => window.removeEventListener("resize", measure);
  }, [full]);
  const { width, height } = full ? size : PLOT;
  const plot = full ? fullPlot(width, height) : PLOT;
  const ticks = full ? valueTicks(points, line, unit) : [];
  const { coords, min, max, y, barWidth } = plotPoints(
    points,
    line,
    plot,
    ticks,
  );
  const stamps = pointStamps(points, zh);
  const shown = active ?? points.length - 1;
  const at = coords[shown];
  const text = (value: number) => valueText(value, unit, zh);
  const pick = (event: PointerEvent<SVGSVGElement>) => {
    const box = event.currentTarget.getBoundingClientRect();
    if (!box.width) return;
    setActive(
      nearestPoint(coords, ((event.clientX - box.left) / box.width) * width),
    );
  };
  const step = (event: KeyboardEvent) => {
    const by = { ArrowLeft: -1, ArrowRight: 1 }[event.key];
    if (!by) return;
    event.preventDefault();
    setActive(Math.max(0, Math.min(points.length - 1, shown + by)));
  };
  const path = coords.map(({ x, y }) => `${x},${y}`).join(" ");
  return (
    <>
      <div className="result-value">
        {valueParts(points[shown].value, unit, zh).map((part) => (
          <span key={part.unit}>
            {part.number}
            <small>{part.unit}</small>
          </span>
        ))}
        <time>{stamps[shown]}</time>
      </div>
      {points.length > 1 && (
        <div className={full ? "result-plot full" : "result-plot"} ref={canvas}>
          <svg
            viewBox={`0 0 ${width} ${height}`}
            tabIndex={full ? 0 : undefined}
            onKeyDown={full ? step : undefined}
            role="img"
            aria-label={points
              .map((p, i) => `${stamps[i]}: ${text(p.value)}`)
              .join(", ")}
            onPointerMove={pick}
            onPointerDown={pick}
            onPointerLeave={() => setActive(null)}
          >
            <path
              className="result-grid"
              d={(full ? ticks.map(y) : [plot.top, plot.bottom])
                .map((at) => `M${plot.left},${at}H${plot.right}`)
                .join("")}
            />
            {full && (
              <g className="result-ticks" aria-hidden="true">
                {ticks.map((tick) => (
                  <text key={tick} x={plot.left - 10} y={y(tick) + 4}>
                    {tickText(tick, unit, zh)}
                  </text>
                ))}
                {timeTicks(points, coords, 104, zh).map((tick) => (
                  <text
                    key={tick.x}
                    className="date"
                    x={tick.x}
                    y={plot.bottom + 22}
                  >
                    {tick.label}
                  </text>
                ))}
              </g>
            )}
            {line ? (
              <>
                <polygon
                  className="result-area"
                  points={`${coords[0].x},${plot.bottom} ${path} ${coords[coords.length - 1].x},${plot.bottom}`}
                />
                {active !== null && (
                  <path
                    className="result-grid"
                    d={`M${at.x},${plot.top}V${plot.bottom}`}
                  />
                )}
                <polyline className="result-line" points={path} />
                <circle className="result-dot" cx={at.x} cy={at.y} r={4} />
              </>
            ) : (
              coords.map(({ x, y }, i) => (
                <path
                  key={i}
                  className="result-bar"
                  data-dim={active !== null && active !== i ? "" : undefined}
                  d={barPath(x, y, barWidth, plot.bottom)}
                />
              ))
            )}
          </svg>
          {!full && (
            <>
              <div className="result-scale" aria-hidden="true">
                <span>{text(max)}</span>
                <span>{min ? text(min) : 0}</span>
              </div>
              <div className="result-axis" aria-hidden="true">
                <span>{stamps[0]}</span>
                <span>{stamps[stamps.length - 1]}</span>
              </div>
            </>
          )}
        </div>
      )}
    </>
  );
}
