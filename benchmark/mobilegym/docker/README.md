# MobileGym Docker Image

This directory contains the Dockerfile used by the active benchmark WebUI and
CLI service paths.

The supported entry points are:

```bash
cd benchmark
uv run python -m runner webui
uv run python -m runner start-mobilegym-env
```

Pass `--phone-api-url` to either command to run a host Bridge against an
[existing phone service](../README.md#option-3-connect-the-bridge-to-a-standalone-mobilegym-service).
This skips the simulator image and local web preview. The agent daemon keeps
its existing Docker workflow.

By default, both paths resolve the MobileGym repository from `.gitmodules` and the exact
commit from the firmware repository's MobileGym gitlink. They reuse the local
image only when its `io.aico.mobilegym.commit` label matches that commit;
otherwise they build `benchmark/mobilegym/docker/Dockerfile` with the
`mobilegym-base` target. The runner and daemon orchestration lives in
`benchmark/runner/webui.py`, `benchmark/runner/services.py`, and
`benchmark/docker/`.

Standalone MobileGym compose/test-runner files were removed because they used
the old `run_aico.py` flow and were no longer part of the WebUI or benchmark
CLI execution path.
