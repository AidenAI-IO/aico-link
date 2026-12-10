import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";
import { resolve } from "node:path";

export default defineConfig({
  // The daemon serves the build output under /web-ui/assets/.
  base: "/web-ui/assets/",
  plugins: [react()],
  define: {
    "process.env.NODE_ENV": JSON.stringify("production"),
  },
  test: {
    environment: "jsdom",
    setupFiles: ["./src/test-setup.ts"],
  },
  build: {
    emptyOutDir: true,
    outDir: resolve(import.meta.dirname, "../internal/agent/web_ui/assets"),
    lib: {
      entry: resolve(import.meta.dirname, "src/main.tsx"),
      formats: ["iife"],
      name: "AicoAgentWebUI",
      cssFileName: "app",
      fileName: () => "app.js",
    },
  },
});
