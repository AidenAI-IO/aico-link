---
sidebar_position: 21
---

# 主动动态反馈

板端即时保存单条动态的 Like 或 Dislike。下一轮模型评估根据反馈筛选普通动态中的可选建议，并决定「发现」的选题及是否发布。

反馈沿用[主动动态](proactive-feed.md)的评估周期、`DONE` 后提交、通知频率、通知前刷新和删除去重规则。

## 改动范围

| 模块 | 职责 |
| --- | --- |
| `internal/feed` | 校验 `feedback_topic`，在 `items.json` 中保存 `feedback`，管理留存与偏好聚合 |
| `proactive_feed_http.go` | 提供反馈写入、撤销、重置和偏好查询接口。列表和详情返回当前反馈 |
| `proactive_feed_material.go`、`proactive_feed_agent.go` | 组装 `feed_preferences` 及单条反馈，校验 `feed_publish` 的主题，调整评估提示词 |
| `proactive_feed.go`、`proactive_feed_notify.go` | 协调反馈写入、条目更新与通知投递，防止已跳过的「发现」重新进入待发队列 |

## 流程

```mermaid
flowchart LR
    C["App / Web UI"] -->|HTTP| A["Feedback API"]
    A -->|Write| S[("Feed Store<br/>+ feedback")]
    S -.->|feed.updated| C
    S -->|Check source permissions| P["Preference summary"]
    P -->|feed_preferences| E["Feed evaluation"]
    M["Existing material"] --> E
    E -->|Commit after DONE| S
    S -->|Pending items only| N["Notifications"]

    classDef change fill:#E2F4EF,stroke:#006F60,stroke-width:1.5px,color:#0F2D27
    classDef keep fill:#F4F6F8,stroke:#9AA8B4,stroke-dasharray:4 3,color:#556673
    class A,S,P,E,N change
    class C,M keep
```

客户端只提交反馈值。板端在存储锁内校验条目、读取 `kind`、`feedback_topic` 和手机数据源，并原子写入反馈。状态变更提交后发送一次 `feed.updated` 事件。

```mermaid
flowchart TD
    A["Collect material on existing schedule"] --> B["Check permissions and build feed_preferences"]
    B --> C["Attach topic and feedback to existing_feed_items"]
    C --> D["Preserve required actions and filter optional content"]
    D --> E["Validate required topic in feed_publish"]
    E --> F["Commit after DONE as before"]

    classDef change fill:#E2F4EF,stroke:#006F60,stroke-width:1.5px,color:#0F2D27
    classDef keep fill:#F4F6F8,stroke:#9AA8B4,stroke-dasharray:4 3,color:#556673
    class B,C,D,E change
    class A,F keep
```

绿色节点表示新增或调整的逻辑，灰色虚线表示沿用现有逻辑。反馈不计为新素材，不触发额外评估。评估失败不影响已保存的反馈。

## 数据结构

### 主题枚举

`feed.Item` 新增 `FeedbackTopic string`（序列化为 `feedback_topic`）。`feed_publish` 每次调用均须指定 `feedback_topic`，板端按 `kind` 校验枚举值。

| `kind` | 分类依据 | 允许的枚举值 |
| --- | --- | --- |
| `ordinary` | 帮助类型 | `weather_advice`、`commute_traffic`、`travel_prep`、`schedule_assist`、`errand_logistics`、`health_insight`、`info_brief`、`unclassified` |
| `discovery` | 兴趣主题 | `technology`、`live_music`、`exhibitions`、`film_stage`、`food_dining`、`outdoors_travel`、`sports_fitness`、`reading_culture`、`lifestyle_deals`、`unclassified` |

无法归类时显式指定 `unclassified`。旧条目缺少该字段时按 `unclassified` 读取。模型在更新未分类条目时可使用该条目的反馈，但该反馈不计入 `feed_preferences`。

更新同一 `dedupe_key` 时，保留原有 `kind` 和具体主题。未分类条目需要更新内容时，若有匹配的具体主题则补齐。不得仅为补充主题而重新发布。补齐后，若所需数据源均已授权，已有反馈在原有 30 天有效期内计入该主题。

### 反馈存储与评估输入

`feed/items.json` 的 `fileState` 新增 `Feedback map[string]FeedbackRecord`（JSON 字段 `feedback`，按条目 ID 存当前选择）。旧文件缺这个字段时视为空映射，新 ID 不继承历史反馈。

```go
type FeedbackRecord struct {
	Value           string    `json:"value"`
	At              time.Time `json:"at"`
	Kind            string    `json:"kind"`
	Topic           string    `json:"topic"`
	RequiresSources []string  `json:"requires_sources,omitempty"`
}

type TopicHints struct {
	Overall string   `json:"overall,omitempty"`
	Prefer  []string `json:"prefer,omitempty"`
	Less    []string `json:"less,omitempty"`
	Avoid   []string `json:"avoid,omitempty"`
}

type Preferences struct {
	Ordinary  *TopicHints `json:"ordinary,omitempty"`
	Discovery *TopicHints `json:"discovery,omitempty"`
}
```

板端以 UTC 记录 `at`，将条目引用的手机数据源（`calendar`、`location`、`health`）去重、排序后写入 `requires_sources`。条目更新时合并新增依赖，保留原有依赖。反馈记录不含标题、正文及来源明细。

`feedMaterial` 的 `Preferences *feed.Preferences`（`feed_preferences`）按需计算，省略空列表、空分组和空字段，不单独持久化，也不写入长期记忆。

`existing_feed_items` 包含最新 20 条有效动态。每个条目（`feedItemSummary`）都包含 `feedback_topic`。若 Like 或 Dislike 的提交时间不晚于评估时间、距评估时间未满 30 天且所需数据源均已授权，条目会附带 `feedback`。主题为 `unclassified` 时同样适用。

### 数据源权限

评估和偏好查询共用权限检查。`requires_sources` 为空时无需手机授权。否则，`CompanionAppFacts().Current` 必须为真，且所有依赖均已在配置中启用并列入 `connected_apps`。检查未通过时，保留原记录，暂停计分，并从模型输入的对应条目中省略 `feedback`。

| 状态 | 处理规则 |
| --- | --- |
| 手机暂时断连 | 沿用最近一次已确认的共享清单。没有历史报告时暂停计分 |
| 已重连，尚未收到新报告 | 暂停计分，收到报告后重新检查 |
| 关闭任一依赖或撤销共享 | 立即停止计分。恢复授权后，仍在统计窗口内的反馈重新计分 |

## 偏好计算与应用

### 汇总规则

沿用单条反馈的时间和权限检查，仅统计具体主题与条目类型匹配的反馈。按 `(kind, topic)` 对全部留存记录分组，不受最新 20 条动态的限制。每个条目 ID 只计当前选择，净分 = Like 数 − Dislike 数。

| 主题净分 | 模型输入 | 生成策略 |
| --- | --- | --- |
| `>= +1` | `prefer` | 优先检索相关内容 |
| `0` | 省略该主题 | 沿用默认策略 |
| `-1` | `less` | 降低优先级，精简可选建议 |
| `<= -2` | `avoid` | 省略同类可选建议，跳过该「发现」主题 |

每个列表按净分绝对值降序、最近反馈时间降序、主题名字典序排列，最多保留 8 项。

### 「发现」整体推荐策略

在截取列表前，按最近 30 天全部有效的「发现」主题计算。**至少 2 个主题的净分为负，且所有主题净分之和 `<= -3`** 时，设置 `discovery.overall = "less"`，否则省略该字段。正分主题也计入总分。

当该字段为 `less` 时，板端将每个通知日的[发现](proactive-feed.md#发现)上限从 3 条降为 1 条，当天已发布的发现计入上限。模型仅在内容与用户兴趣高度匹配时才发布。每轮评估仍最多新增 1 条发现，每个通知日仍最多安排 1 次发现通知。普通动态及其通知频率不受影响。

```json
{
  "feed_preferences": {
    "ordinary": {
      "prefer": ["schedule_assist"],
      "less": ["errand_logistics"],
      "avoid": ["weather_advice"]
    },
    "discovery": {
      "overall": "less",
      "less": ["exhibitions"],
      "avoid": ["live_music"]
    }
  }
}
```

### 反馈优先级

模型在调用 `feed_publish` 前，按以下顺序处理反馈与偏好。

1. **必要事项优先**　保留必要操作、截止时间和实际风险，用户设置的提醒按原计划执行。
2. **更新已有条目**　同一条目 ID 的可选内容以 `existing_feed_items[].feedback` 为准。单条反馈与主题偏好冲突时，优先采用单条反馈。
3. **生成新条目**　同类新内容依据 `feed_preferences` 筛选。新 ID 不继承旧条目的选择，单条反馈仅通过聚合结果影响其他条目。

例如，用户喜欢演出推荐，但对某场演出点了 Dislike。即使 `live_music` 仍在 `prefer` 中，也不重复推荐该场演出，其他演出仍可入选。

### 对生成和通知的影响

下表说明主题偏好对生成决策的影响。`priority` 仅表示紧迫程度，不新增 `intent` 或偏好权重字段。

| 场景 | 影响范围 | `prefer` | `less` | `avoid` |
| --- | --- | --- | --- | --- |
| 用户设置的提醒 | 无 | 照常执行 | 照常执行 | 照常执行 |
| 普通动态 · 必要事项 | 附加建议 | 补充相关建议 | 精简建议，保留操作、期限和风险 | 省略附加建议，完整保留操作、期限和风险 |
| 普通动态 · 可选建议 | 整条建议 | 优先查并生成 | 合并或精简，减少单独发布 | 省略整条建议 |
| [发现](proactive-feed.md#发现) | 选题和是否发布 | 优先检索并核实 | 降低优先级，改选其他主题 | 跳过该主题 |

`feedAgentInstructions` 按 `weather_advice` 决定是否提供日常天气建议。台风导致的航班改签时间和必要操作必须保留。「发现」不得依据健康数据或用户到访过的地点推断兴趣。`feed_publish` 拒绝新增命中 `avoid` 主题的「发现」，允许更正已有条目。

### 「发现」通知状态

普通动态的反馈不改变待发通知。通知前刷新不读取偏好。以下规则只作用于收到反馈的「发现」条目。

| 事件 | 通知处理 |
| --- | --- |
| 待发时收到 Dislike | 原子保存反馈并将 `pending` 改为 `skipped`，保留条目 |
| 已发送或已在应用内展示后收到 Dislike | 保留 `sent` 或 `in_app` 及投递历史 |
| 同一 ID 更新，当前反馈仍为 Dislike | `PublishFrom` 按存储中的最新反馈保留通知状态，禁止重新置为 `pending` |
| 撤销 Dislike、改为 Like 或重置反馈 | 后续更正同一 ID 时只更新内容，用户已取消的通知保持 `skipped`，重启后仍然有效 |
| 新 ID | 按原通知策略处理 |

涉及通知的反馈写入先获取 `dispatchMu`，再获取存储锁，与投递及评估提交串行执行。若反馈先提交，发送前复查时排除该条目。若投递已完成，保留投递结果。写入失败时反馈和通知状态均不变。

## HTTP 接口与数据生命周期

集合级接口使用独立路径，避免与 `/api/feed/{id}` 冲突。

| 类型 | 接口 | 说明 |
| --- | --- | --- |
| 新增 | `PUT /api/feed/{id}/feedback` | 提交 `{"value":"like"}` 或 `{"value":"dislike"}`。返回 `200` 和更新后的条目 |
| 新增 | `DELETE /api/feed/{id}/feedback` | 撤销反馈并保留条目。有效条目无反馈时也返回 `204`。过期条目仍有留存反馈时一并清除 |
| 新增 | `GET /api/feed-preferences` | 按数据源权限实时计算 `feed_preferences`，返回 `200`。无有效偏好时返回 `{"feed_preferences":{}}` |
| 新增 | `DELETE /api/feed-feedback` | 清除全部反馈，保留条目、去重记录和投递历史，返回 `204` |
| 扩展 | `GET /api/feed`、`GET /api/feed/{id}` | 按 ID 关联 `feedback`（`"like"`、`"dislike"` 或 `null`）和 `feedback_topic`，返回 `200` |
| 调整 | `DELETE /api/feed/{id}` | 删除条目及反馈，取消通知，保留[去重记录](proactive-feed.md#动态条目)，返回 `204` |
| 调整 | `DELETE /api/feed` | 清空条目、取消通知，保留去重记录、评估进度及留存上限内的有效反馈，返回 `204` |

Agent Web UI 的 **For you** 支持改选反馈、再次点击撤销和 **Reset feedback**。Config Web 的 `POST /api/proactive-feed/clear` 调用 `DELETE /api/feed`，仅清空列表。

- **一致性**　以服务端提交顺序为准。`PUT` 重复提交同值不更新时间戳，不发送 `feed.updated`。反馈不修改内容版本或过期时间。内容更新保留反馈。
- **展示**　Dislike 后保留条目。客户端可在本地折叠条目。调用 `DELETE /api/feed/{id}` 会同时删除反馈。
- **留存**　有效条目的反馈超过 30 天仍可展示，但不再计分。条目过期、淘汰、由 Agent 移除或被 `DELETE /api/feed` 清空后，删除未分类及超期反馈，其余最多保留最近 100 条。全量重置（`/api/clear`、`/api/clear-all`、交接重置、配置重置）清除全部反馈。
- **错误处理**　请求体非法返回 `400`，目标条目不存在或已过期（撤销时也无留存反馈）返回 `404`，写入失败返回 `500` 并保留原状态，服务未启动返回 `503`。

## 验收

1. **持久化**　改选并重启后仅计最新选择。删除后拒绝迟到的写入。重复提交同值或撤销空反馈不发送 `feed.updated`。过期条目的留存反馈可撤销。
2. **数据权限**　已授权的手机暂时断连时继续计分。首次上报前、重连等待上报时或任一依赖被禁用时暂停计分，并从模型输入中省略该条目的反馈。重新确认授权后恢复。
3. **整体推荐**　两个「发现」主题净分为 −2、−1 时触发 `overall`。−4、+1 只有一个负分主题，−1、−1 总分不足，均不触发。验证列表顺序及截取前的总分。
4. **优先级**　同一主题 3 条 Like、1 条 Dislike，仍为 `prefer`。不重复推荐被否定的条目，其他同类内容仍可入选。`weather_advice` 为 `avoid` 时省略穿衣建议，保留航班改签时间和必要操作。
5. **投递**　覆盖反馈先提交与投递先完成两种顺序。验证同一 ID 更新不重新入队，撤销或改选不补发，写入失败时两个状态均回滚。
6. **清理**　`DELETE /api/feed` 保留符合条件的反馈。`DELETE /api/feed-feedback` 和全量重置清除全部反馈。
