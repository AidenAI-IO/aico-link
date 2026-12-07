#!/bin/sh
# Container entrypoint for the Config Web live tests (run as root; the image
# provides python3 and /usr/local/bin/daemon, usually mounted by run.py).
# Mirrors docker/dev/entrypoint.sh: the Agent and Config Web run side by side
# so Config Web can report the apply state.
#   $1 = container  PC (Launcher) profile: settings that a PC Agent supports
#   $1 = board      board profile: adds configuration backup import/export
# /seed.toml becomes the starting agent.toml.
set -eu
agent_dir=/userdata/agent
mkdir -p "$agent_dir/log" "$agent_dir/memory" "$agent_dir/skill-state" "$agent_dir/cache" \
  /userdata/ota /userdata/system /run/aico /run/agent
[ -f "$agent_dir/agent.toml" ] || cp /seed.toml "$agent_dir/agent.toml"
: > /userdata/system/env
: > /userdata/wpa_supplicant.conf

# Like the aico-link Docker image: Classic (stt) voice needs on-device RKNN
# models and audio hardware that a container lacks. Config Web reports the same
# switch to the UI through AICO_CLASSIC_VOICE.
export AICO_CLASSIC_VOICE=0
daemon -dir "$agent_dir" -addr 127.0.0.1:8080 --classic-voice=false >"$agent_dir/log/agent.log" 2>&1 &

# A board routes provider traffic through its Wi-Fi proxy (127.0.0.1:18080);
# a container has none, so Config Web tests connect directly.
export AICO_WIFI_PROXY_ENABLED=0

if [ "$1" = container ]; then
  exec daemon config-web --container-agent --agent-url=http://127.0.0.1:8080 \
    --bind=0.0.0.0 --port=80 --config="$agent_dir/agent.toml"
fi
exec daemon config-web --bind=0.0.0.0 --port=80 --config="$agent_dir/agent.toml" \
  --wifi-config=/userdata/wpa_supplicant.conf --ota-state=/userdata/ota/state.json \
  --cmdline=/proc/cmdline --system-env=/userdata/system/env --storage-state=/run/aico/storage.state
