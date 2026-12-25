import { useAtom, useAtomValue, useStore } from "jotai";
import { useEffect, useRef } from "react";
import { menuOpenAtom, runtimeAtom, themeAtom } from "./state";
import { toggleTheme } from "./theme";
import { runtimeActionsAtom } from "./runtime/state";
import { FeedButton } from "./feed/FeedButton";

function Icon({ children }: { children: React.ReactNode }) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true">
      {children}
    </svg>
  );
}

export function TopBar() {
  const theme = useAtomValue(themeAtom);
  const runtime = useAtomValue(runtimeAtom);
  const [menuOpen, setMenuOpen] = useAtom(menuOpenAtom);
  const nextTheme = theme === "light" ? "dark" : "light";
  const store = useStore();
  const actions = useAtomValue(runtimeActionsAtom);
  const menuRoot = useRef<HTMLDetailsElement>(null);
  useEffect(() => {
    if (!menuOpen) return;
    const outside = (event: PointerEvent) => {
      if (!menuRoot.current?.contains(event.target as Node)) setMenuOpen(false);
    };
    const escape = (event: KeyboardEvent) => {
      if (event.key === "Escape") setMenuOpen(false);
    };
    document.addEventListener("pointerdown", outside);
    document.addEventListener("keydown", escape);
    return () => {
      document.removeEventListener("pointerdown", outside);
      document.removeEventListener("keydown", escape);
    };
  }, [menuOpen, setMenuOpen]);

  return (
    <header className="topbar" data-busy={runtime.busy || undefined}>
      <a
        className="topbar-title"
        href="https://aico.link"
        target="_blank"
        rel="noopener noreferrer"
        title="Open aico.link"
      >
        <span className="brand-dot" aria-hidden="true" />
        <div>
          <h1>Aico</h1>
          <span className="topbar-subtitle">AICO LINK · WORKSPACE</span>
        </div>
      </a>
      <div className="topbar-actions">
        <FeedButton />
        <a
          href="/debug"
          className="topbar-icon-btn"
          title="Debug workspace"
          aria-label="Debug workspace"
        >
          <Icon>
            <path d="m8 2 1.88 1.88" />
            <path d="M14.12 3.88 16 2" />
            <path d="M9 7.13v-1a3 3 0 1 1 6 0v1" />
            <path d="M12 20c-3.3 0-6-2.7-6-6v-3a4 4 0 0 1 4-4h4a4 4 0 0 1 4 4v3c0 3.3-2.7 6-6 6" />
            <path d="M12 20v-9" />
            <path d="M6.53 9C4.6 8.8 3 7.1 3 5" />
            <path d="M6 13H2" />
            <path d="M3 21c0-2.1 1.7-3.9 3.8-4" />
            <path d="M20.97 5c0 2.1-1.6 3.8-3.5 4" />
            <path d="M22 13h-4" />
            <path d="M17.2 17c2.1.1 3.8 1.9 3.8 4" />
          </Icon>
        </a>
        <button
          type="button"
          className="topbar-icon-btn theme-toggle"
          id="themeToggle"
          onClick={() => toggleTheme(store)}
          title={`Switch to ${nextTheme} theme`}
          aria-label={`Switch to ${nextTheme} theme`}
        >
          <Icon>
            <circle className="theme-icon-sun" cx="12" cy="12" r="4" />
            <path
              className="theme-icon-sun"
              d="M12 2v2M12 20v2m-7.07-15.07 1.41 1.41m11.32 11.32 1.41 1.41M2 12h2M20 12h2m-13.66 5.66-1.41 1.41M19.07 4.93l-1.41 1.41"
            />
            <path
              className="theme-icon-moon"
              d="M12 3a6 6 0 0 0 9 9 9 9 0 1 1-9-9Z"
            />
          </Icon>
        </button>
        <details
          className="topbar-menu"
          id="topbarMenu"
          ref={menuRoot}
          open={menuOpen}
          onToggle={(event) => setMenuOpen(event.currentTarget.open)}
        >
          <summary
            className="topbar-icon-btn"
            title="More"
            aria-label="More actions"
          >
            <Icon>
              <circle cx="5" cy="12" r="1" />
              <circle cx="12" cy="12" r="1" />
              <circle cx="19" cy="12" r="1" />
            </Icon>
          </summary>
          <div className="topbar-menu-items">
            <a href="/web-ui/context.html" target="_blank" rel="noopener">
              <Icon>
                <path d="M12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83Z" />
                <path d="m22 17.65-9.17 4.16a2 2 0 0 1-1.66 0L2 17.65" />
                <path d="m22 12.65-9.17 4.16a2 2 0 0 1-1.66 0L2 12.65" />
              </Icon>
              <span>Context</span>
            </a>
            <a href="/web-ui/memory.html" target="_blank" rel="noopener">
              <Icon>
                <path d="M12 2a7 7 0 0 0-7 7c0 3.2 1.9 5.4 3.5 7.1.7.8 1.3 1.5 1.7 2.3.2.4.5.9.8 1.6h2c.3-.7.6-1.2.8-1.6.4-.8 1-1.5 1.7-2.3C17.1 14.4 19 12.2 19 9a7 7 0 0 0-7-7Z" />
                <path d="M10 21h4" />
              </Icon>
              <span>Memory</span>
            </a>
            <hr />
            <button
              type="button"
              className="danger"
              onClick={() => void actions?.clear()}
            >
              <Icon>
                <path d="M3 12a9 9 0 1 0 9-9 9.75 9.75 0 0 0-6.74 2.74L3 8" />
                <path d="M3 3v5h5" />
              </Icon>
              <span>Clear session</span>
            </button>
            <button
              type="button"
              className="danger"
              onClick={() => void actions?.clear(true)}
            >
              <Icon>
                <path d="M3 6h18" />
                <path d="M19 6v14c0 1-1 2-2 2H7c-1 0-2-1-2-2V6" />
                <path d="M8 6V4c0-1 1-2 2-2h4c1 0 2 1 2 2v2" />
                <path d="M10 11v6M14 11v6" />
              </Icon>
              <span>Clear session &amp; memory</span>
            </button>
          </div>
        </details>
      </div>
    </header>
  );
}
