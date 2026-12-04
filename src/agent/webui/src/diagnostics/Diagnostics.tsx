import { useEffect, useRef, useState } from "react";
import { ContextPage } from "./Context";
import { MemoryPage } from "./Memory";
import { CoordinatePanel } from "./Coordinate";
import { UTGPanel } from "./UTG";
import "./inventory.css";
import "./coordinate.css";

function DebugPage() {
  const [tab, setTab] = useState(
    location.hash === "#utg" ? "utg" : "coordinate",
  );
  const refs = useRef<Array<HTMLButtonElement | null>>([]);
  useEffect(() => {
    const hash = () => setTab(location.hash === "#utg" ? "utg" : "coordinate");
    window.addEventListener("hashchange", hash);
    return () => window.removeEventListener("hashchange", hash);
  }, []);
  function select(value: string) {
    setTab(value);
    history.replaceState(null, "", `#${value}`);
  }
  return (
    <>
      <header className="topbar">
        <div className="topbar-title">
          <span className="brand-dot" aria-hidden="true" />
          <div>
            <h1>Debug</h1>
            <span className="topbar-subtitle">WORKSPACE</span>
          </div>
        </div>
        <a className="new-chat-btn" href="/">
          Back to chat
        </a>
      </header>
      <nav className="debug-tabs" role="tablist" aria-label="Debug tools">
        {["coordinate", "utg"].map((name, index) => (
          <button
            type="button"
            role="tab"
            id={`${name}Tab`}
            aria-controls={`${name}Panel`}
            aria-selected={tab === name}
            tabIndex={tab === name ? 0 : -1}
            ref={(element) => {
              refs.current[index] = element;
            }}
            key={name}
            onClick={() => select(name)}
            onKeyDown={(event) => {
              let next: number | undefined;
              if (event.key === "Home") next = 0;
              else if (event.key === "End") next = 1;
              else if (["ArrowLeft", "ArrowRight"].includes(event.key))
                next = 1 - index;
              if (next !== undefined) {
                event.preventDefault();
                select(["coordinate", "utg"][next]);
                refs.current[next]?.focus();
              }
            }}
          >
            {name === "utg" ? "UTG" : "Coordinate"}
          </button>
        ))}
      </nav>
      <main>
        <section
          className="debug-layout"
          id="coordinatePanel"
          role="tabpanel"
          aria-labelledby="coordinateTab"
          tabIndex={0}
          hidden={tab !== "coordinate"}
        >
          <CoordinatePanel active={tab === "coordinate"} />
        </section>
        <section
          className="utg-panel"
          id="utgPanel"
          role="tabpanel"
          aria-labelledby="utgTab"
          tabIndex={0}
          hidden={tab !== "utg"}
        >
          {tab === "utg" && <UTGPanel />}
        </section>
      </main>
    </>
  );
}
export function Diagnostics({ page }: { page: string }) {
  return page === "context" ? (
    <ContextPage />
  ) : page === "memory" ? (
    <MemoryPage />
  ) : (
    <DebugPage />
  );
}
