---
sidebar_position: 4
---

# Frame Service：HDMI 帧采集服务

`frame_service` 是一个常驻运行的 C++ 服务，独占 `/dev/video0`，通过 Unix 域 socket 提供截图和视频订阅，并保持设备和 V4L2 MMAP 缓冲区打开。User Agent 会话或视频订阅期间持续采集，其余时间在单次请求之间暂停采集。

## 为什么需要 Frame Service

允许多个进程直接打开 `/dev/video0` 可能导致资源冲突和状态不稳定。`frame_service` 对视频设备进行集中管理：

- 收到采集请求后才进行 HDMI 同步、EDID、DV timings 和 VI 初始化；
- 空闲时调用 `VIDIOC_STREAMOFF`，恢复采集时调用 `VIDIOC_STREAMON`；
- 持续采集时保留最新一帧；单次请求只在请求期间保留帧数据；
- 通过 socket 向消费者（Agent、CLI、HTTP 示例等）提供帧；
- 支持在出错时重启采集管理器。

## 默认参数

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| Socket（开发时直接运行） | `/tmp/frame_service.sock` | `frame_service_main.cpp` 中的默认值 |
| Socket（Debian 服务） | `/run/frame_service/frame_service.sock` | systemd 配置中的默认值 |
| EDID | 按桥接芯片区分 | RK628 使用[选定的输入模式](../03-hardware/rk628f-adaptation.md#持久化输入模式)（默认 1080p60）；TC358743 使用 1080p30 |
| 采集模式 | `on_demand` | 会话和视频订阅共享持续采集 |
| 预热帧数 | `0` | STREAMON 后额外丢弃的帧数 |
| 生产环境环形缓冲区占用 | `0` | 健康检查报告 `ring_buffer_size=0`、`ring_buffer_used=0` |
| 像素格式 | `auto` | RK628 使用 NV16 采集并输出 NV12。TC358743 和未识别的桥接芯片使用原生 NV12。 |

## 启动

开发模式：

```bash
/usr/lib/aico/frame_service --socket /tmp/frame_service.sock
```

服务等待采集请求后才打开 HDMI/V4L2。

Debian 服务：

```bash
systemctl start aico-frame.service
```

Debian 服务使用相同的按需采集生命周期。`/etc/aico_frame_service.conf` 中的
`FRAME_SERVICE_PIXEL_FORMAT` 可取 `auto`、`nv16-to-nv12`、`nv12`、`nv16`、`uyvy` 或 `yuyv`，
默认为 `auto`。`FRAME_SERVICE_FPS` 为了配置兼容仍被接受，但在按需模式下会被忽略。

## 参数

```text
frame_service [--socket PATH] [--device PATH] [--width N] [--height N]
              [--pixel-format FMT] [--subdev PATH|--auto-subdev] [--edid PATH]
              [--ring-size N] [--fps N] [--no-hdmi-sync]
              [--force-trigger|--no-force-trigger]
              [--warmup-frames N]
              [--allow-uniform-frames|--reject-uniform-frames]
              [--require-exact-resolution|--allow-resolution-mismatch]
```

| 参数 | 说明 |
| --- | --- |
| `--socket PATH` | UDS socket 路径 |
| `--device PATH` | V4L2 采集设备，默认为 `/dev/video0` |
| `--width N` / `--height N` | 要求的 HDMI 分辨率，默认为 1920x1080 |
| `--pixel-format FMT` | `auto`（默认）、`nv16-to-nv12`、`nv12`、`nv16`、`uyvy` 或 `yuyv` |
| `--subdev PATH` | 显式指定 HDMI 桥接子设备。Debian 服务通常使用 `--auto-subdev`，因为桥接芯片可能在启动后才出现，且其 `/dev/v4l-subdevX` 编号可能变化。 |
| `--auto-subdev` | 每次恢复采集时重新发现 `rk628-csi` 或 `tc358743`。这是 Debian 服务所用的模式，可在没有 HDMI 时保持 IPC 端点在线。 |
| `--edid PATH` | 使用自定义 EDID hex 文件覆盖桥接芯片的默认配置 |
| `--force-trigger` / `--no-force-trigger` | 当 RK628 已声明所选配置时，强制或跳过首次额外协商。两个选项都不会阻止在 `STREAMOFF` 后恢复 EDID。 |
| `--ring-size N` | 已弃用的兼容选项；生产环境的按需采集会忽略它 |
| `--fps N` | 已弃用的兼容选项；生产环境的按需采集会忽略它 |
| `--warmup-frames N` | 开启采集后额外丢弃 N 帧，会话内无需每次截图都预热 |
| `--allow-uniform-frames` | 预热后接受全黑或纯色帧；这是默认行为，因为它们是有效的截图 |
| `--reject-uniform-frames` | 预热后拒绝所有像素相同的紧凑 UYVY/YUYV 帧，用于诊断 |
| `--no-hdmi-sync` | 将 EDID 和 HDMI 时序交由外部控制 |
| `--require-exact-resolution` / `--allow-resolution-mismatch` | 要求或放宽与 `--width/--height` 的匹配；默认启用精确匹配 |

也可以使用环境变量：

```bash
export FRAME_SERVICE_SOCKET=/tmp/frame_service.sock
```

Debian 启动辅助脚本默认将 `FRAME_SERVICE_SUBDEV` 留空，并自动发现 sysfs 名称中包含
`rk628-csi` 或 `tc358743` 的子设备。服务会在采集初始化之前创建其 Unix socket。
服务可以接受按需请求时就报告 `RUNNING`，即使尚未打开 HDMI。这并不意味着信号已锁定。
健康检查和空闲时重启都不会触发采集，单次截图失败后也不会自动重试。采集会话期间打开失败时，
采集线程按有上限的退避间隔重试，直到收到帧或会话结束。
只有在自动发现不适用时，才在 `/etc/aico_frame_service.conf` 中设置显式路径。

在 `auto` 模式下，frame_service 在识别 HDMI 桥接芯片后，每次打开采集时选择格式。
TC358743 和未识别的桥接芯片保留原生 NV12 采集。在 RK628 上，服务向 V4L2 请求单平面 NV16，
并通过 IPC 输出紧凑的 NV12。这样可以避免在 RV1106 上持续使用原生 NV12 采集时间歇出现的垂直色度错位。
采集复制过程会去除行填充，并直接从映射的 NV16 帧中隔行采样交织的 UV 行。负载大小为
`width * height * 3 / 2` 字节。显式指定 `nv16` 会请求原生 NV16 输出，`nv12` 会请求原生 NV12 采集。

截图的默认 JPEG 质量为 `20`。RV1106 Rockit MPI VENC 硬件编码器使用 4:2:0 色度子采样，
是紧凑 NV12 的默认编码器。对于 CPU 内存中的帧，服务会按厂商计算的水平和垂直对齐方式
将帧复制到 MMZ 缓冲区，同步缓存，并在请求之间保留编码通道。JPEG 请求共享编码器锁（包括后台预热期间），
因此并发客户端仍会使用硬件编码。尺寸变化会重新创建通道。在 `/etc/aico_frame_service.conf` 中设置
`FRAME_SERVICE_JPEG_ENCODER=software` 可禁用硬件编码。编码器不可用和临时失败时会保留软件回退，
并带有重试冷却时间。可选地将 `FRAME_SERVICE_VENC_CHANNEL` 设置为 0 到 63 之间的首选通道；
如果通道冲突，服务会自动尝试其他通道。

硬件编码需要匹配的 Debian 媒体内核模块。厂商的汇编代码假定内核 `struct page` 对象为 32 字节，
而启用了 `CONFIG_MEMCG` 的 Debian 内核使用 36 字节。Debian BSP 构建会暂存并重新构建
`mpp_vcodec.ko` 和 `rockit.ko`，加入针对所配置内核头文件编译的转换代码；同时还禁用了未使用的厂商内部 MCU 加载器。
服务在使用 VENC 之前会检查两个模块的只读参数 `aico_page_size`。在旧版 BSP 上只升级应用时，会记录
`venc_kernel_abi_unsupported`，并在平台模块更新之前使用软件编码。这样可以避免之前出现的
`jpege_seek_bits` 内核故障以及随后的 `RK_ERR_VENC_BUF_EMPTY` 超时。

要验证一块开发板，请在设备上运行 `scripts/board/board_jpeg_smoke.py`。它会测试冷启动的 JPEG 请求、质量变化、
完整帧和裁剪帧（包括需要行填充的宽度）、反复的通道尺寸变化，以及并发的原始帧/JPEG 客户端。
将保存的 JPEG 样本复制到主机上进行完整解码和图像检查。确认存在 `venc_encoded` 记录且没有
`software_fallback`，检查 `/proc/vcodec/enc/venc_info` 中已完成的硬件数据包，并检查内核日志中是否有故障。
仅凭 JPEG 输出有效并不能证明是硬件在执行编码。


## 按需采集生命周期

没有 User Agent 会话或视频订阅时，采集流程如下。

服务启动时采集线程休眠。Agent 不再在启动时截图。若首次触屏操作前还没有截图，
工具会在执行该操作前按需获取屏幕映射。

Web Inspector 仅轮询 Phone Bridge 状态。点击黑色卡片上的播放按钮才会展开画面，
建立 WebRTC 视频订阅并启用与画面同步的指针控制。GUI Worker 占用设备时，视频继续播放，
画面显示 **Agent in control · View only**（Agent 控制中，仅供观看）水印。预览会断开输入连接并隐藏导航按钮，
直到新画面表明设备已可用。服务端也会在接受手势前检查设备使用权。
缩小、按 Escape、隐藏标签页或离开页面
都会断开订阅并释放远程输入；返回时不会自动播放。独立的 `/video-preview` 页面保留自己的播放控件。

Frame Service 启动时不写入 EDID，桥接芯片驱动可能已声明启动时的默认配置。
在 `STREAMON` 前，采集线程获取视频设备锁、准备 EDID 并等待时序锁定，不会在每次探测时重写 EDID。
在 `STREAMOFF` 后，线程会在同一子设备上清除 EDID（pad 0，零个块）。
如果启动采集失败或在协商期间不再需要采集，线程也会清除 EDID。
如果清除失败，即使已无客户端，线程也会保留视频设备锁并重试清理，完成后才能重新打开设备。
服务退出时的重试次数有限。
持续采集期间，会话和视频订阅共用一次协商结果。

RK628 曾正常锁定后，恢复采集时在重新协商后若间隔 30 ms 的两次采样均无锁定、无实测宽高且时钟计数为零，
则跳过可能阻塞的 `STREAMON` 并进入常规恢复流程。诊断不可用或部分锁定不会阻止恢复。
这并非内核 ioctl 超时机制。

对于每个 `latest_frame` 请求：

1. 服务准备 EDID 并同步 HDMI。分辨率不变时复用已映射的缓冲区，然后调用 `VIDIOC_STREAMON`。
2. 摄像头层丢弃初始过渡帧。
3. 服务复制一帧，调用 `VIDIOC_STREAMOFF` 并清除 EDID。
4. 服务按需裁剪、编码并发送帧。黑屏或纯色页面也是有效帧。

这样可以避免长时间空闲后拿到旧的已完成缓冲区，并消除之前的排空循环所造成的持续 VI/DDR 流量。
请求是串行处理的，因此多个客户端不会争抢 V4L2 队列。

User Agent 会话通过专用 UDS 连接发送 `{"type":"request","method":"capture_session"}`，
实时模型连接轮换时保持该连接。独立的 Classic 请求仅在本轮持有连接。GUI Worker 不会延长会话。
`OK` 表示已接受请求，不代表 HDMI 已就绪。该连接不传输视频。关闭连接或 Agent 退出都会释放会话；
Frame Service 重启后 Agent 会重新连接。

采集线程持续出队帧，并在支持的设备上预热 DMA JPEG 编码器。Agent 的 `latest_frame` 请求设置
`fresh: true`，等待序号更新且采集时间不早于请求时间的帧（驱动未提供时间戳时仅检查序号）。
`capture_response_completed.total_ms` 计时到 socket 写入结束，`capture_elapsed_ms` 不含裁剪、编码与发送。
按 `request_id` 匹配完成事件。`total_us` 包含等待帧和发送，其余微秒字段为 `frame_wait_us`、
`dma_sync_us`、`raw_copy_us`、`crop_us`、`encoder_lock_us`、`encoder_config_us`、
`encoder_send_us`、`encoder_wait_us`、`jpeg_copy_us`、`grounding_us` 和 `socket_write_us`，未覆盖全部调度和元数据开销。
请求 [UI grounding](../05-agent/ui-grounding.md) 时，`total_us` 包含检测和标注耗时，统计时应区分普通截图与标注截图。
`progress_us` 记录进度采样耗时。`grounding_us` 包含 `detector_us`（其中含 `inference_us`）和
`render_us`。对检测成功的请求，用 `grounding_us` 减去 `inference_us` 可得到推理以外的耗时。
`rga_us` 记录硬件缩放尝试的耗时，包括必要时分配缓冲区和逐行打包。`rga_rgb=1` 表示 Frame Service
已生成 RGB；`rga_reused=1` 表示复用了目标缓冲区及其导入句柄，而非像素内容。
辅助程序的 `grounding_timing` 日志记录实际使用的 `input`（`rga_rgb` 或 `jpeg`）、
解码、缩放和填充、推理及后处理耗时。RGB 路径的 `resize_ms` 只统计张量准备，不含 RGA 操作。
编码器字段只统计 DMA JPEG 路径。`dma=1` 表示源帧位于 DMA 缓冲区；检查 `dma_jpeg=1` 和
`raw_copy_us=0` 可以确认直接编码、没有整帧 CPU 复制。
最后一个会话和视频订阅都结束后，服务释放最新帧并执行 STREAMOFF。

每个 DMA 池首次为标注缩放时会单独分配一个连续的 RGB 缓冲区（498×1080 裁剪约需 1.23 MiB，
960×960 检测器最多需要 2.64 MiB）。每次缩放都写入新像素。容量不足时替换缓冲区，缩放失败时
释放并回退到 JPEG。缓冲区随 DMA 池释放，因此视频流持续运行时它可能仍驻留在内存中。

自动 JPEG 裁剪按实际行跨度读取当前 DMA 帧的亮度平面，不复制整帧 NV12。
只有读取同一不可变图像的请求才共享缓存同步。暗屏或判断不明确时仍进行完整的方向比较。
原始像素响应和软件回退仍可按需生成紧凑 NV12。

RK628 持续采集超时时，服务会立即作废上一帧。已有有效基线的 DMA 路径会在等待 120 ms 时记录
`stream_gap`，在 500 ms 超时后执行 STREAMOFF，在清除 EDID 之前通过 `stream_rearm` 记录信号检查结果。
若重新锁定且时序一致，服务尝试重新协商并恢复一次，视频订阅在帧超时前可保持连接。
模式改变、缺少诊断数据或恢复失败时，服务完整重开设备，视频订阅收到 `SERVICE_RECOVERING` 后需重连。
采集会话期间，要求新帧的截图可在原超时限制内等待恢复。`health.active_video_streams` 和
`health.active_capture_sessions` 分别显示视频订阅数和采集会话数。

## 浏览器视频预览

打开 Agent 的 `/debug#coordinate` 页面（也可通过 `/coordinate-debug` 访问），选择
**Open video preview** 进入独立的 `/video-preview` 页面，再选择 **Start video preview**。
默认请求 30 FPS、4 Mbps，浏览器支持时优先使用 H.265，否则使用 H.264。

### 从预览远程控制

开始播放前启用 **Enable remote control**，即可在手机画面上单击、双击、按住、拖拽或右击。
Android 显示 **Back**、**Home** 和 **App switcher** 按钮，iOS 显示后两项。
触摸板双指缩放，或按住 Option/Alt 后左键拖拽，可模拟双指缩放。

对于每个 H.264/H.265 订阅，Frame Service 在首个编码帧上采样 NV12 亮度以检测有效区域，
之后在距上次采样至少 200 ms 的第一帧上重新检测（最高 5 Hz）。采集恢复或源分辨率变化时
立即重新检测。中间帧沿用上次结果，视频帧率不变，因此手机旋转后，指针坐标映射可能要到
下次采样才会更新。沿用的有效区域不会更改共享的 iOS 触摸板方向。
若采样时无法确定边界（例如全黑画面），后续帧将省略有效区域，
指针控制暂停，直到再次检测成功。

### 键盘输入

独立预览和 Inspector 的实时设备画面均支持键盘输入。启用远程控制后，单击手机画面，
让视频获得键盘焦点，再向手机上已选中的输入框键入内容。也可以用 Tab 聚焦视频。
在本地聊天输入框或其他页面控件中键入内容不会发送到设备；视频有键盘焦点时会显示轮廓。
紧凑工具栏将播放设置和控制状态放在视频上方；点击页面标题旁的信息图标，可查看鼠标、
缩放和键盘帮助。

可打印 ASCII 字符通过配置的键盘布局保留大小写和标点。布局无法输入的字符会报错，
例如 QWERTZ 布局中的 `^`。Enter、Tab/Shift+Tab、Backspace、Delete、方向键、Home/End、
Page Up/Down、Insert、F1–F12 和修饰键组合使用现有的 MNK 键盘后端。
重复的 keydown 事件会产生重复的完整按键操作，不会持续按住修饰键或其他按键。
Escape 始终在本地处理，会移除视频的键盘焦点并释放控制（或关闭 Inspector 预览）。
重新连接不会恢复键盘焦点。浏览器和操作系统快捷键可能优先于页面处理。

Ctrl/Cmd+V、Ctrl/Cmd+Shift+V 和 Shift+Insert 保留给浏览器本地粘贴。
浏览器触发粘贴事件时，预览会发送其剪贴板中的纯文本，每次最多 128 个 ASCII 字符，允许换行和 Tab。
发送前会将 CRLF/CR 统一为换行符。浏览器先检查整段文本的长度和字符，再拆分为每批最多
16 个字符的消息。后端按配置的键盘布局逐批校验，因此后面的批次被拒绝时，前面的批次可能
已经输入。粘贴失败后，请先检查手机上的内容再重试，避免重复输入。
不会转发 Unicode 或本地输入法的组合输入；请在浏览器中使用英文键盘，通过手机输入法
输入中文等非 ASCII 文本。输入操作不会自动聚焦、清空、提交或验证手机上的输入框。

同一控制 WebSocket 在 `ready` 消息中公布 `keyboard` 和 `keyboard_text` 能力。
`keyboard_tap` 携带 `keys`（一个普通按键，可附加 `ctrl`、`alt`、`shift`、`meta`），
`keyboard_text` 携带 `text`（1–16 个 ASCII 字符）。两者均携带 `frame_seq` 和 `mapping`，
使用现有的有序确认队列。相邻且尚未发送的文本会合并为最多 16 个字符的批次；
编辑键和快捷键保留在批次之间的原有顺序。粘贴也拆分为相同的有界文本消息。

在 iOS 触摸板硬件上，一段连续输入复用一次 USB 键盘连接，并保留运行时输入门控、
配置锁和设备权限。停止键入 1.2 秒后、视频失去焦点时、导航或指针按下前，
以及连接断开或输入失败时，键盘会断开。这样既避免每个字符都触发 USB 连接和断开，
又能在停止输入后恢复软键盘。其他后端在每次操作后释放权限。
指针接触尚未释放或工作任务占用设备时，键盘输入会被拒绝。视频帧过期、窗口隐藏或失焦、
播放停止、连接丢失都会停止输入并丢弃排队的按键，不会在恢复后重放。

### 输入队列与生命周期

浏览器最多保留一个等待确认的输入事件和 16 个排队事件。心跳确认使用独立位置，不会阻塞输入。
连续且尚未发送的移动事件会合并，相邻文本会组成批次；按下、抬起和编辑键事件会保留。
之前的操作等待确认时，导航按钮仍然可用，连续点击会按顺序排队，不再因禁用状态切换而闪烁。
成功确认保留稳定的控制状态，不会每次重写状态文字。从视频切换焦点到手机导航按钮时，
排队输入会保留在导航操作之前；离开这些远程控制控件、切换到本地页面控件时，会取消排队按键。
最终释放会携带最后的坐标，即使它已在画面外。输入失败或重新连接后不会重放输入。
慢速网络会降低移动事件的送达频率，
也可能影响手机对双击的识别；操作结果应以实时画面为准。

## 资源与功耗边界

Frame Service 在首次成功获取媒体资源时按需初始化进程级 Rockit SYS，保留到进程退出。
即使只有视频订阅，也不在最后一次断开时调用 `RK_MPI_SYS_Exit`，以免无限等待 Rockit 日志监听线程退出。
这不会让视频编码器、DMA 池或 HDMI 流在空闲时继续运行。其他 SDK 进程仍在最后一个引用释放时关闭 SYS。

采集操作连续 15 秒没有进展时，`health.state` 变为 `STALLED`。这包括最后一个订阅断开后的暂停和关闭操作，
不包括空闲等待或恢复退避。若达到 30 秒，进程不等待被阻塞的线程，直接以失败状态退出。
Debian 上的 `aico-frame.service` 会将其重启，订阅端需重新连接。空闲时 `frame_age_ms`
很大是正常现象，不会单独触发重启。

按需模式去掉了保留的生产环境帧副本以及持续的帧出队/复制工作。空闲时保留视频 fd 和四个驱动 MMAP 缓冲区，
但会撤下 EDID。因此：

- 用户态环形缓冲区内存和持续的内存带宽占用应当下降；
- 单次截图的延迟包括 HDMI 重新协商、数据流重启和所请求的裁剪、编码工作；
- 持续采集避免了每次请求重启数据流，但会在整个会话期间占用内存和带宽；
- 整板功耗的节省取决于当前使用的 RK628D/TC358743 和 VI 驱动在 `VIDIOC_STREAMOFF` 之后是否关闭时钟，必须在硬件上实测。

## CLI

```bash
frame_service_cli [--socket PATH] <health|latest-frame|screenshot|list-frames|restart> [--out PATH]
```

示例：

```bash
frame_service_cli --socket /tmp/frame_service.sock health
frame_service_cli --socket /tmp/frame_service.sock screenshot --out /tmp/screenshot.bmp
frame_service_cli --socket /tmp/frame_service.sock latest-frame --out /tmp/frame.raw
frame_service_cli --socket /tmp/frame_service.sock list-frames
frame_service_cli --socket /tmp/frame_service.sock restart
```

没有持续采集时，`list-frames` 返回空列表。持续采集时只列出最新一帧，可通过 `get_frame` 读取；
更早的序号会返回 `FRAME_NOT_FOUND`。

## 与 Agent 的关系

Go Agent 的 `screenshot` 工具通过 `FrameServiceClient` 访问 `frame_service`。配置：

```toml
[advanced_settings.hardware.hid]
frame_socket = "/run/frame_service/frame_service.sock"
```

当健康检查报告 `capture_mode=on_demand` 时，Agent 会将较旧的 `frame_age_ms` 视为正常的空闲状态，
并发出 `latest_frame` 以触发一次全新采集。缓冲模式下的过期帧检查保持不变。

理解截图内容需要模型/提供商支持图像输入。纯文本模型可以调用 `screenshot`，但无法理解像素内容。

## 与直接使用摄像头的示例冲突

`frame_service` 运行时独占 `/dev/video0`。如需运行 `example_camera_capture`：

```bash
systemctl stop aico-frame.service
example_camera_capture
systemctl start aico-frame.service
```
