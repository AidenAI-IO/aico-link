import { useAtomValue } from "jotai";
import { useEffect, useMemo, useState } from "react";
import { queryAtom } from "../api/query";
import { readJSON } from "../api/polling";
import {
  matchesQuery,
  memoryAtom,
  shortTime,
  type InventoryItem,
} from "./model";
import { Chips, CopyButton, InventoryHeader } from "./shared";
import { Loading } from "../ui/Loading";

function ItemCard({ item }: { item: InventoryItem }) {
  const raw = { ...item };
  delete raw._plane;
  const id = item.id || item.chunk_id || "";
  const body = item.content || item.summary || "(empty)";
  const title =
    item.title && item.title !== id
      ? item.title
      : (item.summary || body)
          .split("\n")
          .find((line) => line.trim())
          ?.trim();
  const preview =
    item.summary && item.title && item.title !== id ? item.summary : body;
  const meta = [
    ["ID", id],
    ["Created", shortTime(item.created_at)],
    ["Expires", shortTime(item.expires_at)],
    ["Session", item.session_id],
    ["App", item.app_name],
  ].filter(([, value]) => value);
  return (
    <details className="item">
      <summary>
        <span className="item-chevron" aria-hidden="true" />
        <div className="item-summary">
          <div className="item-title">{title || id || "Memory"}</div>
          {preview && preview !== title && (
            <div className="item-preview">{preview}</div>
          )}
        </div>
        <div className="item-badges">
          {[
            item.type,
            item.memory_scope || item.source || item.session_id,
            item.sensitive ? "sensitive" : "",
          ]
            .filter(Boolean)
            .map((value, index) => (
              <span className="badge" key={index}>
                {value}
              </span>
            ))}
          <CopyButton text={JSON.stringify(raw, null, 2)} />
        </div>
      </summary>
      <div className="item-detail">
        {Boolean(meta.length) && (
          <dl className="item-meta">
            {meta.map(([label, value]) => (
              <div key={label}>
                <dt>{label}</dt>
                <dd>{value}</dd>
              </div>
            ))}
          </dl>
        )}
        <div className="item-body">{body}</div>
        <Chips values={item.tags} />
        <Chips values={item.entities} />
      </div>
    </details>
  );
}
function InventorySection({
  title,
  kind,
  items,
  error,
  empty,
  loading = false,
}: {
  title: string;
  kind: string;
  items: InventoryItem[];
  error?: string;
  empty: string;
  loading?: boolean;
}) {
  const [filter, setFilter] = useState("");
  const list = items.filter((item) => matchesQuery(item, filter));
  return (
    <section className={kind}>
      <div className="title">
        <h2>{title}</h2>
        <span className="count">
          {filter.trim()
            ? `${list.length} / ${items.length}`
            : `${items.length} total`}
        </span>
      </div>
      <input
        className="filter"
        type="search"
        placeholder="Search…"
        aria-label={`Search ${title}`}
        value={filter}
        onChange={(event) => setFilter(event.currentTarget.value)}
      />
      {error && (
        <div className="error" role="alert">
          {error}
        </div>
      )}
      {loading && !items.length ? (
        <Loading label={`Loading ${title}`} />
      ) : list.length ? (
        list.map((item, index) => (
          <ItemCard
            key={`${item._plane || item.type || item.memory_scope || item.source}:${item.id || item.chunk_id || index}`}
            item={item}
          />
        ))
      ) : !error ? (
        <div className="empty">{items.length ? "No matches." : empty}</div>
      ) : null}
    </section>
  );
}
function EpisodeDetail({ id }: { id: string }) {
  const atom = useMemo(
    () =>
      queryAtom(async (signal) =>
        JSON.stringify(
          await readJSON(`/api/episodes/${encodeURIComponent(id)}`, signal),
          null,
          2,
        ),
      ),
    [id],
  );
  const query = useAtomValue(atom);
  return (
    <>
      {query.error ? (
        <div className="error" role="alert">
          {query.error}
        </div>
      ) : query.data ? (
        <pre className="dump">{query.data}</pre>
      ) : (
        <Loading label="Loading episode details" />
      )}
    </>
  );
}
function EpisodeSection({
  items,
  error,
  refreshed,
  loading = false,
}: {
  items: InventoryItem[];
  error?: string;
  refreshed: number;
  loading?: boolean;
}) {
  const [filter, setFilter] = useState("");
  const [input, setInput] = useState("");
  const [selected, setSelected] = useState<string | null>(null);
  const [requested, setRequested] = useState("");
  const [loadAttempt, setLoadAttempt] = useState(0);
  useEffect(() => {
    if (selected === null && items.length) {
      setSelected(items[0].id || "");
      setInput(items[0].id || "");
    }
  }, [items, selected]);
  const entries =
    requested && !items.some((item) => item.id === requested)
      ? [{ id: requested }, ...items]
      : items;
  const list = entries.filter((item) => matchesQuery(item, filter));
  return (
    <section className="episode">
      <div className="title">
        <h2>Episode</h2>
        <span className="count">
          {filter.trim()
            ? `${list.length} / ${entries.length}`
            : `${entries.length} recent`}
        </span>
      </div>
      <form
        className="episode-form"
        onSubmit={(event) => {
          event.preventDefault();
          const id = input.trim();
          if (id) {
            setRequested(id);
            setLoadAttempt((value) => value + 1);
            setSelected(id);
            setFilter("");
          }
        }}
      >
        <input
          aria-label="Episode ID"
          placeholder="ep_…"
          value={input}
          onChange={(event) => setInput(event.currentTarget.value)}
        />
        <button type="submit" className="action">
          Load
        </button>
      </form>
      <input
        className="filter"
        type="search"
        placeholder="Search…"
        aria-label="Search episodes"
        value={filter}
        onChange={(event) => setFilter(event.currentTarget.value)}
      />
      {error && (
        <div className="error" role="alert">
          {error}
        </div>
      )}
      {list.map((item, index) => (
        <details
          className="item episode-item"
          key={item.id || index}
          open={selected === item.id}
        >
          <summary
            onClick={(event) => {
              event.preventDefault();
              setSelected(selected === item.id ? "" : item.id || "");
              setInput(item.id || "");
            }}
          >
            <span className="item-chevron" aria-hidden="true" />
            <div className="item-summary">
              <div className="item-title">{item.id}</div>
              <div className="item-preview">
                {item.user_goal || item.summary}
              </div>
              {item.started_at && (
                <div className="item-preview">{shortTime(item.started_at)}</div>
              )}
            </div>
            <div className="item-badges">
              {[
                item.status,
                item.success === true
                  ? "ok"
                  : item.success === false
                    ? "fail"
                    : "",
              ]
                .filter(Boolean)
                .map((value) => (
                  <span className="badge" key={value}>
                    {value}
                  </span>
                ))}
              <CopyButton
                label={`Copy episode ${item.id}`}
                text={async () =>
                  JSON.stringify(
                    await readJSON(
                      `/api/episodes/${encodeURIComponent(item.id || "")}`,
                      AbortSignal.timeout(10000),
                    ),
                    null,
                    2,
                  )
                }
              />
            </div>
          </summary>
          {selected === item.id && (
            <div className="item-detail">
              <EpisodeDetail
                key={`${item.id}:${refreshed}:${loadAttempt}`}
                id={item.id || ""}
              />
            </div>
          )}
        </details>
      ))}
      {loading && !entries.length && <Loading label="Loading episodes" />}
      {!loading && !list.length && !error && (
        <div className="empty">
          {entries.length ? "No matches." : "No recent episodes."}
        </div>
      )}
    </section>
  );
}
export function MemoryPage() {
  const query = useAtomValue(memoryAtom);
  const sections =
    query.data?.sections ||
    Array.from({ length: 4 }, () => ({ items: [], error: "" }));
  return (
    <>
      <InventoryHeader
        title="Memory"
        query={query}
        partial={sections.some((section) => section.error)}
      />
      <div className="stats">
        {!query.data ? (
          query.loading ? (
            <Loading label="Loading memory statistics" variant="line" />
          ) : null
        ) : (
          <>
            {["Long-term/temp", "Device", "Chunks", "Episode"].map(
              (name, index) => (
                <span key={name}>
                  {name}{" "}
                  <strong>
                    {sections[index].error ? (
                      query.loading ? (
                        <Loading
                          label="Refreshing memory statistics"
                          variant="line"
                        />
                      ) : (
                        "err"
                      )
                    ) : (
                      sections[index].items.length
                    )}
                  </strong>
                </span>
              ),
            )}
            <span>
              Refresh{" "}
              <strong>{query.data ? `${query.data.elapsed} ms` : "—"}</strong>
            </span>
          </>
        )}
      </div>
      <p className="note">
        Read-only inventory via debug list APIs (includes sensitive). Search
        filters the loaded list. Full conversation context:{" "}
        <a href="/web-ui/context.html" target="_blank" rel="noopener">
          Context
        </a>
        .
      </p>
      {query.error && (
        <p className="error page-error" role="alert">
          {query.error}
        </p>
      )}
      <main>
        {query.loading && !query.data ? (
          <Loading label="Loading memory inventory" lines={6} />
        ) : query.data ? (
          <>
            <InventorySection
              title="Long-term / Temporary"
              kind="longterm"
              {...sections[0]}
              loading={query.loading && Boolean(sections[0].error)}
              error={query.loading ? "" : sections[0].error}
              empty="No long-term or temporary memories."
            />
            <InventorySection
              title="Device"
              kind="device"
              {...sections[1]}
              loading={query.loading && Boolean(sections[1].error)}
              error={query.loading ? "" : sections[1].error}
              empty="No device memories."
            />
            <InventorySection
              title="Session chunks"
              kind="chunks"
              {...sections[2]}
              loading={query.loading && Boolean(sections[2].error)}
              error={query.loading ? "" : sections[2].error}
              empty="No session chunks."
            />
            <EpisodeSection
              {...sections[3]}
              loading={query.loading && Boolean(sections[3].error)}
              error={query.loading ? "" : sections[3].error}
              refreshed={query.data?.revision || 0}
            />
          </>
        ) : null}
      </main>
    </>
  );
}
