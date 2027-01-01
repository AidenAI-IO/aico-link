---
sidebar_position: 8
---

# 会话记忆压缩

本文介绍 Aico 如何存储对话会话、把较长的对话压缩为摘要，并让被压缩的片段能通过 `recall_session_chunks` 召回。

会话记忆是[记忆平面](memory-plane.md)中的一种记忆，与长期记忆、设备记忆和任务 episode 记忆并列。它处理 Agent 发送给模型的对话 transcript，本页详细介绍它。同一机制在提示词层面的视角见[上下文生命周期](context-lifecycle.md)。

## 会话存储

对话由 `ContextManager`（`src/agent/internal/agent/contextmanager/`）持久化。每个角色在配置目录下都有自己的会话目录：

| 目录 | 使用方 |
| --- | --- |
| `<config>/sessions/backend/` | 后端 Agent 循环。压缩 chunk 写在这里。 |
| `<config>/sessions/user/` | realtime 输入模式下面向用户的上下文。 |

在设备上，`<config>` 为 `/userdata/agent`。一个会话目录包含：

```text
sessions/backend/
├── .current_session          # ID of the live session
├── .conversation_identity    # model/provider identity of the live conversation
├── <session_id>.jsonl        # append-only transcript, one message per line
├── <session_id>.meta.json    # lineage and token-usage sidecar
├── <session_id>/
│   ├── attachments/          # attachments registered in the session
│   └── tool-results/         # large tool results stored as artifacts
└── chunks/
    ├── index.yaml            # index of compacted chunks across all sessions
    └── <chunk_id>.jsonl      # messages removed from the live transcript
```

transcript 只追加不改写。改变上下文形态的操作（例如压缩或确定性裁剪）从不重写已有文件，而是创建一个新会话（*修订版*），在其 `.meta.json` 中记录 `parent_session_id`，然后让 `.current_session` 指向它。父 transcript 保留在磁盘上，用于审计和恢复。

当模型或提供商身份发生变化、某项配置变更需要开始新对话，或清除对话历史时，会开始一个新的根会话。清除历史会删除两个目录中的所有会话，包括其中的 chunk。

## 上下文预算

在每次模型请求之前，运行时会用当前模型的可用输入预算衡量活动 transcript，并执行两轮处理：

1. **确定性裁剪。** 当消息 token 超过预算的 `context_prune_threshold`，或保留的截图状态数量超过 `context_prune_state_limit` 时，会丢弃过期的状态快照并缩短较早的工具结果。这一步不调用 LLM，也不写入 chunk。
2. **对话压缩。** 当估算的提示词超过预算的 `context_compaction_threshold` 时，通过一次压缩模型调用对对话进行摘要。

压缩还会在以下情况下运行：在 agent 循环中两次工具迭代之间达到阈值时；提供商因超出上下文窗口而拒绝请求之后；以及作为最后手段，当裁剪无法让下一次请求低于硬性输入预算时。当模型使用提供商托管的压缩（Responses API）时，基于阈值的压缩会被禁用；硬性预算恢复仍然生效。

## 压缩

`Compactor.Compact`（`src/agent/internal/agent/compactor/`）按结构缩减 transcript：

- 开头的消息（`HeadN`，默认 2，通常是系统提示词和第一条用户消息）原样保留。
- 结尾部分（`TailN`，默认 3）原样保留，并扩展到覆盖整个当前用户轮次。
- 两个边界都会被调整，确保工具调用不会与其结果分开。
- 中间片段由模型进行摘要。摘要作为一条包裹在 `<summary>...</summary>` 中的用户消息插入到开头和结尾之间，并被标记为压缩摘要。

新的消息列表作为当前会话的修订版写入。提供商的响应 ID 会被清除，使下一次请求开启新的提供商对话，而不是接续过期的服务端状态。如果父会话在快照之后又被追加过内容，激活会被拒绝。

Agent 将主模型上下文窗口的 5% 作为摘要正文的目标上限。窗口为 32,000 个 token 时，目标上限为 1,600 个 token。窗口为 400,000 个 token 时，目标上限为 20,000 个 token。如果中间片段较短，或扣除受保护的消息、工具定义和摘要包装后可用输入预算较少，目标上限会相应降低。

摘要可以由独立的辅助模型生成。每次请求都为摘要提示和安全余量预留空间，并遵守已知的输出上限。对于使用数值推理预算的模型，Agent 会计入显式配置的预算或根据推理档位计算的预算。如果模型耗尽生成额度，重试时可以额外申请一份摘要目标长度的空间。仅返回空白内容不会增加生成额度。

在归档或激活修订版之前，Agent 使用相同的方法估算压缩前后的消息列表。加入包装后的摘要必须减少 token 总数，并使请求保持在预算内。

## 会话 chunk

在创建修订版之前，`SessionChunkWriter`（`session_chunk_writer.go`）会把被摘要的中间片段写成一个 chunk：

- 被移除的消息写入 `chunks/<chunk_id>.jsonl`。
- 在 `chunks/index.yaml` 中追加一条记录，包含 `id`、`session_id`、`file`、`status`、`summary`、`tags`、`entities`、`event_count`、`checksum` 和 `created_at`。
- `tags` 和 `entities` 由摘要和被移除的消息通过与 Episode 相同的确定性提取得出，因此遵循 [`memory/extraction.yaml`](configuration.md#memoryextractionyaml) 中的词表。

索引更新通过 chunks 目录上的文件锁串行化。索引记录写入失败时，写入器会删除新的 chunk 文件并返回错误。如果进程在写入 chunk 文件之后、更新索引之前停止，仍可能留下没有索引记录的 `.jsonl` 文件，召回无法找到它。在硬性预算恢复期间，chunk 先暂存在内存中，只有在压缩后的修订版被激活之后才会持久化，因此被拒绝的候选版本永远不会成为可搜索的历史。如果之后的写入失败，运行时会记录错误并继续运行，被移除的片段无法通过 `recall_session_chunks` 召回。

所有 chunk 共用 `sessions/backend/` 下的同一个扁平目录，因此在会话修订和模型切换之后依然保留，直到历史被清除。

## 召回

`recall_session_chunks` 通过 `MultiSessionChunkStore`（`multi_session_chunk_store.go`）检索聊天记录和归档片段。它接受：

| 参数 | 含义 |
| --- | --- |
| `chunk_ids` | 精确返回这些 chunk。优先于其他过滤条件。 |
| `tags` | 与 chunk 的 tags、entities 和摘要匹配的主题关键词。 |
| `entities` | 与 chunk 的 entities、tags 和摘要匹配的命名实体。 |
| `start_time`、`end_time` | 按用户轮次开始时间搜索已保存的对话。使用带时区偏移的 RFC3339 时间，含起点、不含终点。 |
| `limit` | 每页最多返回的结果数，默认 8 条，上限 200 条。 |
| `offset` | 从第几条结果开始，默认为 0。 |

前台检索聊天记录（`conversation`）时会排除当前请求和流式草稿。早于聊天记录的对话从活动会话的历史修订（`user_transcript`）中读取。日期查询按用户发起该轮对话的时间筛选，也会合并归档中匹配的轮次。主题查询会匹配归档索引中的摘要及元数据，并在截取聊天片段之前搜索全文。

结果按时间从新到旧排序。查询一整天时，使用用户当地连续两天的午夜作为起止时间。若 `has_more` 为真，保留原过滤条件并将 `next_offset` 作为下一次的 `offset`。若 `partial` 为真，部分历史无法读取。已保存的偏好、事实和屏幕快照通过 `recall_memory` 查询。

## 截图数据清洗

截图和操作后截图工具的结果带有 base64 图像数据。图像会被移到单独的状态消息中，`stripScreenshotData` 会从存储的工具结果中移除 `data` 字段，同时保留 `width`、`height`、`format`、`size` 和 `action_output`。这样可以让几 KB 的 base64 不进入 transcript 文本，也不计入 token 估算。过期的状态消息随后由确定性裁剪丢弃。

## 配置

| 设置 | 位置 | 作用 |
| --- | --- | --- |
| `context_prune_threshold` | Agent 配置 | 触发确定性裁剪的预算比例，上限为 `context_compaction_threshold`。 |
| `context_prune_state_limit` | Agent 配置 | 触发裁剪前最多保留的截图状态数。 |
| `context_compaction_threshold` | Agent 配置 | 触发对话压缩的预算比例。 |
| `tag_candidates`、`entity_suffixes` | `memory/extraction.yaml` | 为 chunk 打标签以便召回的词表。 |

默认值和校验规则参见[分组的运行时字段](configuration.md#分组的运行时字段)。
