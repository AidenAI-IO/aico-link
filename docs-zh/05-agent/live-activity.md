---
sidebar_position: 13
---

# 实时活动 / 灵动岛

实时活动（Live Activity）是 Aico 的 iOS 任务状态面板，也是返回配套 App 的系统入口。任务状态只保留在开发板和手机本地。Aico 不会注册 ActivityKit 推送 token，不会把任务状态发布到 Aico 托管的后端，也不会使用 APNs 更新实时活动。

## 本地更新流程

前台和后台更新读取的是同一份 Agent 快照：

```text
Agent task state changes
        |
        | coalesced BLE Wake (reason=live_activity, no task text)
        v
iOS CoreBluetooth wakes the companion app briefly
        |
        | USB ECM HTTP GET /api/live-activity/current?phone_id=<stable>
        v
Swift native layer parses the latest snapshot
        |
        v
Activity.request / Activity.update
```

BLE 值仍是 [BLE 服务](../04-services/ble-service.md)中记录的 12 字节 Wake 封装。它只包含协议版本、原因和一个单调递增的序列号。任务标题、步骤、目标、错误和结果永远不会出现在 GATT 通知中。手机通过 USB ECM 链路从 `192.168.42.1` 读取这些字段。

Agent 会合并状态变化引起的 Wake 通知，最多大约每 750 ms 发送一次。这样既能及时反映步骤更新，又不会为每个流式 token 或字符都发送一条 BLE 通知。iOS 端总是获取最新的快照，因此被跳过的中间 Wake 通知不会导致最终状态丢失。

## 行为

实时活动显示什么由开发板决定。每份快照都带有一个 `display` 对象，其中包含 `stage` 以及手机要显示的全部文字，语言与 Agent 设置一致（`zh-CN` 或 `en-US`）。iOS 小组件只负责排版：stage 决定图标、颜色，以及是否显示已用时间计时器。

- `standby` / `connecting` / `connected` / `disconnected`：App 自己的连接状态。App 在进入后台之前或进入后台期间创建待机实时活动，使灵动岛始终是返回 Aico 配套 App 的入口，并自行填写这些状态的显示内容。没有活动或保留任务时，开发板也会返回 `standby`。
- `thinking`、`acting`、`observing`、`answering`：任务正在执行。`observing` 涵盖截图及读取新截图的模型请求。纯文本模型请求会立即进入 `thinking`，而不是停留在上一个工具上。Realtime 和 Classic 模式下，`answering` 都显示“整理结果” / “Preparing results”，表示后台正在整理任务结果，不表示语音已经开始播放。
- `recovering`：某个工具失败，任务仍在继续。不会显示错误文本，因为私密工具可能在错误中回显用户数据。
- `waiting_app`：某个操作需要配套 App 位于前台。短状态显示 `点我跳转` / `Open app`，点击实时活动即可打开 Aico。
- `waiting_user`：在 `request_user_action` 之后，转交说明会一直保持可见，直到用户接手，即使 Agent 回合已结束也是如此。
- `completed` / `failed` / `canceled`：在现有实时活动中保留终态文本，而不是立即替换为待机状态。

完成结果保留 30 秒。到期后，开发板发送合并 BLE Wake，并返回待命或下一个符合条件的任务。新任务会立即替换保留结果。失败和已取消的板端快照维持现有的五分钟保留时间；尚未解决的接管请求不会过期。

App 维护返回入口时读取开发板当前快照，不再根据本地没有跟踪中的聊天就假定待命。刷新失败时保留现有显示。本地仅用于连接维护的更新不能覆盖任务或保留结果；原生更新队列也执行此规则，即使 JavaScript 错过了更新的板端状态也不会覆盖。确认物理断连时仍显示未连接。只有权威板端快照能将任务内容替换为待命。

语音与任务进度相互独立。语音会话正在连接或运行时，`voice_active` 会在猫旁叠加小电话标记。Realtime 和 Classic 模式下，回复在手机上播放时，原生播放状态会将标记改为喇叭。只有 `standby` 会临时显示“播报中” / “Speaking”；任务步骤、保留的结果、接管请求和连接状态继续显示各自的文本。播放不改变任务的 `stage`、ID、计时或停止按钮。播放结束或被打断后，小组件显示最新的底层状态。可选的 `voice_playing` 标记属于 App 的 Activity 内容，不属于板端 API。语音开始和结束使用与任务变化相同的合并 BLE Wake；本机播放变化直接更新 ActivityKit，不依赖 JavaScript。

待命时播放语音，展开态和锁屏可以显示本次回复前 160 个字符中的最多两行，替代通用的播报描述。Realtime 使用助手语音转写；Classic 使用送入 TTS 的文本。这是回复预览，不是逐字同步字幕。可选的 `playback_text` 消息通过本地语音连接传输；App 合并文本更新，并仅在播放期间填入 `voice_preview`。播放停止或被打断后移除可见文本。任务细节和保留结果始终优先，即使喇叭标记仍在显示。不支持预览的旧端点继续显示通用播报描述。

收起态和展开态顶部始终在左侧显示猫、电话标记和计时，右侧显示 `display.short`。展开态使用系统的 leading / trailing 区域避开摄像头。任务标题和有用的结果或接管说明放在下方。不单独显示跳转提示或重复的状态标题。

在 iOS 17 及以上，展开态和锁屏右下角会按各操作的独立运行状态显示 44 pt 图标按钮：

- 电话按钮通过 `LiveActivityIntent` POST `/api/realtime/voice/stop`，不带 `tasks=1`；任务继续运行。
- 停止按钮将当前显示的 `request_id` POST 到 `/api/chat/cancel`；语音继续运行，不会取消之后成为当前任务的其他任务。

Intent 在 App 进程内使用原生 USB 链路检查与 Keychain 鉴权，不需要将 App 切到前台，也不依赖 JavaScript。在网络请求或音频操作之前，App 先提交静默的本机处理中状态：对应按钮显示沙漏，任务取消显示“停止中”，隐藏旧操作的计时器，并禁用重复点击。旧快照不会覆盖处理中状态，且状态只作用于对应控制与任务 ID，不会提前宣告结束。本机语音释放与开发板请求并行执行。请求被接受后，App 获取开发板的权威组合快照；后台任务以 `canceling` 保持停止中，直到执行器真正退出，迟到的进度不会让它恢复执行状态。网络错误仅释放对应按钮的处理中状态，不会宣告成功。原生日志分别记录更新提交与请求接受的耗时；实际渲染时机由 iOS 决定。手机锁定时，iOS 可能要求先认证才能执行按钮。

App 只在高价值的状态转换时请求一次性系统提醒：首次建立 USB ECM 连接、人工转交、恢复配套 App 到前台、完成和失败。普通的工具调用、进度变化和重复快照会静默更新。提醒按请求和状态转换去重；一个明确的新 USB 连接会话会获得新的连接事件 ID。

在 App、Agent Web UI 或其他本地 Agent 入口启动的任务使用相同的快照和本地更新路径。

## 后台任务显示的目标规范

本节定义显示重构的目标规范。本页其他行为与 API 章节描述现有实现；下面新增的 stage 与选择规则仍需 Agent 和 App 配套实现。

### 目的与归属

灵动岛每次只展示一个后台任务。目标是通过尽可能丰富、真实且能由本地更新链路送达的中间步骤，说明任务此刻正在做什么，缓解用户的不确定感。用户应能区分已接收、执行中、等待、恢复和确认后的结果。

前台语音通过独立的电话／喇叭标记表达，仅在待命时覆盖显示“播报中”，不把任务替换成收音、说话、创建任务、查询任务或播报结果等状态。前台回复结束不代表后台任务完成。听筒与语音挂断按钮表示会话仍在进行，包括播放回答和暂停收音期间。原生状态单独提供采集标记；现有 `voice_active` 表示会话，不表示每一次收音周期。原生会话快照与生命周期事件直接驱动本机更新，即使 JavaScript 被挂起也会更新。

任务管理工具与其他工具一样使用统一的本地化聊天名称，但调用本身不成为灵动岛主状态：

| 操作 | 对后台任务显示的影响 |
| --- | --- |
| 创建 | 已接收的任务显示排队；若立即开始，直接显示实际执行步骤。 |
| 查询 | 保持当前状态；读取任务不代表任务取得进展。 |
| 修改 | 排队任务保持排队并更新标题；执行中的任务在新目标应用之前显示调整中。 |
| 取消 | 管理器接受取消后显示停止中；任务确认为终态后才显示已停止。 |
| 回应用户操作 | 清除已解决的接管请求，按管理器实际情况显示排队或继续中。 |

“删除任务”采用取消语义，不得暗示已完成的操作被撤销。管理请求被拒绝时，不得将任务切到所请求的状态。没有已接收任务时，前台工具失败应在对话中反馈，不凭空创建任务卡片。

### 状态与中间步骤

`status` 仍表示生命周期，`display.stage` 描述当前呈现。下面的显示词汇不会给任务管理器新增状态。实时活动协议若需新增生命周期值，必须在两端明确映射，不能从文案推断。

| Stage | 中文 / 英文短词 | 仅在以下情况进入 |
| --- | --- | --- |
| `queued` | 排队中 / Queued | 已接收任务正在等待执行器，包括继续任务重新入队。 |
| `preparing` | 准备中 / Preparing | 执行器已取出任务，实际开始准备上下文或资源。 |
| `thinking` | 思考中 / Thinking | 开始纯文本模型请求；规划步骤可使用 规划中 / Planning。 |
| `acting` | 工具专属短词 | 实际操作开始，例如 打开应用 / Open app、点击 / Tap、输入 / Type。 |
| `observing` | 看屏幕 / Screen | 获取或分析新屏幕；等待页面稳定使用 等页面 / Wait。 |
| `recovering` | 重试中 / Retrying | 实际开始恢复或重试；尚未解决的可恢复错误使用 受阻 / Blocked。 |
| `updating` | 调整中 / Updating | 已接受执行中任务的新目标，但尚未应用。 |
| `resuming` | 继续中 / Resuming | 接管或其他有意暂停之后，实际重新开始执行。 |
| `answering` | 整理结果 / Summarize | 后台正在整理任务结果；与前台说话独立。 |
| `waiting_app` | 点我跳转 / Open app | 任务因需要配套 App 回到前台而阻塞。 |
| `waiting_user` | 请求接管 / Take over | 任务存在尚未解决的用户操作请求。 |
| `canceling` | 停止中 / Stopping | 已接受取消，但执行器尚未停止。 |
| `completed` | 已完成 / Done | 后台任务管理器确认完成。 |
| `failed` | 未完成 / Failed | 后台任务管理器确认失败。 |
| `canceled` | 已停止 / Stopped | 后台任务管理器确认取消。 |

连接状态沿用现有含义。新增状态可以复用相近的猫姿势；缺少专属素材不得阻止真实的文字更新。

多个中间步骤可以共用一个 stage。例如打开应用可依次展示打开应用、等待页面、获取屏幕、分析屏幕和确认结果。不同步骤即使 stage 不变，也应更新 `short` 和 `detail`。等待 App 就绪、浏览器回退、输入、记忆、技能和定时任务操作，都使用实际操作与进度事件，包括 Device CLI 的 shell 批处理内的各项动作。

所有工具与进度 key 都在板端目录中定义本地化名称、短词和安全的步骤说明。短词最多四个汉字或十个拉丁字符。聊天使用同一工具名称。原始命令、参数、模型推理和私密工具输出不作为进度文案。面向用户的安全任务标题、接管说明和结果摘要仍按现有隐私规则展示。

### 选择与切换

板端选定一个任务，并输出一份归属一致的显示。不定时轮播任务，不增加独立的前台状态行。

1. 显示当前占用后台执行器的任务。该任务已接受的取消或目标调整，优先于它之前的工具步骤。
2. 执行器空闲时，保留未解决的接管请求；否则按管理器的真实队列顺序选择下一任务。继续任务若仍在排队，即使管理器生命周期仍为 running，也显示排队。
3. 没有未完成任务时，按结果保留规则展示所选任务的确认结果，之后进入待命。
4. 创建、查询、修改或取消另一个排队任务，不替换正在执行的任务。其他任务结束或前台回复结束，不得遮盖执行进度及停止按钮。如果其他任务执行时有任务等待用户，接管请求继续保存在任务状态中，执行器空闲后可再次展示。

任务标题、步骤、计时和任务停止按钮始终指向同一个选定的后台任务 ID，前台请求 ID 不得替换这一身份。所有任务切换期间，听筒标记保持独立。

拒绝旧任务轮次、旧目标版本或已结束工具调用的迟到事件。进入 `updating` 后，旧目标的工具事件不得覆盖调整状态；管理器发出目标已应用事件后，才切到新轮次步骤。进入 `canceling` 后，迟到进度不得恢复执行状态。终态不得被迟到的模型输出覆盖。用户操作确认后，必须先解除旧的等待显示，再开始继续任务。

### 更新频率与等待反馈

每次真实变化立即记录，包括工具内部和同一 stage 内的步骤变化。保留约 750 ms 一次的本地 Wake 合并频率。同一发送间隔内采用最新有效状态，不补播已经结束的历史步骤。快速任务允许跳过部分可见状态，不为等待动画结束或满足最短展示时长而延后执行或新状态。iOS 调度可能进一步合并更新，因此这个频率不保证每个步骤都能显示。

计时表示当前步骤的已用时间。轮询、重复事件、麦克风变化和仅刷新文案不重置计时。同一 stage 下，真实开始新步骤可以重新计时。排队可展示已等待时间；等待用户和终态不保留运行中的操作计时。

操作耗时时，保持具体步骤与计时可见。等待外部服务、重连和重试次数仅依据真实事件展示。没有新事件不代表正在重试、已经失败或已经成功。不循环播放预设步骤，不编造完成时间，不把按事件次数递增的数值当作实测百分比。确认断连后，用连接状态替换过期的运行反馈，并清除操作计时。

中间态静默更新，系统提醒仍只用于现有的高价值转换。新任务可立即替换保留的终态文字，不通过强制停留结果阻塞新进度。

### 实现与验收

重构仍需将任务管理器的排队、目标更新、目标应用、用户操作与继续执行事件接入显示管理器。当前 `BackgroundTaskActivity.Observe` 处理开始运行、取消中与终态。任务选择也需要依据真实执行归属，而不是最近更新的请求。App 类型、原生解码、状态素材、计时及前后台同步必须使用同一套词汇。尤其要统一两条同步路径对已取消结果的保留，避免其中一条立即返回待命。

实现时通过以下行为场景验收：

- A 执行时创建 B：A 保留当前步骤和停止目标；执行器选中 B 时才切换，不插入前台“创建中”。
- shell 批处理依次执行触屏、等待页面、获取屏幕、模型分析：每个真实步骤都有机会显示。
- 模型或工具调用期间修改 A：旧事件不能覆盖调整状态，新目标应用后才恢复；标题与步骤属于同一版本。
- 不可立即中断的调用期间取消：保持停止中，直到执行器确认结束；迟到进度不能让 A 恢复执行。
- 确认用户操作：按实际情况显示排队、继续及观察步骤，不停留在旧接管状态。
- A 执行期间前台回复结束或切换麦克风：A 的 stage、计时、身份与任务按钮保持正确。
- 对比原生后台同步与前台轮询在排队、接管、终态、断连和重连时的结果，确认选出同一显示。

## 隐私与可用性边界

- 不会请求或注册 ActivityKit 推送 token 或 push-to-start token。
- Agent 中没有任何中继、注册或直接的 APNs 发布路径。
- BLE 不携带任务内容。携带内容的请求只在 USB ECM 子网内进行，并且仅限连接到开发板的手机。
- 实时活动并不会授予 iOS 持续的后台执行权限。BLE Wake 只会打开一个由 CoreBluetooth 触发的短暂执行机会。
- 可靠的后台刷新需要一个活跃的 BLE Wake 订阅，以及一条通往 `192.168.42.1:8080` 的可用 USB ECM 路径。
- App 应在被挂起之前创建待机实时活动。如果用户强制退出 App、移除蓝牙权限、断开 USB，或 iOS 拒绝后台执行，更新会一直等到 App 再次打开。
- 有意不提供 APNs 回退，也没有远程 push-to-start 路径。

## 状态模型

当异步聊天请求提供了 `request_id` 时，Agent 会为该请求维护一份 `live_activity` 快照：

```json
{
  "request_id": "chat_...",
  "locale": "en-US",
  "status": "running",
  "task_title": "Send the report",
  "display": {
    "stage": "observing",
    "title": "Checking screen",
    "short": "Screen",
    "detail": "Reading the screen after the action",
    "tool_label": "Touch",
    "timer_started_at": "2026-06-12T07:00:01Z"
  },
  "progress": 0.21,
  "shows_progress": true,
  "can_stop": true,
  "voice_active": true,
  "started_at": "2026-06-12T07:00:00Z",
  "updated_at": "2026-06-12T07:00:02Z"
}
```

`voice_active` 表示独立的语音会话，任务结束后仍然有效。`can_stop` 只控制当前任务的停止按钮。

`status` 表示任务生命周期：

- `ready`：没有活动或保留任务，显示待命。
- `running`：任务正在执行。
- `needs_app`：用户必须在手机上操作（`waiting_app` 或 `waiting_user`）。
- `completed`、`failed`、`canceled`：任务已结束。

`display` 是手机显示的内容：

- `stage`：`thinking`、`acting`、`observing`、`recovering`、`answering`、`waiting_app`、`waiting_user`、`canceling`、`completed`、`failed` 或 `canceled`；`/api/live-activity/current` 没有可显示的任务时为 `standby`。
- `title`：完整状态名称，供辅助功能和系统提醒使用。
- `short`：灵动岛收起态的短词，最多四个汉字或十个拉丁字符，跳转提示为 `点我跳转`。
- `detail`：当前步骤。
- `tool_label`：当前步骤所用工具的名称（如有）。不在开发板目录中的工具显示为通用的“使用工具”，绝不显示其标识符。
- `timer_started_at`：已用时间计时器的起点；缺省时不显示计时器。

每个工具的名称、短词和步骤文案都集中在开发板的一份目录中（`live_activity_display.go`）。工具在调用过程中通过 key 上报进度，由目录翻译，因此不会有未翻译的步骤到达手机。聊天中的 `tool_call` 和 `tool_result` 消息也带有相同的 `tool_label`。

成功的 App 启动请求会进入 `observing`。截图及随后分析该截图的模型请求也使用 `observing`；上下文中保留的旧截图不会让之后的纯文本请求显示为看屏幕。不会显示原始模型推理。

iOS 小组件在各 stage 中使用同一只分层黑猫，只改变眼睛、爪子、尾巴和小道具。素材与姿势定义保存在 App 扩展中，不随开发板数据传输。只有 stage 变化时才使用 1.2 秒的 SwiftUI 数据过渡动画。减少动态效果与全天候显示使用静态最终姿势，iOS 16 使用系统的过渡时长。参见 [Apple 动画指南](https://developer.apple.com/documentation/widgetkit/animating-data-updates-in-widgets-and-live-activities)。

Device CLI 会在 shell 内执行每项设备操作时更新当前任务，包括等待页面稳定和最后读取屏幕。一次批处理可以在一个 BLE 更新间隔内执行多项操作。CLI 进度省略原始命令、工具输出和私密参数。

`phone_app_state` 事件还会报告 `return_entry` 和 `return_entry_available`。当 iOS App 处于后台或非活动状态时，它可以报告 `return_entry="dynamic_island"`，让开发板端的恢复逻辑知道有一个可见的配套 App 入口可以把用户带回 App。

## API

### 查询单个请求

```http
GET /api/live-activity/status?request_id=<id>
```

响应：

```json
{
  "status": "ok",
  "live_activity": {
    "request_id": "chat_...",
    "status": "running",
    "task_title": "Open Settings",
    "display": {"stage": "observing", "title": "Checking screen", "short": "Screen", "detail": "Checking the screen", "tool_label": "Look at screen"},
    "progress": 0.21,
    "shows_progress": true,
    "can_stop": true
  }
}
```

### 查询当前任务

原生 BLE Wake 处理程序使用：

```http
GET /api/live-activity/current?phone_id=<stable-phone-id>
```

当不存在匹配的活动任务或保留任务时，接口返回带独立语音标记的待命状态：

```json
{"status":"ok","live_activity":{"request_id":"aico_standby","status":"ready","voice_active":true,"can_stop":false,"display":{"stage":"standby","title":"Aico","short":"Ready","detail":""}}}
```

`GET /api/chat/result?request_id=<id>&offset=<n>` 也包含 `live_activity` 字段，因此前台聊天轮询可以通过同一个本地原生模块更新 ActivityKit。

## 配置

Agent 唯一需要的设置是保持实时活动快照处于启用状态：

```toml
[advanced_settings.runtime.live_activity]
enabled = true
```

`enabled` 就是实时活动的全部配置项。Agent 没有后端 URL、APNs 凭据、注册 token 或开发板 ID 之类的设置。

iOS App 可以选择设置 `LIVE_ACTIVITY_PHONE_ID`。为空时，原生层会把 `identifierForVendor` 持久化为稳定的手机 ID，用于过滤开发板快照。

## Apple 开发者前提条件

- 为 App 启用 Live Activities，并包含 `AidenLiveActivityExtension` Widget Extension。
- 这一纯本地流程不需要 Push Notifications 能力和 APNs 凭据。
- 启用现有 BLE Wake 服务所需的蓝牙后台模式，并在真实 iPhone 上测试；模拟器无法验证 USB ECM 或 CoreBluetooth 后台投递。

## 验证

1. 将 iPhone 与开发板配对，并通过 `/api/bluetooth/status` 确认 `wake_subscriber=true`。
2. 通过 USB 连接手机，确认它可以访问 `http://192.168.42.1:8080/api/live-activity/current`。
3. 将 App 切到后台，确认已存在一个 `Aiden Ready` 实时活动。
4. 从 Agent Web UI 启动一个任务，确认卡片在不重新打开 App 的情况下变为 `running`。
5. 触发 `request_user_action`，确认卡片只提醒一次、显示建议操作，并在 Agent 轮次停止后保持在转交状态。
6. 确认完成和失败的文本保持可见并只提醒一次；普通的进度和工具更新不得触发提醒。
7. 检查 App 和 Agent 日志中的 `live_activity` Wake 投递和本地开发板同步记录。
8. 从回环地址和 USB ECM 子网之外查询 `/api/live-activity/current`，确认请求被以 HTTP `403` 拒绝。
