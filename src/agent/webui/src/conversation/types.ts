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
  tool_input?: string;
  content?: string;
  reasoning_content?: string;
  timestamp?: string;
  source?: string;
  [key: string]: unknown;
}

export type ConversationAction =
  | { type: "history"; messages: ConversationMessage[] }
  | { type: "remove"; key: string }
  | { type: "final"; message: ConversationMessage }
  | { type: "live"; message: ConversationMessage; beforeRequestId?: string };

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
