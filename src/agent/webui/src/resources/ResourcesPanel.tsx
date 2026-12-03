import { useAtomValue } from "jotai";
import { Fragment, type ReactNode } from "react";
import { resourcesAtom } from "./store";
import { Loading } from "../ui/Loading";
import {
  bytes,
  cpuPercent,
  finite,
  networkRate,
  percent,
  previousSample,
  usagePercent,
  usageText,
  validPercent,
} from "./model";

function Gauge({
  label,
  value,
  text = percent(value),
  description = text,
  children,
}: {
  label: string;
  value: unknown;
  text?: string;
  description?: string;
  children?: ReactNode;
}) {
  return (
    <div className="resource-gauge">
      <div className="resource-reading">
        <span>{label}</span>
        <span>
          {text}
          {children}
        </span>
      </div>
      <meter
        min={0}
        max={100}
        value={validPercent(value) ? value : 0}
        hidden={!validPercent(value)}
        aria-label={`${label} ${label === "Battery" ? "level" : "usage"}`}
        aria-valuetext={validPercent(value) ? description : "Unavailable"}
        title={description}
      />
    </div>
  );
}

export function ResourcesPanel() {
  const state = useAtomValue(resourcesAtom);
  const current = state.current;
  const previous = previousSample(state);
  const cpu = cpuPercent(current, previous);
  const memory = usagePercent(current.memory);
  const seconds =
    previous && current.sampled_at_ms && previous.sampled_at_ms
      ? (current.sampled_at_ms - previous.sampled_at_ms) / 1000
      : 0;
  const wifi = current.wifi || [];
  const addresses =
    wifi
      .map(
        (item) =>
          `${item.name}: ${item.ips.length ? item.ips.join(", ") : "No IP"}`,
      )
      .join("\n") || "Unavailable";
  const network =
    wifi
      .map(
        (item) =>
          `${wifi.length > 1 ? item.name + ": " : ""}${item.ips.find((ip) => !ip.includes(":")) || item.ips[0] || "No IP"}`,
      )
      .join(", ") || "Unavailable";
  const rate = (direction: "rx_bytes" | "tx_bytes") =>
    wifi.length
      ? wifi.map((item, index) => {
          const text = networkRate(item, previous, seconds, direction);
          return (
            <Fragment key={item.name}>
              {index > 0 && "\n"}
              {wifi.length > 1 && `${item.name}: `}
              {text === "Sampling…" ? (
                <Loading
                  label={`Sampling ${item.name} traffic`}
                  variant="line"
                />
              ) : (
                text
              )}
            </Fragment>
          );
        })
      : "Unavailable";
  const disks = current.disks || [];
  const diskLabels: Record<string, string> = {
    "/": "System",
    "/userdata": "Data",
    "/userdata/ota": "OTA",
  };
  const summary = [
    cpu === null ? "" : `CPU ${percent(cpu)}`,
    memory === null ? "" : `MEM ${percent(memory)}`,
  ]
    .filter(Boolean)
    .join(" · ");

  return (
    <details className="inspector-section resource-panel">
      <summary className="resource-panel-head">
        <span className="inspector-section-title">Hardware resources</span>
        <span className="resource-summary">
          {summary ||
            (state.status === "loading" && (
              <Loading label="Loading resource summary" variant="line" />
            ))}
        </span>
      </summary>
      <div className="resource-panel-body">
        {state.status === "loading" && !Object.keys(current).length ? (
          <Loading label="Loading hardware resources" lines={7} />
        ) : (
          <>
            <div className="resource-status" role="status">
              {state.status === "live" ? (
                "Live · 1s"
              ) : state.status === "offline" ? (
                "Offline · retrying"
              ) : (
                <Loading label="Refreshing hardware resources" variant="line" />
              )}
            </div>
            <div className="resource-network">
              <div className="resource-reading">
                <span>Wi-Fi</span>
                <span title={addresses}>{network}</span>
              </div>
              <div className="resource-rate-grid">
                <div>
                  <span className="resource-caption">↓ RX</span>
                  <span>{rate("rx_bytes")}</span>
                </div>
                <div>
                  <span className="resource-caption">↑ TX</span>
                  <span>{rate("tx_bytes")}</span>
                </div>
              </div>
            </div>
            <Gauge label="Battery" value={current.battery?.percent}>
              <span className="resource-caption">
                {finite(current.battery?.millivolts)
                  ? ` · ${(current.battery.millivolts / 1000).toFixed(2)} V`
                  : " · Voltage unavailable"}
              </span>
            </Gauge>
            <div className="resource-gauge-grid">
              <Gauge
                label="CPU"
                value={cpu}
                text={cpu === null && current.cpu ? "" : percent(cpu)}
              >
                {cpu === null && current.cpu && (
                  <Loading label="Sampling CPU usage" variant="line" />
                )}
              </Gauge>
              <Gauge label="NPU" value={current.npu_percent} />
            </div>
            <Gauge
              label="Memory"
              value={memory}
              description={usageText(current.memory)}
            />
            <Gauge
              label="CMA"
              value={usagePercent(current.cma)}
              description={usageText(current.cma)}
            />
            <div className="resource-storage">
              <div className="resource-caption">Storage</div>
              <div>
                {disks.length
                  ? disks.map((disk) => (
                      <Gauge
                        key={disk.path}
                        label={diskLabels[disk.path] || disk.path}
                        value={usagePercent(disk.usage)}
                        description={usageText(disk.usage)}
                      />
                    ))
                  : "Unavailable"}
              </div>
            </div>
            <details className="resource-details">
              <summary>Details</summary>
              <dl>
                <dt>Network addresses</dt>
                <dd>{addresses}</dd>
                <dt>Traffic totals · RX / TX</dt>
                <dd>
                  {wifi
                    .map(
                      (item) =>
                        `${item.name}: ${bytes(item.rx_bytes)} / ${bytes(item.tx_bytes)}`,
                    )
                    .join("\n") || "Unavailable"}
                </dd>
                <dt>Memory · used / total</dt>
                <dd>{usageText(current.memory)}</dd>
                <dt>CMA · allocated / reserved</dt>
                <dd>{usageText(current.cma)}</dd>
                <dt>Storage · used / total</dt>
                <dd>
                  {disks
                    .map((disk) => `${disk.path}: ${usageText(disk.usage)}`)
                    .join("\n") || "Unavailable"}
                </dd>
              </dl>
            </details>
          </>
        )}
        <a
          className="terminal-open-link"
          href="/webtty/"
          target="_blank"
          rel="noopener noreferrer"
        >
          Open terminal ↗
        </a>
      </div>
    </details>
  );
}
