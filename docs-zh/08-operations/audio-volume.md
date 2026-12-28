---
sidebar_position: 2
---

# 音频音量初始化与调节

`scripts/board/setup_audio_volume.sh` 用于在 Aico Link 开发板上把音频输出混音器音量设为最大。

镜像中的 `aico-audio-mixer.service` 在开机时只初始化麦克风 ADC 控件，不会设置下面的 DAC 输出控件，因此这些控件仍需使用此脚本设置。

## 默认设置

该脚本设置：

- `DAC HPMIX`：`2/2`（100%）
- `DAC LINEOUT`：`30/30`（100%）

## 部署脚本

```bash
scp scripts/board/setup_audio_volume.sh root@<device-ip>:/root/
```

登录设备后执行：

```bash
cd /root
chmod +x setup_audio_volume.sh
./setup_audio_volume.sh
```

## 开机自动执行

### 方法 1：systemd 服务

```bash
cat > /etc/systemd/system/audio-volume.service << 'EOF'
[Unit]
Description=Set audio volume to maximum
After=sound.target

[Service]
Type=oneshot
ExecStart=/root/setup_audio_volume.sh
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable audio-volume.service
systemctl start audio-volume.service
systemctl status audio-volume.service
```

### 方法 2：应用启动脚本

```sh
#!/bin/sh
/root/setup_audio_volume.sh
/path/to/your/app
```

## 验证

```bash
amixer sget 'DAC HPMIX'
amixer sget 'DAC LINEOUT'
```

预期输出：

- `DAC HPMIX`：`Mono: 2 [100%]`
- `DAC LINEOUT`：`Mono: 30 [100%]`

## 深度休眠后

RV1106 编解码器驱动会在唤醒时恢复挂起前的 `DAC LINEOUT` 值，包括自定义设置。
未运行最大音量脚本时，开发板默认值为 `26`（0 dB）。在旧版内核上，即使
`audio_service` 仍报告音量为 `100`，深度休眠也可能将该值重置为 `0`（−39 dB）。

在休眠前和唤醒后分别运行 `amixer -c rv1106acodec sget 'DAC LINEOUT'` 比较读数。
在受影响的内核上，请先停止播放，再恢复原值。例如，使用
`amixer -c rv1106acodec sset 'DAC LINEOUT' 26` 恢复开发板默认值。
永久修复需要更新内核。

## 手动调节

```bash
amixer sset 'DAC HPMIX' 2
amixer sset 'DAC LINEOUT' 30
alsactl store   # Optional, save ALSA settings
```

## 与 audio_service 音量的关系

- 混音器音量决定硬件输出的上限；
- `audio_service_cli set-volume --volume N` 设置服务内的逻辑音量 `0..100`；
- 如果硬件混音器音量过低，即使逻辑音量为 100，实际声音仍可能很小。
