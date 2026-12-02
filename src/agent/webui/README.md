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
The bridge in `src/legacy.ts` connects protocol updates to Jotai without watching
the document for mutations. The remaining `projectedMessages` global is an
accessor for `conversationAtom`, so history, live transport updates, and React
share one array. Pure identity, deduplication, grouping, and reconciliation live
in `src/conversation/`; the build also generates the dependency-free classic
`scripts/conversation_projection.js` entry used by the protocol regression tests.

Hardware resources are fully rendered by React from `resourcesAtom`. Its first
subscriber starts one polling loop and its last subscriber stops it. Visibility
changes abort pending requests and reset CPU/network sampling. The resource
model and polling tests replace the previous fake-DOM script tests.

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

The Docker web suite copies this package to a temporary directory and verifies
that its regenerated embedded artifacts match the committed files. It does not
replace the host's platform-specific `node_modules`.
