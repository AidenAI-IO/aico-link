import type { Store } from "jotai/vanilla/store";
import { themeAtom, type Theme } from "./state";

const storageKey = "aico.webui.theme";

function storedTheme(): Theme | null {
  try {
    const value = localStorage.getItem(storageKey);
    return value === "light" || value === "dark" ? value : null;
  } catch {
    return null;
  }
}

function systemTheme(): Theme {
  return matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
}

function applyTheme(store: Store, theme: Theme): void {
  document.documentElement.dataset.theme = theme;
  store.set(themeAtom, theme);
}

export function initializeTheme(store: Store): () => void {
  const media = matchMedia("(prefers-color-scheme: light)");
  applyTheme(store, storedTheme() ?? systemTheme());

  const followSystem = () => {
    if (!storedTheme()) applyTheme(store, systemTheme());
  };
  const followStorage = (event: StorageEvent) => {
    if (event.key === storageKey)
      applyTheme(store, storedTheme() ?? systemTheme());
  };
  media.addEventListener("change", followSystem);
  window.addEventListener("storage", followStorage);
  return () => {
    media.removeEventListener("change", followSystem);
    window.removeEventListener("storage", followStorage);
  };
}

export function toggleTheme(store: Store): void {
  const next = store.get(themeAtom) === "light" ? "dark" : "light";
  try {
    localStorage.setItem(storageKey, next);
  } catch {
    // The in-memory atom still supports private browsing and disabled storage.
  }
  applyTheme(store, next);
}
