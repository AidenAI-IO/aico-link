---
sidebar_position: 7
---

# Agent 上下文生命周期

本文从端到端的角度说明哪些内容会进入一次 Aico Agent 运行、每个上下文层来自哪里，以及何时刷新。它是对 [会话记忆压缩](session-memory.md) 和 [记忆平面](memory-plane.md) 的补充：前者侧重对话窗口压缩，后者侧重设备记忆、长期记忆和任务 Episode 记忆。

## 上下文层

每次运行都由多个层组装而成。有些层是持久化的记忆，另一些则是仅在本次请求内有效的提示词上下文。

| 层 | 来源 | 可见范围 | 持久化方式 |
| --- | --- | --- | --- |
| 基础指令 | 内置 Agent 指令加上 `agent.toml` 中的 `prompt` | Agent | 配置 |
| 运行时默认值 | 内置提示词规则、主机运行时信息 | Agent | 不持久化 |
| 轮次状态 | 每个用户轮次之前的状态消息：设备类型、`controller_time`、`controller_timezone`、`shared_files`、截图 | Agent | 对话历史 |
| Skill | Skill 索引加上已激活的 `SKILL.md` 内容 | Agent | Skill 文件和 Skill 状态 |
| 运行时上下文 | `RunRequest.RuntimeContext`，例如语音打断说明 | Agent | 对话记录 |
| 工具目录 | 解析后的内置工具加上 Skill 工具 | Agent 可调用 | 不在记忆中持久化 |
| 用户画像 | 长期记忆中已保存的画像、偏好和规则记忆 | Agent 系统提示词的最后一节；也会放在实时指令的末尾 | 文件系统记忆 |
| 召回的设备记忆 | `recall_device_memory` 工具结果 | Agent 工具上下文 | 文件系统记忆 |
| 对话历史 | 当前会话的对话记录，被压缩的消息由一条压缩摘要代替 | Agent | 会话对话记录 |
| 输入附件 | `RunRequest.Attachments` | Agent 用户消息 | 仅当前运行 |

## Agent 执行循环

Agent 使用一个精简的执行循环：通过工具调用处理用户输入，并直接生成响应。所有运行共享由 `MaxIterations` 控制的同一个迭代预算。

执行流程：

```text
Run starts
  |
  v
Agent receives user input and context
  |
  v
Agent decides on action (tool call or final answer)
  |
  v
Execute tool calls as needed
  |
  v
Generate final response
  |
  v
Run ends
```

在整个执行过程中，Agent 可以使用所有已注册的工具，并根据请求的复杂度自行决定任务拆解策略。

## 提示词结构

在当前执行循环中，`Runtime.Run` 会在执行前构建一个 `RoleProfile`。Agent 系统提示词包含：

1. 角色身份；
2. 基础指令；
3. 设备记忆证据指引；
4. 环境说明和内置默认行为；
5. 屏幕信息持久化规则；
6. 可用 Skill 摘要；
7. 角色规则；
8. 响应语言指引；
9. 用户画像一节（如果用户保存了画像、偏好或规则记忆）。

系统提示词是会话对话记录中的第一条消息。自上一个任务以来保存的提示词设置（例如语言区域或时区）会在下一次运行时改写它；用户画像变化时会写入对话记录的一个新修订版本，因此画像不变时提供商的提示词缓存得以保留。工具以工具 schema 的形式发送，而不是提示词文本；完整的 Skill 指令通过 `skill_read` 的结果进入上下文。

每次模型请求都把对话记录作为原生聊天消息发送：系统提示词、之前的轮次（被压缩的轮次由一条压缩摘要代替），以及当前轮次的运行时上下文、`<state>` 消息、用户消息和工具交互。

## 记忆召回

用户画像一节是唯一注入 Agent 系统提示词的记忆。它列出已保存的画像、偏好和规则记忆，长度约限制在 1,500 个字符以内；事实和敏感记忆从不列出，需通过 `recall_memory` 获取。系统提示词中没有会话摘要：被压缩移出的对话通过 `recall_session_chunks` 按需召回。

设备记忆内容不会在执行前注入。当任务实质上依赖已保存的设备或 UI 知识时，模型可以按需调用 `recall_device_memory`。运行时不会在执行前运行相关性路由器，不会强制第一次工具调用，也不会改写模型的查询；该工具会把它实际返回的 ID 记录到 Episode 上。

正常的设备记忆召回只返回处于活跃状态且适用的记录，最多五条结果，输出约 4,800 个字符。有争议的记录和旧版冲突记录只对后台整合可见。

## 运行生命周期

从宏观上看，一次运行遵循以下顺序：

```text
RunRequest
  |
  v
normalize input and activate requested skills
  |
  v
resolve model, context window, tools, and memory handle
  |
  v
start EpisodeRecorder
  |
  v
build role profile; load or rotate the session transcript and refresh its system prompt
  |
  v
append runtime context, turn state, and user message to the transcript
  |
  v
agent execution loop, pruning and compacting the transcript as needed
  |
  v
commit run: request a debounced user-profile rebuild
  |
  v
commit task Episode and notify background consolidation
```

`CurrentEnvironmentHints` 是运行时已经知道的轻量事实，例如截图尺寸、语言和最后观察到的 App 名称。它们不得执行任何设备操作。如果需要最新的屏幕证据，Agent 必须使用工具。

## 更新机制

### 运行时上下文

`RunRequest.RuntimeContext` 携带来自语音路径的请求级事实。存在时，它会作为一条助手消息追加到对话记录中，位于本轮的 `<state>` 消息和用户消息之前；它从不写入长期记忆或设备记忆。手机状态则通过 `<state>` 消息到达模型。手机桥接（Phone Bridge）维护连接状态、平台、心跳时间、App 前台/后台状态、返回入口状态、PiP Bridge 状态以及最新的手机环境。每次运行在 `<state>` 块中接收紧凑的状态事实：`app_connected`、`app_state`、`app_platform`、`app_pip_enabled`、`app_fgs_enabled`、`app_connected_apps`（用户在配套 App 中连接的手机数据）以及 `app_time_zone`（手机时区）。桥接断开时，过期的环境数据会被清除，但会保留最后一次的已连接应用和手机时区，因为处于后台的 iOS App 仍会执行数据命令。实时语音模型不接收 `<state>`；它的会话指令中包含同样的已连接应用和手机时区，会话时间也按手机时区计算。

工具可用性与面向模型的运行时上下文文本分开评估。在每次对话运行之前，Agent 会根据同一份实时的 Phone Bridge 和 BLE 能力，过滤仅限 App 的工具及其支持的操作。`open_app` 始终保留，因为它可以选择 BridgeOpenApp，或回退到 SearchLaunchApp。当为 HTTP(S) URL 配置了可见浏览器回退时，`open_url` 也会保留。只有当前台 Phone Bridge、灵动岛恢复、PiP/FGS 轮询、iOS BLE Wake 或直接 BLE 通知查询路径能够执行相应操作时，才会暴露 `bridge_notification`。`bridge_clipboard`、`bridge_calendar`、`bridge_contacts`、`bridge_location` 和 `bridge_health` 仍保持注册，但每次运行都会从模型的工具目录中移除；模型通过 `device-cli app ...` 命令使用它们（参见 [device-cli](device-cli.md)）。

外部运行时信号就是通过这种方式添加面向模型的事实。例如，当物理唤醒按键打断一个进行中的语音轮次时，下一次语音输入会收到描述该打断的运行时上下文。

### 会话对话记录

对话是每个会话一份只追加的对话记录。后端 Agent 把它的会话保存在配置目录下的 `sessions/backend/` 中，实时语音对话则把自己的会话保存在 `sessions/user/` 中：

```text
sessions/backend/.current_session        # ID of the live session
sessions/backend/<session_id>.jsonl      # transcript, one message per line
sessions/backend/<session_id>.meta.json  # parent session and token usage
sessions/backend/<session_id>/           # attachments/ and tool-results/
```

每次运行都会在发生时把运行时上下文、`<state>` 消息、用户消息、工具交互和助手输出追加到当前对话记录中，每次追加都会同步到磁盘。构建提示词时，这些消息作为原生聊天消息发送；不会把它们渲染进 `Conversation history:` 文本块，也不会添加边界标记。

不存在会话边界检测：每次运行都延续当前的对话记录。只有在对话记录被改写或重置时，会话才会轮换：

- 压缩、裁剪或用户画像变化会把改写后的消息列表写成一个新修订版本，其 `.meta.json` 记录父会话；
- 更换模型或提供商时，会在下一个任务边界开始新的对话；
- 清空历史会删除会话文件，并开始一个空会话。

激活某个会话时，会把它的 ID 记录到 `.current_session`。之前的对话记录仍保留在磁盘上，但不会被加载进提示词。

### 会话压缩

压缩在执行循环内部、针对模型可用的输入预算进行，而不是在运行结束后作为维护任务执行。在每次模型请求之前，Agent 会先裁剪过期的 `<state>` 快照和较早的工具交互（`context_prune_threshold`、`context_prune_state_limit`）。当上下文达到 `context_compaction_threshold` 时，压缩器保留最前面两条和最后三条消息（并扩展到覆盖整个当前轮次以及完整的工具调用对），把中间部分替换为一条 LLM 摘要消息。阈值参见 [配置](configuration.md#分组的运行时字段)。

如果摘要为空白或被截断，Agent 最多重试两次。只有模型触及输出上限时，才会尝试增加输出额度。如果初始提示超出窗口，Agent 会先尝试缩短后的提示。缩短操作只影响摘要提示中的历史工具参数和结果，保留工具错误、必须完整保留的结果和已有占位内容。原始消息仍可用于归档。

如果摘要仍未通过检查、空间不足或无法缩减上下文，只要请求仍在可用输入预算内，Agent 就会保留当前历史，并在本次运行中跳过后续由阈值触发的摘要。重试不会重复执行 GUI 操作。本地裁剪、输入硬上限和模型服务商的上下文溢出恢复仍然生效。摘要预算详见[会话记忆压缩](session-memory.md#压缩)。

当前上下文窗口在可用时来自 `ModelResolver.Spec()`。未知模型回退到 `memory/extraction.yaml` 中的 `context_window`。

被压缩的消息会写成一个分块：

```text
sessions/backend/chunks/index.yaml
sessions/backend/chunks/<chunk_id>.jsonl
```

索引记录每个分块的会话、摘要、标签和实体，`recall_session_chunks` 会跨所有会话搜索它们。未能持久化的分块无法召回；失败情形参见[会话记忆](session-memory.md#会话-chunk)。

### 长期记忆和画像

长期记忆把用户偏好、规则、事实、操作流程和手动保存的记忆存放在：

```text
memory/long_term/
```

`save_memory` 和 `forget_memory` 工具会更新这个存储。`profile.md` 通过长期记忆画像流水线重建，并带有防抖，以避免在集中写入时反复重建。

在同一个运行时内，记忆工具、`MemoryPlane` 和画像重建共享同一个 `LongTermMemoryStore`。它的已解析 Markdown 缓存有固定的准入上限，因此全量扫描既不会让内存无限增长，也不会不断替换掉有用的工作集。长期索引第 2 版带有 `expires_at`，使搜索和画像生成可以在读取 Markdown 文件之前就排除已过期的条目。

### 设备记忆和 Episode 记忆

Episode 记录器会在运行期间捕获工具调用、工具结果、截图、用户纠正和记录的结果数据。`MemoryPlane.CommitEpisode` 持久化这份轨迹并通知共享的后台 `MemoryWorker`；该 worker 随后在公共空闲窗口内调用 `EpisodeProcessor`。

常见的 Episode 事件类型：

| 事件类型 | 记录时机 |
| --- | --- |
| `tool_call` / `tool_result` | 执行期间 Agent 使用工具时 |

主要存储包括：

```text
memory/device/
memory/episodes/
memory/lifecycle/
```

成功与否不会限制学习。worker 会独立评估目标是否完成，然后在有直接证据支持时，创建或更新操作流程、导航、校准、失败或事实类设备记忆。

确定性的设备和 App 画像与 LLM 生成的经验教训分开存放。自动 Episode 学习不会向长期记忆写入用户画像、偏好或规则条目。

## 对话历史 API

8080 端口上的 Agent Web UI 和配套 App 通过 `GET /api/history` 读取显示的上下文。在单核开发板上，转换和序列化很长的上下文会与正在运行的任务争抢资源，因此客户端按页读取。

| 查询 | 响应 |
|---|---|
| 无 | 旧版行为：以 JSON 数组返回完整历史，供旧客户端使用 |
| `limit=N` | 最新的 `N` 条消息（默认 50，最多 200） |
| `before=I&session_id=S&limit=N` | 截至索引 `I` 的最多 `N` 条消息，用于向上翻看 |
| `after=I&session_id=S&limit=N` | 从索引 `I` 到末尾的消息，用于增量刷新 |

分页响应是一个对象：

```json
{"session_id": "…", "total": 120, "start": 70, "end": 120, "has_more": true, "reset": false, "messages": [ … ]}
```

`start`、`end` 和 `total` 计数的是原始上下文消息，包括系统提示词等隐藏消息，因此只要 `session_id` 不变，它们就始终是有效的游标。每条消息的 `request_id` 为 `context-<role>-<index>`，使用同样的绝对索引，因此一条消息在不同页之间保持同一个身份。当游标无法被满足时（清空或重写后出现了另一个 `session_id`、索引超出末尾，或 `after` 刷新落后超过 `limit` 条消息），响应会返回最新一页并带上 `reset: true`，客户端应替换掉手中已有的内容。

消息的 `type` 取值为 `user`、`assistant`、`tool_call`、`tool_result`、`notice`、`state` 或 `proactive` 之一。`proactive` 消息是 Agent 在任何用户轮次之外主动发起的助手消息；参见 [主动消息](#主动消息)。

聊天响应（`/api/chat` 的 `done` 和 `error` 事件，以及 `/api/chat/result`）在 `history` 中只携带最新一轮：从最后一条用户消息开始的消息，最多 200 条。客户端通过 `/api/history` 读取更早的消息。

## 主动消息

Agent 可以主动开口。`POST /api/proactive` 携带 `{"content": "..."}`，会把文本作为标记为 `proactive` 的助手消息添加到后端对话中，然后决定如何告知用户：

| 配套 App 状态 | `delivery` | 用户看到的内容 |
|---|---|---|
| 已连接且处于 `active` | `chat` | 聊天页面中的这条消息 |
| 不在前台，但有可用的通知路由 | `notification` | 一条带有该消息的本地通知；打开聊天页面时也能看到 |
| 没有通知路由 | `deferred` | 下次打开聊天页面时看到这条消息 |

历史是唯一的记录：每种结果都会在聊天页面中显示同一条消息，因此不需要单独排队。通知路由与 `notification_send` 已在使用的路由相同（前台 WebSocket、PiP 或 Android 前台服务队列，或 iOS 上的 BLE 唤醒）。它从不通过返回入口恢复 App，因为通知不应把用户拉进 App。如果发送失败，`delivery` 为 `deferred`，`error` 会说明原因。

追加操作会等待正在运行的任务结束，因此主动消息绝不会落在工具调用与其结果之间。模型看到的是一条普通的助手消息，所以用户的回复会接着它继续。追加完成后，旧版事件流会携带这条消息，语义流会发出 `message.appended`，通知已打开的聊天视图重新加载历史。

当 `input_mode = "realtime"` 时不支持主动消息，因为此时实时语音会话拥有显示的用户上下文；在这种情况下该端点返回 `409 Conflict`。

## 存储布局

```text
/userdata/agent/
|-- sessions/
|   |-- backend/
|   |   |-- .current_session     # live session ID
|   |   |-- <session_id>.jsonl   # transcript
|   |   |-- <session_id>.meta.json
|   |   |-- <session_id>/        # attachments and tool results
|   |   `-- chunks/              # compacted messages and index.yaml
|   `-- user/                    # realtime voice conversation
`-- memory/
    |-- long_term/
    |   |-- profile.md           # synthesized profile
    |   |-- index.yaml
    |   `-- memories/
    |-- device/
    |   |-- profile.yaml
    |   |-- apps/
    |   |-- procedures/
    |   |-- navigation/
    |   |-- calibration/
    |   `-- failures/
    |-- episodes/
    |   |-- index.yaml
    |   `-- <yyyy>/<episode_id>/
    `-- lifecycle/
```

## 不变式

- 运行时上下文属于本次请求及其对话记录；不要把它当作持久记忆使用。
- 改写对话记录会开始一个新的会话修订版本；之前的对话记录保留在磁盘上，但从不加载进提示词。
- 被压缩的消息通过 `recall_session_chunks` 按需召回；系统提示词中不会注入会话摘要或边界标记。
- Agent 能看到检索到的经验记忆，并自行管理执行策略。
- 工具结果和截图是当前运行的证据；可复用的经验只会在 Episode 提交之后或显式调用记忆工具时写入。
- 设备操作必须基于当前的工具观察结果或截图，而不能只依赖记忆中可能已过期的状态。
