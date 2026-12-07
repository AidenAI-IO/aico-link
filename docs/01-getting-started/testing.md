---
sidebar_position: 7
---

# Testing and Validation

## Docker Test Entry Point

The host is only used as a Docker client. The compiler, test runners, Python
packages, Node.js, Go toolchain, and ARM cross compiler are supplied by the
pinned `docker/test/Dockerfile` image.

For local iterations, run the **quick feedback** profile:

```bash
make check
```

It runs shared contracts, C++ host tests (the `aico_tests` target), Go format/vet
and focused contract tests, Web tests, and a small benchmark sample plus SkillOpt.
It intentionally does **not** run every Go test, all 879 benchmark cases, the
long-running shell/release tests, or the 30-second CTest watchdog check.
It is not a substitute for the full test gate. Before merging, run:

```bash
make check-full
```

CI skips its test jobs on PRs limited to `docs/`, `docs-zh/`, and the root
`README.md` and `AGENTS.md` files. Other PRs and pushes to `main` run the same
full manifest as `make check-full` in parallel across the host, agent, and
benchmark jobs. The `manifest-tests` check requires every shard to pass.
`make test` is also an alias for the full check. To run one suite while
iterating, use `bash scripts/run_tests_in_docker.sh --suite go-unit` (or another
name from `bash scripts/run_tests_in_docker.sh --list`). All commands still run
inside the same Docker test image.

Docker-backed package tests that need the host Docker socket are explicit and
separate from the normal manifest because the socket grants access to the
Docker daemon:

```bash
make check-docker
```

The Linux CI runner additionally uses `--docker-socket --host-network` to run
`docker-sandbox-smoke` inside the test image. These options are explicit and
not part of local `make check` or `make check-full`.

The `config-web-live` CI job checks the Config Web settings users change most
(main model, STT/TTS, realtime voice, configuration backup) against real
providers, with keys from `CONFIG_WEB_*` repository secrets. It builds the
Agent `daemon` binary and runs [`tests/config_web_live`](../../tests/config_web_live/README.md)
in throwaway containers, with no board. Like the other test jobs it runs on
pushes to `main` and on every PR that is not documentation-only; fork PRs have
no secrets and skip it. A rejected or exhausted key is reported as a key
problem, not as a test failure.

The suite list and quick commands live in [`tests/test-manifest.yaml`](../../tests/test-manifest.yaml).
A selected required suite with a missing dependency or an unexpected skip fails
the runner. The JSON result at `output/test-summary.json` records the profile
and the suites actually executed. CI uploads one summary per shard, with the
shard name appended to the artifact name.

The production cross-build smoke test uses the vendored `pico-sdk/` sources
and requires the pinned RKNN archive. The Docker smoke runner downloads and
checksums the pinned OpenCV-Mobile source when it is not already cached:

```bash
make check-production
```

Tests cover UDS messaging, Frame Service protocol, Audio Service protocol, Ring Buffer, system environment parsing and generation, RK628 HDMI modes, image processing, and other modules.

## Frame Service Validation

After the service is running:

```bash
frame_service_cli --socket /run/frame_service/frame_service.sock health
frame_service_cli --socket /run/frame_service/frame_service.sock screenshot --out /tmp/screenshot.bmp
frame_service_cli --socket /run/frame_service/frame_service.sock latest-frame --out /tmp/frame.raw
frame_service_cli --socket /run/frame_service/frame_service.sock list-frames
```

For temporary service execution on development machines, the default socket is `/tmp/frame_service.sock`:

```bash
/usr/lib/aico/frame_service --socket /tmp/frame_service.sock
frame_service_cli --socket /tmp/frame_service.sock health
```

## Audio Service Validation

```bash
audio_service_cli --socket /run/audio_service/audio_service.sock health
audio_service_cli --socket /run/audio_service/audio_service.sock get-volume
audio_service_cli --socket /run/audio_service/audio_service.sock set-volume --volume 80
```

Record to PCM:

```bash
audio_service_cli --socket /run/audio_service/audio_service.sock record-stream --seconds 3 > /tmp/record.pcm
```

Play PCM:

```bash
cat /tmp/record.pcm | audio_service_cli --socket /run/audio_service/audio_service.sock play-stream --rate 16000 --ch 1 --bits 16
```

## USB HID Validation

`example_usb_hid` is not part of the device image. Build it with
`scripts/debian-apps/build-apps.sh all` and copy it to the device temporarily:

```bash
scp output/debian-apps/apps/bin/example_usb_hid root@<device-ip>:/userdata/example_usb_hid
```

Then run it on the device by its copied path:

```bash
sudo /userdata/example_usb_hid setup composite
sudo /userdata/example_usb_hid keyboard tap ENTER
sudo /userdata/example_usb_hid keyboard text "hello from pico"
sudo /userdata/example_usb_hid touch click 16000 16000
```

Remove the copy with `sudo rm /userdata/example_usb_hid` when the test is
complete.

## Agent Validation

Check the service on the device:

```bash
systemctl status aico-agent.service --no-pager
```

The Agent Web UI is available in every input mode. Open:

```text
http://<device-ip>:8080
```

Tool API:

```bash
curl http://<device-ip>:8080/api/tools
curl -X POST http://<device-ip>:8080/api/tools/shell \
  -H 'Content-Type: application/json' \
  -d '{"input":{"command":"pwd"}}'
```

The live Anthropic relay test requires `AICO_RELAY_BASE_URL` and
`AICO_RELAY_AUTH_TOKEN`; `AICO_RELAY_MODEL` optionally overrides its model.
It does not use the shell's `ANTHROPIC_*` variables, so credentials used by
development tools do not automatically enable this test. The visual coordinate
evaluation uses the same relay credentials and requires `AICO_VISUAL_LIVE=1`,
`AICO_VISUAL_MODEL` (the model to evaluate), and `AICO_VISUAL_RESULTS` (the output
directory for evaluation results). Both tests send the relay token as Bearer auth.
Anthropic model requests send `User-Agent: Claude Code`.

## Audio Model Roundtrip Script

`scripts/test_audio_roundtrip.sh` is used to generate audio via OpenRouter audio model, then send the audio back as input for recognition:

```bash
export OPENROUTER_KEY=sk-or-...
./scripts/test_audio_roundtrip.sh
```

Optionally set proxy:

```bash
export HTTP_PROXY=http://127.0.0.1:7890
export HTTPS_PROXY=http://127.0.0.1:7890
```
