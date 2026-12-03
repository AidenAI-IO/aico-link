#!/usr/bin/env bash
# Only the latest gate run for this SHA owns its commit status. The workflow
# serializes runs for the SHA, including reruns of an older command.
# STATUS_CONTEXT selects the status (default baseline-gate; the Config Web
# baseline uses benchmark-config).
set -euo pipefail

state="$1"
description="$2"
context="${STATUS_CONTEXT:-baseline-gate}"
repo_url="$GITHUB_SERVER_URL/$GITHUB_REPOSITORY"
run_url="$repo_url/actions/runs/$GITHUB_RUN_ID"
latest_url="$(gh api "repos/$GITHUB_REPOSITORY/commits/$HEAD_SHA/status" \
  --jq ".statuses[] | select(.context == \"$context\") | .target_url // empty")"
latest_id="${latest_url#"$repo_url/actions/runs/"}"
if [[ "$latest_id" =~ ^[0-9]+$ && "$latest_id" != "$GITHUB_RUN_ID" ]]; then
  latest_number="$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$latest_id" --jq .run_number)"
  if (( latest_number > GITHUB_RUN_NUMBER )); then
    echo "A newer gate run owns the status for $HEAD_SHA."
    exit 0
  fi
fi

gh api "repos/$GITHUB_REPOSITORY/statuses/$HEAD_SHA" -f state="$state" \
  -f context="$context" -f target_url="$run_url" -f description="$description" >/dev/null
