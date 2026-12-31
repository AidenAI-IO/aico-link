#!/usr/bin/env bash
# Generate only the assets that the Go daemon embeds. Keep host node_modules
# separate from the Linux dependencies used by the build and test containers.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
agent="$root/src/agent"
output="$agent/internal/agent/web_ui/assets"
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
if [[ ${1:-} == --native ]]; then
    mkdir "$stage/webui"
    tar -C "$agent/webui" --exclude=node_modules --exclude=coverage -cf - . \
        | tar -C "$stage/webui" -xf -
    (
        cd "$stage/webui"
        npm ci --ignore-scripts --no-audit --no-fund --prefer-offline
        npm run build
    )
    assets="$stage/internal/agent/web_ui/assets"
else
    assets="$stage/assets"
    docker build --target agent-webui-assets --output "type=local,dest=$assets" \
        -f "$root/docker/dev/Dockerfile" "$root"
fi

# Replace the whole output so renamed worklets cannot survive a rebuild.
test -s "$assets/app.js"
rm -rf "$output"
mv "$assets" "$output"
