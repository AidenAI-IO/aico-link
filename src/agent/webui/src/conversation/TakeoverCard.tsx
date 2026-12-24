import { useSetAtom } from "jotai";
import { useState } from "react";
import { HTTPError } from "../api/client";
import { notifyAtom } from "../notifications";
import { answerTakeover } from "../tasks/model";
import { messageIdentity } from "./projection";
import type { ConversationMessage, MessageTakeover } from "./types";

export function TakeoverCard({
  message,
  takeover,
}: {
  message: ConversationMessage;
  takeover: MessageTakeover;
}) {
  const notify = useSetAtom(notifyAtom);
  // The row itself reports the outcome, so a tap stays pending until then.
  const [tapped, setTapped] = useState("");
  const waiting = message.status === "waiting";
  const chosen = takeover.options?.find(({ id }) => id === takeover.answer);
  const answer = async (id: string) => {
    setTapped(id);
    try {
      await answerTakeover(takeover.task_id, id);
    } catch (error) {
      if (error instanceof HTTPError && error.status === 409)
        return notify("This request was already handled.", "info");
      setTapped("");
      notify(
        `Couldn't send your answer: ${error instanceof Error ? error.message : error}`,
      );
    }
  };
  return (
    <article
      className={`message takeover ${waiting ? "waiting" : "settled"}`}
      data-message-id={messageIdentity(message)}
    >
      <div className="message-shell">
        <div className="message-body">
          {waiting && takeover.type === "user_action" && (
            <div className="takeover-label">Your turn</div>
          )}
          <div className="message-copy">
            {takeover.instruction || message.content}
          </div>
          <div
            role="status"
            className={waiting ? undefined : "takeover-outcome"}
          >
            {!waiting && (chosen ? `✓ ${chosen.label}` : "No longer waiting")}
          </div>
          {waiting && Boolean(takeover.options?.length) && (
            <div className={`takeover-options ${takeover.type}`}>
              {takeover.options?.map(({ id, label }) => (
                <button
                  key={id}
                  type="button"
                  className={
                    tapped === id || (!tapped && id === "approve")
                      ? "primary"
                      : undefined
                  }
                  disabled={Boolean(tapped)}
                  aria-busy={tapped === id}
                  onClick={() => void answer(id)}
                >
                  {label}
                </button>
              ))}
            </div>
          )}
        </div>
      </div>
    </article>
  );
}
