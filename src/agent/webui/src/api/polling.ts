export interface PollingOptions<T> {
  interval: number;
  timeout?: number;
  read(signal: AbortSignal): Promise<T>;
  sample(value: T): void;
  failed(): void;
  reset?(): void;
}

// Poll after completion, with one request per owner. Visibility changes create
// a new generation so even a transport that ignores abort cannot publish late.
export function startPolling<T>(options: PollingOptions<T>): () => void {
  let stopped = false;
  let generation = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let active: AbortController | null = null;

  async function refresh() {
    if (stopped || document.hidden || active) return;
    const controller = new AbortController();
    const started = generation;
    active = controller;
    const timeout = setTimeout(
      () => controller.abort(),
      options.timeout ?? 4000,
    );
    try {
      const value = await options.read(controller.signal);
      if (!stopped && generation === started && !controller.signal.aborted)
        options.sample(value);
    } catch {
      if (!stopped && generation === started) options.failed();
    } finally {
      clearTimeout(timeout);
      if (active === controller) active = null;
      if (!stopped && generation === started && !document.hidden)
        timer = setTimeout(refresh, options.interval);
    }
  }

  function visibility() {
    generation++;
    clearTimeout(timer);
    active?.abort();
    active = null;
    options.reset?.();
    if (!document.hidden) void refresh();
  }
  document.addEventListener("visibilitychange", visibility);
  void refresh();
  return () => {
    stopped = true;
    generation++;
    clearTimeout(timer);
    active?.abort();
    document.removeEventListener("visibilitychange", visibility);
  };
}

export async function readJSON<T>(
  url: string,
  signal: AbortSignal,
  options?: RequestInit,
): Promise<T> {
  const response = await fetch(url, { ...options, cache: "no-store", signal });
  if (!response.ok) throw new Error(`Request failed: ${response.status}`);
  return response.json() as Promise<T>;
}
