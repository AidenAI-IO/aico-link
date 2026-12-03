import { useEffect, useRef, useState } from "react";

// Finish the current CSS sweep before removing it when a run completes.
export function useBusySweep(busy: boolean) {
  const [sweeping, setSweeping] = useState(busy);
  const started = useRef(Date.now());
  useEffect(() => {
    if (busy) {
      if (!sweeping) {
        started.current = Date.now();
        setSweeping(true);
      }
      return;
    }
    if (!sweeping) return;
    const timeout = setTimeout(
      () => setSweeping(false),
      1800 - ((Date.now() - started.current) % 1800),
    );
    return () => clearTimeout(timeout);
  }, [busy, sweeping]);
  return sweeping;
}
