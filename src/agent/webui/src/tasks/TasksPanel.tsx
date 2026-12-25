import { useAtom, useAtomValue, useSetAtom } from "jotai";
import { useMemo, useRef, useState } from "react";
import { queryAtom } from "../api/query";
import { historyDate, historyTimeline, type HistoryTask } from "./history";
import { HTTPError, requestJSON } from "../api/client";
import { Modal } from "../ui/Modal";
import { Loading } from "../ui/Loading";
import { TaskTimeline } from "./TaskTimeline";
import {
  cancelTaskAtom,
  reorderTasksAtom,
  selectedTaskAtom,
  taskDragAtom,
  taskOrderBusyAtom,
  tasksAtom,
  taskStatus,
  taskTitle,
  type TaskDetail,
} from "./model";

export function TasksPanel() {
  const query = useAtomValue(tasksAtom);
  const [drag, setDrag] = useAtom(taskDragAtom);
  const busy = useAtomValue(taskOrderBusyAtom);
  const reorder = useSetAtom(reorderTasksAtom);
  const cancel = useSetAtom(cancelTaskAtom);
  const select = useSetAtom(selectedTaskAtom);
  const dropped = useRef(false);
  const tasks = drag?.tasks || query.data?.tasks || [];
  const queued = tasks
    .filter((task) => task.status === "queued")
    .map((task) => task.id);
  const running = tasks.filter((task) =>
    ["running", "cancelling"].includes(task.status),
  ).length;
  const summary = [
    running ? `${running} working` : "",
    tasks.length > running ? `${tasks.length - running} queued` : "",
  ]
    .filter(Boolean)
    .join(" · ");
  return (
    <section className="inspector-section" aria-labelledby="tasksTitle">
      <h2 className="inspector-section-title" id="tasksTitle">
        Background tasks{" "}
        <span className="inspector-summary" id="inspectorSummary">
          {summary}
        </span>
      </h2>
      <ol
        className="inspector-list task-list"
        id="taskList"
        aria-describedby="taskHint"
      >
        {tasks.map((task) => {
          const draggable =
            task.status === "queued" && queued.length > 1 && !busy;
          return (
            <li
              className={`inspector-row task-row${draggable ? " draggable" : ""}${drag?.id === task.id ? " dragging" : ""}`}
              key={task.id}
              data-key={task.id}
              data-task-id={task.id}
              data-status={task.status}
              draggable={draggable}
              aria-roledescription={draggable ? "Reorderable task" : undefined}
              onDragStart={(event) => {
                dropped.current = false;
                setDrag({ id: task.id, tasks });
                event.dataTransfer.effectAllowed = "move";
                event.dataTransfer.setData("text/plain", task.id);
              }}
              onDragOver={(event) => {
                if (!drag || !draggable) return;
                event.preventDefault();
                if (drag.id === task.id) return;
                const box = event.currentTarget.getBoundingClientRect();
                const after = event.clientY > box.top + box.height / 2;
                const moved = tasks.find((item) => item.id === drag.id);
                if (!moved) return;
                const next = tasks.filter((item) => item.id !== drag.id);
                next.splice(
                  next.findIndex((item) => item.id === task.id) + Number(after),
                  0,
                  moved,
                );
                setDrag({ ...drag, tasks: next });
              }}
              onDrop={(event) => {
                event.preventDefault();
                dropped.current = Boolean(drag && draggable);
              }}
              onDragEnd={() => {
                if (!drag) return;
                if (!dropped.current) {
                  setDrag(null);
                  return;
                }
                const order = drag.tasks
                  .filter((item) => item.status === "queued")
                  .map((item) => item.id);
                const original = (query.data?.tasks || [])
                  .filter((item) => item.status === "queued")
                  .map((item) => item.id);
                if (order.join("\n") !== original.join("\n"))
                  void reorder(order);
                else setDrag(null);
              }}
            >
              <button
                type="button"
                className="inspector-row-main"
                title="Show task details"
                onClick={() => select(task.id)}
                onKeyDown={(event) => {
                  if (
                    !draggable ||
                    !event.altKey ||
                    !["ArrowUp", "ArrowDown"].includes(event.key)
                  )
                    return;
                  event.preventDefault();
                  const at = queued.indexOf(task.id);
                  const next = at + (event.key === "ArrowUp" ? -1 : 1);
                  if (next < 0 || next >= queued.length) return;
                  const order = [...queued];
                  [order[at], order[next]] = [order[next], order[at]];
                  void reorder(order);
                }}
              >
                <span className="inspector-row-name">{taskTitle(task)}</span>
                <span className="task-status">{taskStatus(task)}</span>
              </button>
              <button
                type="button"
                className="inspector-row-remove"
                title="Cancel task"
                aria-label={`Cancel ${taskTitle(task)}`}
                disabled={task.status === "cancelling"}
                onClick={() => void cancel(task)}
              >
                ×
              </button>
            </li>
          );
        })}
      </ol>
      {query.loading && !tasks.length && (
        <Loading label="Loading background tasks" />
      )}
      {!query.loading && !tasks.length && (
        <p className="inspector-empty" id="taskEmpty">
          {query.error
            ? "Background tasks are unavailable."
            : query.data?.enabled
              ? "No background tasks."
              : "Background tasks run in Realtime mode."}
        </p>
      )}
      <p className="inspector-hint" id="taskHint" hidden={queued.length < 2}>
        Drag queued tasks to change their order.
      </p>
    </section>
  );
}

function TaskModalContent({ id }: { id: string }) {
  const query = useMemo(() => {
    const key = encodeURIComponent(id);
    // Completed tasks may only be in history after a daemon restart.
    let archived: TaskDetail | undefined;
    return queryAtom(async (signal) => {
      if (archived) return archived;
      try {
        return await requestJSON<TaskDetail>(`/api/agent-tasks/${key}`, {
          signal,
        });
      } catch (error) {
        if (!(error instanceof HTTPError && error.status === 404)) throw error;
        const task = await requestJSON<HistoryTask>(
          `/api/agent-tasks/history/${key}`,
          { signal },
        );
        archived = { task, timeline: historyTimeline(task), archived: true };
        return archived;
      }
    }, 2000);
  }, [id]);
  const { data, error, loading, refresh } = useAtomValue(query);
  const cancel = useSetAtom(cancelTaskAtom);
  const [stopping, setStopping] = useState(false);
  const select = useSetAtom(selectedTaskAtom);
  const task = data?.task;
  return (
    <Modal
      id="taskModal"
      titleId="taskModalTitle"
      className="task-modal-card"
      close={() => select("")}
    >
      <div className="state-detail-header task-detail-header">
        <button
          type="button"
          className="state-detail-close"
          id="taskModalClose"
          aria-label="Close task details"
          onClick={() => select("")}
        >
          <svg
            aria-hidden="true"
            width="22"
            height="22"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="2"
            strokeLinecap="round"
            strokeLinejoin="round"
          >
            <path d="M15.5 5 8.5 12l7 7" />
          </svg>
        </button>
        <strong id="taskModalTitle">{task ? taskTitle(task) : "Task"}</strong>
        {!error && !data?.archived && task?.status === "running" && (
          <button
            type="button"
            className="state-detail-close task-stop"
            title="Stop task"
            aria-label="Stop task"
            disabled={stopping}
            onClick={async () => {
              setStopping(true);
              try {
                await cancel(task);
                refresh();
              } finally {
                setStopping(false);
              }
            }}
          />
        )}
      </div>
      <div className="state-detail-body task-modal-body" id="taskModalBody">
        {error ? (
          <p className="inspector-empty">This task is no longer available.</p>
        ) : !task && loading ? (
          <Loading label="Loading task details" />
        ) : (
          task && (
            <>
              <section className="task-overview">
                <span
                  className="task-badge"
                  data-status={task.status}
                  id="taskModalStatus"
                >
                  {taskStatus(task)}
                </span>
                <p className="state-detail-copy">
                  {task.prompt || taskTitle(task)}
                </p>
                {task.started_at && (
                  <time dateTime={task.started_at}>
                    {historyDate(task.started_at)}
                  </time>
                )}
              </section>
              {task.progress && (
                <section className="task-modal-section">
                  <div className="message-role">Progress</div>
                  <p className="state-detail-copy">{task.progress}</p>
                </section>
              )}
              {(task.error || task.result) && (
                <section className="task-modal-section">
                  <div className="message-role">
                    {task.error ? "Error" : "Result"}
                  </div>
                  <p className="state-detail-copy">
                    {task.error || task.result}
                  </p>
                </section>
              )}
              <TaskTimeline timeline={data?.timeline} heading="Recent steps" />
            </>
          )
        )}
      </div>
    </Modal>
  );
}
export function TaskModal() {
  const id = useAtomValue(selectedTaskAtom);
  return id ? <TaskModalContent key={id} id={id} /> : null;
}
