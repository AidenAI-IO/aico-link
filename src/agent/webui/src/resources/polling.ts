import type { ResourceSnapshot } from "./model";
import { readJSON, startPolling } from "../api/polling";

export interface ResourceEvents {
  pending?(): void;
  sample(snapshot: ResourceSnapshot): void;
  offline(): void;
  reset(): void;
}

export function startResourcePolling(events: ResourceEvents): () => void {
  return startPolling({
    interval: 1000,
    timeout: 2500,
    read: (signal) => readJSON<ResourceSnapshot>("/api/resources", signal),
    sample: (snapshot) => events.sample(snapshot ?? {}),
    pending: events.pending,
    failed: events.offline,
    reset: events.reset,
  });
}
