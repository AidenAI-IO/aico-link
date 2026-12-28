---
sidebar_position: 5
---

# Audio Service：音频录制与播放服务

`audio_service` 是一个常驻运行的 C++ 服务，提供录音、播放和音量控制能力。Go Agent 的设备语音管线和 `audio_volume` 工具通过 Unix 域 socket 调用该服务。

## 默认参数

| 参数 | 默认值 |
| --- | --- |
| Socket | `/run/audio_service/audio_service.sock` |
| 日志 | `/var/log/audio_service/audio_service.log` |
| 二进制文件 | `/usr/lib/aico/audio_service` |
| 音量状态文件 | `/userdata/audio_service/playback_volume` |

## 命令行参数

```text
audio_service [--socket PATH] [--volume-state PATH]
```

| 参数 | 说明 |
| --- | --- |
| `--socket PATH` | 服务通信使用的 Unix 域 socket 路径 |
| `--volume-state PATH` | 用于在重启后保留播放音量的持久化文件路径；默认为 `/userdata/audio_service/playback_volume` |

在开发过程中直接运行时，它同样默认使用 `/run/audio_service/audio_service.sock`，可以通过参数或环境变量覆盖：

```bash
AUDIO_SERVICE_SOCKET=/tmp/audio_service.sock /usr/lib/aico/audio_service
/usr/lib/aico/audio_service --socket /tmp/audio_service.sock
```

## 启动

```bash
systemctl start aico-audio.service
systemctl status aico-audio.service --no-pager
systemctl restart aico-audio.service
```

## CLI

```text
audio_service_cli [--socket PATH] <command>

Commands:
  health
  record-stream [--seconds N]
  play-stream [--rate N] [--ch N] [--bits N]
  get-volume
  set-volume --volume N
```

示例：

```bash
audio_service_cli --socket /run/audio_service/audio_service.sock health
audio_service_cli --socket /run/audio_service/audio_service.sock get-volume
audio_service_cli --socket /run/audio_service/audio_service.sock set-volume --volume 80
```

录音：

```bash
audio_service_cli --socket /run/audio_service/audio_service.sock record-stream --seconds 3 > /tmp/record.pcm
```

播放：

```bash
cat /tmp/record.pcm | audio_service_cli --socket /run/audio_service/audio_service.sock play-stream --rate 16000 --ch 1 --bits 16
```

## Agent 配置

```toml
[voice_settings.classic.audio]
socket = "/run/audio_service/audio_service.sock"
sample_rate = 16000
channels = 1
bit_width = 16
mic_sensitivity = "low"
```

在语音模式下，Agent 使用音频服务完成以下步骤：

1. 启动录音会话；
2. 读取 PCM 数据块；
3. 使用 RKNN Silero VAD 检测语音边界；
4. 需要播放时，启动播放会话并写入 PCM。

每次打开或重新初始化麦克风时，录音服务都会在开启采集之前通过 ALSA 设置并回读 RV1106 左右声道的两项增益：`ADC MIC` 为 `3`（+12 dB），`ADC ALC` 为 `10`。深度休眠可能使麦克风前置放大器的增益重置为 `0`，此时即使 ALC 回读正常，采集到的 PCM 也可能只有很大的直流偏移而没有人声。写入或回读校验失败时会停止初始化。

三档灵敏度的 ALC 增益均使用 `10`，而不是开机时的 `26`。模拟增益过高会导致板载扬声器的回声在进入 VQE 之前就被削波，与数字参考信号相比产生失真，可能触发回声消除器重置。由于随时可能开始播放，即使在两次回复之间也保持 ADC 设置不变。

VQE 处理后，低（默认）、中、高三档分别将 PCM16 样本放大 8、16、32 倍，超出 PCM16 范围时做饱和处理。这样能恢复原来 `22`/`26`/`30` 三档 ADC 设置的标称增益（每步 1.5 dB）。这不是按距离过滤人声；近处轻声说话的音量也会降低。

要验证休眠恢复，请双击唤醒处于深度休眠的板子，在首次录音期间检查以下控制值，并在 `/var/log/audio_service/audio_service.log` 中确认 `mic_gain_verified` 包含 `alc=10 mic=3`：

```bash
amixer -c rv1106acodec sget 'ADC MIC Left Gain'
amixer -c rv1106acodec sget 'ADC MIC Right Gain'
amixer -c rv1106acodec sget 'ADC ALC Left'
amixer -c rv1106acodec sget 'ADC ALC Right'
```

## 对比板端麦克风录音

在 Agent Web UI 中打开 **Debug → Microphone**（`/debug#microphone`），选择模式，
点击 **Start recording** 开始录音，再点击 **Stop recording** 或等待 60 秒自动停止。
两种模式均以 16 kHz 单声道 PCM16 录制。可在浏览器中试听每种模式的最新录音，
也可在离开该标签页前点击 **Download WAV** 下载。Agent 不使用浏览器麦克风，
不会把音频发送给 STT，也不会在板端保存录音文件。

- **Processed** 走正常语音处理链路，包括 VQE/AEC 和配置的麦克风灵敏度增益。
- **Raw** 直接提取 ADC 麦克风通道，不混入数字播放参考信号，跳过 VQE/AEC 和数字增益，
  因此音量可能明显偏低。两种模式使用相同的前置放大器和 ALC 增益设置。

请同时更新 Agent 和 `audio_service`。`start_debug_recording` 套接字操作接收 `mode`
（`processed` 或 `raw`），不会抢占已有录音。请先结束正在进行的语音会话。
录音过程中离开该标签页会取消录音。

## 采集语音处理（VQE）

除原始调试录音外，录音会话都会启用由 `/usr/share/aico/audio/config_aivqe.json`
（`overlay-debian/usr/share/aico/audio/config_aivqe.json`）配置的 Rockchip VQE 管线。
AEC 使用播放通路的数字回环作为参考信号。其他已启用的阶段包括残余回声抑制（`aes`）、
降噪（`anr`）和去混响（`dereverb`）。

该文件中的若干设置针对板载麦克风的采集质量进行了调优：

- `aes.thd_flag` 开启谐波回声抑制，处理板载扬声器产生的失真。为保留播放期间的近端人声，硬抑制保持关闭。
- `howl` 已禁用。设备从不会通过扬声器实时回放麦克风声音，而在扬声器静音时，
  该阶段会引入稳态音调（约 2.4、4.0、5.6 和 7.2 kHz），并将底噪抬高约 25 dB。
- `anr.fGmin` 为 `0.2`（约 -14 dB），而不是 `0.01`。更低的下限会把背景声压成数字静音，
  并切掉较弱的音节和词尾。
- 默认关闭自动增益控制（`agc`），避免 VQE 在说话停顿时放大背景人声。
  可通过 `mic_sensitivity` 调整 VQE 处理后的固定增益。

请同时部署配套的 `config_aivqe.json` 和 `audio_service`。VQE 配置随基础 rootfs 发布，
仅更新业务包不会改变设备上的回声抑制和 AGC 设置。

在板上验证回声时，先启动 `record-stream`，再启动 `play-stream`，等播放队列排空后再结束录音。
使用包含停顿的已知语音片段，固定扬声器音量和麦克风灵敏度，第一轮保持环境安静。
将每句话开头的 300 ms 和整段录音分别与空闲底噪比较，并检查音频服务日志中是否有
`echo canceller` 重置警告。再请人在播放期间说话并重复测试：如果近端人声也被抑制，
就不能认定回声测试通过。CLI 省略 `mic_sensitivity`，因此还需通过 Agent 验证中档和高档。

## 经过处理的录音

对于 16 或 24 kHz 的单声道 PCM16，服务以 16 kHz 采集并使用 Rockchip VQE 降噪和回声消除。
服务将音频转换为请求的采样率，应用麦克风灵敏度增益后将 PCM 排队发送。采集循环不提交神经网络推理任务。

`stop_recording` 会请求关闭采集；客户端必须持续读取直到收到 `end_of_stream`，才能关闭会话。
CLI 会将最后这段 PCM 写到 stdout，Agent 则会在完成流式 STT 之前以及在回退的 WAV/音频归档中包含它。
缺少 EOF 会被报告为排空（drain）错误，而不是静默接受被截断的录音。

## 播放响度均一化

`audio_service` 在将单声道或双声道 PCM16 送入播放器前，将语音的均方根（RMS）电平向 -9 dBFS 调整。
这适用于所有经过音频服务的设备播放，包括流式 TTS、实时语音回复、提示音和 `play-stream`。
其他采样格式原样透传。该处理不改变用户设置的音量或麦克风增益。

每个会话独立按 20 毫秒的窗口测量电平，不受服务商分包大小影响，流结束时也会播放最后不足一个窗口的音频。
语音变响时快速降低增益，变轻时缓慢恢复；电平低于 -50 dBFS 时暂停调整，避免在停顿期间不断提高增益。
两个声道共用同一增益，最多放大 8 倍，并根据峰值进一步限制增益，避免削波。因此，原始音量极低或峰值突出的音频可能仍低于目标电平。

在板上验证时，固定扬声器音量，用 `play-stream` 分别播放同一段语音的两个不同输入电平版本。
除整体响度外，也要比较首个音节、停顿和词尾。

## 音量

`audio_service` 对外提供 `0..100` 的逻辑音量。底层设备的最大音量可以通过以下命令初始化：

```bash
scripts/board/setup_audio_volume.sh
```

详情参见[音量初始化与调整](../08-operations/audio-volume.md)。
