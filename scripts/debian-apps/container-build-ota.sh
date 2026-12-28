#!/usr/bin/env bash
set -euo pipefail

# Run from src/agent. Boot recovery must not depend on shared libraries from
# the slot being updated. Keep DNS and user lookups in Go as in the pure Go build.
CGO_ENABLED=1 CC=arm-linux-gnueabihf-gcc GOOS=linux GOARCH=arm GOARM=7 \
    go build -mod=readonly -trimpath -buildvcs=false -tags ota_native,netgo,osusergo \
    -ldflags "-s -w -buildid= -linkmode=external -extldflags=-static" \
    -o "$1" ./cmd/ota
