export interface MessageAttachment {
  kind: string;
  name?: string;
  mime_type?: string;
  data?: string;
  preview_url?: string;
  download_url?: string;
  transcript?: string;
}

export interface MessageUsage {
  input_tokens?: number;
  output_tokens?: number;
  total_tokens?: number;
}

// A finished task that needs the user. The row's status is "waiting",
// "answered" (by a button) or "closed" (in the conversation, or dropped).
export interface MessageTakeover {
  task_id: string;
  type: string;
  goal?: string;
  instruction?: string;
  options?: { id: string; label: string }[];
  answer?: string;
}

export interface ConversationMessage {
  id?: string;
  revision?: number;
  before_id?: string;
  type?: string;
  role?: string;
  request_id?: string;
  episode_id?: string;
  tool_text_key?: string;
  tool_name?: string;
  tool_call_id?: string;
  tool_input?: string;
  content?: string;
  reasoning_content?: string;
  timestamp?: string;
  source?: string;
  status?: string;
  attachments?: MessageAttachment[];
  usage?: MessageUsage;
  audio_file?: string;
  audio_duration_ms?: number;
  is_error?: boolean;
  tool_error?: unknown;
  card_id?: string;
  kind?: string;
  schema_version?: number;
  title?: string;
  locale?: string;
  data?: unknown;
  task_id?: string;
  takeover?: MessageTakeover;
  [key: string]: unknown;
}

export type ConversationItem =
  | { type: "tools"; key: string; messages: ConversationMessage[] }
  | { type: "message"; message: ConversationMessage };

export type ToolEntry =
  | {
      kind: "tool";
      key: string;
      call: ConversationMessage | null;
      result: ConversationMessage | null;
    }
  | { kind: "marker"; key: string; message: ConversationMessage };
