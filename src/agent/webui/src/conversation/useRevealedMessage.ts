import {
  createContext,
  useContext,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import { createStreamingTextReveal, type TextTarget } from "./reveal";
import type { ConversationMessage } from "./types";

export const ConversationScroll = createContext({ current: true });

export function useRevealedMessage(
  message: ConversationMessage,
  live: boolean,
) {
  const sticky = useContext(ConversationScroll);
  const immediate = useRef(false);
  const key = message.id || "message";
  const [visible, setVisible] = useState({
    content: message.content || "",
    reasoning: message.reasoning_content || "",
  });
  const [targets] = useState(() => {
    const target = (field: "content" | "reasoning"): TextTarget => {
      let current =
        field === "content"
          ? message.content || ""
          : message.reasoning_content || "";
      return {
        get textContent() {
          return current;
        },
        set textContent(value) {
          current = value || "";
          setVisible((previous) =>
            previous[field] === current
              ? previous
              : { ...previous, [field]: current },
          );
        },
      };
    };
    return { content: target("content"), reasoning: target("reasoning") };
  });
  const [reveal] = useState(() =>
    createStreamingTextReveal({
      immediate: () =>
        immediate.current ||
        document.hidden ||
        Boolean(
          window.matchMedia?.("(prefers-reduced-motion: reduce)").matches,
        ),
    }),
  );
  useLayoutEffect(() => {
    // A loaded snapshot is already visible. Seed it before revealing later
    // deltas so reconnects cannot retype the received prefix from zero.
    immediate.current =
      !reveal.has(key) && (!live || message.status !== "streaming");
    reveal.bind(key, targets, {
      content: message.content,
      reasoning: message.reasoning_content,
    });
    immediate.current = false;
  }, [
    key,
    live,
    message.content,
    message.reasoning_content,
    message.status,
    reveal,
    targets,
  ]);
  useLayoutEffect(() => {
    const conversation = document.getElementById("conversation");
    if (sticky.current && conversation)
      conversation.scrollTop = conversation.scrollHeight;
  }, [visible, sticky]);
  useEffect(() => {
    const visibility = () => {
      if (document.hidden) reveal.flush();
    };
    const preference = window.matchMedia?.("(prefers-reduced-motion: reduce)");
    const motion = () => {
      if (preference?.matches) reveal.flush();
    };
    document.addEventListener("visibilitychange", visibility);
    preference?.addEventListener("change", motion);
    return () => {
      document.removeEventListener("visibilitychange", visibility);
      preference?.removeEventListener("change", motion);
      reveal.clear();
    };
  }, [reveal]);
  return visible;
}
