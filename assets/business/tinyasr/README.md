# TinyASR Classic deployment inputs (RV1106, ARM hard float)

The business package installs `tinyasr_helper`, `librknnmrt.so`,
`LICENSE.tinyasr` and `models/` together in `/usr/lib/aico/`. The helper
uses `$ORIGIN` for the private runtime. It does not replace the system
runtime or the static 2.3.2 runtime in the other audio helpers.

- Aico TinyASR `b211ca6fbef50f40b05a1351c84dbfcd899a4537`, built with
  Rust 1.95.0 for `armv7-unknown-linux-gnueabihf`
  and [Aico VAD](https://github.com/AidenAI-IO/aico-vad/tree/2c180495f14dcf95c938363e0cf43f8c148aaf41)
  for the `CLASSIC 1` protocol. The Agent supplies the Silero model and weights.
- [TinyASR](https://github.com/dkaraush/tinyasr/tree/c2e03f26442ab2e4b9e14c3919a85eede2f86d84)
  and [Telegram Chinese weights](https://huggingface.co/TelegramMessenger/TinyASR/tree/0b8ad96c026b90e3d47e20fa2b3d7b0c87a68239)
  (Apache 2.0, see `LICENSE.tinyasr`). Aico modified the loader, streaming
  decoder and kernels for hybrid CPU/NPU execution. The apps build downloads
  the pinned `zh.tzf.gz` and stages the unmodified `models/zh.tzf`.
- The INT16 frontend, 15 INT8 encoder layers and INT8 joiner were converted
  from the same float32 checkpoint with RKNN Toolkit2 2.5.0, calibrated with
  `stt_weather_zh.wav`, `session_idle.zh-CN.wav` and `tts-unavailable.zh-CN.wav`.
  See `tinyasr/README.md` in the firmware repository for rebuild instructions.
- [Rockchip Mini Runtime 2.5.0](https://github.com/airockchip/rknn-toolkit2/tree/2c723177a94fac65cbc036d722907ddbc91980cf/rknpu2/runtime/Linux/librknn_api)
  (`armhf/librknnmrt.so`, Git blob `99b78f9dacd63559120228feb59437c4a6c99231`).
  Rockchip copyright and upstream terms apply.
