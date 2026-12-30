import { Loading } from "../ui/Loading";
import { useAtom, useAtomValue, useSetAtom } from "jotai";
import { useLayoutEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { requestJSON } from "../api/client";
import { queryAtom } from "../api/query";
import type { QueryState } from "../api/query";
import { TaskTimeline } from "./TaskTimeline";
import { tasksAtom, taskStatus, taskTime, taskTitle } from "./model";
import {
  cacheRate,
  cost,
  duration,
  historyAtom,
  historyDate,
  historyOpenAtom,
  historyTimeline,
  tokens,
  type HistoryTask,
} from "./history";

const columns = [
  "Task",
  "Status",
  "Time",
  "Duration",
  "Backend tokens",
  "Cached input",
  "Uncached input",
  "Output",
  "Cache hit rate",
  "Cost",
];
function HistoryDetail({
  data,
  loading,
  error,
}: QueryState<HistoryTask | null>) {
  if (error)
    return <p className="inspector-empty">Task details are unavailable.</p>;
  if (!data && loading) return <Loading label="Loading task history details" />;
  if (!data) return null;
  const source = (
    {
      provider: "Provider reported",
      telemetry: "Telemetry estimate",
      catalog: "Catalog estimate",
      mixed: "Mixed sources",
    } as Record<string, string>
  )[data.cost?.source || ""];
  const metrics = [
    [
      "Duration",
      duration(data.duration_ms),
      `Execution ${duration(data.execution_ms)}`,
    ],
    ["Backend tokens", tokens(data.tokens?.total)],
    [
      "Cost",
      cost(data.cost),
      [source, data.cost?.partial ? "Partial amount" : ""]
        .filter(Boolean)
        .join(" · "),
    ],
  ];
  return (
    <>
      {(data.error || data.result) && (
        <p className="task-history-outcome" data-status={data.status}>
          {data.error || data.result}
        </p>
      )}
      <dl className="task-history-metrics">
        {metrics.map(([label, value, caption]) => (
          <div key={label}>
            <dt>{label}</dt>
            <dd>{value}</dd>
            {caption && <small>{caption}</small>}
          </div>
        ))}
      </dl>
      {Boolean(data.pricing?.length) && (
        <div className="task-history-usage">
          {data.pricing!.map((price, at) => (
            <span key={at}>{price}</span>
          ))}
        </div>
      )}
      {data.tokens && (
        <div className="task-history-usage">
          {[
            ["Cached input", data.tokens.cached_input],
            ["Uncached input", data.tokens.input - data.tokens.cached_input],
            ["Output", data.tokens.output],
          ].map(([label, value]) => (
            <span key={label}>
              {label} <strong>{tokens(Number(value))}</strong>
            </span>
          ))}
        </div>
      )}
      <TaskTimeline
        heading="Execution timeline"
        timeline={historyTimeline(data)}
      />
    </>
  );
}
function HistoryDialog() {
  const setOpen = useSetAtom(historyOpenAtom);
  const page = useAtomValue(historyAtom);
  const { refresh } = useAtomValue(tasksAtom);
  const [pending, setPending] = useState(false);
  const [failed, setFailed] = useState("");
  async function resume(id: string) {
    if (pending) return;
    setPending(true);
    setFailed("");
    try {
      await requestJSON(
        `/api/agent-tasks/history/${encodeURIComponent(id)}/resume`,
        { method: "POST" },
      );
      refresh();
      setOpen(false);
    } catch {
      setFailed(id);
    } finally {
      setPending(false);
    }
  }
  const [selected, setSelected] = useState<HistoryTask | null>(null);
  const selectedId = selected?.id;
  const detailQuery = useMemo(
    () =>
      queryAtom((signal) =>
        selectedId
          ? requestJSON<HistoryTask>(
              `/api/agent-tasks/history/${encodeURIComponent(selectedId)}`,
              { signal },
            )
          : Promise.resolve(null),
      ),
    [selectedId],
  );
  const detail = useAtomValue(detailQuery);
  const root = useRef<HTMLDialogElement>(null);
  const opener = useRef<HTMLElement | null>(null);
  const back = useRef<HTMLButtonElement>(null);
  useLayoutEffect(() => {
    root.current?.showModal();
    const dialog = root.current;
    return () => {
      dialog?.close();
      document
        .getElementById("taskHistoryOpen")
        ?.focus({ preventScroll: true });
    };
  }, []);
  return createPortal(
    <dialog
      ref={root}
      className="state-modal-card task-modal-card task-history-dialog"
      id="taskHistoryDialog"
      aria-labelledby="taskHistoryTitle"
      onClose={() => {
        if (!root.current?.open) setOpen(false);
      }}
      onCancel={(event) => {
        event.preventDefault();
        setOpen(false);
      }}
      onKeyDown={(event) => {
        if (event.key === "Escape") event.stopPropagation();
      }}
    >
      <div className="state-detail-header">
        <div className="task-history-heading">
          <button
            type="button"
            ref={back}
            className={`state-detail-close${selected ? "" : " hidden"}`}
            id="taskHistoryBack"
            aria-label="Back to task history"
            onClick={() => {
              setSelected(null);
              requestAnimationFrame(() =>
                opener.current?.focus({ preventScroll: true }),
              );
            }}
          >
            ‹
          </button>
          <div>
            <div
              className={`message-role${selected ? "" : " hidden"}`}
              id="taskHistoryMetadata"
            >
              {selected
                ? detail.data
                  ? [
                      taskStatus(detail.data),
                      taskTime(detail.data.started_at),
                      ...(detail.data.providers || []),
                      ...(detail.data.models || []),
                    ]
                      .filter(Boolean)
                      .join(" · ")
                  : taskStatus(selected)
                : ""}
            </div>
            <strong id="taskHistoryTitle" tabIndex={-1}>
              {selected ? taskTitle(selected) : "Task history"}
            </strong>
          </div>
        </div>
        <button
          type="button"
          className="state-detail-close"
          aria-label="Close task history"
          onClick={() => setOpen(false)}
        >
          ×
        </button>
      </div>
      <div
        className={`state-detail-body${selected ? " hidden" : ""}`}
        id="taskHistoryListView"
      >
        <div
          id="taskHistoryTable"
          className={page.items.length ? "" : "hidden"}
          role="region"
          aria-label="Task list"
        >
          <table className="task-history-table" role="table">
            <thead>
              <tr>
                {columns.map((column) => (
                  <th
                    scope="col"
                    key={column}
                    title={
                      column === "Backend tokens"
                        ? "Total tokens across the backend agent’s model calls for this task, including cached input."
                        : undefined
                    }
                  >
                    {column}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody role="rowgroup" id="taskHistoryRows">
              {page.items.map((task) => {
                const usage = task.tokens;
                const values = [
                  historyDate(task.started_at),
                  duration(task.duration_ms),
                  tokens(usage?.total),
                  tokens(usage?.cached_input),
                  tokens(usage ? usage.input - usage.cached_input : undefined),
                  tokens(usage?.output),
                  cacheRate(usage?.input, usage?.cached_input),
                  cost(task.cost),
                ];
                return (
                  <tr
                    key={task.id}
                    className="task-history-row"
                    role="row"
                    data-status={task.status}
                    onClick={(event) => {
                      opener.current =
                        event.currentTarget.querySelector("button");
                      setSelected(task);
                      requestAnimationFrame(() => back.current?.focus());
                    }}
                  >
                    <td role="cell">
                      <button type="button" className="inspector-row-main">
                        {taskTitle(task)}
                      </button>
                    </td>
                    <td role="cell">
                      <span className="task-status">{taskStatus(task)}</span>
                    </td>
                    {values.map((value, at) => (
                      <td role="cell" key={columns[at + 2]}>
                        <span
                          className="task-history-cell-label"
                          aria-hidden="true"
                        >
                          {columns[at + 2]}
                        </span>
                        {value}
                      </td>
                    ))}
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
        {page.loading && <Loading label="Loading task history" />}
        {!page.loading && (page.error || !page.items.length) && (
          <p className="inspector-empty" id="taskHistoryNotice" role="status">
            {page.error ? "Task history is unavailable." : "No task history."}
          </p>
        )}
        {(page.cursor || page.error) && (
          <button
            type="button"
            className="terminal-open-link task-history-more"
            id="taskHistoryMore"
            disabled={page.loading}
            onClick={page.more}
          >
            {page.error ? "Retry" : "Load more"}
          </button>
        )}
      </div>
      <div
        className={`state-detail-body task-modal-body${selected ? "" : " hidden"}`}
        id="taskHistoryDetail"
      >
        {detail.data?.can_resume && (
          <button
            type="button"
            disabled={pending}
            onClick={() => resume(detail.data!.id)}
          >
            Continue
          </button>
        )}
        {failed && failed === selectedId && (
          <p role="alert">
            Could not continue this task. Refresh task history and try again.
          </p>
        )}
        {selected && <HistoryDetail {...detail} />}
      </div>
    </dialog>,
    document.body,
  );
}
export function TaskHistoryPanel() {
  const hasHistory = useAtomValue(tasksAtom).data?.has_history;
  const [open, setOpen] = useAtom(historyOpenAtom);
  return (
    <section className="inspector-section" aria-labelledby="taskHistoryHeading">
      <h2 id="taskHistoryHeading">
        <button
          type="button"
          className="inspector-section-title task-history-trigger"
          id="taskHistoryOpen"
          aria-haspopup="dialog"
          onClick={() => setOpen(true)}
        >
          <span>Task history</span>
          <span className="task-history-chevron" aria-hidden="true">
            ›
          </span>
        </button>
      </h2>
      {hasHistory === false && (
        <p className="inspector-empty" id="taskHistoryEmpty">
          No task history.
        </p>
      )}
      {open && <HistoryDialog />}
    </section>
  );
}
