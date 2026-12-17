---
sidebar_position: 3
---

# 硬件概览

## Aico Link 开发板

Aico Link 运行在一体化的 Aico Link SCH v1 开发板上，无需外部接线或组装：屏幕采集、USB 输入、音频、无线和电源管理都集成在一块板上。

| 组件 | 作用 |
| --- | --- |
| Rockchip RV1106 + eMMC | 主 SoC，运行 Debian、硬件服务和 Agent。 |
| RK628F HDMI 接收芯片 | 将目标设备的视频转换为四路 MIPI CSI，输出到 `/dev/video0`。参见 [RK628F 硬件适配](../03-hardware/rk628f-adaptation.md)。 |
| 协处理 MCU | 负责电源、充电、电量计、触摸按键和唤醒事件。参见 [MCU 服务](../04-services/mcu-service.md)。 |
| AIC8800D80 模组 | Wi-Fi 和蓝牙（BLE）。 |
| 音频编解码器、麦克风和扬声器 | 通过 [音频服务](../04-services/audio-service.md) 进行语音输入和播放。 |

## 与目标设备的连接

开发板通过一个 Type-C 接口（J3）连接手机或电脑。该接口同时承载 USB 2.0 设备连接和 Type-C 视频输出：

```text
Target device (iPhone / Android / PC)
          │ Type-C
          ▼
   Aico Link J3 ──┬─ Type-C video ──→ RK628F ──→ four-lane CSI ──→ RV1106 /dev/video0
                  └─ USB 2.0 device ──→ HID keyboard/pointer/control (board nodes /dev/hidgN)
                                       └─ USB ECM network: board at 192.168.42.1
```

开发板直连要求目标设备通过 J3 向采集通路提供 Type-C 视频，并接受 USB HID 输入；仅有 USB-C 接口不代表支持视频输出。Lightning 接口的 iPhone 不支持直连：仅使用 Lightning 转 USB-C 转接头，不能建立所需的视频与 HID 通路。iPhone Air 也不支持直连：Apple 的 [USB-C 规格](https://support.apple.com/en-us/125092)仅列出充电和 USB 2，未列出 DisplayPort 视频输出。这些限制仅针对开发板直连；另见[在电脑上运行本地 Agent 控制 iPhone](local-agent-real-phone.md)，该流程通过 USB/WDA 从电脑控制 iPhone。

Wi-Fi 为模型调用提供互联网访问。USB ECM 网络用于在本地访问 Config Web、Agent Web 和 SSH；参见 [USB 共享上网](../08-operations/usb-internet.md)。

## iOS HID 前提条件

当前固件使用 HID 触控板驱动 iOS。请在目标 iPhone 上开启 `Settings > Accessibility > Zoom`，并关闭 `Settings > Accessibility > Touch > AssistiveTouch`。中文界面中，iOS 27 及以上将「辅助功能」（Accessibility）改名为「无障碍」，层级不变，例如 AssistiveTouch 位于「无障碍 > 触控 > 辅助触控」。详情参见 [USB HID](../04-services/usb-hid.md)。

## 默认设备节点

| 能力 | 默认节点 / 路径 | 说明 |
| --- | --- | --- |
| 视频采集 | `/dev/video0` | RK628F 桥接芯片输出到 V4L2 采集设备；驱动同时支持 TC358743 |
| HDMI 子设备 | 自动检测到的 `rk628-csi` 或 `tc358743` 节点 | EDID / DV timings / HDMI 同步；具体的 `/dev/v4l-subdevX` 编号可能不同 |
| 键盘 HID | `/dev/hidg0` | Go Agent 和示例工具使用的默认键盘设备 |
| 鼠标/触控 HID | `/dev/hidg1` | Go Agent 使用同一个 HID 设备进行鼠标/触控输入 |
| 辅助控制 HID | `/dev/hidg2` | 触屏模式下的 Android 扩展按键；绝对坐标模式下的 Consumer Control 媒体、音量、亮度和截图按键 |
| Frame 套接字 | `/run/frame_service/frame_service.sock` | 系统服务部署时的默认路径 |
| 音频套接字 | `/run/audio_service/audio_service.sock` | 系统服务部署时的默认路径 |

上表中的 HID 编号是三个 HID 功能都已链接时的默认值。iOS 配置启动时不包含键盘，按需挂载；`/dev/hidgN` 编号随已链接的功能变化，请在 configfs 中查找（`functions/hid.usbN/dev`），参见 [USB HID](../04-services/usb-hid.md)。

在开发期间直接运行二进制文件时，默认的 frame 套接字为 `/tmp/frame_service.sock`；使用固件启动脚本部署后，默认路径为 `/run/frame_service/frame_service.sock`。
