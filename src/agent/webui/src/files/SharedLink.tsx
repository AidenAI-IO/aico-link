import { Loading } from "../ui/Loading";
import { atom, useAtomValue, useSetAtom } from "jotai";
import {
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type AnchorHTMLAttributes,
} from "react";
import { createPortal } from "react-dom";
import { requestJSON } from "../api/client";
import { queryAtom } from "../api/query";
import {
  fileLocation,
  fileStackAtom,
  openFileLinkAtom,
  type SharedFile,
} from "./model";
import { readPreview, extension } from "./preview";
import { FilePreview } from "./FilePreview";
import { fileMeta } from "./FileModal";

const hoverAtom = atom<{ href: string; anchor: HTMLAnchorElement } | null>(
  null,
);
export function SharedLink({
  href = "",
  children,
  ...props
}: AnchorHTMLAttributes<HTMLAnchorElement>) {
  const setHover = useSetAtom(hoverAtom);
  const open = useSetAtom(openFileLinkAtom);
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const hide = () => {
    clearTimeout(timer.current);
    setHover(null);
  };
  useEffect(() => () => clearTimeout(timer.current), []);
  const schedule = (anchor: HTMLAnchorElement) => {
    clearTimeout(timer.current);
    timer.current = setTimeout(() => setHover({ href, anchor }), 250);
  };
  return (
    <a
      {...props}
      href={href}
      className="shared-file-link"
      onMouseEnter={(event) => schedule(event.currentTarget)}
      onMouseLeave={hide}
      onFocus={(event) => {
        if (event.currentTarget.matches(":focus-visible"))
          schedule(event.currentTarget);
      }}
      onBlur={hide}
      onClick={(event) => {
        if (
          event.button !== 0 ||
          event.metaKey ||
          event.ctrlKey ||
          event.shiftKey ||
          event.altKey
        )
          return;
        event.preventDefault();
        hide();
        event.currentTarget.focus({ preventScroll: true });
        void open(href);
      }}
    >
      {children}
    </a>
  );
}
function HoverContent({
  href,
  anchor,
}: {
  href: string;
  anchor: HTMLAnchorElement;
}) {
  const query = useMemo(
    () =>
      queryAtom(async (signal) => {
        const location = fileLocation(href);
        if (!location) throw new Error("Invalid shared link");
        const result = await requestJSON<{ files?: SharedFile[] }>(
          `/api/files${location.folder ? `?path=${encodeURIComponent(location.folder)}` : ""}`,
          { signal },
        );
        const file = result.files?.find(
          (item) => item.kind !== "directory" && item.name === location.name,
        );
        if (!file) throw new Error("This file no longer exists.");
        return { file, preview: await readPreview(file, signal, true) };
      }),
    [href],
  );
  const { data, error } = useAtomValue(query);
  const root = useRef<HTMLDivElement>(null);
  const [position, setPosition] = useState({ left: 8, top: 8 });
  useLayoutEffect(() => {
    const card = root.current;
    if (!card || !anchor.isConnected) return;
    const place = () => {
      const box = anchor.getBoundingClientRect();
      const above = box.top - 8 - card.offsetHeight;
      setPosition({
        left: Math.max(
          8,
          Math.min(box.left, window.innerWidth - card.offsetWidth - 8),
        ),
        top: Math.max(
          8,
          above >= 8
            ? above
            : Math.min(
                box.bottom + 8,
                window.innerHeight - card.offsetHeight - 8,
              ),
        ),
      });
    };
    place();
    const observer = new ResizeObserver(place);
    observer.observe(card);
    return () => observer.disconnect();
  }, [anchor, data, error]);
  const preview = data?.preview;
  return createPortal(
    <div
      ref={root}
      className="shared-link-preview visible"
      aria-hidden="true"
      style={position}
    >
      <div className="shared-link-preview-media" hidden={!data}>
        {data &&
          preview &&
          (preview.kind && !preview.message ? (
            preview.kind === "html" ? (
              <div className="shared-link-preview-html-viewport">
                <FilePreview file={data.file} preview={preview} hover />
              </div>
            ) : (
              <FilePreview file={data.file} preview={preview} hover />
            )
          ) : (
            <div className="shared-link-preview-badge">
              {extension(data.file.name).toUpperCase() || "FILE"}
            </div>
          ))}
      </div>
      <div className="shared-link-preview-caption">
        <span className="shared-link-preview-name">
          {data?.file.name || fileLocation(href)?.name}
        </span>
        <span className="shared-link-preview-meta">
          {error ? (
            "Preview unavailable."
          ) : data ? (
            fileMeta(data.file)
          ) : (
            <Loading label="Loading file preview" variant="line" />
          )}
        </span>
      </div>
    </div>,
    document.body,
  );
}
export function SharedLinkPreview() {
  const hover = useAtomValue(hoverAtom);
  const stack = useAtomValue(fileStackAtom);
  const setHover = useSetAtom(hoverAtom);
  useEffect(() => {
    const hide = () => setHover(null);
    const escape = (event: KeyboardEvent) => {
      if (event.key === "Escape") hide();
    };
    window.addEventListener("resize", hide);
    document.addEventListener("scroll", hide, true);
    document.addEventListener("keydown", escape);
    return () => {
      window.removeEventListener("resize", hide);
      document.removeEventListener("scroll", hide, true);
      document.removeEventListener("keydown", escape);
    };
  }, [setHover]);
  return hover && !stack.length && hover.anchor.isConnected ? (
    <HoverContent key={hover.href} {...hover} />
  ) : null;
}
