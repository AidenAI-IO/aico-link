import { atom, useAtomValue, useSetAtom } from "jotai";
import { useEffect } from "react";
import { createPortal } from "react-dom";

interface Notice {
  id: number;
  text: string;
  kind: "error" | "info";
  sticky?: boolean;
}
export const noticesAtom = atom<Notice[]>([]);
let nextNotice = 0;
export const notifyAtom = atom(
  null,
  (
    get,
    set,
    text: string,
    kind: Notice["kind"] = "error",
    sticky: boolean = false,
  ) => {
    if (!text.trim()) return;
    set(
      noticesAtom,
      [
        ...get(noticesAtom).filter(
          (item) => item.text !== text || item.kind !== kind,
        ),
        { id: ++nextNotice, text, kind, sticky },
      ].slice(-4),
    );
  },
);
function NoticeItem({ notice }: { notice: Notice }) {
  const set = useSetAtom(noticesAtom);
  useEffect(() => {
    if (notice.sticky) return;
    const timer = setTimeout(
      () => set((items) => items.filter((item) => item.id !== notice.id)),
      6000,
    );
    return () => clearTimeout(timer);
  }, [notice, set]);
  return (
    <div
      className="toast"
      data-kind={notice.kind}
      role={notice.kind === "error" ? "alert" : "status"}
    >
      <div className="toast-text">{notice.text}</div>
      <button
        className="toast-close"
        type="button"
        aria-label="Dismiss"
        onClick={() =>
          set((items) => items.filter((item) => item.id !== notice.id))
        }
      >
        ×
      </button>
    </div>
  );
}
export function Notifications() {
  const notices = useAtomValue(noticesAtom);
  return createPortal(
    <div
      id="toastRegion"
      className="toast-region"
      role="region"
      aria-label="Notifications"
    >
      {notices.map((notice) => (
        <NoticeItem key={notice.id} notice={notice} />
      ))}
    </div>,
    document.body,
  );
}
