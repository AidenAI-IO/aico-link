---
sidebar_position: 22
---

# Worker 循环复核

面向用户的后台或 GUI Worker 在满足复核条件时会自动执行 [Helper Model](configuration.md#model_settingsmodel) 的裁决。[现有 Loop Guard](configuration.md#conversation_settingstermination_policy) 优先处理已识别的循环。

复核随终止策略默认启用，关闭终止策略也会关闭复核。前台对话、静默任务和记忆整理任务不参与复核。

## 触发时机

```mermaid
flowchart TD
    A["Tool result"] --> B{"Loop Guard"}
    B -->|Stop| C["End run"]
    B -->|Notice or warning| N["Notify Worker"]
    N --> E["Skip Helper"]
    B -->|Clear| D{"3 empty searches or<br/>4 unchanged results?"}
    D -->|No| E
    D -->|Yes| F{"Same target and operation<br/>proposed again?"}
    F -->|No| E
    F -->|Yes| G["Helper reviews before dispatch"]
    G --> I{"Verdict"}
    I -->|continue| J["Run call"]
    I -->|redirect| K["Replan"]
    I -->|finish| L["Answer without tools"]
    I -->|stop| M["Report incomplete work"]
    classDef review fill:#E2F4EF,stroke:#006F60,stroke-width:2px,color:#0F2D27
    class G review
```

Loop Guard 只要提醒过一次，同一段停滞就跳过复核。连续 3 次查空，最早在**第 4 次查询前**复核。连续 4 次操作返回相同结果，最早在**第 5 次调用前**复核。只换关键词不重置计数。结果、工具、操作或用户目标改变时重新计数。

Worker 在本地将关键词与委派任务比对。任务中明确提到的另一目标单独计数。首个关键词的片段仍算同一目标。这是一种启发式判断。界面操作和 device-cli 设备反馈由现有规则处理。查询失败不计入成功查空次数。

## 裁决与限制

| 裁决 | Worker 的行为 |
| --- | --- |
| `continue` | 在现有预算和权限范围内放行本次调用。 |
| `redirect` | 跳过本次调用，提示 Worker 调整策略。 |
| `finish` | 跳过本次调用，只允许 Worker 用已有证据作一次文字答复。再次请求工具则停止并标记未完成。 |
| `stop` | 派发前停止，报告任务未完成。 |

每次 Worker 运行最多复核 2 次，每次最多 3 秒。运行中更改目标不补充次数。取消任务或收到新目标时丢弃旧裁决。超时、响应无效或复核次数耗尽时，普通调用沿用本地规则。若敏感手机工具需要复核，Worker 会在派发前停止。

Helper 只收到触发原因、工具类别、任务特征，以及最近最多 4 次调用和拟执行调用的关键词关系。它没有可用工具，也不会收到任务原文、原始参数、结果或截图。`worker_loop_review` 日志记录触发原因、裁决和耗时。

## 通讯录隐私

同一姓名连续查空 3 次后，下一次 `bridge_contacts` 查询若只传单个字或空关键词，可以触发复核。复核无法阻止首次调用就传空关键词，也无法保证精确匹配。[手机端协议](phone-bridge-protocol.md)仍使用关键词查询，授权范围需要独立校验。
