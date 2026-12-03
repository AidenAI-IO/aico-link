import { useEffect, useRef, useState } from "react";
import type { QueryState } from "../api/query";
import { Loading } from "../ui/Loading";

export function InventoryHeader({
  title,
  query,
  partial = false,
}: {
  title: string;
  query: Pick<QueryState<unknown>, "loading" | "error" | "refresh">;
  partial?: boolean;
}) {
  return (
    <header>
      <span className="mark" />
      <div className="inventory-heading">
        <h1>{title}</h1>
        <span className="meta" role={query.loading ? undefined : "status"}>
          {query.loading ? (
            <Loading label={`Loading ${title}`} variant="line" />
          ) : query.error ? (
            "error"
          ) : partial ? (
            "loaded with errors"
          ) : (
            "loaded"
          )}
        </span>
      </div>
      <div className="inventory-actions">
        <a className="refresh" href="/">
          Chat
        </a>
        <button
          className="refresh"
          type="button"
          disabled={query.loading}
          onClick={query.refresh}
        >
          ↻ Refresh
        </button>
      </div>
    </header>
  );
}
export function CopyButton({
  text,
  label = "Copy",
}: {
  text: string | (() => Promise<string>);
  label?: string;
}) {
  const [status, setStatus] = useState("");
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      clearTimeout(timer.current);
    };
  }, []);
  async function copy() {
    try {
      const value = typeof text === "function" ? await text() : text;
      if (!mounted.current) return;
      if (navigator.clipboard?.writeText)
        await navigator.clipboard.writeText(value);
      else {
        const active = document.activeElement;
        const input = document.createElement("textarea");
        input.value = value;
        input.style.position = "fixed";
        input.style.opacity = "0";
        document.body.append(input);
        try {
          input.select();
          if (!document.execCommand("copy")) throw new Error("Copy failed");
        } finally {
          input.remove();
          if (active instanceof HTMLElement)
            active.focus({ preventScroll: true });
        }
      }
      if (!mounted.current) return;
      setStatus("Copied");
      clearTimeout(timer.current);
      timer.current = setTimeout(() => setStatus(""), 1000);
    } catch {
      if (mounted.current) setStatus("Copy failed");
    }
  }
  return (
    <button
      type="button"
      className={`copy${status === "Copied" ? " copied" : ""}`}
      title={status || label}
      aria-label={status || label}
      onClick={(event) => {
        event.preventDefault();
        event.stopPropagation();
        void copy();
      }}
    >
      <svg viewBox="0 0 24 24" aria-hidden="true">
        {status === "Copied" ? (
          <path d="M20 6 9 17l-5-5" />
        ) : (
          <>
            <rect x="9" y="9" width="13" height="13" rx="2" />
            <path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1" />
          </>
        )}
      </svg>
    </button>
  );
}
export function Chips({ values }: { values?: string[] }) {
  return values?.length ? (
    <div className="chips">
      {values.map((value, index) => (
        <span className="chip" key={`${value}:${index}`}>
          {value}
        </span>
      ))}
    </div>
  ) : null;
}
