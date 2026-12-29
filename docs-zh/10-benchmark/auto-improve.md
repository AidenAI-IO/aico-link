---
sidebar_position: 5
---

# Benchmark 自动改进

> 状态：配置前处于禁用状态。分析已在自托管 runner 上运行过，并在合并前的试运行中提交了一个真实的 issue；
> 在新窗口中对已打开 issue 追加评论的行为已有测试覆盖。该流水线从不修改代码。

自动改进（auto-improve）会分析已完成的每日基准测试运行，并将有证据支撑的缺陷报告为 GitHub issue。
开发者在本地修复每个 issue，通常借助编码 Agent；issue 的写法就是为了作为该 Agent 的起点。
仓库中不会有任何内容被自动修改。

自动改进优先分析日测证据和当前源码，只有需要解答具体疑问时才重跑任务。
每项发布的发现都要通过程序校验和独立审计。默认每次运行最多提交三个新 issue。

```mermaid
flowchart TD
    A["Odd-day trigger"] --> B["Collect pending daily runs"]
    B --> C["Diagnosis (read-only model)"]
    C --> D["Evidence checks"]
    D --> E{"What evidence is needed?"}
    E -->|"daily evidence sufficient"| H["Independent batch audit"]
    E -->|"specific question"| F["Rerun one representative task"]
    E -->|"cannot verify"| G["Record insufficient evidence"]
    F -->|"usable evidence"| H
    F -->|"inconclusive"| G
    H --> I["Deduplicate against issues; cap new issues"]
    I --> J["Publisher rechecks and files or comments"]
```

## 流水线

1. **发现。** 工作流在奇数日的 UTC 01:37 运行，收集 `main` 上所有待处理的定时 `Benchmark` 运行，
   这些运行需在 3 小时到 13 天前之间完成。更早的运行不再符合条件。如果待处理的运行超过 13 个，
   发现阶段会报错停止，而不是丢弃证据；请使用 `source_run` 子集手动分派，在它们过期前处理掉。
   每个任务按每日运行保留各自的结果。在任何任务运行之前就失败的运行（其产物只包含仪表盘）
   会作为空来源留在窗口内。发现阶段还会加载仓库中已有的 auto-improve issue 以及人们对它们的处理结果。
   驱动程序在聚合前排除状态为 `judge_error` 的日测记录，在 `manifest.json` 中按运行记录排除次数。
   同一任务的其他执行记录仍然保留。任务失败时，即使工具内部报告了判断错误，也仍然计为失败。
   每个任务的失败比例只统计至少保留了一次执行记录的日测。
2. **诊断。** 只读会话先浏览 `input.json` 中的任务索引，对比多天的执行结果、失败断言、
   逐项评分、Judge 评语、实际回复和工具调用顺序，再深入调查可能的原因。
   `detail_only` 列出的字段在对应任务的详情文件中完整保留。审阅器检查原始证据、相关截图和源码后，
   将根因相同的任务归为一项发现（finding）。每个发现都有一个领域：
   - `agent`：Agent 的 Go 代码、提示词、工具描述或 Skill；
   - `benchmark`：runner、任务定义、评分或环境中的评估缺陷，且具有可观察的症状，例如 setup 失败、
     Judge 错误、环境故障、工具结果失败、硬断言或错误文本；
   - `external`：runner 无法执行的硬件、固件、App 或服务代码。

   该会话能看到之前的 issue，并被告知不要重新提出已被人们拒绝的发现。已有打开 issue 跟踪的原因，
   会带着该 issue 的目标再次提出，经确认后可在该 issue 下追加评论。
3. **证据检查。** 受信任的代码会丢弃以下发现：引用了在窗口内未观察到失败的任务、没有引用任何仓库中现存的源文件，
   或没有证据。Agent 发现必须针对计入 Agent 的失败，并且诊断本身没有将其归因于评估器或环境。
   Benchmark 发现需要有有效的症状。索引中的每个任务都要有通过检查的发现，或引用对应的详情文件，
   说明评测或环境问题或证据不足的原因。首轮诊断出现未知任务时，流程会停止。
   如果遗漏了任务，且能确认剩余预算至少有 8 轮和 30 秒，驱动程序会发起一次独立补查。
   补查只接收遗漏的任务，详情文件重新编号。补查如果引用了范围外的任务，驱动程序会丢弃这次补查结果。

   即使补查失败或仍有遗漏，已通过检查的发现也会继续处理。`manifest.json` 记录覆盖情况，
   作业摘要列出剩余的遗漏任务。产物中的 `diagnosis.json` 和 `diagnosis-followup.json`
   分别保留首轮和补查的回复。完整审阅后可以没有任何 issue。
4. **判断是否需要重跑。** 默认使用 `recheck.kind=none`。审阅器在原始执行记录中找到首次偏离预期的位置，
   对比成功与失败的尝试，并核对相关源码和任务定义。仅凭任务状态无法确定根因。
   Benchmark 缺陷需在记录中匹配指定症状。对于外部代码和本 runner 无法执行的设备任务，
   至少需要两次不同日测的证据。

   如果重跑能回答具体问题，诊断会在 `recheck` 中指定一个代表任务并说明原因。
   可选原因包括执行记录缺失（`incomplete_trace`）、相关实现或任务发生变化（`changed_code`）、
   疑似偶发问题（`flakiness`）或存在多个可能的原因（`competing_causes`）。
   驱动程序会核对该任务是否属于通过证据检查的发现，且在当前任务目录中可执行。
   仅支持可运行的 `isolated` 和 `mobilegym` 任务。证据不足且无法有效验证时，审阅器记录
   `insufficient_evidence`。

   只有需要重跑时才要求提供 benchmark 凭据并构建 Docker 镜像。驱动程序使用当前签出的版本，
   为每个选定任务启动全新的守护进程，相同评分方式下每个任务只运行一次。Agent 缺陷需出现可评估的失败。
   Benchmark 缺陷需再次出现指定症状，且不重新评分。重跑通过后，仅当怀疑是偶发问题且该任务在至少
   两次日测中出现相应失败时，才会送审。Issue 会注明本次重跑通过。
5. **独立审计。** 每个新建的只读会话集中审计最多八项发现，共用任务索引和源码。
   审计者逐项核查原始证据、当前实现、按需重跑的结果，并检查评估器范围或环境准备等其他可能原因。
   输出结构限定了本批次允许的 `finding_id`。若审计者误填了完整任务键，只有当该键在本批次内唯一对应一项发现、
   出现在结论的目标列表中，且列表中所有目标都属于该发现时，驱动程序才会恢复编号。
   原始任务键保留在 `audit-batch-N.json` 中，并记入 `manifest.json` 的 `audit_task_key` 字段。
   只有 `confirmed` 的发现才能生成草稿。

   引用的详情文件必须与最终确认的目标子集完全匹配。若请求了重跑，代表任务必须保留在子集中，并引用有效的执行记录。
   每个草稿都需要有效的仓库代码位置和验收标准。行号范围的链接会指向首个引用行。
   缺少结论或结论重复时，窗口仍待处理，其他有效结论继续处理。
   产物中的 `audit-batch-N.json` 保存审计结论，`manifest.json` 记录各项发现的验证方式、审计批次和重跑请求。
6. **去重与限额。** 发现按领域和目标任务识别，而不是按模型的措辞。与流水线之前提交的 issue 对比：
   - 与某个打开的 issue 共享目标时，该 issue 每个窗口收到一条评论，而不是提交重复 issue；
   - 以“不计划处理”关闭，或带有 `invalid`、`wontfix`、`duplicate` 或
     `auto-improve:false-positive` 标签的已关闭 issue，会抑制目标被其覆盖的发现；
     这些发现不会被复现或重新提交；
   - 以“已完成”关闭的 issue 会在新 issue 中被链接，作为可能的回归。

   在同一次运行中，与之前某个发现重叠的发现会被丢弃。新 issue 按已复现的目标数、失败的每日运行数和覆盖广度排序，
   最多提交 `AUTO_IMPROVE_MAX_ISSUES`（默认 3）个。
7. **发布。** 一个只拥有 `issues: write` 权限的独立作业从 `issues.json` 中提交草稿。
   它会先将每个草稿与仓库当前的 issue 重新核对，因此重试是幂等的，并且会尊重自发现阶段以来新提交或关闭的 issue。
   开启发布后，即使仍有其他任务待审阅，也可以提交已确认的草稿。

issue 元数据是正文中的一段隐藏注释。只有由工作流机器人（`github-actions[bot]`，或
`AUTO_IMPROVE_ISSUE_AUTHOR` 中的登录名）创建的 issue 才会在去重和抑制时被信任，
因此他人撰写的 issue 无法抑制或重定向发现。

## Issue 内容

每个 issue 都带有 `auto-improve` 标签，标题以 `[auto-improve][<domain>]` 开头，并包含：

- 一个头部，说明修复应落在哪里（Go 代码、提示词、工具描述、Skill、benchmark 代码、任务定义或外部代码）、
  失败的 Agent 模型，以及失败是否依赖模型：即代码或提示词已经写明了正确行为，而模型没有遵循，
  由维护者决定是加固代码还是接受现状；
- 摘要以及对用户可见的影响；
- 受影响任务的表格，包含其环境、失败的每日运行数量，以及该任务在分析所用的分支和提交
  （定时运行为 `main`）上是否复现；
- 以 CI 相同方式运行每个任务的命令（`--auto-agent-setup`，加上该用例的执行模式和目标平台），
  以及任务需要环境桥接时的说明；
- 预期行为、实际行为和根因；
- 以分析时所用提交为基准的代码位置永久链接，这样后续修改不会让引用的行发生偏移；
- 证据引用、原始日测链接和本次分析的产物链接（保留 14 天）。每项发现的 `daily-observations.json`
  保存了对应任务在整个窗口内的执行结果。
- 修复必须满足的验收标准，以及一个可选的、非约束性的修复方向。

模型撰写的文本被视为不可信：其中的提及会被破坏以免通知任何人，HTML 注释会被转义以免伪造元数据，
各字段都有长度限制。元数据、任务表格和命令等结构性部分由受信任的代码生成。

要拒绝某个发现，请以“不计划处理”关闭该 issue，或添加 `auto-improve:false-positive` 标签后关闭。
打开状态的 issue 永远不会被视为已拒绝：后续运行会在其上追加评论。一旦关闭，流水线就不会在该领域中再次为这些任务提交 issue，
下一次诊断也会看到这一结果。

## 运行与测试

入口包括[工作流](../../.github/workflows/auto-improve.yml)、
[驱动程序](../../benchmark/ci/auto_improve/driver.py)、
[issue 渲染器](../../benchmark/ci/auto_improve/issues.py)以及
[发现与发布器](../../benchmark/ci/auto_improve/control.py)。

该工作流只在 `main` 上运行；其他分支和 pull request 永远不会触发它。

- **手动运行。** 从 `main` 分派。没有 `publish_issues=true` 时只进行分析：产物包含 `issues.json`
  和渲染后的 `issues/*.md`，不会向 GitHub 写入任何内容。只有在 `publish_issues=true` 时才会提交 issue：

  ```bash
  gh workflow run auto-improve.yml --ref main -f publish_issues=true
  ```

  添加 `-f source_run=<id>[,<id>...]` 以选择特定的已完成每日运行。
- **定时。** 设置 `AUTO_IMPROVE_ENABLED=true`。`main` 上的定时运行会提交 issue。

如果只剩诊断遗漏，有草稿的运行标为 `partial`，没有草稿的运行标为 `blocked`。
复现或审计会话执行出错时，运行也标为 `blocked`。
两者都不会将窗口标为已处理，下次定时运行仍可选取这些日测。发布时会再次核对现有 issue，
跳过同一窗口已经提交过的记录。

每次运行都会将其证据上传为 `auto-improve-<run>-<attempt>`。另一个
`auto-improve-source-<identity>` 标记会将该窗口的每日运行排除在后续发现之外，并且只在没有剩余待提交内容时上传：
要么由发布作业在每个 issue 操作都成功后上传，要么在已结束的运行（`completed` 或 `no_failures`）
没有 issue 操作时直接上传。出错、被取消、无法执行复现尝试、发布失败或只做了分析
（没有 `publish_issues=true` 的手动运行）的运行不会上传标记，因此下一次运行会再次分析同一窗口。

## 配置

| 名称 | 类型 | 用途 |
| --- | --- | --- |
| `AUTO_IMPROVE_ENABLED` | Variable | 选择启用定时执行；默认禁用 |
| `AUTO_IMPROVE_REVIEW_AGENT` | Variable | 诊断和审计共用的审阅器，可选 `opencode`（默认）、`chat-completions` 或 `claude-code` |
| `AUTO_IMPROVE_REVIEW_MODEL` | Variable | 所选网关接受的模型 ID |
| `AUTO_IMPROVE_REVIEW_BASE_URL` | Variable | OpenCode 和 Chat Completions 必填的 API 基础地址，或 Claude Code 可选的 Anthropic Messages 基础地址 |
| `AUTO_IMPROVE_REVIEW_API_KEY` | Secret | 审阅模型凭据；只提供给审阅会话 |
| `AUTO_IMPROVE_REVIEW_MAX_TURNS` | Variable | 首轮诊断与补查共用的轮数上限，每批审计单独使用相同上限。默认 48，范围 8–100 |
| `AUTO_IMPROVE_MAX_ISSUES` | Variable | 每次运行的新 issue 数，默认 3；在已有 issue 上的评论不计入 |
| `AUTO_IMPROVE_ISSUE_TOKEN` | 可选 Secret | 组织策略要求时用于发布的机器人 token；否则使用作业的 `GITHUB_TOKEN` |
| `AUTO_IMPROVE_ISSUE_AUTHOR` | Variable | 该机器人 token 的登录名，使其创建的 issue 在去重时被信任 |
| `AUTO_IMPROVE_DELAY_HOURS` | Variable | 每日运行完成后的最短等待时间；默认 3 |

工作流默认安装固定版本的 OpenCode CLI。基础地址填写兼容 OpenAI 的 API 根地址
（例如 `https://gateway.example/v1`）。网关需要支持流式 Chat Completions、原生工具调用和截图输入。
OpenCode 原样使用配置的模型 ID，并将审阅密钥作为 Bearer token。诊断和每批独立审计各自使用全新的会话，
仅允许在暂存工作区内使用 `read`、`grep` 和 `glob`。OpenCode 在会话预算内预留两轮。
当 JSON 解析或字段校验失败时，它会在同一会话中关闭工具并请求修正结果。只有这次请求的输出
被截断或仍请求调用工具时，才使用第二轮。CLI 自动续跑也算一轮。运行清单会记录每次格式修正的
结束原因。驱动程序会拒绝未完成、未通过字段校验或修改了已有有效审计结论的结果。
即使 JSON 对象前后有说明文字，格式修正也必须保留原有结论。如果其中多个对象对同一项发现的有效结论
互相冲突，审计会在格式修正前失败。

如果网关不支持原生工具调用，可以选择 `chat-completions`，使用内置的 JSON 审阅器。
它使用相同的 API 根地址，需要网关支持 JSON 对象模式。

如果现有部署使用 Anthropic Messages，请在下次运行前将 `AUTO_IMPROVE_REVIEW_AGENT` 设为
`claude-code`。只有这个选项会安装 Claude Code。CLI 通过 `ANTHROPIC_BASE_URL` 接收去掉末尾
`/v1` 的基础地址，通过 `ANTHROPIC_API_KEY` 接收审阅密钥。

[行业机会分析周报](../../.github/workflows/industry-analysis-weekly.yml)共用模型、基础地址和审阅密钥。
选择 OpenCode 后，周报仍直接调用 Chat Completions，不使用工具。手动运行时设置
`dry_run=true` 即可预览报告，不会发布。

OpenCode 和内置审阅器都会请求 DeepSeek 模型关闭思考模式。如果输出被截断，内置审阅器会提高输出上限
并重试当前轮次一次，行业分析会请求一次更短的报告。两个工作流都会拒绝截断的结果。

所有审阅器都只能读取暂存的证据和源代码，输出都必须通过同一套校验。复现使用独立的
`BENCHMARK_AGENT_*` 和 `BENCHMARK_JUDGE_*` 凭据。只有发布作业可以写入 issue。

首轮诊断与可选的补查共用默认 48 轮和 15 分钟的预算。每批审计单独计算预算。
驱动程序总预算两小时，作业上限 150 分钟。
没有模型费用上限。manifest 会记录可用的 token 用量，缺失的费用估算会显示为不可用。

## 边界

- 流水线只报告缺陷；它不会修复缺陷、打开 pull request 或合并。
- 一次重跑通过无法证明偶发问题已经修复。
- ADB 和外部设备任务依赖多次日测的失败证据和审计。
- 超出 Agent、benchmark 以及外部设备或服务代码范围的发现不会被提交。
