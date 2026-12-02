# Agent Web UI frontend

This package contains the React and Jotai layer for the Agent Web UI served on
port 8080. Vite writes the checked-in browser bundle to
`../internal/agent/web_ui/assets/app.js`; the Go Agent embeds that directory in
its binary.

The migration is intentionally incremental. One React root and Jotai provider
now own the application chrome, activity layer, composer, and shared UI state;
portals preserve the existing layout slots while avoiding independent React
trees. The existing protocol services under
`../internal/agent/web_ui/scripts/` continue to own streaming chat, voice, and
device communication while those modules are moved behind typed React hooks.
The bridge in `src/legacy.ts` is the only supported integration point for new
shared state during this transition.

## Development

Use the pinned Node.js toolchain from the repository test image:

```bash
npm ci
npm run check
```

`npm run check` runs TypeScript, ESLint, Prettier, Vitest, and the production
build. Commit source changes, `package-lock.json`, and the generated
`assets/app.js` together. The repository-level required check remains
`make check` from the repository root.
