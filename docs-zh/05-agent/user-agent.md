# User Agent

守护进程拥有一个统一的 User Agent，提供 Classic 和 Realtime 两种引擎适配器。
`input_mode = "stt"` 选择 Classic，`input_mode = "realtime"` 选择 Realtime，没有灰度开关或第二套前台实现。
两种适配器共用 `sessions/user/` 作为展示对话。Classic 使用主模型和完整的运行时过滤 Agent 工具目录。无论使用哪家服务商，Realtime 都将任务交给同一个 Worker 管理器。

## 归属关系

`internal/useragent.Controller` 串行化前台准入、取消和模式切换。被中断的请求在其引擎返回前保持准入权。配置准备阶段会等待该边界再替换输入资源；准备失败时保留当前模式。

守护进程在引擎切换期间复用同一个 `agenttask.Manager`。Worker 复用现有的 Runtime 执行引擎、工具实现、记忆服务、Phone Bridge、定时任务和遥测能力。每个任务将其执行上下文存放在 `sessions/workers/<task_id>/` 下；设备工作保持串行。替换前台引擎不会取消正在执行的 Worker，也不会把用户对话交给它。硬件配置变更会等待活跃的 Worker 执行完成后再替换共享设备。定时任务创建和归档召回使用当前执行会话；Worker 的交互控制不能结束前台会话。

## 前台工具面

统一控制器不会让两种引擎拥有完全相同的工具列表。
Classic 保留重构前 backend agent 的工具面：每次运行都会解析完整的、按运行时过滤的工具目录，包括当前设备平台可用的设备控制、shell、搜索、MCP、记忆、调度和配置工具。该目录由 `Runtime.runTools()` 解析，因此硬件和 Bridge 变化会在下一次运行时生效。

所有 Realtime 提供商共用[客户端委派路由器](realtime-voice.md)，先匹配本地手机操作规则，未命中时调用辅助模型。GPT-Live、Qwen Live 和 Moss Live 使用原生事件，不接收前台工具。Gemini、xAI、Volcengine 和 Speko 仅接收 `delegate` 函数。

Classic 在每轮用户输入时注入当前状态和相关记忆。在首次设备命令前采集截图时，Classic 会短暂获取设备权限，在等待模型响应前释放。如果用户在 Classic 已获取本轮设备权限后补充指令，Classic 会复用该权限采集新截图，并继续持有权限直到本轮结束。如果 Worker 正在使用设备，Classic 会跳过截图并保留文字状态。用户已附上图片时也会跳过截图。Realtime 使用自己的会话上下文，不逐轮注入这些状态。

GUI Worker 在每次执行期间持有共享设备权限，覆盖观察和后续操作。需要用户协助时，Worker 会结束任务并释放权限。Classic 在第一次调用 `device-cli` 时尝试获取同一权限，并持有到当前轮结束。如果 Worker 已持有权限，命令不访问设备，而是返回 `device_busy` 和占用者的 `task_id`。对话和非设备工具可以继续使用。

## 现有任务与投递契约

仅 Classic 暴露 `create_agent_task`、`update_agent_task`、`query_agent_task` 和 `cancel_agent_task`。Classic 默认直接执行普通请求，只为需要在当前轮次之外继续的工作创建任务，例如用户明确要求放到后台的查找。Realtime 还会委托普通的设备操作和查找。两种模式下，任务被接受都不代表已经完成。Worker 可以在运行期间报告进展。[需要用户协助](human-handoff.md)时，会在最终回答中说明具体操作。

[GPT-Live、Qwen Live 和 Moss Live](realtime-voice.md) 使用客户端委派。三者都通过 `session.thinking.append` 接收进展，通过 `session.commentary.append` 接收最终结果。

如果 `query_agent_task`、`cancel_agent_task` 或 `update_agent_task` 找不到指定的 `task_id`，错误结果会附带 `tasks` 数组，列出候选任务的 ID、状态和简短的任务描述。查询和取消会列出未完成的任务及结果尚未送达的任务，更新则只列出仍可修改目标的任务。没有候选任务时返回空数组。查询时省略 `task_id` 仍会正常返回待处理任务报告。

EventQueue 同时传递 Worker 进展和最终结果。队列在内存中为每个运行中的任务只保留最新一条待处理的 `task.progress`，将 Worker 和定时任务的结果持久化到 `realtime-events.json`。原生 Live 将进展发送给当前绑定的委派。Gemini、xAI 和 Speko 在会话空闲时将进展静默写入上下文。进展不会进入结果合批、Classic 播报或待机手机通知。支持 commentary 的 Live 会话逐条推送事件，写入成功即确认。其他 Realtime 会话保留原有合批和播放规则。Classic 在语音会话期间或前台轮次结束后记录 notice 消息并广播到聊天通道。配置了 TTS 服务商和播放通道时，它还会播报结果的前几句，只有播完才算已送达。被打断或播放失败的结果会留在队列中，延迟后再次尝试；连续失败三次后视为已送达。没有扬声器时，notice 即是送达。Classic 不会为此打开语音会话。语音会话正在监听时到达的结果会在会话内播报，用户可以插话打断；根据用户说的话决定该结果是重播、只询问是否要听，还是放弃。相近时间完成的结果会合并为一次播报。

待机时，守护进程尝试通过 Phone Bridge 的 `notification_send` 发送本地通知，不拉起 App，也不启动对话。Classic 不能播报时，App 返回成功后任务结果才算送达。Classic 能够播报时，通知不代替播放，结果要等播完才离开队列。若没有可用通道或发送失败，事件留在队列中。会话接管前，守护进程会停止正在进行的投递并核对结果。它使用同一个队列，不存在第二个收件箱或投递账本。

定时任务保留现有的 routines 管理器和工具。到期工作使用串行的 Worker 执行通道及其记录的会话锚点。上下文副本仅在完整副本落盘后才安装生效。

## 对话存储

规范的前台对话目录是 `sessions/user/`。首次启动 Classic 时，仅在用户目录尚无对话的情况下才会复制现有的 backend 对话，其转录附件路径会被重映射，源目录保持不变；已有的用户对话始终保留。不存在旧引擎回滚/导出机制。中断的导入会在记忆消费者启动前继续游标迁移，废弃的导入副本会在启动或清空历史时清理。Classic 导入历史时会保留无转录文本的 realtime 启动身份元数据。

Classic 和 Realtime 在切换模型时保留可移植的消息和工具结果，并在新的上下文修订中剥离服务商特定的续传字段。清空历史会排空输入消费者、暂停共享任务管理器、清空现有队列和对话存储并重新挂载新打开的队列。短暂的队列重开失败会保持管理器暂停状态，并在重启已排空的输入监听前自动重试。Classic 在多次投递尝试间保留待确认状态，避免队列确认临时失败时重复发送通知。

产物清理沿用 backend、user 和 Worker 上下文的既有保留规则，在清理时动态发现新的 Worker 目录。原始 HTTP 日志清理会保护持有该监控器的 Runtime 的当前活跃对话。

本次重构复用 `main` 上已有的服务商、音频、任务、调度和存储能力。服务商修复、新事件类型、主动任务生产者和新通知 UI 不在本次变更范围内。
