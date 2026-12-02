import { defineConfig } from "vite";
import { resolve } from "node:path";

// Keep the classic protocol scripts and their Node regression harness on the
// same reducer as the React app. This compatibility artifact has no runtime
// dependencies and can be removed when those scripts are migrated.
export default defineConfig({
  build: {
    emptyOutDir: false,
    minify: false,
    outDir: resolve(import.meta.dirname, "../internal/agent/web_ui/scripts"),
    lib: {
      entry: resolve(import.meta.dirname, "src/conversation/compat.ts"),
      formats: ["iife"],
      name: "AicoConversation",
      fileName: () => "conversation_projection.js",
    },
    rolldownOptions: {
      output: {
        banner:
          "// Generated from src/agent/webui/src/conversation/compat.ts. Run npm run build in src/agent/webui.",
        footer:
          "var { messageIdentity, isControlMessage, assistantMessageForToolCall, isContextMarkerMessage, isToolMessage, startsUserTurnContext, groupConversationItems, toolGroupEntries, contextMarkerAnchorIndex, projectConversationMessages, parseMarkdown, parseMarkdownInline, safeMarkdownUrl, splitSpeechText, createStreamingTextReveal } = AicoConversation;",
      },
    },
  },
});
