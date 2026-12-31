# Config Web live tests

Checks the settings users change most often — main model, STT/TTS, realtime
voice and configuration backup — against the real providers, without a board.
The `config-web-live` job in `.github/workflows/ci.yml` runs them like the
other test jobs: on pushes to `main` and on every pull request that is not
documentation-only. Fork pull requests have no secrets and skip the job.

## How it runs

CI builds the Agent `daemon` binary from the checkout and `run.py` mounts it
into throwaway `python:3.13-slim` containers; no image is built. The binary
serves Config Web next to the Agent (`serve.sh`):

| Container | Config Web profile | Cases |
| --- | --- | --- |
| `pc` | PC (Launcher) | A model, B STT/TTS, C realtime/mode, E common rules |
| `board-a` | board, seed configuration | D backup export/import |
| `board-b` | board, factory default (`docker/dev/agent.toml`) | D cross-board migration |

The PC Config Web only exposes model tests over HTTP, so STT/TTS run the same
`daemon config-test` command inside the container. TTS plays into
`fake_audio_service.py`, which stands in for the board's audio service and saves
the PCM, and the STT provider must transcribe it back (TTS → STT loopback).
`fixtures/stt_weather_zh.wav` is a fixed 16 kHz mono recording of
"今天天气很好，我们去公园散步吧。". Import format rejections (empty, malformed,
legacy flat, dangling references) are covered by the Go tests in
`src/agent/internal/configweb/configweb_test.go`, not here.

A run takes about 90 seconds. Containers carry the label
`aico-config-web-live=1` and are removed at the end.

## Keys and endpoints

`seed.template.toml` is the starting `agent.toml`. `run.py --seed-template`
fills its `${NAME}` placeholders from the environment, which the CI job takes
from repository secrets (keys) and variables (account IDs and endpoints). A
missing required value stops the run and names it.

| Name | Kind | Used for |
| --- | --- | --- |
| `CONFIG_WEB_DEEPSEEK_API_KEY` | secret | main model `deepseek` (`deepseek-flash`, `deepseek-v4-pro`) |
| `CONFIG_WEB_GEMINI_API_KEY` | secret | decision model (Gemini) |
| `CONFIG_WEB_TENCENT_ASR_SECRET_ID` | secret | STT `tencent-asr` |
| `CONFIG_WEB_TENCENT_ASR_SECRET_KEY` | secret | STT `tencent-asr` |
| `CONFIG_WEB_ALICLOUD_API_KEY` | secret | TTS `alicloud` |
| `CONFIG_WEB_QWEN_API_KEY` | secret | Qwen Live |
| `CONFIG_WEB_TENCENT_ASR_APP_ID` | variable | STT `tencent-asr` app ID |
| `CONFIG_WEB_TENCENT_ASR_REGION` | variable, optional | default `ap-guangzhou` |
| `CONFIG_WEB_ALICLOUD_TTS_MODEL` | variable, optional | default `qwen3-tts-flash-realtime` |
| `CONFIG_WEB_QWEN_WORKSPACE_ID` | variable, optional | Beijing workspace ID; defaults to `ws-config-web-test` for mode switching only |
| `CONFIG_WEB_QWEN_LIVE_ENDPOINT` | variable, optional | custom Qwen Live WebSocket endpoint |

Group C validates the saved Qwen route, rejects a missing route or key, and
switches modes. It does not open a Qwen voice session. The fixture workspace
is not a production default or a test of provider connectivity.

Only `results.json`, `summary.txt` and `key_problems.json` are uploaded; the
rendered configuration and Agent logs are not. Key values, and the masked key
tails some providers echo, are scrubbed from every message.

## Results

| Result | Meaning | Effect |
| --- | --- | --- |
| `PASS` | The check passed | — |
| `FAIL` | A regression | Fails the job |
| `KNOWN` | Matches a tracked product bug in `KNOWN_ISSUES` (`run.py`) | Reported only; remove the entry once the case passes |
| `KEY` | Needs a key that the key preflight found unusable | Fails the job with a key error |

Before the cases, `preflight.py` calls each provider once (main model,
decision model, STT; TTS is checked by B-03). Cases reuse those responses, and
provider calls are retried once on a timeout, 5xx or rate limit. A rejected,
expired or out-of-credit key marks the cases that need it (`CASE_NEEDS`) as
`KEY` instead of `FAIL`. Wrong-key cases pass only when the provider rejects
the key, not on any failure.

Output follows the other CI jobs: `Successful in 86s` when everything passed;
otherwise a headline such as `Failed in 86s: 2 failed, 26 passed` and one line
per problem, for example
`KEY  model: update CONFIG_WEB_DEEPSEEK_API_KEY (deepseek: API error 401 …)` or
`FAIL A-07 live model catalog: source=fallback …`. Known issues appear only in
`results.json`.

## Running locally

With Docker and Go, from the repository root (export the `CONFIG_WEB_*` values
first; use `GOARCH=arm64` on Apple silicon):

```sh
bash scripts/build-agent-webui.sh
(cd src/agent && CGO_ENABLED=0 GOOS=linux go build -trimpath -o /tmp/daemon ./cmd/daemon)
python3 tests/config_web_live/run.py --daemon-binary /tmp/daemon \
  --seed-template tests/config_web_live/seed.template.toml --out /tmp/config-web-live
```

`--seed PATH` takes a finished `agent.toml` instead of the template, and
`--groups model,voice,mode,common,backup` selects case groups. Python 3.11 or
later is required.
