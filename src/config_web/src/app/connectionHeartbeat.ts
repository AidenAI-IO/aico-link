export const CONNECTION_HEARTBEAT_INTERVAL_MS = 1000;
export const CONNECTION_HEARTBEAT_TIMEOUT_MS = 1000;
export const CONNECTION_HEARTBEAT_FAILURES = 2;

export function startConnectionHeartbeat(
  publish: (connected: boolean) => void,
  probe: (signal: AbortSignal) => Promise<unknown> = (signal) =>
    fetch('/', { method: 'HEAD', cache: 'no-store', signal }),
) {
  let stopped = false;
  let failures = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let controller: AbortController | undefined;

  const schedule = () => {
    if (!stopped && !document.hidden) timer = setTimeout(run, CONNECTION_HEARTBEAT_INTERVAL_MS);
  };
  const run = async () => {
    if (stopped || document.hidden || controller) return;
    controller = new AbortController();
    const deadline = setTimeout(() => controller?.abort(), CONNECTION_HEARTBEAT_TIMEOUT_MS);
    try {
      await probe(controller.signal);
      failures = 0;
      publish(true);
    } catch {
      failures += 1;
      if (failures >= CONNECTION_HEARTBEAT_FAILURES) publish(false);
    } finally {
      clearTimeout(deadline);
      controller = undefined;
      schedule();
    }
  };
  const onVisibility = () => {
    clearTimeout(timer);
    if (document.hidden) controller?.abort();
    else void run();
  };

  void run();
  document.addEventListener('visibilitychange', onVisibility);
  return () => {
    stopped = true;
    clearTimeout(timer);
    controller?.abort();
    document.removeEventListener('visibilitychange', onVisibility);
  };
}
