import { useEffect, useRef, useState } from "react";
import { ContextPage } from "./Context";
import { MemoryPage } from "./Memory";
import { CoordinatePanel } from "./Coordinate";
import { UTGPanel } from "./UTG";
import { MicrophonePanel } from "./Microphone";
import { FeedDebugPanel } from "./FeedDebug";
import "./inventory.css";
import "./coordinate.css";

const tabs = [
  { name: "coordinate", label: "Coordinate" },
  { name: "utg", label: "UTG" },
  { name: "microphone", label: "Microphone" },
  { name: "feed", label: "Proactive Feed" },
];
function currentTab() {
  return (
    tabs.find(({ name }) => location.hash === `#${name}`)?.name ?? tabs[0].name
  );
}
function DebugPage() {
  const [tab, setTab] = useState(currentTab);
  const refs = useRef<Array<HTMLButtonElement | null>>([]);
  useEffect(() => {
    const hash = () => setTab(currentTab());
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
        {tabs.map(({ name, label }, index) => (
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
              else if (event.key === "End") next = tabs.length - 1;
              else if (event.key === "ArrowRight")
                next = (index + 1) % tabs.length;
              else if (event.key === "ArrowLeft")
                next = (index + tabs.length - 1) % tabs.length;
              if (next !== undefined) {
                event.preventDefault();
                select(tabs[next].name);
                refs.current[next]?.focus();
              }
            }}
          >
            {label}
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
        <section
          className="mic-panel"
          id="microphonePanel"
          role="tabpanel"
          aria-labelledby="microphoneTab"
          tabIndex={0}
          hidden={tab !== "microphone"}
        >
          {tab === "microphone" && <MicrophonePanel />}
        </section>
        <section
          className="utg-panel"
          id="feedPanel"
          role="tabpanel"
          aria-labelledby="feedTab"
          tabIndex={0}
          hidden={tab !== "feed"}
        >
          {tab === "feed" && <FeedDebugPanel />}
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
