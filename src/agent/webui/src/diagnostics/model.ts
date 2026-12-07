import { queryAtom } from "../api/query";
import { readJSON } from "../api/polling";

export type InventoryItem = Record<string, unknown> & {
  id?: string;
  chunk_id?: string;
  title?: string;
  summary?: string;
  content?: string;
  status?: string;
  type?: string;
  memory_scope?: string;
  source?: string;
  session_id?: string;
  app_name?: string;
  user_goal?: string;
  created_at?: string;
  expires_at?: string;
  started_at?: string;
  tags?: string[];
  entities?: string[];
};
export function matchesQuery(item: InventoryItem, query: string) {
  const needle = query.trim().toLowerCase();
  return (
    !needle ||
    [
      item.id,
      item.chunk_id,
      item.type,
      item.status,
      item.title,
      item.summary,
      item.content,
      item.memory_scope,
      item.source,
      item.session_id,
      item.app_name,
      item.user_goal,
      ...(item.tags || []),
      ...(item.entities || []),
    ].some((value) =>
      String(value || "")
        .toLowerCase()
        .includes(needle),
    )
  );
}
export function shortTime(value?: string) {
  return (value || "").replace(
    /^(\d{4}-\d{2}-\d{2})T(\d{2}:\d{2}).*$/,
    "$1 $2",
  );
}
let memoryRevision = 0;
export const memoryAtom = queryAtom(async (signal) => {
  const started = performance.now();
  const plane = async (name: string) => {
    const result = await readJSON<{ items?: InventoryItem[] }>(
      `/api/memory/debug?plane=${name}`,
      signal,
    );
    return (result.items || []).map((item) => ({ ...item, _plane: name }));
  };
  const results = await Promise.allSettled([
    plane("long_term"),
    plane("temporary"),
    plane("device"),
    plane("chunks"),
    readJSON<{ episodes?: InventoryItem[] }>(
      "/api/episodes?limit=50",
      signal,
    ).then((data) => data.episodes || []),
  ]);
  const parts = results.map((result, index) =>
    result.status === "fulfilled"
      ? { items: result.value, error: "" }
      : {
          items: [] as InventoryItem[],
          error: String(
            `${["long_term", "temporary", "device", "chunks", "episodes"][index]}: ${
              result.reason instanceof Error
                ? result.reason.message
                : result.reason
            }`,
          ),
        },
  );
  const sections = [
    {
      items: [...parts[0].items, ...parts[1].items],
      error: [parts[0].error, parts[1].error].filter(Boolean).join(" · "),
    },
    ...parts.slice(2),
  ];
  return {
    sections,
    revision: ++memoryRevision,
    elapsed: Math.round(performance.now() - started),
  };
});

export interface ContextMessage {
  id?: string;
  role?: string;
  content?: string;
  tool_calls?: unknown;
  tool_results?: unknown;
  attachments?: Array<{ file_path?: string; mime_type?: string }>;
  usage?: {
    input_tokens?: number;
    output_tokens?: number;
    total_tokens?: number;
  };
}
export interface ContextDump {
  session_id?: string;
  messages?: ContextMessage[];
}
export const contextAtom = queryAtom((signal) =>
  readJSON<{ user?: ContextDump; backend?: ContextDump }>(
    "/api/context",
    signal,
  ),
);

export interface UTGSnapshot {
  platform: string;
  available: boolean;
  enabled: boolean;
  current_label?: string;
  has_recent_frame?: boolean;
  nodes: Array<{
    label: string;
    summary: string;
    samples: number;
    pitfall?: string;
  }>;
  edges: Array<{
    from: string;
    to: string;
    intent: string;
    successes: number;
    guide?: string;
  }>;
  intents: string[];
  tips: string[];
}
export const utgAtom = queryAtom((signal) =>
  readJSON<UTGSnapshot>("/api/debug/utg", signal),
);
