---
sidebar_position: 2
---

# Frame / Audio Service 协议参考

本页概述基于 UDS 信封的应用层协议。通用信封参见 [Unix 域套接字协议](uds-protocol.md)。

## Frame Service

默认套接字：

- 开发时直接运行：`/tmp/frame_service.sock`
- Debian 服务：`/run/frame_service/frame_service.sock`

### 操作

| op / command | 说明 |
| --- | --- |
| `health` | 返回服务健康状态、采集模式、最新请求序列号、错误信息、平均延迟等 |
| `latest_frame` | 空闲时单次采集，持续采集时从流中读取 |
| `capture_session` | 通过专用连接保持采集运行，不传输视频 |
| `video_stream` | 通过专用连接订阅 raw/JPEG/H.264/H.265 帧 |
| `render_grounding` | 在传入的 JPEG 上绘制标注，不请求新帧 |
| `get_frame` | 按序号读取持续采集的最新帧，否则返回 `FRAME_NOT_FOUND` |
| `list_frames` | 列出持续采集的最新帧，未持续采集时返回空列表 |
| `restart` | 请求服务重启采集管理器 |

`latest_frame` 接受 `format: "jpeg"` 或 `format: "raw"`、可选的 JPEG `quality`（默认为 `20`）、
可选的布尔值 `crop_black`、可选的旧版 `minimal_width`，以及可选且成对出现的
`screen_width` / `screen_height` 字段。当 `crop_black`
为 true 且提供了当前屏幕尺寸时，服务会按该宽高比计算最大的居中裁剪区域：宽或高之一保持与源帧
相同。没有屏幕尺寸时，JPEG 和 raw 响应都会检测水平和垂直方向上居中的黑边，并且最多只裁剪一个
方向。`minimal_width` 保留旧版仅水平方向的居中裁剪。raw 裁剪会保留源像素格式，并将边界对齐到
完整的色度采样。省略 `crop_black` 或为 false 时不做裁剪。响应中包含 `source_width`、
`source_height` 以及 `crop_*` 矩形，用于坐标映射。

检测屏幕稳定性时，Agent 发送不裁剪的 `latest_frame`，使用 `format: "raw"`、`fresh: true`
以及可选的 `luma_grid` 对象：

```json
{"columns":40,"rows":80,"step":2,"ignore_top_percent":8,"source_width":1920,"source_height":1080,"x":716,"y":0,"width":488,"height":1080}
```

仅当源尺寸匹配时使用指定的活动区域，否则使用整帧。忽略顶部指定比例后，各块分别从左上角开始按指定步长
在两个方向上采样。`pixel_format: "luma_grid"` 响应的 `width` 和 `height` 为网格尺寸，不超过区域尺寸。
每块按行优先顺序提供两个小端 uint32，分别为亮度总和和采样数。40×80 网格共 25,600 字节。
旧服务或不支持的布局返回原始像素，由 Agent 在本地计算相同的均值。视频订阅不使用此格式。

生产服务在 `health` 中报告 `capture_mode: "on_demand"` 以及 `ring_buffer_size: 0`、
`ring_buffer_used: 0`。非持续采集时，`latest_frame` 请求串行执行，每次采集新帧并分配新序号。
持续采集时默认返回最新帧，传入 `since_seq` 则等待更新的帧。设置 `fresh: true` 时，帧序号必须同时
大于 `since_seq` 和请求时的最新序号；如果驱动提供时间戳，还要求采集时间不早于请求时间。默认为 `false`。
`latest_frame` 的 `timeout_ms` 省略或为零时，默认等待 10 秒，包含 HDMI 重新协商时间。

`{"type":"request","method":"capture_session"}` 被接受后只返回一次 `OK`，不返回帧，也不保证采集已就绪。
保持该连接，使用其他 socket 请求截图，断开连接即可释放会话。会话和视频订阅共享采集线程，
健康检查分别报告 `active_capture_sessions` 和 `active_video_streams`。两者都结束后，线程释放最新帧并暂停采集。
视频订阅最多八个。`video_stream` 的 `timeout_ms` 默认为 10000，取值范围为 1–60000 毫秒，
不计入为限制帧率而主动等待的时间。RK628 在相同时序下恢复时可保留连接，完整重开设备或服务停止则返回
`SERVICE_RECOVERING`；等待帧超时返回 `TIMEOUT`。

`render_grounding` 接受 `width`、`height` 和 `rect_count`（1–2048）。载荷以指定数量的
11 字节填充指令开头：四个小端 u16 像素坐标（左、上、右、下，右下边界不包含在内），
再接三个 RGB 字节。其余字节为原始 JPEG。成功时返回尺寸不变的带标注 JPEG。
输入无效或渲染器繁忙时返回 `INTERNAL_ERROR`，Agent 可在本地绘制。

JPEG `latest_frame` 接受可选的布尔值 `grounding`。省略或设为 `false` 时仍只返回原图。示例：

```json
{"type":"request","method":"latest_frame","format":"jpeg","fresh":true,"crop_black":true,"grounding":true}
```

成功时载荷依次为原图 JPEG（`frame.bytes` 字节）和标注图 JPEG（`grounding.bytes` 字节）。
两图帧序号、裁剪和尺寸相同。响应头 `grounding.elements` 列出 `id`、`center` 和 `box`，
使用裁剪后的像素坐标，右下边界不包含在内。`inference_us` 为 NPU 推理耗时。
没有控件时第二张 JPEG 与第一张相同，列表为空。标注失败时截图仍返回 `OK`，只携带原图，
`grounding.bytes` 为 0，`elements` 为空，`grounding.error` 给出原因。旧版服务完全省略
`grounding` 字段。该选项不适用于原始帧或视频流。

JPEG `latest_frame` 也接受 `progress_v1: {}` 或带有 `tap_x`、`tap_y`（0–1000 整数）的
`progress_v1` 对象。支持的 NV12 DMA 采集路径会在两张 JPEG 之后（无标注图时在原图之后）
追加 `progress_v1_bytes` 字节。前 38,400 字节为原始裁剪区域的 40×80 行优先网格，
每块依次为小端 uint32 的 Y、Cb、Cr 总和。先跳过顶部 8%（向上取整），再从各块左上角
开始按横纵步长 2 采样。有效点按坐标还会附加以点按位置为中心、裁剪至画面内的方环区域的
行优先 Y 字节，内半径 3%（不含），外半径 5%（含），均按裁剪宽度计算并四舍五入。
省略长度表示没有特征。

### FrameMetadata

核心字段：

| 字段 | 说明 |
| --- | --- |
| `seq` | 帧序列号 |
| `capture_ts_ns` | 采集时间戳（纳秒） |
| `width` / `height` | 分辨率 |
| `pixel_format` | 像素格式，如 `nv12`（frame_service 默认）或 `uyvy` |
| `stride` | 行跨度 |
| `bytes` | 数据字节数 |
| `planes` | 多平面元数据：offset / stride / bytes |
| `stale` | 帧是否已过期 |

H.264/H.265 视频流的可选字段 `active_x`、`active_y`、`active_width` 和 `active_height`
表示该订阅最近一次亮度采样得到的有效区域，不一定来自当前帧。首个编码帧立即检测，
之后检测间隔至少为 200 ms（最高 5 Hz）。采集恢复或源分辨率变化时立即重新检测。
`active_cached: true` 表示沿用了之前的有效区域，可用于像素映射，但不能作为新的方向观测。
重新采样时省略该标记。检测失败后省略这四个字段和标记，直到再次检测成功。

CLI 会原样写出 `latest-frame` 的数据；`screenshot` 会先将帧编码为 BMP 再写出。

## Audio Service

默认套接字：`/run/audio_service/audio_service.sock`

### AudioFormat

```json
{
  "sample_rate": 16000,
  "channels": 1,
  "bit_width": 16
}
```

### 操作

| op / CLI command | 说明 |
| --- | --- |
| `health` | 返回录音/播放会话状态 |
| `start_recording` | 创建录音会话，返回 `session_id`。可选的顶层字段 `mic_sensitivity` 接受 `low`、`medium` 或 `high`。Agent 默认发送 `low`。省略此字段时也使用 `low`。灵敏度控制回声消除后的增益，不改变 ADC 电平。 |
| `read_record_chunk` | 长轮询读取 PCM 数据块 |
| `stop_recording` | 停止录音会话 |
| `start_playback` | 创建播放会话，返回 `session_id` |
| `write_play_chunk` | 写入 PCM 数据；可标记流结束 |
| `stop_playback` | 停止播放会话 |
| `get_playback_volume` | 获取逻辑音量 `0..100` |
| `set_playback_volume` | 设置逻辑音量 `0..100` |

### 响应状态

Audio Service 使用共享的 `AicoServiceStatus`。录音长轮询超时时可能返回 `TIMEOUT`；会话不存在时返回 `SESSION_NOT_FOUND`。

## 版本兼容建议

- 新增字段时保持 JSON 向后兼容；
- payload 保持为原始二进制数据，不要转换为 base64；
- 客户端应忽略未知字段；
- 服务端出错时也应返回有效的信封和 `status`；只有套接字连接/读写失败才视为传输失败。
