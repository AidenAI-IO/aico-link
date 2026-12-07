# User Agent

守护进程拥有一个统一的 User Agent，提供 Classic 和 Realtime 两种引擎适配器。
`input_mode = "stt"` 选择 Classic，`input_mode = "realtime"` 选择 Realtime，没有灰度开关或第二套前台实现。
两种适配器共用 `sessions/user/` 作为展示对话，并暴露现有的任务工具来执行设备工作。Realtime 需要服务商支持文本/上下文注入；当前 Moss 适配器不支持该契约。

## 归属关系

`internal/useragent.Controller` 串行化前台准入、取消和模式切换。被中断的请求在其引擎返回前保持准入权。配置准备阶段会等待该边界再替换输入资源；准备失败时保留当前模式。

守护进程在引擎切换期间复用同一个 `agenttask.Manager`。Worker 复用现有的 Runtime 执行引擎、工具实现、记忆服务、Phone Bridge、定时任务和遥测能力。每个任务将其执行上下文存放在 `sessions/workers/<task_id>/` 下；设备工作保持串行。替换前台引擎不会取消正在执行的 Worker，也不会把用户对话交给它。硬件配置变更会等待活跃的 Worker 执行完成后再替换共享设备。定时任务创建和归档召回使用当前执行会话；Worker 的交互控制不能结束前台会话。

## 现有任务与投递契约

Classic 与 Realtime 暴露相同的任务 schema 和执行器。两者均使用 `create_agent_task`、`update_agent_task`、`query_agent_task`、`cancel_agent_task` 和 `response_user_action`。续跑使用现有的 `action_id` 和 `goal_revision`，没有独立的确认令牌协议。

现有的 EventQueue（`realtime-events.json`）负责任务结果、待确认操作、确认回执、持久化和恢复。Realtime 保留原有的合批和播报规则。当 Classic 空闲时，其适配器会将待处理的更新记录为 notice 消息，并通过现有聊天通道广播。它使用同一个队列和动作 checkpoint，包括续跑前的上下文校验，不存在第二个收件箱或投递账本。

定时任务保留现有的 routines 管理器和工具。到期工作使用串行的 Worker 执行通道及其记录的会话锚点。上下文副本仅在完整副本落盘后才安装生效。

## 对话存储

规范的前台对话目录是 `sessions/user/`。首次启动 Classic 时，仅在用户目录尚无对话的情况下才会复制现有的 backend 对话，其转录附件路径会被重映射，源目录保持不变；已有的用户对话始终保留。不存在旧引擎回滚/导出机制。中断的导入会在记忆消费者启动前继续游标迁移，废弃的导入副本会在启动或清空历史时清理。Classic 导入历史时会保留无转录文本的 realtime 启动身份元数据。

Classic 和 Realtime 在切换模型时保留可移植的消息和工具结果，并在新的上下文修订中剥离服务商特定的续传字段。清空历史会排空输入消费者、暂停共享任务管理器、清空现有队列和对话存储并重新挂载新打开的队列。短暂的队列重开失败会保持管理器暂停状态，并在重启已排空的输入监听前自动重试。Classic 在多次投递尝试间保留待确认状态，避免队列确认临时失败时重复发送通知。

产物清理沿用 backend、user 和 Worker 上下文的既有保留规则，在清理时动态发现新的 Worker 目录。原始 HTTP 日志清理会保护持有该监控器的 Runtime 的当前活跃对话。

本次重构复用 `main` 上已有的服务商、音频、任务、调度和存储能力。服务商修复、新事件类型、主动任务生产者和新通知 UI 不在本次变更范围内。
