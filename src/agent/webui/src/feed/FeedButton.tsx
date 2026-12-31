import { useAtomValue, useSetAtom } from "jotai";
import { useEffect, useRef, useState } from "react";
import { Loading } from "../ui/Loading";
import { Modal } from "../ui/Modal";
import {
  changeFeedAtom,
  changingFeedAtom,
  proactiveFeedAtom,
  type FeedItem,
} from "./model";
import "./feed.css";

const dateFormat = new Intl.DateTimeFormat(undefined, {
  month: "short",
  day: "numeric",
  hour: "numeric",
  minute: "2-digit",
});

function feedIcon(item: FeedItem) {
  if (item.emoji) return item.emoji;
  if (item.kind === "discovery") return "🧭";
  if (item.sources.some((source) => source.type === "calendar")) return "🗓️";
  if (item.sources.some((source) => source.type === "notification"))
    return "🔔";
  return "📌";
}

function FeedRow({ item }: { item: FeedItem }) {
  const [expanded, setExpanded] = useState(false);
  const change = useSetAtom(changeFeedAtom);
  const changing = useAtomValue(changingFeedAtom);
  const long = item.body.length > 160 || item.body.split("\n").length > 3;
  const collapsed = long && !expanded;
  return (
    <li className="feed-row">
      <span aria-hidden="true">{feedIcon(item)}</span>
      <div>
        <h3>{item.title}</h3>
        <p className={collapsed ? "feed-preview" : undefined}>{item.body}</p>
        {long && (
          <button
            type="button"
            aria-expanded={expanded}
            onClick={() => setExpanded(!expanded)}
          >
            {expanded ? "Show less" : "Show more"}
          </button>
        )}
        {!collapsed &&
          item.sources.map(({ type, ref, title }, index) =>
            type === "web" && ref && /^https?:\/\//i.test(ref) ? (
              <a
                key={index}
                href={ref}
                target="_blank"
                rel="noopener noreferrer"
              >
                {title || ref} ↗
              </a>
            ) : null,
          )}
        <div className="feed-actions">
          <span className="feed-meta">
            {item.kind === "discovery" && "Discovery · "}
            <time dateTime={item.created_at}>
              {dateFormat.format(new Date(item.created_at))}
            </time>
          </span>
          {item.feedback !== undefined &&
            (["like", "dislike"] as const).map((value) => {
              const label = value === "like" ? "Like" : "Dislike";
              const selected = item.feedback === value;
              return (
                <button
                  type="button"
                  key={value}
                  className="topbar-icon-btn feed-vote"
                  aria-label={`${label} ${item.title}`}
                  aria-pressed={selected}
                  title={selected ? `Undo ${value}` : label}
                  disabled={changing}
                  onClick={() =>
                    void change({ action: "feedback", item, value })
                  }
                >
                  <svg
                    viewBox="0 0 24 24"
                    aria-hidden="true"
                    style={
                      value === "dislike"
                        ? { transform: "rotate(180deg)" }
                        : undefined
                    }
                  >
                    <path d="M7 10H3v11h4zm0 0 5-8a3 3 0 0 1 3 3l-1 4h5a2 2 0 0 1 2 2.5l-2 8A2 2 0 0 1 17 21H7" />
                  </svg>
                </button>
              );
            })}
          <button
            type="button"
            className="topbar-icon-btn feed-delete"
            aria-label={`Delete ${item.title}`}
            title="Delete item"
            disabled={changing}
            onClick={() => void change({ action: "delete", item })}
          >
            <svg viewBox="0 0 24 24" aria-hidden="true">
              <path d="M3 6h18M9 6V3h6v3M5 6l1 15h12l1-15M10 10v7m4-7v7" />
            </svg>
          </button>
        </div>
      </div>
    </li>
  );
}

function FeedDialog({ close }: { close(): void }) {
  const { data, error, loading, refresh } = useAtomValue(proactiveFeedAtom);
  const change = useSetAtom(changeFeedAtom);
  const changing = useAtomValue(changingFeedAtom);
  const closeButton = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    // Deleting a focused row, here or on the phone, can drop focus on the page.
    if (document.activeElement === document.body)
      closeButton.current?.focus({ preventScroll: true });
  }, [data, changing, error]);
  return (
    <Modal
      id="feedDialog"
      titleId="feedTitle"
      className="feed-dialog"
      close={close}
    >
      <header>
        <h2 id="feedTitle">For you</h2>
        <button
          type="button"
          className="topbar-icon-btn"
          title="Refresh feed"
          aria-label="Refresh feed"
          onClick={refresh}
        >
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <path d="M20 11a8 8 0 1 0-2.3 6.7M20 5v6h-6" />
          </svg>
        </button>
        <button
          type="button"
          className="topbar-icon-btn"
          aria-label="Close feed"
          ref={closeButton}
          onClick={close}
        >
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <path d="M6 6l12 12M18 6 6 18" />
          </svg>
        </button>
      </header>
      <div className="feed-content" aria-busy={loading || changing}>
        {!data && loading && <Loading label="Loading feed" />}
        {error && (
          <p role="alert" className="feed-message">
            Could not load the feed.{" "}
            <button type="button" onClick={refresh}>
              Retry
            </button>
          </p>
        )}
        {!error && data?.length === 0 && (
          <p role="status" className="feed-message">
            No feed items yet.
          </p>
        )}
        {data && data.length > 0 && (
          <>
            <ul>
              {data.map((item) => (
                <FeedRow key={item.id} item={item} />
              ))}
            </ul>
          </>
        )}
        {data && (
          <footer>
            <button
              type="button"
              disabled={changing || loading || Boolean(error)}
              onClick={() => void change({ action: "reset" })}
            >
              Reset feedback
            </button>
            {data.length > 0 && (
              <button
                type="button"
                disabled={changing || loading || Boolean(error)}
                onClick={() => void change({ action: "clear" })}
              >
                Clear all
              </button>
            )}
          </footer>
        )}
      </div>
    </Modal>
  );
}

export function FeedButton() {
  const [open, setOpen] = useState(false);
  return (
    <>
      <button
        type="button"
        className="topbar-icon-btn feed-trigger"
        title="Proactive feed"
        aria-haspopup="dialog"
        aria-expanded={open}
        onClick={() => setOpen(true)}
      >
        <svg viewBox="0 0 24 24" aria-hidden="true">
          <rect x="3" y="3" width="18" height="18" rx="6" />
          <path d="M8 9h8M8 13h5" />
        </svg>
        For you
      </button>
      {open && <FeedDialog close={() => setOpen(false)} />}
    </>
  );
}
