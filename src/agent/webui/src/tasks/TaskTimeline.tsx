import { taskTime, type Timeline } from "./model";

export function TaskTimeline({
  timeline = {},
  heading,
}: {
  timeline?: Timeline;
  heading: string;
}) {
  return (
    <section className="task-modal-section">
      <div className="message-role">{heading}</div>
      <ol className="task-timeline">
        {Boolean(timeline.omitted) && (
          <li className="task-step omitted">
            {timeline.omitted} earlier steps omitted
          </li>
        )}
        {(timeline.steps || []).map((step, index) => (
          <li
            className="task-step"
            key={step.id || `${step.at}|${step.title}|${index}`}
            data-kind={step.kind || ""}
            data-status={step.is_error ? "failed" : step.status || ""}
          >
            <div className="task-step-head">
              <span className="task-step-time">{taskTime(step.at)}</span>
              <span className="task-step-title">{step.title || step.kind}</span>
              {step.kind === "tool" && step.status && (
                <span className="task-step-status">
                  {step.is_error ? "failed" : step.status}
                </span>
              )}
            </div>
            {step.detail &&
              (step.kind === "tool" &&
              (step.detail.length > 240 ||
                step.detail.split("\n", 5).length > 4) ? (
                <details className="task-step-disclosure">
                  <summary>
                    {step.status === "running" ? "Tool input" : "Tool result"}
                  </summary>
                  <pre className="task-step-detail">{step.detail}</pre>
                </details>
              ) : (
                <pre className="task-step-detail">{step.detail}</pre>
              ))}
          </li>
        ))}
        {!timeline.steps?.length && !timeline.omitted && (
          <li className="task-step omitted">No steps yet.</li>
        )}
      </ol>
    </section>
  );
}
