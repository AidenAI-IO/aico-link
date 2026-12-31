---
sidebar_position: 17
---

# 实时语音模块

实时语音是 Agent 在 `input_mode = "realtime"` 下的全双工音频路径。
守护进程在一个实时会话中保持麦克风和扬声器开启，由所选提供商负责轮次检测、
语音生成、转写以及（在支持时）工具调用。

本页介绍仓库中的实现。提供商的线路协议细节单独记录在
[Qwen Live API 参考](https://help.aliyun.com/zh/model-studio/qwen-audio-live-api-reference)中；
不得将适配器包视为与 OpenAI 兼容的线路协议。

## 职责与边界

### 输入转写

实时音频理解和面向用户的转写是同一个提供商会话的两路独立输出。提供商直接使用
麦克风音频生成回复。客户端将用户最终转写用于 Web 历史记录和本地手机快捷操作，不会作为第二条文本提示词回传。

GPT-Live、OpenRouter、Qwen、xAI、Gemini、火山引擎和阶跃使用各自提供商原生的转写路径（部分 OpenRouter alpha 路由暂不返回用户转写，详见下表）。普通的 `[stt]` 配置只适用于
`input_mode = "stt"`，不会配置实时会话。已配置的 Agent locale 通过会话指令控制
实时回复的语言；它不会设置或限制提供商的输入转写语言。

实时路径分为三层：

```text
daemon/realtime_wakeup.go
  session lifecycle, audio capture/playback, history, task updates,
  notifications, tool execution, and chat bridge
              │
              ▼
internal/agent/realtimevoice
  provider registry, normalized events, optional capabilities,
  device/provider media negotiation, and managed resampling
              │
              ▼
  Native: qwen.go, openai.go, openrouter.go, xai.go, gemini.go, moss.go, volcengine.go, stepfun.go
  Broker: speko.go → mint credential, then delegate to Gemini Live or xAI
```

`realtimevoice.Provider` 和 `Session` 只暴露守护进程需要的语义：
PCM 上传、归一化事件、会话信息以及关闭/错误流。
认证、端点构造、JSON 帧、事件名称和原生音频格式都留在各个适配器内部。

`ProviderRegistry` 将提供商名称映射到工厂。`ProviderRegistry.Open`
随后将原始会话包装为托管会话，该托管会话会：

- 协商面向设备的输入和输出 `AudioFormat`；
- 当设备和提供商的采样率不同时，对单声道 PCM16 进行重采样；
- 转发归一化事件，而不暴露提供商的 JSON；
- 当 Gemini 声明运行时采样率时刷新输出重采样器；以及
- 根据实际的会话实现报告可选能力。

`Conversation` 包装器让可选操作保持显式。调用方必须对这些接口进行特性检测，
而不是假定每个提供商都支持它们：

| 能力 | 用途 |
| --- | --- |
| `KeepAliveSender` | 保持空闲连接，不请求回复 |
| `TurnCommitter` | 在提供商要求时发送客户端侧的轮次结束标记 |
| `ResponseInterrupter` | 在插话打断时取消/截断回复 |
| `VideoSender` | 在协商好的发送轨道上传输 H.264 屏幕视频，与工具图片输入无关 |
| `ToolResultSender` | 在实时连接上返回工具结果 |
| `NotificationSender` | 直接播报准备好的文本，无需发起文字对话 |
| `TextSession` | 注入文本并显式请求回复 |
| `NotificationSession` | 请求播报系统提醒或任务更新，不依赖文字聊天 |
| `CommentarySender` | 发送可向用户表达的进度或结果，不强制发起回复 |
| `ContextReplayer` | 重连后恢复最近的用户上下文 |

## 已内置的适配器

| 适配器 | 传输方式 | 说明 |
| --- | --- | --- |
| Qwen Live | JSON WebSocket | 上行 16 kHz PCM16，下行 24 kHz PCM16；支持双工对话、输入和输出转写、文本消息与客户端委派。历史通过指令提供。 |
| OpenAI GPT-Live | JSON WebSocket 或 WebRTC | 默认双向 24 kHz 单声道 PCM16。`gpt-live-1.2` 可选用 WebRTC 传输 Opus 音频和 H.264 屏幕视频。两种方式都支持字幕、文字输入、启动时载入文字历史和客户端委派。 |
| xAI | JSON WebSocket | xAI 实时事件别名被归一化为共享的事件模型 |
| 火山引擎 | JSON WebSocket | [豆包 Seed Realtime 1.0](https://docs.volcengine.com/docs/zh/doubao-voice/seedrealtime.md)（`1.3.0.0`）；上行 16 kHz PCM16，每帧 20 ms，下行 24 kHz PCM16。支持成对回放历史问答、委派 Worker 任务和主动播报通知，不支持文字提问或视频帧。 |
| Gemini | Gemini Live WebSocket | `setup`/`serverContent` 协议；输入/输出转写和函数响应；服务端 VAD 不提供 Aico 语音边界事件 |
| Speko S2S | HTTP 签发 + 委托给提供商的 WebSocket | 签发一个短期有效的提供商凭据，然后使用所选的 Gemini 或 xAI 适配器；有意拒绝 OpenAI/WebRTC 路由 |
| Moss | JSON + 二进制 WebSocket | [MOSS-Live 1.1](https://platform.moss.cn/docs/reference/moss-live)（兼容 ID `moss-live-1.0`）；16 kHz PCM 上行 / 48 kHz PCM 下行；立即确认播放数据块，使用客户端委派。仅支持语音输入（不支持 `/api/chat` 文本注入、配置 `voice` 或摄像头/屏幕帧）。 |
| 阶跃 | JSON WebSocket | [StepAudio 3 Realtime](https://platform.stepfun.com/docs/zh/api-reference/realtime/chat)（`stepaudio-3-realtime`）；双向 24 kHz PCM16；服务端 VAD、嵌套函数工具和 `delegate` 路由。回传工具结果后需要显式 `response.create`。模态固定为文本加音频，纯文本会话会被拒绝。没有原生 Live 委派事件。 |
| OpenRouter Realtime | JSON WebSocket | OpenRouter Realtime Alpha（`wss://openrouter.ai/api/alpha/realtime?model=<author>/<slug>`）；双向 24 kHz 单声道 PCM16。按 `model` 分发协议：对话式语音到语音模型使用带 `delegate` 工具的 **OpenAI Realtime GA** 事件协议（默认 `openai/gpt-realtime-2.1`，启用 `gpt-transcribe` 输入转写并在上游拒绝时自动回退；另支持 `openai/gpt-realtime-2.1-mini`、`x-ai/grok-voice`、`elevenlabs/realtime-v1-*`、`qwen/qwen3.8-omni-flash-realtime`、`qwen/qwen-audio-3.1-realtime-*`、提供转写、alpha 期间不支持手动取消并在回传工具结果后自动继续的 `google/gemini-*-live` / `google/gemini-live-1`、`microsoft/realtime-flash-1` / `microsoft/azure-realtime`、`fish-audio/realtime-1-mini`）；`openai/gpt-live-1` 和 `openai/gpt-live-1.2` 使用 **GPT-Live** 原生 WebSocket 协议（原生客户端委派、`openrouter-events` 会话元数据/费用事件，不支持 WebRTC 屏幕视频）。拒绝专用 STT/TTS 模型和单次延迟通道模型。 |

Speko 是一个控制面适配器，而不是另一个 PCM 中继。它的租约包装器会在过期前发出
`ErrSessionRotated`，使守护进程可以重连并重放持久化的实时上下文。

## 事件与历史生命周期

每次连接都使用相同的有界[对话快照](foreground-background-agents.md)。适配器负责传输近期文本和私有参考数据，不会因此请求回复：

- 原生 `openai` 适配器的 GPT-Live 只把近期对话传入 `session.input`；旧对话记录、时间和任务数据放入指令，不进入委派转写上下文。OpenRouter 上的所有模型都通过指令接收启动历史，因为各上游接受的历史条目和发送频率不同。
- Qwen Live 和 MOSS Live 通过 `session.update` 的指令接收带引号的历史记录块。如果加入某个区块会超过 16,000 个字符，MOSS 会跳过该区块，不会截断基础指令。
- Gemini、xAI 和 StepFun 在连接后重放文本和独立的参考信息。Speko 复用上游的重放机制，不会把快照放入向代理申请凭证的请求。
- 火山引擎重放完整问答对。若对话包含未配对的消息，则改用参考文本传递对话，避免丢失被打断的轮次。

守护进程消费与提供商无关的 `Event` 值。一个典型的音频轮次如下：

```text
audio → speech_started → speech_stopped → input_committed → transcript_final
      → response_started → transcript_delta/audio/tool_call
      → response_done or response_cancelled
```

提供商可能省略或重排这个序列中的部分事件。例如 Gemini 不发出 Aico 语音边界事件，
因此守护进程使用本地能量门限，仅用于防止用户说话时插入后台任务更新。
它并不替代 Gemini 服务端的轮次检测器。

当回复既没有聊天请求 ID 也没有提供商回复 ID 时，守护进程会分配本地回复 ID，
以便会话历史在没有最终转写时也能合并并保存转写增量。仅当事件流未记录该请求的
任何助手回复片段时，聊天完成事件才会补写回复。
如果 Gemini 在 `turnComplete` 后继续发送转写文本，Web 会话历史和已保存的用户上下文
都会更新同一条已完成的回复。守护进程会将迟到的分片合并到一个会话修订版本中，
保留回复原有的时间戳和用量，并在下一轮对话开始或会话关闭前保存尚未写入的文本。
被打断的回复迟到的转写会被丢弃，直到新的输入或模型轮次开启下一条回复。

用户的最终转写一到达就会追加到实时用户上下文中。助手的文本/转写只有在回复完成
且未被抑制时才会持久化。工具调用由支持后台执行的实时工具执行器执行；工具结果通过
`ToolResultSender` 回传，对于需要显式继续的提供商，会在该回复的所有结果都到达后
发送一个新的 `CreateResponse`。如果此时另一条回复正在播放、已被请求，或用户正在说话，结果会立即回传，但不再请求继续回复，因为已受理的任务之后会自行播报结果。
只有调用失败时，才会在那条回复结束后请求继续回复；如果下一条回复的上下文已包含该失败信息，则不再额外请求。

所有 Realtime 提供商都使用客户端委派。GPT-Live（含 OpenRouter 上的 `openai/gpt-live-*`）、Qwen Live 和 Moss Live 使用原生事件，不提供工具。
Gemini、xAI、Volcengine、Speko、StepFun 和 OpenRouter GA 模型仅提供 `delegate(objective, context?)` **一个函数**，
两个参数均为字符串。守护进程使用提供商的调用 ID 将函数调用转换为委派。
两种委派都由客户端通过同一个队列按顺序处理。
提供商取消函数调用只会撤回尚未执行的路由，不会停止已经派发的 Worker。

所有实时语音提供商共用同一套本地规则，支持简体中文、繁体中文、英文和中英混说，匹配不受回复语言限制。
提供商确认用户转写完成后，客户端可以在收到委派前启动单步手机操作。

Qwen 和 GPT-Live 只发送增量字幕，不提供已确认的语音结束信号。
适配器在收到首段回复字幕或出现 900 毫秒间隔时合并输入，供 Web 历史记录和轮次匹配使用。
中间分片、客户端自行合并的转写和断线时补存的转写都不会触发操作。
客户端收到委派后再匹配本地规则。文字聊天、依赖屏幕画面的操作和多步目标也需要委派。

收到明确的点按或长按语音分片后，客户端可提前读取一次原始屏幕画面。打开应用、导航和普通对话跳过预热。
用户重新说话、后续语句与当前操作冲突或会话取消时，客户端会在运行 UI Grounding 之前直接丢弃预热画面。
只有六秒内通过校验的同一轮视觉委派才会对预热画面进行标注并发给辅助模型。Worker 在执行前仍会用新画面复核。

先命中的请求负责启动操作。同一条指令的原生委派稍后到达时，可以接收正在执行的 Worker 的结果。
匹配的 `delegate` 调用会收到正常回执，两者都不会再启动 Worker。
双工提供商按音频轮次关联字幕。没有轮次 ID 时，客户端在五秒内对相同操作进行一次配对。
用户重新说一遍仍可执行相同指令。

未命中的转写不会单独触发辅助模型。收到新委派时，如果本次请求不是补充信息，路由器会用同一套规则匹配委派目标。
命中后直接创建 GUI 任务，跳过辅助模型请求和 Worker 的首轮规划。
手机正在执行其他任务时，只有与当前页面无关的完整指令（打开应用、回到桌面和打开系统面板）会排队，轮到时直接执行。
返回和滑动针对用户当时看到的页面，因此仍追加到当前任务，由 Worker 查看画面后再操作。

本地快捷操作支持系统导航、系统面板、单次滑动和启动应用。中文的“向下滑”“往下滑”都表示查看下方内容，
只有明确说“手指”时才按手指方向执行。Worker 也遵循这一约定。
对于 `open_app`，路由器会用完整应用名匹配内置别名，或匹配当前 Phone Bridge 上报的唯一可用应用名。
客户端不会遍历所有已安装应用。未知名称进入常规规划。
如果委派目标明确要求先启动应用，Worker 可以在启动期间并行检索相关记忆，核对屏幕后继续执行剩余步骤。

后台查询可以与独立的手机操作并行。辅助模型仍可查看后台任务，以便处理纠正和取消请求。
对于目标明确、独立的手机指令，GUI Worker 只接收本次操作的目标。路由器会保留用户明确指定的任务依赖。

等待用户确认的任务可以跨会话保留。转写和委派两条路径都会检查待确认的问题及选项。
等待用户选择或批准时，可能是在回答问题的指令由辅助模型处理，以便继续或结束原任务。无关的快捷操作可以在本地执行，原任务继续等待确认。
等待用户自行操作手机时（例如恢复画面或登录），手机指令不算回答，不影响快捷操作。

Live 模型收到的指令要求保留简短操作的原话。提供商在单步操作后附加的验证或汇报要求，
如果符合已知格式，且其中提到的方向或目标与操作一致，路由器可以在匹配和去重时忽略这些要求。
用户原话中的要求会完整保留，Worker 仍会验证操作结果。
用户已说完的指令与摘要一致时，以用户原话为准。

如果提供商的摘要改变目标或遗漏步骤，最近两秒内收到的用户转写可以否决本地快捷操作或辅助模型的单步建议。
问句、备选和复合操作进入常规规划，只有明确且安全的应用启动操作可以先行执行。
先到的委派无需等待最终转写即可继续处理。如果随后确认的转写是与待处理委派一致的完整本地指令，客户端会取消仍在进行的辅助模型请求并直接执行，
与转写先到时的处理一致；如果随后确认的转写与同一轮无字幕委派存在冲突，路由器会带上用户原话重新判断。用户重新说话后，新的转写不会用于之前的委派。
对于单次点按或长按，路由器可以将中文指令开头对当前页面的描述视为上下文。
使用手势前仍会检查完整指令中的安全限制。

其他请求由[辅助模型](configuration.md#model_settingsmodel)决定操作、目标任务和 Worker 类型。
辅助模型默认使用主模型，并在委派路由阶段自动关闭思考或使用最低推理档位以降低首动作延迟。
可选的固定选项决策模型不参与委派路由。
辅助模型超时时，如果目标是独立的单步手机操作，且没有等待用户选择或批准的任务，客户端会用原目标创建普通 GUI 任务。
对于独立的 GUI 请求，辅助模型可以在创建任务时附带一个可选的 `operation`。
客户端校验操作参数并在本地构造设备命令。纠正、取消和补充请求沿用常规路由。
命中否定、备选、重复操作或提交付款等敏感操作规则时，不直接执行。

处理点按或长按请求时，即使语音提供商没有接收视频，路由器也可能将**当前手机截图发给辅助模型**。
启用且可用时，[UI Grounding](ui-grounding.md) 会给截图加上编号框。
辅助模型按照画面选择目标的实际框编号，也可给出 0–1000 范围内的坐标。
列表中的序号不等于框编号。无法截图或辅助模型拒绝图片时，在同一超时预算内继续用文本路由。
没有提供操作或操作无效时，完整任务由 Worker 处理。

Worker 取得设备使用权后才执行输入。点按或长按前，先用新画面核对设备、截图尺寸和裁剪范围、
页面布局及目标区域。目标发生变化或路由截图超过 15 秒时，Worker 会重新查看画面并按常规流程规划。
目标变更会丢弃旧操作。应用启动得到手机桥接或系统搜索确认后，任务直接完成，无需再次调用模型。
单次导航或滑动发出后，板子最多用 1.5 秒在本地检查画面是否变化，不调用模型，也不会因为没有画面而一直占用手机。
没有看到变化时，任务同样结束，并说明效果未确认。
视觉点按和未确认的应用启动仍由模型核验。
单步输入完成后，除启动应用外，Worker 只能使用 `look` 和 `wait` 观察画面。应用启动保留包括系统搜索在内的完整恢复流程。

开启 iOS 键盘隔离时，Worker 在检查已规划的操作前先独占 HID。
通过手机桥接直接启动应用或执行指针手势时无需切换 USB 配置。
需要输入文字时才挂载键盘。

一次委派可以先取消多项任务，再按需新建或修改一项目标。辅助模型返回有序的 `actions` 数组。
守护进程对照候选列表校验整个计划，任务管理器在同一把锁内检查实时状态和队列容量后
再执行操作。目标未知、重复或已完成时拒绝整批操作。只有保留的目标使用本次委派的
进度和结果通道。彼此独立的新目标应分别委派。

如果辅助模型只返回一个更新操作，而目标 GUI 任务已正常完成，守护进程会用本地规则
重新匹配最新的独立指令。例如，手机此时空闲，就可以执行一次“返回上一页”。
守护进程使用原始请求，无需再次调用辅助模型，并记录
`delegation_guard reason=completed_gui_step`。补充请求、需要用户接手的任务、
内容冲突或尚未完成的转写均不适用。

新建或修改目标时，辅助模型在 `task` 中说明结束条件和汇报要求。用户明确指定数量时以用户要求为准。
Worker 可以复用已记录的发现，避免重复检查。

对于新增的设备操作，辅助模型只提供新增目标。已有运行中或等待启动的 GUI 任务时，
任务管理器会把新目标追加到该任务中，保留会话历史、任务 ID 和用户指定的执行顺序。
纠正原要求时，如果 Worker 类型不变，就在原任务中修改完整目标。需要更改类型时，先取消原任务，再创建新任务。
提供商已绑定任务的补充事件只能更新原任务，不能更改其类型。
被明确取消的任务不接收追加目标。如果原任务在路由期间已完成，
则单独启动新目标。后台查询、单独查询或调节 Aico 扬声器音量的请求，以及只涉及
Aico App 中已连接的手机数据的请求，都独立于 GUI 任务运行。
除非用户或上下文指明其他目标，否则辅助模型默认音量请求针对 Aico 自身的扬声器。
手机、应用和通话音量请求由 GUI 任务处理。如果不需要任何变更，辅助模型可以
返回 `{"actions":[]}`。此时 Live 不发送失败通知，函数调用收到 `{"status":"noop"}`。
缺少 `actions` 字段或该字段为 null 仍属于无效响应。

设备语音会话中，如果 `delegate` 函数调用经过 350 毫秒仍在等待处理，且语音提供商尚未发声，
板子可以播放一次本地短提示音，表示已收到请求。可在 `agent.log` 中查找 `delegation_cue queued=true`。
函数响应会返回实际路由结果。对于能立即执行的打开应用、导航和滑动，客户端最多等待三秒，
用 `{"status":"finished","result":"..."}` 返回实际结果，不再另行播报。这样所有使用函数调用的提供商都能得知当前状态。
排队、超时、需要模型核验或未能完成的操作先返回 `accepted`，结果随后照常汇报。

前台空闲后，Gemini、xAI、Speko、StepFun 和 OpenRouter GA 模型
仅通过 `SendText()` 接收每个运行中任务最新的待处理进展。进展只更新当前会话的上下文，
不请求回复，不再发送函数响应，也不写入可重放的历史记录。用户或模型说话期间，
新进展会替换待处理的旧进展。目标变更、取消任务或产生最终结果时，会撤回待处理的进展。
最终结果仍先调用 `SendText()`，再调用 `CreateResponse()`。火山引擎仅支持直接播报，
只接收最终结果，不接收中间进展。

实时语音提示词遵循 [GPT-Live 提示词指南](https://developers.openai.com/api/docs/guides/live-prompting)，
按配置的语言选择中文或英文，保留 `Backchannel policy`、`Interruption policy` 和
`Delegation policy` 三个标题。用户插话时停止说话，不自动取消任务。用户停顿时等对方说完，
不因沉默而重复提问。只有启用实时视频时才根据清晰的当前画面直接回答；其他情况下委派屏幕检查。
只有使用函数模拟委派的适配器才会收到 `delegate` 调用说明。保存的用户偏好会发给语音模型，
后端专用的记忆工具说明不会发给它。

Live 共用的会话指令会说明设备操作能力，要求即使是打开应用这样的单步操作也要委派。
单凭转写不会结束会话。排查 Moss 时，可在 `agent.log` 中查找
`Moss Live session.delegation.created`，判断适配器是否收到委派，还是模型只做了语音回复。

在 `agent.log` 中查找 `delegation_route`。`route` 字段记录 Worker 执行前选中的路径，
包括本地匹配（`local`）、辅助模型给出且通过校验的单步操作（`helper_step`）和常规路由（`helper`）。
转写直接命中时会记录 `route=local reason=transcript` 和任务 ID。
后到的委派命中去重时会记录 `delegation_guard reason=transcript_echo`。
后到的转写直接完成路由时记录 `transcript_settled`，超时后改为创建普通任务时记录 `helper_timeout`。
`helper_request` 记录辅助模型请求的耗时和错误，`direct_step` 记录单次操作的效果是否得到确认。
通过委派路由时，该事件还记录委派 ID、候选任务数、路由耗时（`helper_ms`，含可能的截图耗时）、
操作名称和路由结果（`applied`、`noop`、`ignored` 或 `failed`）。
`reason` 字段区分提供商错误、超时、空响应、输出截断、JSON 语法错误、响应结构错误、
无效操作计划及任务管理器拒绝等情况。这些事件不记录对话内容、任务目标或模型原始响应。
可通过 `delegation_preview reused=true` 和 `age_ms` 确认是否复用了预热画面及其时间间隔。
可通过 `delegation_guard` 排查转写冲突（`caption_mismatch`）、设备或后端变化
（`phone_changed`、`platform_changed`、`tools_changed`）及画面校验失败（`visual_unverified`）。
Worker 丢弃已规划的操作并重新查看屏幕时，会记录 `delegation_step fallback=look`。
新请求提交失败并不代表之前的任务失败，Worker 会单独报告执行结果。

所有 Realtime 提供商都会把结束当前对话作为独立请求委派，与任务操作分开。只有新的
委派被路由为 `end_conversation` 时，才会触发这种
[返回待机](foreground-background-agents.md#结束对话) 操作。无需告别语，不创建 Worker，
也不取消已有任务。没有相应委派时，即使模型口头告别，会话也会保持开启。

默认情况下，GPT-Live 在[主 WebSocket](https://developers.openai.com/api/reference/resources/live/primary-websocket/)
上发送 `session.start` 并等待 `session.started`。最近的用户与助手消息在原生 `openai` 适配器上通过启动时的
`session.input` 传入（在 OpenRouter 上则通过 `session.start` 指令传入，并协商 `openrouter-events`），不会当作新请求。文字输入使用 `session.thinking.append`，
委派 ID 为 null，并要求模型语音回复。文字聊天显示回复的转写，仍使用 Live 音频。

在原生 `openai` 的 `gpt-live-1.2` 提供商记录中启用 `screen_video = true` 后，语音会话改用
[Live WebRTC](https://developers.openai.com/api/docs/guides/voice-webrtc?api=live)。
Agent 通过 `POST /v1/live/sessions` 一次提交会话配置和 SDP offer，协商双向 Opus
音频和仅发送的 H.264 视频。`oai-events` 数据通道传输字幕、委派和汇报，不再发送
`session.start`。收到 `session.started` 后，Agent 才订阅板端 `frame_service` 的硬件编码
视频流（5 帧/秒，目标码率 2 Mbit/s）。模型可以直接回答清晰可见的屏幕内容，设备操作
仍然通过委派执行。采集失败时语音继续，模型会收到停止使用旧画面并委派屏幕检查的提示。
会话结束或重连前会释放视频订阅。

GPT-Live 和 Skydive 会为 WebRTC 连接期间浏览器采集的麦克风音频预留空间（最长 10 秒）。
每个发送周期最多发送三个 20 毫秒的音频包，追上实时进度后队列最多保留 160 毫秒的音频。
采集数据突发时会丢弃最早的样本，而不会阻塞扬声器播放。麦克风静音会清空 WebRTC 队列。
会话结束时，Agent 日志记录麦克风队列峰值和丢弃时长；
收到音频时还会记录下行 RTP 包数、丢包数和抖动，便于区分本地积压与网络问题。

OpenAI 的[客户端委派](https://developers.openai.com/api/docs/guides/live-delegation)
只提供 ID、目标和时间偏移，不含任务文本。适配器为延迟字幕预留 300 毫秒，不阻塞音频，
然后把新的用户输入和近期对话交给后端。对于任务请求，后端判断要创建、更新还是取消任务。打断语音本身不会
取消任务。即使没有收到转写，每次委派也会确定已处理的音频时间边界。
属于该时间段的迟到字幕只能用作上下文，不能成为新目标。文字输入按独立序号处理，不受音频时间偏移影响。

Qwen 在 `session.update` 中请求 `delegation: {"type":"client"}`，等收到
`session.updated` 后再发送音频。Moss 使用 `attach_session` 并检查
`session_attached.data.delegation`。收到
`session.delegation.created` 后，路由器根据目标、近期对话和可更新的任务，决定停止哪些任务、
新建 Worker 任务或完整替换某项任务的目标。收到 `session.delegation.cancelled`
（也接受 `session.delegation.cancel`）后，辅助模型选择要停止的任务。守护进程会拒绝
无效的目标，不会猜测。决策按顺序执行，不阻塞音频。修改目标会保留 Worker 任务 ID，
替换委派 ID；旧 ID 的取消事件即使延迟到达，也不会停止新目标。
路由期间会忽略重复的取消请求。如果路由失败，Worker 仍保留绑定，可再次请求取消。
在分配 Worker 前已撤回的请求不会启动任务。

用户插话会停止播报，但不会取消已经委派的工作。

Worker 将截图保存在自己的执行上下文中。语音模型接收任务汇报，而不是 Worker 的工具结果。
快照不包含历史工具调用和原始输出、设备状态、截图、音频、视频或委派 ID，不影响实时屏幕共享。

Seed Realtime 将 ASR 与播放控制分开。`response.created` 开始播放，
`response.canceled` 立即清空播放队列，`response.done` 则让剩余音频自然播完。
并行工具调用的结果按调用顺序合并到一条 `conversation.item.create` 中回传，
随后服务端会自动继续回复。

Seed 与其他实时提供商共用投递队列。Agent 通过 `speech_text_buffer.commit`
直接发送通知原文或简短的 Worker 任务汇报，无需提示模型朗读。
Seed 会把播报文本放入当前会话的上下文。Agent 在本地聊天历史中保存任务汇报，
但不保存私有语音通知。直接合成语音时（`chat_tts_text`），
`response.output_audio.done` 可能是会话关闭前的最后一个事件。
只有本地音频播放完毕，才会确认送达。

Qwen Live 分别发送输入和输出转写流，不提供明确的回复边界。适配器根据字幕时间戳和
静默间隔在本地划分回复。双工音频中的静音帧不会开启或延长回复。转写滞后时，Web UI
会把先说的内容放在对应回复之前，而不会把后来的插话提前。适配器不会提交音频缓冲区
或主动请求回复。文字消息通过 `session.item.create` 发送。
使用 `qwen-audio-3.1-live` 服务时，补充信息复用原有的
`delegation_id`，因此客户端按 `event_id` 对请求去重。

使用 `qwen-audio-4-live` 时，只要当前连接已受理过相同的 `event_id` 或
`delegation_id`，客户端就会忽略重复的
[操作](https://www.alibabacloud.com/help/en/model-studio/qwen-audio-live-server-events#session-delegation-created)。
`session.delegation.update` 只修改、恢复或替换 `target_delegation_id` 指向的任务，
即使该任务正在等待用户输入也是如此。后续进度和结果使用新的 ID 回传。

`session.delegation.get` 必须提供 `target_delegation_ids` 数组。只有显式传入
`[]` 才会查询本次会话中的所有任务。即使已完成的任务被移出历史记录，
只要仍需用户响应，查询就会返回 `waiting_for_user`。
`session.delegation.cancel` 必须使用 `target_delegation_id` 指定单个目标，
或使用 `target_delegation_ids` 指定至少两个
互不相同的目标，两个字段不能同时出现。适配器会忽略目标字段格式错误的请求。
每次有效的查询或取消操作都以本次操作的 ID 接收一条 `session.commentary.append` 回执。
同一批取消操作共用两秒的等待时间。排队任务的取消结果若未能写入，客户端会在此期间等待重试。
只要有目标无法停止或超时仍未确认停止，回执就会包含 `error`。

即使在文字会话中，双工推理也需要输入
音频时钟持续推进。与 [Qwen Audio Agent 的接入方式](https://qwenaudio.github.io/qwen-audio-agent/zh/voice-frontends/qwen-audio-live)一样，
适配器在没有采集音频或采集中断时，每次补发 100 毫秒的全零 PCM。文字聊天不会开启麦克风。

排查漏播时，在 `agent.log` 中用
`session.commentary.append` 的 `event_id` 匹配 `session.commentary.appended`
的 `client_event_id`。回执只表示 Qwen 已受理结果，不表示已播报。可对照回执的
`start_ms` 和同一会话时间线上后续的 `Qwen Live output transcript` 日志。

排查 Qwen Live 限流时，在设备上查看 Agent 日志。时间戳使用 UTC。

```sh
grep -E 'qwen_live_(upgrade_error|error|usage|closed)|session ended:' /userdata/agent/log/agent.log | tail -30
```

WebSocket 握手被拒绝时，`qwen_live_upgrade_error` 记录 HTTP 状态码以及服务端返回的
重试和限流响应头。连接建立后，将 `qwen_live_error` 与原有的 `session ended`
报错对照，查看服务端是否提供了 `error_code`、`error_param`、`error_metric` 和
`error_limit`。可用会话、请求和事件 ID 与百炼侧记录核对。仅凭通用的
`Throttling` 无法确定触发了哪项限制。

收到首个用量快照时记录 `qwen_live_usage`，之后每分钟最多记录一次。
报错和 `qwen_live_closed` 也会附上最近一次收到的累计用量及距今时间（如有）。
仅在服务端提供时记录 `usage_*_tokens`。`context_usage_ratio` 表示上下文占用比例，
`context_age_ms` 单独记录该样本距今的毫秒数。后缀为 `_60s` 的字段按秒统计当前连接
最近一分钟的数据。音频传输时长包含上行补发的静音帧和播放前被滤除的下行静音帧。
`sent_text_tokens_est_60s` 仅估算已发送的文字消息、任务进度和回传结果的 Token 数，
`instructions_tokens_est` 单独估算初始指令。账号级 RPM、TPM 和并发数需在
百炼侧按同一时间段核对。

在同一个回复中，语音和工具或后台任务的执行可能重叠，因此实时指令要求一道结果声明
门槛：在能体现实际结果的结果可用之前，模型只能确认自己正在处理请求；之后必须依据该
证据报告成功或失败。只表明工作已被接受、已排队或已开始的工具结果不算数。工具错误则
算作启动或更新工作失败，因此模型必须报告失败，而不是继续说自己正在处理。`delegate` 的接受回执
只是确认，实际结果来自最终任务更新。取消是另一回事：
`cancelling` 表示停止仍在进行中，只有 `cancelled` 才确认工作已停止；该状态既不是原
工作的成功也不是失败。不相关的请求必须启动自己的任务，而不是并入已有工作。

实现 `CommentarySender` 的 Live 会话由服务端负责播报。守护进程通过
`session.commentary.append` 逐条推送队列中的结果，即使正在说话也不等待。
不合批、不追加 `response.create`，也不检查播放情况。传输通道写入成功后即确认该事件；
写入失败时，该事件和后续事件仍留在队列中。提醒也按相同规则推送。服务端决定何时播报、
如何表达；静默或插话不会触发本地重播，守护进程也不会把下一次回复认作该事件的播报。

当前委派的汇报携带 `delegation_id`，提醒和此前会话的结果使用会话级 commentary。
GPT-Live 要求会话级上下文显式传入 `delegation_id: null`。每次追加上限为 500 个 token，
适配器保守地按 500 字节的上限在 UTF-8 字符边界处分段。
GPT-Live、Qwen Live 和 Moss Live 都通过 `session.thinking.append` 静默发送 `<progress>`，
通过 `session.commentary.append` 发送结果和提醒。Moss Live 每条消息最多 2,000 个 Unicode 字符。

GPT-Live 还支持[在一次客户端委派中多次更新](https://developers.openai.com/api/docs/guides/live-delegation#receive-a-client-delegation)。
Worker 的每条 `<commentary>` 都通过 `session.commentary.append` 发送标签内的文字，
沿用同一个 `delegation_id`，每次追加使用新的 `event_id`。这不会关闭委派或确认最终结果已送达。
Worker 向用户请求协助时，该请求是最终回答，而不是中间进展。

其他提供商会等到会话空闲。支持文本输入的提供商先接收私有消息，再接收回复请求。
通知回复是私有语音，播放排空后才确认，不会加入用户可见的对话历史。

在开发板上，发送最后一个音频块后，该播放会话在排空期间不再接受写入。Agent 会跳过这个
会话的保活请求，等到下一次回复时再打开新的播放会话，而不会结束语音对话。

对于不支持 commentary 的提供商，播报任务更新的回复完成、并且播放排空后才算送达。在它仍在
播放时发来的聊天会等它播完再开始。回复失败、被静音或没有播放完时，更新会回到队列，并被
标记为需要模型重新播报。扬声器静音期间，更新会等待，取消静音后再播报。同一条更新的回复
失败或没有播放完达到三次后即视为已送达，这样故障不会让它在整个会话中反复播报。当用户在
结果播报中插话时：

- 如果结果还没有播出任何声音，它会回到队列，在回答完用户之后完整播报。
- 否则，守护进程会记录一条关于打断的私有说明，仅在提供商支持文本输入时静默发送。随后由用户的
  话决定如何处理这条结果（决策 op `interrupted_report`，见
  [配置](configuration.md)）：如果用户还想听，就在回答完用户之后简短地重新播报；如果
  不想听，就丢弃；如果判断不清，模型只会询问用户是否还要听。同一条结果每再被插话一次，
  处理就降一级，从播报到询问再到丢弃，判断不清时再多降一级，因此用户一再插话的结果
  不会反复出现。

开发板无法知道被打断的结果用户听到了多少：它只知道音频是什么时候发出去的，而语音客户端
会从自己的缓冲区播放。

## 音频路由与 Web UI 语音模式

实时会话从一个 `RealtimeAudioIO` 端点
（`src/agent/internal/agent/realtime_voice.go`）获取音频：麦克风使用一个录音后端，
回复使用一个播放后端，格式均与提供商协商。对话、工具、转写和历史对每个端点都相同；
只有音频路径不同。

| 路由 | 发起方式 | 麦克风与扬声器 |
| --- | --- | --- |
| `device` | 说出唤醒词或双击设备按键 | 通过 `audio_service`（或本地主机后端）使用开发板音频 |
| `web` | Web UI 中的语音按钮 | 按下按钮的浏览器，通过 `/api/realtime/voice/ws` |
| `text` | 没有对话在运行时的一条 `/api/chat` 消息 | 无；向提供商请求文本回复 |

对于 `device` 和 `web` 路由，Web UI 显示相同的语音模式：输入框上方的光球、
麦克风和扬声器静音按钮，以及一个结束按钮。只有提供商支持文字输入时，输入框中
键入的文本才会注入到实时会话中。只有发起 `web` 会话的标签页会采集和播放音频；其他标签页，以及
`device` 会话期间的所有标签页，都只做显示。

`text` 会话不是语音模式。它不打开麦克风或扬声器，Web UI 不显示光球，
`GET /api/realtime/voice` 报告 `idle`。其回复以文本形式流式返回给聊天请求。
会话期间完成的后台任务结果会以文本形式投递到该会话中；需要播报的语音通知会保持待处理，
等待语音会话或独立的语音路径。

同一时间只运行一个对话。在 `device` 或 `web` 对话期间，关键词唤醒或双击唤醒会被忽略，
因此 `web` 对话结束时不会打开开发板麦克风。在 `text` 会话期间，说出唤醒词、双击设备按键或
点击 Web UI 语音按钮会结束该会话，并改为打开所请求的语音路由；对话历史会延续下来。
当提供商限制了会话时长时，守护进程会重连，对话在同一路由上以相同的静音状态继续。

GUI Worker 运行期间，守护进程会保留当前连接。连续 30 秒没有麦克风音频或回复结束事件后，
守护进程会在对话轮次之间检查适配器是否需要发送保活消息。文字聊天不会因此打开麦克风，
也不会添加用户消息。仅有排队中的任务或后台 Worker 时，不会触发保活。

- [Gemini Live](https://ai.google.dev/gemini-api/docs/live-api/session-management#inactivity-timeout)
  的 120 秒客户端空闲计时器不会因 WebSocket Ping/Pong 而重置，因此适配器会发送 100 毫秒的静音 PCM，
  这可能产生音频输入费用。xAI、StepFun 和非双工 Qwen 也使用各自采样率的静音音频，不提交轮次。
  Speko 沿用上游适配器的方式。
- [Moss Live](https://platform.moss.cn/docs/reference/moss-live) 使用 `ping` 事件。
  [GPT-Live](https://developers.openai.com/api/docs/guides/live-conversations)
  和[双工 Qwen](https://help.aliyun.com/zh/model-studio/qwen-audio-live-go-sdk) 已自行维持音频时钟。
  [Seed](https://docs.volcengine.com/docs/zh/doubao-voice/seedrealtime.md) 在采集停止和恢复时发送静音和取消静音事件。

如果提供商在 GUI 任务运行期间仍因空闲关闭会话，且用户未主动结束对话，守护进程会尝试重连。
重连期间音频可能中断。未发送的聊天请求会转交新连接；已发送的请求会报告中断，不会自动重发。
Live 委派 ID 只在原连接有效。运行中的任务等待重新绑定后再发送进展。如果任务结束时仍未绑定，
GPT-Live 会先收到队列中的 commentary，再收到最终结果，均作为会话级更新发送。

GUI 任务运行期间，如果只有本地麦克风检测到声音，而提供商始终没有确认该轮输入，
60 秒看门狗超时后只会解除输入等待，不会结束对话。实际请求或回复停滞时仍会超时。

Classic（`input_mode = "stt"`）会话使用相同的 Web UI 语音模式和端点，但只有
`device` 和 `web` 两种路由；Classic 会话在各路由上的行为请参见
[Web UI 语音模式](audio-features.md#web-ui-语音模式)。

Web UI 使用以下端点：

- `GET /api/realtime/voice` 返回 `available`（实时或 Classic 持续语音循环正在运行）、
  `state`（`idle`、`connecting` 或 `active`）、`route`、`muted`、
  `speaker_muted` 以及 `https_port`（Agent 正在提供服务时的 HTTPS 端口，用于把普通
  HTTP 页面重新打开到允许使用麦克风的地址）。
  已被要求停止的对话会立即报告 `idle`，即使守护进程仍在关闭它。
- `POST /api/realtime/voice/stop` 结束 `device` 或 `web` 会话，并让守护进程回到待机。
  它不会结束 `text` 会话。
- `POST /api/realtime/voice/mute` 接受 `{"muted": bool}`、
  `{"speaker_muted": bool}` 或两者同时提供。麦克风静音时发送静音，因此提供商持续收到
  连续的音频流，其轮次检测看到的是静音而不是停顿。扬声器静音时用静音替代回复播放，
  并丢弃已排队等待播放的语音；转写、工具和历史照常继续。扬声器静音期间本应播报的通知
  会保持待处理。
- `GET /api/realtime/voice/ws` 启动 `web` 会话。二进制帧在两个方向上都携带有符号
  16 位小端 PCM。Agent 发送 JSON 控制消息：`capture_start` 和 `playback_start`
  携带 PCM 格式，`capture_stop` 结束麦克风采集，`playback_stop` 在插话打断后丢弃
  排队中的语音，`ended` 携带会话结束的原因。关闭 socket 会结束会话。当另一个语音会话
  正在连接或处于活跃状态时，该端点会拒绝启动；正在运行的 `text` 会话会被结束，
  以便语音会话启动。

守护进程从不等待浏览器：回复音频会排队并在后台写入 socket。落后约 40 秒语音的浏览器
会被断开，会话随之结束。Agent 日志会记录浏览器语音 socket 关闭的原因。

浏览器回声消除不保证能去除通过 Web Audio 播放的语音，因此如果回复打断了自己，请使用耳机。
失败的 `web` 会话会在 Web UI 中报告错误，不会播放设备上的失败播报。

### 浏览器音频的 HTTPS

浏览器只向安全上下文开放麦克风，即 HTTPS 或 `localhost`。因此开发板的 Web 服务
同时监听 HTTP 和 HTTPS：

| 服务 | HTTP | HTTPS |
| --- | --- | --- |
| Config Web | `http://192.168.42.1`（80） | `https://192.168.42.1`（443） |
| Agent Web UI | `http://192.168.42.1:8080` | `https://192.168.42.1:8443` |

开发板的 Wi-Fi 地址使用相同的端口。HTTP 端口为兼容而保留。每个 HTTPS 端口遵循与
其 HTTP 端口相同的局域网访问规则，经由 USB 链路的请求在两者上都受信任。Agent 通过
`-https-addr` 启用 HTTPS，Config Web 通过 `--https-port` 和 `--tls-dir` 启用；
随固件发布的 systemd 单元已设置好这些参数。

开发板没有公网 DNS 名称，因此无法使用公开受信任的证书。开发板改为在
`/userdata/agent/tls/` 中保存一个本地证书颁发机构（`ca.pem` 和私有的 `ca-key.pem`），
由两个服务共享。先启动的服务负责创建它。每个服务会为客户端所连接的地址签发证书，
例如 `192.168.42.1`、Wi-Fi 地址或 `localhost`，并保存在 `certs/` 下，使其在重启
之间保持不变，直到临近过期。该颁发机构受名称约束，仅限回环、私有和链路本地地址以及
`localhost`，因此信任它不会让浏览器接受某个公网站点的证书。它保存在用户数据中，
因此在固件升级后依然保留。

使用浏览器语音：

1. 打开 `https://192.168.42.1:8443`（或开发板 Wi-Fi 地址的 8443 端口）。
   在普通 HTTP 页面上按下语音按钮会自动打开这个地址；通过 Wi-Fi 访问时，浏览器可能会
   在那里再次要求输入设备密码，因为它把 HTTPS 页面视为不同的站点。
2. 针对这个地址接受浏览器的证书警告。不需要安装颁发机构：接受警告后，页面仍然是安全
   上下文。每个地址都是一个独立站点，因此 USB 地址和 Wi-Fi 地址需要分别确认，
   有些浏览器在一段时间后还会再次询问。
3. 可选：将该颁发机构安装为受信任的根证书，以在该设备上消除警告。通过 USB 链路从
   `/tls/ca.pem` 下载，例如 `http://192.168.42.1/tls/ca.pem`。通过 Wi-Fi 下载会被
   拒绝，即使已经登录也是如此：安装根证书是一项信任决策，而局域网上的普通 HTTP 响应
   可能已被替换。在 macOS 上，用“钥匙串访问”打开该文件并将其设为“始终信任”。
   Firefox 有自己的证书存储，因此也需要在其中导入。

证书有效期以开发板的时钟为准。固件设置了一个接近真实时间的默认系统时间，因此在时钟
同步之前签发的证书仍会被浏览器接受。

要更换颁发机构，请删除 `/userdata/agent/tls/` 并同时重启 `aico-agent` 和
`aico-config-web`；只重启其中一个会让两个服务使用不同的颁发机构。之后，信任过旧
颁发机构的浏览器会再次显示警告。

## 配置

使用 `[voice_settings.mode].input_mode = "realtime"` 并选择一个命名的提供商记录：

```toml
[voice_settings.mode]
input_mode = "realtime"

[voice_settings.realtime.providers.qwen-main]
type = "qwen"
api_key = "$DASHSCOPE_API_KEY"
workspace_id = "ws-example"
model = "qwen-audio-4-live"
voice = "zhixia"

[voice_settings.realtime]
provider = "qwen-main"
```

省略 `model` 时，Qwen Live 默认使用 `qwen-audio-4-live`。如需继续使用原来的默认模型，
请设置 `model = "qwen-audio-4.0-realtime-preview"`。

提供商专用的凭据和路由字段属于
`[voice_settings.realtime.providers.<name>]`；`[voice_settings.realtime]` 用于选择记录。
轮次检测由提供商负责。所有字段及提供商可见性规则请参见
[Agent 配置参考](configuration.md#voice_settingsrealtime)。

## 测试与扩展点

提供商转换器和线路帧在 `src/agent/internal/agent/realtimevoice` 下有针对性测试。
托管会话测试覆盖媒体转换、事件转发和能力检测。守护进程测试覆盖配置、事件循环准入、
播放和通知行为。

添加一个提供商：

1. 在 `realtimevoice` 中实现 `Provider.Open` 和一个原始 `Session`。
2. 将原生事件归一化为 `Event` 值，并让原生载荷类型保持为适配器私有。
3. 只实现该提供商实际支持的可选能力接口。
4. 在 `DefaultProviderRegistry` 中注册工厂，并将其描述符添加到共享的提供商元数据中。
5. 在 Config Web 中启用该提供商之前，添加协议重放测试。

旧的 `rtclient` 包曾是 Qwen/OpenAI 专用的传输抽象层。它已不再是运行时依赖；
新代码应放在 `realtimevoice` 中，提供商特定的协议行为保留在对应的适配器里。
