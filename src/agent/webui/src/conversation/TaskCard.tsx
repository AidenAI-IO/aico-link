import { useSetAtom } from "jotai";
import { historyDate } from "../tasks/history";
import { selectedTaskAtom, taskStatus, taskTitle } from "../tasks/model";
import { messageIdentity } from "./projection";
import type { ConversationMessage } from "./types";

export function TaskCard({ message: m }: { message: ConversationMessage }) {
  const select = useSetAtom(selectedTaskAtom);
  const zh = m.locale === "zh-CN";
  const t = (cn: string, en: string) => (zh ? cn : en);
  const fallback = m.content ? (
    <p className="message-copy">{m.content}</p>
  ) : null;
  if (
    m.schema_version !== 1 ||
    m.kind !== "task" ||
    !m.data ||
    typeof m.data !== "object" ||
    !("handoff" in m.data || "summary" in m.data)
  )
    return fallback;
  const data = m.data;
  const id = m.task_id;
  const status = m.status;
  if (!id || !status) return fallback;
  const label =
    "handoff" in data && data.handoff
      ? t("已交由用户处理", "Handed over")
      : zh
        ? ((
            {
              queued: "排队中",
              running: "执行中",
              cancelling: "取消中",
              cancelled: "已取消",
              completed: "已完成",
              failed: "失败",
              interrupted: "已中断",
            } as Record<string, string>
          )[status] ?? taskStatus({ status }))
        : taskStatus({ status });
  return (
    <article
      className="message result-card"
      data-message-id={messageIdentity(m)}
    >
      <div className="message-shell">
        <button
          type="button"
          className="message-body task-preview"
          aria-haspopup="dialog"
          onClick={() => select(id)}
        >
          <strong>{taskTitle({ id, prompt: m.title })}</strong>
          <small>
            <time dateTime={m.timestamp}>
              <svg
                aria-hidden="true"
                width="16"
                height="16"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                strokeWidth="2"
                strokeLinecap="round"
              >
                <rect x="3" y="5" width="18" height="16" rx="2" />
                <path d="M7 3v4m10-4v4M3 10h18M7 14h2m3 0h2m-7 3h2" />
              </svg>
              {historyDate(m.timestamp)}
            </time>
            <span className="task-badge" role="status" data-status={status}>
              {label}
            </span>
          </small>
        </button>
      </div>
    </article>
  );
}
