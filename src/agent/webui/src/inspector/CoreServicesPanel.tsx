import { useAtom, useAtomValue, useSetAtom } from "jotai";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { Loading } from "../ui/Loading";
import {
  coreIncidentsExpandedAtom,
  coreServicesExpandedAtom,
  incidentBoard,
  incidentExit,
  incidentKey,
  incidentReason,
  incidentsAtom,
  incidentTime,
  selectedIncidentAtom,
  serviceBytes,
  serviceCPU,
  serviceLabel,
  servicesAtom,
  servicesSnapshotAtom,
  serviceSeverity,
  severityLabel,
  unitLogAtom,
  type Incident,
} from "./services";

async function copyText(text: string) {
  if (navigator.clipboard?.writeText)
    return navigator.clipboard.writeText(text);
  const previous =
    document.activeElement instanceof HTMLElement
      ? document.activeElement
      : null;
  const area = document.createElement("textarea");
  area.value = text;
  area.readOnly = true;
  area.style.position = "fixed";
  area.style.opacity = "0";
  document.body.appendChild(area);
  try {
    area.select();
    if (!document.execCommand("copy")) throw new Error("Copy failed");
  } finally {
    area.remove();
    previous?.focus({ preventScroll: true });
  }
}

function IncidentLog({ unit }: { unit: string }) {
  const log = useAtomValue(unitLogAtom(unit));
  const [copied, setCopied] = useState("");
  const root = useRef<HTMLPreElement>(null);
  useLayoutEffect(() => {
    if (root.current) root.current.scrollTop = root.current.scrollHeight;
  }, [log.text]);
  useEffect(() => {
    if (!copied) return;
    const timer = setTimeout(() => setCopied(""), 1200);
    return () => clearTimeout(timer);
  }, [copied]);
  return (
    <>
      <div className="core-incident-log-head">
        <div className="core-incident-log-label">Latest unit log</div>
        <button
          type="button"
          className="core-incident-copy"
          disabled={log.status !== "ready"}
          onClick={() =>
            void copyText(log.text).then(
              () => setCopied("Copied"),
              () => setCopied("Failed"),
            )
          }
        >
          {copied || "Copy"}
        </button>
      </div>
      <pre className="core-incident-log" ref={root}>
        {log.status === "loading" ? (
          <Loading label="Loading service log" />
        ) : (
          log.text
        )}
      </pre>
    </>
  );
}

function IncidentRow({
  event,
  visible,
}: {
  event: Incident;
  visible: boolean;
}) {
  const [selected, setSelected] = useAtom(selectedIncidentAtom);
  const key = incidentKey(event);
  const open = selected === key;
  const root = useRef<HTMLDetailsElement>(null);
  useEffect(() => {
    if (open) root.current?.scrollIntoView?.({ block: "nearest" });
  }, [open]);
  const facts = [
    ["Board", incidentBoard(event.board)],
    [
      "State",
      [event.active_state, event.sub_state, incidentExit(event)]
        .filter(Boolean)
        .join(" · "),
    ],
  ];
  return (
    <details
      className="core-incident-item"
      data-unit={event.unit}
      data-incident-key={key}
      data-severity={event.severity || "failed"}
      open={open}
      ref={root}
      onToggle={(toggle) => {
        const expanded = toggle.currentTarget.open;
        setSelected((current) =>
          expanded ? key : current === key ? "" : current,
        );
      }}
    >
      <summary
        className="core-incident-summary"
        title={[
          incidentReason(event),
          event.active_state,
          event.sub_state,
          incidentBoard(event.board),
        ]
          .filter(Boolean)
          .join(" · ")}
      >
        <span className="core-incident-main">
          <span className="core-incident-title">
            {serviceLabel(event.unit)}
          </span>
          <span className="core-incident-meta">{incidentTime(event.ts)}</span>
        </span>
        <span className="core-incident-badge">{incidentReason(event)}</span>
      </summary>
      {open && visible && (
        <div className="core-incident-body">
          <dl className="core-incident-facts">
            {facts
              .filter(([, value]) => value)
              .map(([label, value]) => (
                <div className="core-incident-fact" key={label}>
                  <dt>{label}</dt>
                  <dd>{value}</dd>
                </div>
              ))}
          </dl>
          <IncidentLog unit={event.unit} />
        </div>
      )}
    </details>
  );
}

function CoreServicesContent() {
  const { current, previous, loading, error } = useAtomValue(servicesAtom);
  const incidents = useAtomValue(incidentsAtom);
  const [expanded, setExpanded] = useAtom(coreIncidentsExpandedAtom);
  const setSelected = useSetAtom(selectedIncidentAtom);
  const services = current.services || [];
  const previousByUnit = new Map(
    (previous?.services || []).map((service) => [service.unit, service]),
  );
  const seconds =
    previous?.sampled_at_ms && current.sampled_at_ms
      ? (current.sampled_at_ms - previous.sampled_at_ms) / 1000
      : 0;
  useEffect(() => {
    setSelected((current) =>
      incidents.events.some((event) => incidentKey(event) === current)
        ? current
        : "",
    );
  }, [incidents.events, setSelected]);
  const select = (unit: string) => {
    setExpanded(true);
    const event = incidents.events.find((event) => event.unit === unit);
    setSelected(event ? incidentKey(event) : "");
  };
  return (
    <div className="resource-panel-body">
      <div
        id="coreServicesList"
        className="core-services-list"
        aria-live="polite"
      >
        {services.length ? (
          services.map((service) => {
            const severity = serviceSeverity(service);
            const cpu = serviceCPU(
              service,
              previousByUnit.get(service.unit),
              seconds,
            );
            return (
              <button
                type="button"
                className="core-service-row"
                key={service.unit}
                data-unit={service.unit}
                data-severity={severity}
                onClick={() => select(service.unit)}
              >
                <span className="core-service-copy">
                  <span className="core-service-name">
                    {service.label || service.unit}
                  </span>
                  <span className="core-service-metrics">
                    {cpu == null ? (
                      service.proc ? (
                        <>
                          CPU{" "}
                          <Loading
                            label="Sampling service CPU usage"
                            variant="line"
                          />
                        </>
                      ) : (
                        "CPU —"
                      )
                    ) : (
                      `CPU ${Math.round(cpu)}%`
                    )}{" "}
                    · MEM {serviceBytes(service.proc?.mem_rss_bytes)}
                    {Number(service.n_restarts) > 0
                      ? ` · R${service.n_restarts}`
                      : ""}
                  </span>
                </span>
                <span
                  className="core-service-state"
                  title={
                    [service.active_state, service.sub_state, service.result]
                      .filter(Boolean)
                      .join(" · ") || service.load_error
                  }
                >
                  {severityLabel(severity)}
                </span>
              </button>
            );
          })
        ) : loading ? (
          <Loading label="Loading core services" />
        ) : error ? (
          "Unavailable"
        ) : (
          "No core services."
        )}
      </div>
      <details
        className="resource-details"
        id="coreIncidentsDetails"
        open={expanded}
        onToggle={(event) => setExpanded(event.currentTarget.open)}
      >
        <summary>Recent failures</summary>
        <div className="core-incidents-list" id="coreIncidentsList">
          {incidents.events.map((event) => (
            <IncidentRow
              key={incidentKey(event)}
              event={event}
              visible={expanded}
            />
          ))}
        </div>
        {!incidents.events.length && incidents.loading && (
          <Loading label="Loading failure history" />
        )}
        {!incidents.events.length && !incidents.loading && (
          <p className="inspector-empty" id="coreIncidentsEmpty">
            {incidents.error
              ? "Failure history unavailable."
              : "No recorded failures."}
          </p>
        )}
      </details>
    </div>
  );
}

export function CoreServicesPanel() {
  const [open, setOpen] = useAtom(coreServicesExpandedAtom);
  // Visible content subscribes to the polling owner. The summary reads the
  // retained snapshot, so collapsing the panel stops requests without losing it.
  return (
    <details
      className="inspector-section resource-panel"
      id="coreServicesPanel"
      open={open}
      onToggle={(event) => setOpen(event.currentTarget.open)}
    >
      <summary className="resource-panel-head">
        <span className="inspector-section-title">Core services</span>
        <CoreServicesSummary />
      </summary>
      {open && <CoreServicesContent />}
    </details>
  );
}

function CoreServicesSummary() {
  const { current, sampledAt, error } = useAtomValue(servicesSnapshotAtom);
  const counts = new Map<string, number>();
  for (const service of current.services || []) {
    const severity = serviceSeverity(service);
    counts.set(severity, (counts.get(severity) || 0) + 1);
  }
  const parts = (
    [
      ["failed", "failed"],
      ["degraded", "watch"],
      ["unavailable", "unavailable"],
    ] as const
  )
    .filter(([key]) => counts.has(key))
    .map(([key, label]) => `${counts.get(key)} ${label}`);
  if (!parts.length && current.services?.length)
    parts.push(`${current.services.length} ok`);
  return (
    <span
      className="resource-summary"
      id="coreServicesSummary"
      title={
        error
          ? "Service status unavailable."
          : sampledAt != null
            ? `Last updated ${new Date(sampledAt).toLocaleString()}. Updates pause while collapsed.`
            : "Expand to load service status."
      }
    >
      {parts.join(" · ")}
    </span>
  );
}
