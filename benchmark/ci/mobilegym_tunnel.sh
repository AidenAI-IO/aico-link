#!/usr/bin/env bash
# Only the runner-side bridge needs this connection. The agent uses the bridge.
set -euo pipefail
umask 077
: "${MOBILEGYM_SSH_KEY:?Configure the MobileGym tunnel key or a direct API URL}"
: "${MOBILEGYM_SSH_KNOWN_HOSTS:?Pin the MobileGym SSH host key}"
read -r host algorithm _ <<< "$MOBILEGYM_SSH_KNOWN_HOSTS"
[[ "$host" =~ ^[a-zA-Z0-9][a-zA-Z0-9.-]*$ && "$algorithm" == ssh-ed25519 ]] || {
  echo "::error::Expected one host and its ssh-ed25519 key"
  exit 1
}
echo "::add-mask::$host"
dir=$(mktemp -d /tmp/mobilegym.XXXXXXXX)
trap 'rm -f "$dir/key" "$dir/known_hosts"; rmdir "$dir" 2>/dev/null || true' EXIT
printf '%s\n' "$MOBILEGYM_SSH_KEY" > "$dir/key"
printf '%s\n' "$MOBILEGYM_SSH_KNOWN_HOSTS" > "$dir/known_hosts"
unset MOBILEGYM_SSH_KEY MOBILEGYM_SSH_KNOWN_HOSTS
port=$(python3 -c 'import socket
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])')
# Keep the control socket outside the checkout. The gate checks out the PR next.
socket="$dir/control"
echo "socket=$socket" >> "$GITHUB_OUTPUT"
ssh -F /dev/null -fMNT -S "$socket" -i "$dir/key" \
  -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes \
  -o UserKnownHostsFile="$dir/known_hosts" -o GlobalKnownHostsFile=/dev/null \
  -o ConnectTimeout=15 -o ConnectionAttempts=2 -o ExitOnForwardFailure=yes \
  -o ServerAliveInterval=20 -o ServerAliveCountMax=3 \
  -L "127.0.0.1:$port:127.0.0.1:9090" "mg-benchmark@$host"
url="http://127.0.0.1:$port"
curl --noproxy '*' -fsS --max-time 10 "$url/health"
echo
echo "url=$url" >> "$GITHUB_OUTPUT"
