import type { ResourceSnapshot } from "./model";

export interface ResourceEvents {
  sample(snapshot: ResourceSnapshot): void;
  offline(): void;
  reset(): void;
}

// One owner for all subscribers. Hiding the tab or unmounting aborts both the
// response and its body; a late response cannot publish into a later session.
export function startResourcePolling(events: ResourceEvents): () => void {
  let stopped = false;
  let generation = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let active: AbortController | null = null;

  async function refresh() {
    if (stopped || document.hidden || active) return;
    const controller = new AbortController();
    active = controller;
    const started = generation;
    const timeout = setTimeout(() => controller.abort(), 2500);
    try {
      const response = await fetch("/api/resources", {
        cache: "no-store",
        signal: controller.signal,
      });
      if (!response.ok) throw new Error("Resource request failed");
      const snapshot: ResourceSnapshot = await response.json();
      if (!stopped && started === generation && !controller.signal.aborted)
        events.sample(snapshot ?? {});
    } catch {
      if (!stopped && started === generation) events.offline();
    } finally {
      clearTimeout(timeout);
      if (active === controller) active = null;
      if (!stopped && started === generation && !document.hidden)
        timer = setTimeout(refresh, 1000);
    }
  }

  function visibilityChanged() {
    generation++;
    clearTimeout(timer);
    active?.abort();
    active = null;
    events.reset();
    if (!document.hidden) void refresh();
  }

  document.addEventListener("visibilitychange", visibilityChanged);
  void refresh();
  return () => {
    stopped = true;
    generation++;
    clearTimeout(timer);
    active?.abort();
    document.removeEventListener("visibilitychange", visibilityChanged);
  };
}
