export interface PollingOptions<T> {
  interval: number | null;
  timeout?: number;
  // A paginated read can start a fresh timeout for its next request
  // without losing the signal that cancels the whole refresh.
  read(signal: AbortSignal, resetTimeout: () => void): Promise<T>;
  sample(value: T): void;
  failed(error: unknown): void;
  pending?(): void;
  reset?(): void;
}

// Poll after completion, with one request per owner. Visibility changes create
// a new generation so even a transport that ignores abort cannot publish late.
export function startPolling<T>(options: PollingOptions<T>) {
  let stopped = false;
  let generation = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let active: AbortController | null = null;

  async function refresh() {
    if (stopped || document.hidden || active) return;
    const controller = new AbortController();
    const started = generation;
    active = controller;
    let timeout: ReturnType<typeof setTimeout> | undefined;
    function resetTimeout() {
      clearTimeout(timeout);
      timeout = setTimeout(() => controller.abort(), options.timeout ?? 4000);
    }
    resetTimeout();
    try {
      options.pending?.();
      const value = await options.read(controller.signal, resetTimeout);
      if (!stopped && generation === started && !controller.signal.aborted)
        options.sample(value);
    } catch (error) {
      if (!stopped && generation === started) options.failed(error);
    } finally {
      clearTimeout(timeout);
      if (active === controller) active = null;
      if (
        !stopped &&
        generation === started &&
        !document.hidden &&
        options.interval !== null
      )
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
  const stop = () => {
    stopped = true;
    generation++;
    clearTimeout(timer);
    active?.abort();
    document.removeEventListener("visibilitychange", visibility);
  };
  return Object.assign(stop, { refresh: visibility });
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
