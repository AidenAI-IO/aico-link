import { useAtomValue } from "jotai";
import { useEffect, useState, type ReactNode } from "react";
import { HTTPError, requestJSON, send } from "../api/client";
import { Loading } from "../ui/Loading";
import {
  feedDebugAtom,
  type FeedDebugCall,
  type FeedDebugItem,
  type FeedDebugRun,
  type FeedTopicHints,
  type FeedDebugSnapshot,
} from "./model";
import "./feed-debug.css";

type Tone = "ok" | "warn" | "error" | "muted" | "active";

const outcomes: Record<string, [string, Tone]> = {
  committed: ["Committed", "ok"],
  sent: ["Sent", "ok"],
  in_app: ["Shown in app", "ok"],
  no_new_material: ["No new material", "muted"],
  nothing_sendable: ["Nothing to send", "muted"],
  cancelled: ["Cancelled", "muted"],
  discarded: ["Discarded", "muted"],
  disabled: ["Feed disabled", "muted"],
  deferred: ["Deferred", "warn"],
  no_route: ["No route", "warn"],
  kept_for_retry: ["Kept for retry", "warn"],
  material_dropped: ["Material dropped", "warn"],
  collect_failed: ["Collect failed", "error"],
  failed: ["Failed", "error"],
  refused: ["Refused by app", "error"],
  send_failed: ["Send failed", "error"],
};
const triggers: Record<string, string> = {
  scheduled: "Regular check",
  recheck: "Follow-up",
  daily: "Full review",
};
const notificationTones: Record<string, Tone> = {
  sent: "ok",
  in_app: "ok",
  pending: "active",
  skipped: "muted",
  failed: "error",
};

// Go writes the zero time for an unset non-optional time.
function parse(value?: string) {
  if (!value || value.startsWith("0001-")) return null;
  const time = Date.parse(value);
  return Number.isNaN(time) ? null : time;
}
// Today shows the time only; other days add the date.
function clock(value?: string, now = Date.now()) {
  const time = parse(value);
  if (time === null) return "";
  const date = new Date(time);
  const hm = date.toLocaleTimeString([], {
    hour: "2-digit",
    minute: "2-digit",
  });
  // Step by calendar days: across a daylight-saving change a day is not 24h.
  const day = (offset: number) => {
    const other = new Date(now);
    other.setDate(other.getDate() + offset);
    return other.toDateString() === date.toDateString();
  };
  if (day(0)) return hm;
  if (day(-1)) return `Yesterday ${hm}`;
  if (day(1)) return `Tomorrow ${hm}`;
  return `${date.toLocaleDateString([], { month: "short", day: "numeric" })} ${hm}`;
}
function span(ms: number) {
  const minutes = Math.round(Math.abs(ms) / 60000);
  if (minutes < 1) return "<1m";
  if (minutes < 60) return `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  if (hours < 48)
    return minutes % 60 ? `${hours}h ${minutes % 60}m` : `${hours}h`;
  return `${Math.round(hours / 24)}d`;
}
function relative(value: string | undefined, now: number) {
  const time = parse(value);
  if (time === null) return "";
  const ms = time - now;
  if (Math.abs(ms) < 30000) return "now";
  return ms > 0 ? `in ${span(ms)}` : `${span(ms)} ago`;
}
function elapsed(run: FeedDebugRun, now: number) {
  const start = parse(run.started_at) ?? now;
  const ms = Math.max((parse(run.finished_at) ?? now) - start, 0);
  if (ms < 1000) return `${ms} ms`;
  if (ms < 60000) return `${(ms / 1000).toFixed(1)} s`;
  return span(ms);
}
// Board messages carry RFC3339 times; show them like the rest of the page.
function readable(text: string | undefined, now: number) {
  return (text ?? "").replace(
    /\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})/g,
    (match) => clock(match, now) || match,
  );
}
function plural(count: number, one: string, many = `${one}s`) {
  return `${count} ${count === 1 ? one : many}`;
}
function millis(ms: number) {
  return ms >= 1000 ? `${(ms / 1000).toFixed(1)} s` : `${ms} ms`;
}
function bytes(size: number) {
  return size >= 1024 ? `${(size / 1024).toFixed(1)} KB` : `${size} B`;
}

function Pill({ tone, children }: { tone: Tone; children: ReactNode }) {
  return <span className={`feed-pill feed-pill--${tone}`}>{children}</span>;
}
function Tag({ children, title }: { children: ReactNode; title?: string }) {
  return (
    <span className="feed-tag" title={title}>
      {children}
    </span>
  );
}
function Outcome({ run }: { run: FeedDebugRun }) {
  if (!run.finished_at) return <Pill tone="active">Running</Pill>;
  const [label, tone] = outcomes[run.outcome ?? ""] ?? [
    (run.outcome ?? "").replaceAll("_", " "),
    "muted",
  ];
  return <Pill tone={tone}>{label}</Pill>;
}

// A fact row is left out when it has nothing to say.
type Fact = [string, ReactNode] | false | null | undefined | "" | 0;
function Facts({ rows }: { rows: Fact[] }) {
  return (
    <dl className="feed-facts">
      {rows.filter(Boolean).map((row) => {
        const [name, value] = row as [string, ReactNode];
        return (
          <div key={name}>
            <dt>{name}</dt>
            <dd>{value}</dd>
          </div>
        );
      })}
    </dl>
  );
}
function Card({
  title,
  hero,
  sub,
  children,
}: {
  title: string;
  hero: ReactNode;
  sub?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section className="feed-card" aria-label={title}>
      <h3>{title}</h3>
      <div className="feed-hero">{hero}</div>
      <div className="feed-sub">{sub || "\u00a0"}</div>
      {children}
    </section>
  );
}

// discoveryQuota describes what is left of today's discoveries: new items,
// and whether one of them can still notify.
function discoveryQuota({
  items_left,
  notifications_left,
}: FeedDebugSnapshot["schedule"]["discovery"]) {
  if (items_left === 0) return "None left";
  return `${items_left} left · ${notifications_left > 0 ? "can notify" : "feed only"}`;
}

// Hints lists the topics the model is told to favor, shorten or skip.
function Hints({ hints }: { hints?: FeedTopicHints }) {
  const topics = [
    ...(hints?.prefer ?? []).map((topic) => [topic, "prefer"]),
    ...(hints?.less ?? []).map((topic) => [topic, "less"]),
    ...(hints?.avoid ?? []).map((topic) => [topic, "avoid"]),
  ];
  if (!topics.length) return <span className="feed-muted">No hints</span>;
  return (
    <span className="feed-chips">
      {topics.map(([topic, hint]) => (
        <span key={topic} className={`feed-chip feed-chip--${hint}`}>
          {topic}
          <small>{hint}</small>
        </span>
      ))}
    </span>
  );
}

function FeedbackCard({ data }: { data: FeedDebugSnapshot }) {
  const rated = data.items.filter((item) => item.feedback);
  const used = rated.filter((item) => item.feedback_used).length;
  const prefs = data.feed_preferences;
  return (
    <Card
      title="Feedback"
      hero={plural(rated.length, "reaction")}
      sub={
        rated.length
          ? `${used} of ${rated.length} on live items eligible for evaluation`
          : "No reactions on live items"
      }
    >
      <Facts
        rows={[
          ["Ordinary", <Hints hints={prefs?.ordinary} />],
          ["Discovery", <Hints hints={prefs?.discovery} />],
          prefs?.discovery?.overall === "less" && [
            "Amount",
            <span className="feed-warn">Fewer discoveries</span>,
          ],
        ]}
      />
    </Card>
  );
}

function ScheduleCard({ data, now }: { data: FeedDebugSnapshot; now: number }) {
  const { schedule, state, runtime } = data;
  return (
    <Card
      title="Next evaluation"
      hero={
        data.enabled ? relative(schedule.next_eval_at, now) || "—" : "Disabled"
      }
      sub={
        data.enabled &&
        `${clock(schedule.next_eval_at, now)} · ${triggers[schedule.next_trigger] ?? schedule.next_trigger}`
      }
    >
      <Facts
        rows={[
          state.last_tick_at && [
            "Last check",
            `${clock(state.last_tick_at, now)} · ${relative(state.last_tick_at, now)}`,
          ],
          ["Last full review", clock(state.last_full_eval_at, now) || "Never"],
          state.recheck_at && ["Follow-up", clock(state.recheck_at, now)],
          ["Discovery today", discoveryQuota(schedule.discovery)],
          Boolean(state.failures) && [
            "Failures",
            <span className="feed-warn">
              {state.failures} on the same material
            </span>,
          ],
          runtime.wake_at && ["Board wake-up", clock(runtime.wake_at, now)],
          data.state_unsaved && [
            "Run state",
            <span className="feed-warn">Not saved; kept in memory</span>,
          ],
        ]}
      />
    </Card>
  );
}

function NotificationCard({
  data,
  now,
}: {
  data: FeedDebugSnapshot;
  now: number;
}) {
  const { notifications, state } = data;
  const lastSent = state.delivery?.recent?.at(-1);
  return (
    <Card
      title="Notifications"
      hero={`${notifications.pending} pending`}
      sub={
        notifications.next_notify_at &&
        `First due ${clock(notifications.next_notify_at, now)}`
      }
    >
      <Facts
        rows={[
          ["Frequency", data.notification_frequency],
          [
            "Next allowed",
            notifications.slot_open
              ? "Now"
              : clock(notifications.next_slot_at, now),
          ],
          [
            "Last sent",
            lastSent
              ? `${clock(lastSent, now)} · ${relative(lastSent, now)}`
              : "None kept",
          ],
        ]}
      />
    </Card>
  );
}

function PhoneCard({ data }: { data: FeedDebugSnapshot }) {
  const { phone, runtime } = data;
  const connected = phone?.connected_apps ?? [];
  return (
    <Card
      title="Phone"
      hero={
        <span className="feed-presence">
          <span
            className={`feed-dot ${phone?.connected ? "feed-dot--on" : ""}`}
            aria-hidden="true"
          />
          {phone
            ? phone.connected
              ? "Connected"
              : "Disconnected"
            : "No bridge"}
        </span>
      }
      sub={phone?.app_state && `App ${phone.app_state}`}
    >
      <Facts
        rows={[
          phone &&
            !phone.reported && [
              "Report",
              <span className="feed-warn">Waiting for the app</span>,
            ],
          runtime.route_blocked && [
            "Route",
            <span className="feed-warn">Blocked; items wait</span>,
          ],
          [
            "Data",
            <span className="feed-chips">
              {Object.entries(data.sources).map(([name, on]) => {
                const shared = on && connected.includes(name);
                return (
                  <span
                    key={name}
                    className={`feed-chip ${shared ? "feed-chip--on" : ""}`}
                    title={
                      shared
                        ? "Read by evaluations"
                        : on
                          ? "Not connected in the app"
                          : "Turned off for the feed"
                    }
                  >
                    {name}
                    {!shared && <small>{on ? "not connected" : "off"}</small>}
                  </span>
                );
              })}
            </span>,
          ],
          ["Timezone", data.timezone],
        ]}
      />
    </Card>
  );
}

function CallView({ call }: { call: FeedDebugCall }) {
  const rejected = !call.error && call.output?.startsWith("Rejected");
  return (
    <details className="feed-call">
      <summary>
        <span className="feed-time">
          {new Date(call.started_at).toLocaleTimeString([], {
            hour: "2-digit",
            minute: "2-digit",
            second: "2-digit",
          })}
        </span>
        <code className="feed-call-tool">{call.tool}</code>
        <Tag>{call.caller}</Tag>
        <span className="feed-call-result">
          {call.error ? (
            <span className="feed-error">{call.error}</span>
          ) : rejected ? (
            <span className="feed-error">{call.output}</span>
          ) : (
            <span className="feed-muted">
              {call.output && call.output_bytes <= 120
                ? call.output
                : bytes(call.output_bytes)}
            </span>
          )}
        </span>
        <span className="feed-muted feed-num">{millis(call.duration_ms)}</span>
      </summary>
      <div className="feed-call-body">
        <h5>Arguments · {bytes(call.input_bytes)}</h5>
        <pre>{call.input || "(none)"}</pre>
        <h5>
          Result · {bytes(call.output_bytes)}
          {call.output_clipped && " (preview)"}
        </h5>
        <pre>{call.output || "(empty)"}</pre>
        {Boolean(call.urls?.length) && (
          <>
            <h5>Pages it showed</h5>
            <ul>
              {call.urls!.map((url) => (
                <li key={url}>
                  <code>{url}</code>
                </li>
              ))}
            </ul>
          </>
        )}
      </div>
    </details>
  );
}

// A run in progress is read again until it finishes.
function RunDetail({ id, live }: { id: string; live: boolean }) {
  const [run, setRun] = useState<FeedDebugRun | null>(null);
  const [error, setError] = useState("");
  useEffect(() => {
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    async function load() {
      // Each attempt has its own timeout, so a stalled read cannot stop the
      // retries; unmounting still cancels it.
      const attempt = new AbortController();
      const cancel = () => attempt.abort();
      controller.signal.addEventListener("abort", cancel);
      const deadline = setTimeout(
        () =>
          attempt.abort(
            new DOMException("the request timed out", "TimeoutError"),
          ),
        10000,
      );
      try {
        const next = await requestJSON<FeedDebugRun>(
          `/api/debug/feed/runs/${encodeURIComponent(id)}`,
          { signal: attempt.signal },
        );
        setRun(next);
        setError("");
        if (!next.finished_at) timer = setTimeout(load, 2000);
      } catch (cause) {
        if (controller.signal.aborted) return;
        setError(cause instanceof Error ? cause.message : "Unavailable");
        // A running evaluation keeps changing, so a failed read is retried
        // until it ends; a run no longer kept (404) is gone for good.
        const gone = cause instanceof HTTPError && cause.status === 404;
        if (live && !gone) timer = setTimeout(load, 2000);
      } finally {
        clearTimeout(deadline);
        controller.signal.removeEventListener("abort", cancel);
      }
    }
    void load();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [id, live]);
  if (!run)
    return error ? (
      <p className="feed-muted">Could not load the run ({error}).</p>
    ) : (
      <Loading label="Loading run" variant="line" />
    );
  return (
    <div className="feed-run-detail">
      {error && (
        <p className="feed-muted">Could not refresh the run ({error}).</p>
      )}
      {run.detail && <p className="feed-error">{run.detail}</p>}
      {Boolean(run.item_ids?.length) && (
        <p className="feed-muted feed-ids">
          Items{" "}
          {run.item_ids!.map((item) => (
            <code key={item}>{item}</code>
          ))}
        </p>
      )}
      {run.calls?.length ? (
        <div className="feed-calls">
          {run.calls.map((call, index) => (
            <CallView call={call} key={index} />
          ))}
        </div>
      ) : (
        <p className="feed-muted">No tool calls.</p>
      )}
      {run.material !== undefined && (
        <details className="feed-raw">
          <summary>Material sent to the model</summary>
          <pre>{JSON.stringify(run.material, null, 2)}</pre>
        </details>
      )}
    </div>
  );
}

function summary(run: FeedDebugRun, now: number) {
  if (run.type === "delivery") {
    const count = run.item_ids?.length ?? 0;
    return [
      `${count} item${count === 1 ? "" : "s"}`,
      run.repeats ? `repeated ${run.repeats + 1}×` : "",
      readable(run.detail, now),
    ];
  }
  const done = run.outcome === "committed" || run.outcome === "kept_for_retry";
  return [
    run.new_reasons?.length
      ? `new ${run.new_reasons.join(", ")}`
      : "no new material",
    done &&
      (run.published || run.removed
        ? [
            run.published && `published ${run.published}`,
            run.removed && `removed ${run.removed}`,
            run.failed && `${run.failed} failed`,
          ]
            .filter(Boolean)
            .join(", ")
        : "nothing published"),
    run.capped && "hit the item cap",
    run.outcome !== "committed" && readable(run.detail, now),
  ];
}

function Activity({ data, now }: { data: FeedDebugSnapshot; now: number }) {
  const [open, setOpen] = useState("");
  const runs = [...data.evaluations, ...data.deliveries].sort(
    (a, b) => (parse(b.started_at) ?? 0) - (parse(a.started_at) ?? 0),
  );
  return (
    <section className="feed-section" aria-label="Activity">
      <div className="feed-section-head">
        <h3>Activity</h3>
        <span className="feed-muted">
          {plural(data.evaluations.length, "evaluation")} and{" "}
          {plural(data.deliveries.length, "delivery", "deliveries")} since the
          agent started
        </span>
      </div>
      {runs.length ? (
        <ul className="feed-list">
          {runs.map((run) => {
            const expanded = open === run.id;
            return (
              <li key={run.id}>
                <button
                  type="button"
                  className="feed-row"
                  aria-expanded={expanded}
                  onClick={() => setOpen(expanded ? "" : run.id)}
                >
                  <span className="feed-row-time">
                    <span>{clock(run.started_at, now)}</span>
                    <small>{relative(run.started_at, now)}</small>
                  </span>
                  <span className="feed-row-main">
                    <span className="feed-row-title">
                      {run.type === "delivery"
                        ? "Delivery"
                        : (triggers[run.trigger ?? ""] ?? run.trigger)}
                      {run.manual && <Tag>manual</Tag>}
                      {run.discovery_open && <Tag>discovery</Tag>}
                      <Outcome run={run} />
                    </span>
                    <span className="feed-row-summary">
                      {summary(run, now).filter(Boolean).join(" · ")}
                    </span>
                  </span>
                  <span className="feed-row-stats">
                    <span>
                      {run.call_count} call{run.call_count === 1 ? "" : "s"}
                    </span>
                    <small>{elapsed(run, now)}</small>
                  </span>
                  <span className="feed-chevron" aria-hidden="true" />
                </button>
                {expanded && <RunDetail id={run.id} live={!run.finished_at} />}
              </li>
            );
          })}
        </ul>
      ) : (
        <p className="feed-empty">
          No evaluation or delivery since the agent started.
        </p>
      )}
    </section>
  );
}

function ItemRow({ item, now }: { item: FeedDebugItem; now: number }) {
  const status = item.notification?.status ?? "";
  return (
    <li>
      <details className="feed-item">
        <summary className="feed-row">
          <span className="feed-row-main">
            <span className="feed-row-title">
              {item.title}
              {item.kind === "discovery" && <Tag>discovery</Tag>}
              {item.priority === "high" && <Tag>high</Tag>}
              {item.feedback && (
                <Tag
                  title={
                    item.feedback_used
                      ? "Can be sent to the model with this item"
                      : "Outside the 30-day feedback window or requires phone data that is not shared"
                  }
                >
                  {item.feedback === "like" ? "liked" : "disliked"}
                  {!item.feedback_used && " · unused"}
                </Tag>
              )}
            </span>
            <span className="feed-row-summary">
              {[
                item.notify_at && `notify ${clock(item.notify_at, now)}`,
                item.expires_at && `expires ${clock(item.expires_at, now)}`,
                triggers[item.trigger ?? ""],
                item.feedback_topic &&
                  item.feedback_topic !== "unclassified" &&
                  item.feedback_topic,
              ]
                .filter(Boolean)
                .join(" · ")}
              {item.dedupe_key && <code>{item.dedupe_key}</code>}
            </span>
            {item.notification?.reason && (
              <span className="feed-row-summary">
                {item.notification.reason}
              </span>
            )}
          </span>
          <Pill tone={notificationTones[status] ?? "muted"}>
            {status.replaceAll("_", " ") || "—"}
          </Pill>
          <span className="feed-chevron" aria-hidden="true" />
        </summary>
        <pre>{JSON.stringify(item, null, 2)}</pre>
      </details>
    </li>
  );
}

function Items({ data, now }: { data: FeedDebugSnapshot; now: number }) {
  return (
    <section className="feed-section" aria-label="Items">
      <div className="feed-section-head">
        <h3>Items</h3>
        <span className="feed-muted">{data.items.length} live</span>
      </div>
      {data.items.length ? (
        <ul className="feed-list">
          {data.items.map((item) => (
            <ItemRow item={item} now={now} key={item.id} />
          ))}
        </ul>
      ) : (
        <p className="feed-empty">No live items.</p>
      )}
      {Boolean(data.dismissed.length) && (
        <details className="feed-raw">
          <summary>Dismissed by the user · {data.dismissed.length}</summary>
          <ul className="feed-dismissed">
            {data.dismissed.map((item, index) => (
              <li key={item.dedupe_key || index}>
                {item.title} <code>{item.dedupe_key}</code>
                <span className="feed-muted">
                  {" "}
                  · {clock(item.dismissed_at, now)}
                </span>
              </li>
            ))}
          </ul>
        </details>
      )}
    </section>
  );
}

function status(data: FeedDebugSnapshot, now: number): [Tone, string] {
  if (!data.enabled) return ["muted", "Disabled"];
  const running = data.evaluations.find((run) => !run.finished_at);
  if (data.runtime.evaluating)
    return [
      "active",
      running ? `Evaluating · ${elapsed(running, now)}` : "Evaluating",
    ];
  if (data.runtime.manual_pending) return ["active", "Run requested"];
  return ["ok", "Idle"];
}

export function FeedDebugPanel() {
  const { data, error, loading, refresh } = useAtomValue(feedDebugAtom);
  const [requesting, setRequesting] = useState(false);
  const [notice, setNotice] = useState("");
  const busy = Boolean(
    data && (data.runtime.evaluating || data.runtime.manual_pending),
  );
  const now = parse(data?.now) ?? Date.now();

  async function run(full: boolean) {
    setRequesting(true);
    setNotice("");
    try {
      await send("/api/debug/feed/run", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ full }),
      });
      setNotice(full ? "Full review requested." : "Evaluation requested.");
    } catch (cause) {
      setNotice(
        `Could not start the evaluation${cause instanceof Error && cause.message ? `: ${cause.message}` : "."}`,
      );
    } finally {
      setRequesting(false);
      refresh();
    }
  }

  const [tone, label] = data ? status(data, now) : ["muted" as Tone, ""];
  return (
    <div className="feed-debug">
      <header className="feed-head">
        <div>
          <h2>
            Proactive Feed
            {data && <Pill tone={tone}>{label}</Pill>}
          </h2>
          <p className="feed-muted">
            Runs are real evaluations: they save items, move the next checks and
            may notify.
          </p>
        </div>
        <div className="feed-actions">
          <button
            className="debug-button"
            type="button"
            disabled={loading && !data}
            onClick={refresh}
          >
            Refresh
          </button>
          <button
            className="debug-button"
            type="button"
            disabled={!data?.enabled || busy || requesting}
            onClick={() => void run(true)}
          >
            Run full review
          </button>
          <button
            className="debug-button primary"
            type="button"
            disabled={!data?.enabled || busy || requesting}
            onClick={() => void run(false)}
          >
            Run now
          </button>
        </div>
      </header>
      <div
        role={!data && loading ? undefined : "status"}
        className="feed-notice"
      >
        {!data && loading ? (
          <Loading label="Loading proactive feed" />
        ) : (
          [
            error &&
              `Could not load the proactive feed (${error}).${data ? " Showing the last snapshot." : ""}`,
            notice,
          ]
            .filter(Boolean)
            .join(" ")
        )}
      </div>
      {data && (
        <>
          <div className="feed-cards">
            <ScheduleCard data={data} now={now} />
            <NotificationCard data={data} now={now} />
            <PhoneCard data={data} />
            <FeedbackCard data={data} />
          </div>
          <Activity data={data} now={now} />
          <Items data={data} now={now} />
          <details className="feed-raw">
            <summary>Raw run state</summary>
            <pre>{JSON.stringify(data.state, null, 2)}</pre>
          </details>
        </>
      )}
    </div>
  );
}
