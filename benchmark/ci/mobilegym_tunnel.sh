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
# No private key on disk or in the checkout that the gate is about to replace.
socket="$dir/control"
cleanup() {
  if [[ -n "${agent_pid:-}" ]]; then
    kill "$agent_pid" 2>/dev/null || true
  fi
  rm -f "$dir/identity.pub" "$dir/known_hosts" "$dir/stop" "$dir/agent" "$dir/control"
  rmdir "$dir" 2>/dev/null || true
}
trap cleanup EXIT
printf '%s\n' "$MOBILEGYM_SSH_KNOWN_HOSTS" > "$dir/known_hosts"
private_key=$MOBILEGYM_SSH_KEY
unset MOBILEGYM_SSH_KEY MOBILEGYM_SSH_KNOWN_HOSTS
export SSH_AUTH_SOCK="$dir/agent"
ssh-agent -D -a "$SSH_AUTH_SOCK" </dev/null >/dev/null 2>&1 &
agent_pid=$!
for ((attempt=0; attempt<50; attempt++)); do
  [[ -S "$SSH_AUTH_SOCK" ]] && break
  sleep 0.1
done
printf '%s\n' "$private_key" | ssh-add -q -
unset private_key
ssh-add -L > "$dir/identity.pub"
port=$(python3 -c 'import socket
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])')
url="http://127.0.0.1:$port"
forward() {
  exec ssh -F /dev/null -MNT -S "$socket" -i "$dir/identity.pub" \
    -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes \
    -o UserKnownHostsFile="$dir/known_hosts" -o GlobalKnownHostsFile=/dev/null \
    -o ConnectTimeout=15 -o ConnectionAttempts=2 -o ExitOnForwardFailure=yes \
    -o ServerAliveInterval=10 -o ServerAliveCountMax=3 \
    -L "127.0.0.1:$port:127.0.0.1:9090" "mg-benchmark@$host"
}
# The supervisor owns the same port for the entire job. It has no dependency
# on the checkout after startup. Check for shutdown even during reconnects.
supervise() {
  cd "$dir"
  trap cleanup EXIT
  trap 'if [[ -n "${child:-}" ]]; then kill "$child" 2>/dev/null || true; fi; exit 0' TERM INT
  while [[ ! -e stop ]]; do
    rm -f "$socket"
    forward &
    child=$!
    while kill -0 "$child" 2>/dev/null; do
      if [[ -e stop ]]; then
        kill "$child" 2>/dev/null || true
        break
      fi
      sleep 1
    done
    wait "$child" || true
    unset child
    [[ -e stop ]] || sleep 2
  done
  # Bash 3.2 skips the EXIT trap on implicit return from a background function.
  exit 0
}
abort_startup() {
  # The supervisor may have died before installing its own cleanup trap.
  touch "$dir/stop" 2>/dev/null || true
  wait "$supervisor" || true
  cleanup
  wait "$agent_pid" || true
}
supervise </dev/null >/dev/null 2>&1 &
supervisor=$!
trap abort_startup EXIT
for ((attempt=0; attempt<45; attempt++)); do
  kill -0 "$supervisor" 2>/dev/null || break
  if [[ -S "$socket" ]] && curl --noproxy '*' -fs --max-time 3 "$url/health" && kill -0 "$supervisor" 2>/dev/null; then
    echo
    echo "url=$url" >> "$GITHUB_OUTPUT"
    echo "stop=$dir/stop" >> "$GITHUB_OUTPUT"
    trap - EXIT
    exit 0
  fi
  sleep 1
done
echo "::error::Could not establish a healthy MobileGym tunnel"
exit 1
