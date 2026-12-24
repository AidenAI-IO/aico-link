import { useSetAtom } from "jotai";
import { historyDate } from "../tasks/history";
import { selectedTaskAtom, taskStatus, taskTitle } from "../tasks/model";
import { messageIdentity } from "./projection";
import type { ConversationMessage } from "./types";

function object(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
}
function rows(value: unknown) {
  return Array.isArray(value) ? value.map(object) : [];
}
function text(value: unknown) {
  return typeof value === "string" ? value : "";
}

export function ResultCard({ message: m }: { message: ConversationMessage }) {
  const select = useSetAtom(selectedTaskAtom);
  const zh = m.locale === "zh-CN";
  const t = (cn: string, en: string) => (zh ? cn : en);
  const date = (value: unknown) => {
    const d = new Date(text(value));
    return Number.isNaN(d.getTime())
      ? ""
      : d.toLocaleString(zh ? "zh-CN" : "en-US");
  };
  const data = object(m.data);
  const fallback = m.content ? (
    <p className="message-copy">{m.content}</p>
  ) : null;
  if (m.schema_version !== 1 || !m.kind || !Object.keys(data).length)
    return fallback;
  let body;
  switch (m.kind) {
    case "calendar_events": {
      const events = rows(data.events);
      body = events.length
        ? events.map((r, i) => (
            <section key={i}>
              <strong>{text(r.title)}</strong>
              <div>
                {date(r.start_at)} – {date(r.end_at)}
              </div>
              {text(r.location)}
            </section>
          ))
        : t("暂无日程", "No events");
      break;
    }
    case "task": {
      const id = m.task_id;
      const status = m.status;
      if (!id || !status) return fallback;
      const label = data.handoff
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
    default:
      return fallback;
  }
  return (
    <article
      className="message result-card"
      data-message-id={messageIdentity(m)}
    >
      <div className="message-shell">
        <div className="message-body">
          <h4>{m.title}</h4>
          {body}
        </div>
      </div>
    </article>
  );
}
