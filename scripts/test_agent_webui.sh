#!/usr/bin/env bash
# Keep Linux native npm bindings and generated artifacts out of the host tree.
set -euo pipefail
source_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
test_dir=$(mktemp -d)
trap 'rm -rf "${test_dir}"' EXIT
mkdir -p "${test_dir}/webui"
mkdir -p "${test_dir}/internal/agent/web_ui"
tar -C "${source_root}/src/agent/internal/agent/web_ui" -cf - . \
    | tar -C "${test_dir}/internal/agent/web_ui" -xf -
tar -C "${source_root}/src/agent/webui" --exclude=node_modules --exclude=coverage -cf - . \
    | tar -C "${test_dir}/webui" -xf -
cd "${test_dir}/webui"
npm ci --ignore-scripts --no-audit --no-fund
npm run check
for artifact in assets/app.js scripts/conversation_projection.js; do
    cmp "${test_dir}/internal/agent/web_ui/${artifact}" \
        "${source_root}/src/agent/internal/agent/web_ui/${artifact}"
done
