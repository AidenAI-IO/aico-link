# Config Web baseline

Checks the settings users change most often — model, STT/TTS, realtime voice
and configuration backup — without a board. A maintainer comments
`/benchmark config` on a pull request; the `Benchmark config` workflow then runs
these cases on the benchmark runner against the PR head, sets the
`benchmark-config` commit status and comments the result table. The workflow
can also be run by hand from the Actions page for a branch of this repository.

## How it runs

`run.py` starts throwaway containers from the benchmark daemon image
(`benchmark/docker/Dockerfile.agent-daemon*`, built from the tested commit with
the same cache as the benchmark suites). The image's `daemon` binary serves
Config Web next to the Agent (`serve.sh`):

| Container | Config Web profile | Cases |
| --- | --- | --- |
| `pc` | PC (Launcher) | A model, B STT/TTS, C realtime/mode, E common rules |
| `board-a` | board, seed config | D backup export/import |
| `board-b` | board, factory default (`docker/dev/agent.toml`) | D cross-board migration |

The PC Config Web only exposes model tests over HTTP, so STT/TTS run the same
`daemon config-test` command inside the container. TTS plays into
`fake_audio_service.py`, which stands in for the board's audio service and saves
the PCM, and the STT provider must transcribe it back (TTS → STT loopback).
`fixtures/stt_weather_zh.wav` is a fixed 16 kHz mono recording of
"今天天气很好，我们去公园散步吧。".

A run takes about three minutes. Containers carry the label
`aico-config-baseline=1` and are removed at the end.

## Seed configuration

The cases call real providers, so they need an `agent.toml` (grouped schema)
with working keys. It lives on the runner, never in GitHub:

```sh
install -d -m 700 ~/config-baseline
install -m 600 agent.toml ~/config-baseline/agent.toml
```

The repository variable `BENCHMARK_CONFIG_SEED` can point elsewhere. The seed
needs these records:

- model record `deepseek` (key) as the main model; models `deepseek-flash`
  and `deepseek-v4-pro` exist;
- a decision model that answers;
- STT selected with a working key (for example `tencent-asr`);
- TTS record `alicloud` with a working key (override with `--tts-provider`);
- realtime record `qwen` with a key.

Only `results.json` and `summary.md` are uploaded. Keys, configuration files and
Agent logs stay on the runner; key values are only compared, never printed.

## Results

| Result | Meaning | Effect |
| --- | --- | --- |
| `PASS` | The check passed | — |
| `FAIL` | A regression | Fails the run (`benchmark-config` status: failure) |
| `KNOWN` | Matches a tracked product bug in `KNOWN_ISSUES` (`run.py`) | Reported only; remove the entry once the case passes |
| `KEY` | Needs a saved key that the key preflight found unusable | Reported only |

Before the cases, `preflight.py` calls each saved provider once (main model,
decision model, STT, TTS). A rejected, expired or out-of-credit key is named at
the top of the summary and the PR comment, the cases that need it
(`CASE_NEEDS`) are marked `KEY`, and the status is `error` with the key name
instead of `failure`: the fix is to replace the key in the runner's seed, not
to change the pull request. Any `FAIL` still makes the run fail. Key values,
and the masked key tails some providers echo, are scrubbed from every message.

Run locally (Docker, an existing daemon image):

```sh
python3 benchmark/ci/config_baseline/run.py --image aico-agent-daemon:local \
  --seed ~/config-baseline/agent.toml --out /tmp/config-baseline
```

`--groups model,voice,mode,common,backup` selects case groups. The case list
and rationale are in the Config Web baseline case document.
