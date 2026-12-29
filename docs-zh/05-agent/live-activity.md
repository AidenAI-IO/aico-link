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

- `standby`：没有活动或保留任务。开发板返回该状态及其文案（“待命” / “Ready”）。App 在进入后台之前或进入后台期间创建待机实时活动，使灵动岛始终是返回 Aico 配套 App 的入口；显示时使用开发板 `local_display` 中的文案。
- `connecting` / `connected` / `disconnected`：手机的 USB 连接状态。开发板无法描述自己不在其上的链路，因此由手机决定何时进入这些状态；文案来自开发板的 `local_display`。
- `thinking`、`acting`、`observing`、`answering`：任务正在执行。`observing` 涵盖截图及读取新截图的模型请求。纯文本模型请求会立即进入 `thinking`，而不是停留在上一个工具上。Realtime 和 Classic 模式下，`answering` 都显示“整理结果” / “Preparing results”，表示后台正在整理任务结果，不表示语音已经开始播放。
- `recovering`：某个工具失败，任务仍在继续。不会显示错误文本，因为私密工具可能在错误中回显用户数据。
- `waiting_app`：某个操作需要配套 App 位于前台。短状态显示 `点我跳转` / `Open app`，点击实时活动即可打开 Aico。
- `waiting_user`：已完成的任务[需要用户协助](human-handoff.md)。它取代该任务自己的 `completed` 结果，一直显示到用户回应或放弃，但会让位给正在运行的任务和更新的结果。说明文字就是需要用户做的事。实时活动上没有回应按钮：点击后进入 App 批准或选择。停止按钮会放弃该请求。
- `completed` / `failed` / `canceled`：在现有实时活动中保留终态文本，而不是立即替换为待机状态。任务失败时显示固定说明（“任务没有完成，详情见 App” / “The task didn't finish; see the app”），不显示错误内容，原因与 `recovering` 相同。

完成结果保留 30 秒。到期后，开发板发送合并 BLE Wake，并返回待命或下一个符合条件的任务。失败和已取消的结果最多保留五分钟。这些都是上限：新的活动会立即替换保留的 `completed`、`failed` 或 `canceled` 结果：新任务，或者用户的任意一轮输入，包括打字以及 Realtime、Classic 模式下的语音。因此对这轮输入的回复会在待命状态上播放。

App 维护返回入口时读取开发板当前快照，不再根据本地没有跟踪中的聊天就假定待命。刷新失败时保留现有显示。本地仅用于连接维护的更新不能覆盖任务或保留结果；原生更新队列也执行此规则，即使 JavaScript 错过了更新的板端状态也不会覆盖。确认物理断连时仍显示未连接。只有权威板端快照能将任务内容替换为待命。

语音与任务进度相互独立。语音会话正在连接或运行时，`voice_active` 会在猫旁叠加小电话标记。Realtime 和 Classic 模式下，回复在手机上播放时，原生播放状态会将标记改为喇叭。只有 `standby` 会临时显示开发板的 `local_display.speaking_short`（“播报中” / “Speaking”）；任务步骤、保留的结果和连接状态继续显示各自的文本。播放不改变任务的 `stage`、ID、计时或停止按钮。播放结束或被打断后，小组件显示最新的底层状态。可选的 `voice_playing` 标记属于 App 的 Activity 内容，不属于板端 API。语音开始和结束使用与任务变化相同的合并 BLE Wake；本机播放变化直接更新 ActivityKit，不依赖 JavaScript。

待命时播放语音，展开态和锁屏可以显示本次回复前 160 个字符中的最多两行，替代通用的播报描述。Realtime 使用助手语音转写；Classic 使用送入 TTS 的文本。这是回复预览，不是逐字同步字幕。可选的 `playback_text` 消息通过本地语音连接传输；App 合并文本更新，并仅在播放期间填入 `voice_preview`。播放停止或被打断后移除可见文本。任务细节和保留结果始终优先，即使喇叭标记仍在显示。

收起态和展开态顶部始终在左侧显示猫、电话标记和计时，右侧显示 `display.short`。展开态使用系统的 leading / trailing 区域避开摄像头。任务标题和有用的结果放在下方。不单独显示跳转提示或重复的状态标题。

在 iOS 17 及以上，展开态和锁屏右下角会按各操作的独立运行状态显示 44 pt 图标按钮：

- 电话按钮通过 `LiveActivityIntent` POST `/api/realtime/voice/stop`，不带 `tasks=1`；任务继续运行。
- 停止按钮将当前显示的 `request_id` POST 到 `/api/chat/cancel`；语音继续运行，不会取消之后成为当前任务的其他任务。

Intent 在 App 进程内使用原生 USB 链路检查与 Keychain 鉴权，不需要将 App 切到前台，也不依赖 JavaScript。在网络请求或音频操作之前，App 先提交静默的本机处理中状态：对应按钮显示沙漏，任务取消显示“停止中”，隐藏旧操作的计时器，并禁用重复点击。旧快照不会覆盖处理中状态，且状态只作用于对应控制与任务 ID，不会提前宣告结束。本机语音释放与开发板请求并行执行。请求被接受后，App 获取开发板的权威组合快照；后台任务以 `canceling` 保持停止中，直到执行器真正退出，迟到的进度不会让它恢复执行状态。网络错误仅释放对应按钮的处理中状态，不会宣告成功。原生日志分别记录更新提交与请求接受的耗时；实际渲染时机由 iOS 决定。手机锁定时，iOS 可能要求先认证才能执行按钮。

App 只在高价值的状态转换时请求一次性系统提醒：首次建立 USB ECM 连接、恢复配套 App 到前台、完成和失败。普通的工具调用、进度变化和重复快照会静默更新。提醒按请求和状态转换去重；一个明确的新 USB 连接会话会获得新的连接事件 ID。

在 App、Agent Web UI 或其他本地 Agent 入口启动的任务使用相同的快照和本地更新路径。

## 显示状态

`status` 仍表示任务生命周期。`display.stage` 描述当前呈现，不会给任务管理器新增状态。各 stage 的文案由开发板目录 `live_activity_display.go` 定义：

| Stage | 标题（中文 / 英文） | 收起态短词（中文 / 英文） |
| --- | --- | --- |
| `thinking` | 思考中 / Thinking | 思考 / Think |
| `acting` | 操作中 / Working | 工具专属短词，例如 打开应用 / Open app、点击 / Tap、长按 / Hold、滑动 / Swipe、输入 / Type |
| `observing` | 查看屏幕 / Checking screen | 看屏幕 / Screen；等待页面稳定时为 等页面 / Wait |
| `recovering` | 操作受阻 / Action blocked | 受阻 / Blocked |
| `answering` | 整理结果 / Preparing results | 整理结果 / Summarize |
| `waiting_app` | 打开 Aico App / Open Aico App | 点我跳转 / Open app |
| `waiting_user` | 需要你操作 / Your turn；请求批准 / Approval needed；需要你选择 / Choose an option | 待操作 / Your turn；请求批准 / Approval；点我选择 / Choose |
| `canceling` | 正在停止任务 / Stopping task | 停止中 / Stopping |
| `completed` | 任务完成 / Task completed | 完成 / Done |
| `failed` | 任务失败 / Task failed | 失败 / Failed |
| `canceled` | 已停止 / Stopped | 已停止 / Stopped |
| `standby` | Aico | 待命 / Ready |
| `connecting` | 正在连接 Aico App / Connecting to Aico App | 连接中 / Linking |
| `connected` | Aico App 已连接 / Aico App connected | 已连接 / Linked |
| `disconnected` | 硬件已断开 / Hardware disconnected | 未连接 / Offline |

多个中间步骤可以共用一个 stage。不同步骤即使 stage 不变，也会更新 `short` 和 `detail`；例如 Device CLI 批处理会在 `acting` 和 `observing` 中依次展示触屏、等待页面和读取屏幕。短词最多四个汉字或十个拉丁字符。

任务语义以及实时活动显示的每一个文字都归开发板所有。App 和小组件只负责排版，不自行编写、翻译或保存文案。App 只决定开发板无法得知的内容：何时正在连接、已连接或离线，本机语音会话何时进行或播放，以及停止或挂断的点击正在处理中。这些状态的文案全部来自开发板的 `local_display`。

管理器接受取消后，任务显示 `canceling`，说明为“正在结束当前操作” / “Finishing the current operation”，直到执行器停止。迟到的进度不能恢复执行状态，终态也不会被迟到的模型输出覆盖。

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

每份快照还带有 `local_display`，即手机自行显示的内容所用的文案，语言与 Agent 设置一致：

- `standby`、`connecting`、`connected`、`disconnected`：手机无法询问开发板时进入的状态的完整显示内容。
- `stopping`：点击停止后、开发板响应之前显示的 `canceling` 内容。
- 回复在手机上播放时使用 `speaking_short` 和 `speaking_title`，语音会话进行但没有播放时使用 `voice_active_title`。
- `end_voice`、`ending_voice`、`stop_task`：控制按钮的名称。

App 按语言保留最新的 `local_display`，这是它唯一的一份文案。收到之前不会显示这些状态；开发板可访问时会先读取它的快照。

`status` 表示任务生命周期：

- `ready`：没有活动或保留任务，显示待命。
- `running`：任务正在执行。
- `needs_app`：配套 App 必须在前台（`waiting_app`）。
- `needs_user`：任务已结束，正在等待用户（`waiting_user`）。
- `completed`、`failed`、`canceled`：任务已结束。

`display` 是手机显示的内容：

- `stage`：取值见[显示状态](#显示状态)；仅当 `/api/live-activity/current` 没有可显示的任务时为 `standby`。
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
{"status":"ok","live_activity":{"request_id":"aico_standby","status":"ready","voice_active":true,"can_stop":false,"display":{"stage":"standby","title":"Aico","short":"Ready","detail":""},"local_display":{"standby":{"stage":"standby","title":"Aico","short":"Ready","detail":""},"connecting":{...},"connected":{...},"disconnected":{...},"stopping":{...},"speaking_title":"Speaking","speaking_short":"Speaking","voice_active_title":"Voice conversation active","end_voice":"End voice","ending_voice":"Ending voice","stop_task":"Stop task"}}}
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
3. 将 App 切到后台，确认已存在待命实时活动：标题为 `Aico`，短词随 Agent 语言为 `待命` 或 `Ready`。
4. 从 Agent Web UI 启动一个任务，确认卡片在不重新打开 App 的情况下变为 `running`。
5. 尝试一个需要登录的任务，确认卡片显示操作说明、停止运行，并一直保留到你让 Aico 继续。
6. 确认完成和失败的文本保持可见并只提醒一次；普通的进度和工具更新不得触发提醒。
7. 检查 App 和 Agent 日志中的 `live_activity` Wake 投递和本地开发板同步记录。
8. 从回环地址和 USB ECM 子网之外查询 `/api/live-activity/current`，确认请求被以 HTTP `403` 拒绝。
