---
sidebar_position: 2
---

# Audio Volume Initialization and Adjustment

`scripts/board/setup_audio_volume.sh` is used to set audio output mixer volumes to maximum on the Aico Link board.

The image's `aico-audio-mixer.service` initializes only the microphone ADC
controls at boot. It does not set the DAC output controls below, so use this
script for those.

## Default Settings

The script sets:

- `DAC HPMIX`: `2/2` (100%)
- `DAC LINEOUT`: `30/30` (100%)

## Deploy Script

```bash
scp scripts/board/setup_audio_volume.sh root@<device-ip>:/root/
```

After logging into the device, execute:

```bash
cd /root
chmod +x setup_audio_volume.sh
./setup_audio_volume.sh
```

## Auto-Execute on Boot

### Method 1: systemd service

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

### Method 2: Application startup script

```sh
#!/bin/sh
/root/setup_audio_volume.sh
/path/to/your/app
```

## Verification

```bash
amixer sget 'DAC HPMIX'
amixer sget 'DAC LINEOUT'
```

Expected output:

- `DAC HPMIX`: `Mono: 2 [100%]`
- `DAC LINEOUT`: `Mono: 30 [100%]`

## After deep sleep

The RV1106 codec driver restores the pre-suspend `DAC LINEOUT` value on
resume, including custom settings. Without the maximum-volume script, the
board defaults to `26` (0 dB). On older kernels, deep sleep can reset it to
`0` (−39 dB) even when `audio_service` still reports volume `100`.

Compare `amixer -c rv1106acodec sget 'DAC LINEOUT'` before sleep and after
wake. On an affected kernel, stop playback before restoring the previous
value, for example `amixer -c rv1106acodec sset 'DAC LINEOUT' 26` for the
board default. The permanent fix requires a kernel update.

## Manual Adjustment

```bash
amixer sset 'DAC HPMIX' 2
amixer sset 'DAC LINEOUT' 30
alsactl store   # Optional, save ALSA settings
```

## Relationship with audio_service Volume

- Mixer volume determines the hardware output upper limit;
- `audio_service_cli set-volume --volume N` sets the logical volume `0..100` within the service;
- If hardware mixer is too low, even if logical volume is 100, actual sound may still be quiet.
