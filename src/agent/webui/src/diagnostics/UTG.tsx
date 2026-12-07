import { useAtomValue } from "jotai";
import { useEffect, useState } from "react";
import { utgAtom } from "./model";
import { Loading } from "../ui/Loading";
export function UTGPanel() {
  const { data, error, loading, refresh } = useAtomValue(utgAtom);
  const [query, setQuery] = useState("");
  const [intent, setIntent] = useState("");
  useEffect(() => {
    if (data && !data.intents.includes(intent)) setIntent("");
  }, [data, intent]);
  const term = query.trim().toLowerCase();
  const matches = (...values: Array<string | undefined>) =>
    !term || values.some((value) => value?.toLowerCase().includes(term));
  const searchable = new Set(
    data?.nodes
      .filter((node) => matches(node.label, node.summary, node.pitfall))
      .map((node) => node.label),
  );
  const edges =
    data?.edges.filter(
      (edge) =>
        (!intent || edge.intent === intent) &&
        (matches(edge.from, edge.to, edge.guide) ||
          searchable.has(edge.from) ||
          searchable.has(edge.to)),
    ) || [];
  const labels = new Set(edges.flatMap((edge) => [edge.from, edge.to]));
  const nodes =
    data?.nodes.filter(
      (node) =>
        labels.has(node.label) || (!intent && searchable.has(node.label)),
    ) || [];
  const populated = Boolean(data && (data.nodes.length || data.edges.length));
  return (
    <>
      <div className="utg-heading">
        <div>
          <h2>Skill-UTG</h2>
          <p className="debug-intro">
            Learned device screens and intent-specific transitions. Read-only
            snapshot.
          </p>
        </div>
        <button
          className="debug-button"
          type="button"
          disabled={loading}
          onClick={refresh}
        >
          Refresh
        </button>
      </div>
      <div role={loading ? undefined : "status"} className="debug-status">
        {loading ? (
          <Loading
            label="Loading UTG snapshot"
            variant={data ? "line" : "panel"}
          />
        ) : error ? (
          `Could not load UTG (${error}).${data ? " Showing the last successful snapshot." : ""}`
        ) : data ? (
          [
            data.enabled ? "ConAct-UTG enabled." : "ConAct-UTG disabled.",
            !data.available
              ? "Persistent UTG is not available for this runtime."
              : populated
                ? ""
                : "No learned landmarks yet. The Agent can learn after a completed visual task.",
          ]
            .filter(Boolean)
            .join(" ")
        ) : (
          ""
        )}
      </div>
      {data && (
        <>
          <dl className="utg-overview">
            {[
              ["Platform", data.platform],
              ["Landmarks", data.nodes.length],
              ["Transitions", data.edges.length],
              [
                "Cached screen match",
                data.current_label ||
                  (data.has_recent_frame
                    ? "No confident match"
                    : "No recent frame"),
              ],
            ].map(([name, value]) => (
              <div key={name}>
                <dt>{name}</dt>
                <dd>{value}</dd>
              </div>
            ))}
          </dl>
          {populated && (
            <>
              <div className="utg-filters">
                <div className="debug-field">
                  <label htmlFor="utgQuery">Search landmarks or guides</label>
                  <input
                    type="search"
                    id="utgQuery"
                    placeholder="e.g. Settings"
                    value={query}
                    onChange={(event) => setQuery(event.currentTarget.value)}
                  />
                </div>
                <div className="debug-field">
                  <label htmlFor="utgIntent">Transition intent</label>
                  <select
                    id="utgIntent"
                    value={intent}
                    onChange={(event) => setIntent(event.currentTarget.value)}
                  >
                    <option value="">All intents</option>
                    {data.intents.map((value) => (
                      <option key={value}>{value}</option>
                    ))}
                  </select>
                </div>
              </div>
              <section className="debug-card utg-card">
                <h3>Landmarks</h3>
                <p className="debug-status">
                  {nodes.length
                    ? `${nodes.length} of ${data.nodes.length}`
                    : "No matching landmarks."}
                </p>
                <div
                  className="utg-scroll"
                  role="region"
                  aria-label="Landmark table"
                  tabIndex={0}
                >
                  <table aria-label="UTG landmarks">
                    <thead>
                      <tr>
                        {["Label", "Summary", "Samples", "Pitfall"].map(
                          (name) => (
                            <th scope="col" key={name}>
                              {name}
                            </th>
                          ),
                        )}
                      </tr>
                    </thead>
                    <tbody>
                      {nodes.map((node) => (
                        <tr key={node.label}>
                          <td>
                            <code>{node.label}</code>
                          </td>
                          <td>{node.summary}</td>
                          <td>{node.samples}</td>
                          <td>{node.pitfall || "—"}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </section>
              <section className="debug-card utg-card">
                <h3>Transitions</h3>
                <p className="debug-status">
                  {edges.length
                    ? `${edges.length} of ${data.edges.length}`
                    : "No matching transitions."}
                </p>
                <div
                  className="utg-scroll"
                  role="region"
                  aria-label="Transition table"
                  tabIndex={0}
                >
                  <table aria-label="UTG transitions">
                    <thead>
                      <tr>
                        {["From", "To", "Intent", "Successes", "Guide"].map(
                          (name) => (
                            <th scope="col" key={name}>
                              {name}
                            </th>
                          ),
                        )}
                      </tr>
                    </thead>
                    <tbody>
                      {edges.map((edge) => (
                        <tr key={`${edge.from}:${edge.to}:${edge.intent}`}>
                          <td>
                            <code>{edge.from}</code>
                          </td>
                          <td>
                            <code>{edge.to}</code>
                          </td>
                          <td>
                            <code>{edge.intent}</code>
                          </td>
                          <td>{edge.successes}</td>
                          <td>{edge.guide}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </section>
            </>
          )}
          {Boolean(data.tips.length) && (
            <section className="debug-card utg-card">
              <h3>Tips</h3>
              <ul>
                {data.tips.map((tip, index) => (
                  <li key={index}>{tip}</li>
                ))}
              </ul>
            </section>
          )}
        </>
      )}
    </>
  );
}
