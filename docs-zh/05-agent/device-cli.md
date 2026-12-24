---
sidebar_position: 4
---

# Device CLI

后台 Agent 通过前台 `shell` 调用使用 `device-cli`。CLI 会将操作转发给现有的 [Tools HTTP API](tools-http-api.md)。实时会话中，由 Worker 而不是语音模型执行命令并接收截图。

对于 `device-cli tap 500 650` 或 `device-cli wait 800` 这样的单条字面量前台命令，Agent 可在进程内调用相同作用域的控制器，
无需启动 shell、导出上一张 JPEG/PPM 或监听本机端口。设备权限、方向检查和最终观察保持不变。
使用引号、变量展开、重定向、管道、工作目录、PTY 或多步操作的命令仍走普通 shell 路径。
Agent 记录 `shell_timing`（准备、执行、收尾）和 `observation_timing`（收尾中的稳定等待、
截图、准备、标注和压缩）。

```sh
device-cli tap 500 650
device-cli swipe 500 800 500 300
device-cli type --at 500 650 'Hello'  # tap the field, wait for it to settle, then type
```

横屏 iPhone 使用触控板时，如果旋转方向尚未确认，请在偏离屏幕中心的位置选择一个目标，确保误触镜像位置 `(1000-x, 1000-y)` 也安全。对 `tap`、`double-tap` 或 `long-press` 添加 `--mirror-ok`。例如，在单独的前台 shell 中运行 `device-cli tap 200 500 --mirror-ok`。Agent 会跳过稳定性等待，尽快截图以保留短暂的界面反馈。

- 红圈处有反馈时，运行 `device-cli orientation-set expected`。
- 蓝圈处有反馈时，运行 `device-cli orientation-set mirror`，再重试原操作。
- 看不到反馈时，请换一个安全的目标。屏幕中心与镜像点重合，无法用于判断方向。

也可在按下时会高亮的控件上运行 `device-cli orientation-probe X Y`，自动判断方向。仅确认方向或已确认方向后再次探测都不会发送触控输入，也不计入 `device_no_effect_limit`。

横纵坐标均归一化为 0–1000。CLI 先检查范围，再对小数四舍五入，例如 `493 766.5` 变为 `493 767`。时长仍须使用整数毫秒。一个前台 shell 最多执行 64 项设备操作，并附加一张最终截图。除方向检查外，开启 UI Grounding 且检测器可用时，截图会包含带编号的框和归一化坐标。

对于常规界面操作，Agent 会在截取最终画面前检查一次画面稳定性。它使用与 `wait_for_stable_screen` 相同的帧比较算法：默认要求画面连续稳定 250 毫秒，轮询超时为 2 秒。如果画面持续变化，Agent 仍会返回截图，并提示画面可能仍在变化。如果无法轮询，则直接截图。画面稳定并不代表目标 App 已打开。只观察画面的 shell（`look` 或普通 `wait`）会跳过此检查。`wait --change` 有自己的轮询预算，shell 退出时不会再次等待稳定。成功点按后仍会单独暂停 50 毫秒，以控制连续输入的节奏。

在本地开发板上，Agent 在稳定性轮询前可等待最多 10 秒让 HDMI 锁定。执行 `type --at` 时，会在点按之前等待，避免 HDMI 协商占用点按后 1 秒的焦点等待时间。

后台 Agent 的[循环防护](configuration.md#conversation_settingstermination_policy) 每条 shell 最多检查一次操作效果。它将未标注的最终截图与首次操作前已有的基准图比较，缺少基准图时使用本轮任务中上一张未标注的截图。支持 DMA 的采集路径由 Frame Service 从未标注的裁剪区域提取颜色总和及点按反馈样本；样本缺失或不兼容时，Agent 改用原始 JPEG 比较，不额外截图。可以比较时，截图说明会包含 `screen_changed`。检测会排除状态栏和指针移动的干扰，哪怕只有一个网格块发生变化或点按位置周围出现反馈，也视为有进展。截图缺失、最终画面仍在变化或拖拽尚未释放时，不累计无效操作。画面有变化本身不能证明任务已完成。

运行 `device-cli` 的 shell 命令默认超时为 120 秒而不是 30 秒，以便打开 App 和 URL 的回退流程能够完成。下一步依赖新界面时，请拆成单独调用。命令链失败或超时后，先检查最终画面，因为前面的操作可能已经执行。若画面已旋转，方向检查可在派发前拒绝坐标输入。

- `device-cli type --at X Y TEXT` 点按 X Y 处的编辑框，等待画面稳定（最多 1 秒）后输入文本。`device-cli type TEXT` 使用当前已聚焦的编辑框。两者都像不带 `route` 的 `enter_text` 一样选择路径：环境提供原生输入时使用原生输入，否则在 Phone Bridge 剪贴板可用时使用剪贴板，其他情况下使用 HID/IME。原生输入和剪贴板路径会校验编辑框。上一个操作是点按时，校验会把该点作为编辑框位置，不会再次点按。其他界面操作、App 数据命令或超过 30 秒都会清除该位置。只有同一条 `type --at` 的点按会在 iOS Bridge 流程切换 App 并返回后重新点按。
- `device-cli app type TEXT` 强制使用 Phone Bridge 剪贴板路径，写入请求文本或确认已准备的剪贴板，再向当前焦点发送粘贴快捷键，然后校验编辑框，不会回退到设备输入。前台 shell 会附加最终截图。若粘贴失败或无法校验且文本可能已插入，先检查画面再重试。iOS 未启用 PiP 时，需要最近准备的匹配剪贴板和可用的直接读取路径。

文本输入使用 `device-cli type`。只有任务要求使用伴侣 App 粘贴路径时才使用 `device-cli app type`。多行文本使用一个包含实际换行的单引号参数。shell 工具的 JSON 示例为 `{"command":"device-cli type --at 500 600 'First line\nSecond line'"}`。避免 Bash 风格的 `$'...'` 和作为文本传入的字面量 `\n`。

支持的 App 数据操作还可以使用 BLE Wake 或返回入口。没有活动 shell 作用域时，使用 `--url` 直接指定 daemon，默认地址为 `http://127.0.0.1:8080`。

`drag` 在控制器上完成两个阶段。shell 失败或取消且触点仍按下时，会尝试在起点释放触点。成功的 `drag-start` 会保留接触，供之后调用 `drag-release`。直接 HTTP 拖动保留原有验证流程。

## 命令帮助

运行 `device-cli --help` 查看命令。将 `--help` 紧跟在命令、命令组或操作之后可查看对应语法，例如 `device-cli app contacts --help` 或 `device-cli app calendar create --help`。帮助写入标准输出，无需访问 daemon。命令被拒绝时，stderr 中也会附带最接近的用法，Agent 无需另外调用 `--help` 即可更正。要传入字面量 `--help`，使用 `device-cli type -- --help`、`device-cli type --at X Y -- --help`、`device-cli app type -- --help` 或 `device-cli app clipboard write -- --help`。

## 退出状态与标准输出

如果前台 shell 输出中包含 NUL 字节，Agent 会保留首个 NUL 所在行之前完整有效的 UTF-8 文本行，并用提示替换其余内容。使用 `file` 识别文件类型，使用 `hexdump -C` 以十六进制和 ASCII 格式查看文件内容。

后台 shell 只对未读输出应用这一过滤规则。进程在某一行写入 NUL 之前，先前的轮询可能已经返回了该行的部分内容。提示只显示一次。后续轮询仍会报告进程状态，但不会再返回该会话的输出。

轮询会保持 UTF-8 字符完整。如果首个字符超过请求的字节上限，轮询会一次返回整个字符。

退出状态 `0` 表示命令成功。失败返回非零状态，并将错误写入标准错误。操作成功后仍可能需要检查画面。标准输出承载结果数据。

| 结果 | 标准输出 |
| --- | --- |
| 只有确认信息 | 无，例如 `wait`、成功的点按、输入和剪贴板写入。 |
| 单个字符串字段 | 原始字符串，无 JSON 引号和附加换行，例如剪贴板文本或新事件 ID。 |
| 单个非字符串字段 | 单独的 JSON 值，例如 `app calendar query` 或 `app contacts query` 返回的数组，无匹配时为 `[]`。 |
| 多个数据字段 | JSON 对象，例如 `quick` 的路径和操作详情。 |

CLI 从结构化结果中省略 `ok` 和内部字段 `restored_from_return_entry`。`look --save` 单独输出保存的 JPEG 路径。Tools HTTP API 保留现有响应格式。

## 配套 App 数据

这些命令按操作检查可用路径和权限，无附加截图。

```sh
device-cli app clipboard read
device-cli app clipboard write 'Hello'
device-cli app calendar query --from 2026-11-23T00:00:00+08:00 --to 2026-11-24T00:00:00+08:00
device-cli app calendar create --title 'Team sync' --start-at 2026-11-23T09:00:00+08:00 --end-at 2026-11-23T09:30:00+08:00
device-cli app calendar delete --event-id EVENT_ID
device-cli app contacts query --query Alice --limit 5
device-cli app contacts create --name Alice --phone-number '+15550100'
device-cli app contacts update --contact-id CONTACT_ID --organization 'Example'
device-cli app notification send --title Reminder --body 'Check the calendar' --sound=false
device-cli app location get --accuracy coarse
device-cli app health query --metric steps --metric sleep --from 2026-11-17T00:00:00+08:00 --to 2026-11-24T00:00:00+08:00
```

读取剪贴板时，标准输出只包含文本，不额外添加换行。空剪贴板无输出且成功退出。读取失败以非零状态退出。将结果存入 shell 变量时，先检查赋值的退出状态，再用引号包裹变量作为参数。shell 的命令替换会移除末尾换行。

日历、联系人和通知发送使用命名参数。日历查询的 `--start` 和 `--end` 分别等同于 `--from` 和 `--to`，每个边界只指定一次。多个电话号码或邮箱可重复使用 `--phone-number` 或 `--email`。日历时间和通知的 `--schedule-at` 使用带时区的 RFC3339。省略 `--schedule-at` 会立即发送。创建或删除日历事件前请确认详情。

模型通过这些命令操作剪贴板、日历、联系人和发送通知。底层 Bridge handler 仍供 CLI、Tools HTTP API 和旧调用方使用。查询通知继续通过 `bridge_notification` 的 `action=query` 读取开发板的通知缓冲区。顶层 `open` 和 `url` 保留现有的路径选择和 UI 回退。

## 键盘快捷键

`device-cli key meta+a` 和 `device-cli key meta a` 都会同时按下 Meta 和 A：一条 `key` 命令中的所有按键组成一个组合键。按顺序按键时，请使用多条 `key` 命令。支持多个修饰键，例如 `key ctrl+shift+tab`。全选等平台语义操作优先使用 `device-cli quick select_all`。

未知按键或格式错误的组合键会返回非零状态。在 Agent shell 中，即使管道或后续成功命令掩盖了 CLI 的退出状态，失败的 `key` 请求也会将工具结果标记为失败。需要在失败后停止时，使用 `&&` 并避免掩盖退出状态的管道。

## 查看与保存截图

```sh
device-cli wait 0                                      # Attach the final shell screenshot without a delay
device-cli wait --change 1500                          # Wait up to 1.5 s for a screen change to settle
device-cli look --region 100 200 900 800               # Also attach a detail crop of that region
device-cli look --save                                 # Save a JPEG in /tmp instead
device-cli look --dir /tmp --region 100 200 900 800     # Save a cropped JPEG
```

在前台 Agent shell 中，`look` 与 `wait 0` 一样附加 shell 最终截图。使用 `--region X1 Y1 X2 Y2` 时，结果还会附带该区域的全分辨率裁剪图，Agent 无需再调用一次工具即可读取小字。左上角和右下角使用归一化坐标（0–1000），点按坐标仍以完整截图为准。`--save`（或 `--dir DIRECTORY`）改为保存 JPEG 并输出其绝对路径；目标目录必须已经存在且可写，默认使用 `/tmp`。Agent 可使用 `read_image` 查看保存的图片。在 Agent shell 之外，`look` 总是保存文件。

`wait N` 固定等待毫秒数（0–30000，默认 2000），不会轮询画面稳定性或拍摄中间帧。在前台 Agent shell 中，退出时会捕获最终截图。独立运行普通 `wait` 只等待，无需访问 Agent。

如果上一张截图仍显示过渡动画或加载中的内容，单独执行 `wait --change [milliseconds]`。目标已就绪时直接继续；只需刷新画面时用 `look`。仅在明确需要固定延迟时使用普通 `wait`。

`--change` 的取值范围和默认值与普通 `wait` 相同，但时长是包括等待稳定在内的轮询上限。Agent 将最新亮度网格与上一次未标注的观察进行比较，因此也能发现模型思考期间发生的变化。独立运行 `--change` 时会联系守护进程，以第一帧新样本为基准；Agent 没有可用基准时也采用这一方式。比较会排除状态栏、已知指针位置和持续运动的小区域。超过 1% 的网格块发生变化后，画面还须在配置的稳定时长内保持平静。

命令输出 JSON，例如 `{"changed":true,"stable":true,"timed_out":false,"elapsed_ms":360,"samples":5}`。`changed` 表示最后一个样本相对基准是否变化，不代表上一步操作成功。画面稳定但未发生变化时会超时并返回 `changed=false`。`samples` 是本次等待中可用的新帧数。若预算大于零但超时前没有可用帧，`samples` 为 `0`，`reason` 为 `capture_unavailable`，此时 `changed=false` 表示**未知**，并不意味着画面未变化。预算为零时跳过轮询。超时不算错误。Agent shell 仍只附加一张最终截图，开启标注时只对这张图标注；最终截图耗时不计入 `elapsed_ms`。独立运行 `--change` 只打印结果，不保存图片。

## ConAct 与 Skill-UTG

在连接设备的后台 Device CLI 运行中，ConAct 和 Skill-UTG 始终启用，包括 MobileGym 等环境桥接。独立 CLI、无设备和脚本化基准测试不启用这两项功能。

- **`fold_subtask`** 在明确的子任务边界记录经验证的事实和下一目标。它用这些内容和一张新截图替换当前子任务，保留磁盘上的原始会话修订版本以及用户消息和附件。自上一个边界以来至少需要派发一次 UI 操作。当已验证的视觉子任务完成且还有目标待执行时，系统提示会要求 Agent 折叠。截图观察达到十四张时，备用机制保留最新的六张。提供商溢出和输入预算保护继续生效。
- **`utg_search` 和 `utg_goto`** 提供查找结果和路线指导。图谱区分 `nav`、`create`、`edit`、`commit`、`cancel` 和 `delete`。默认路线仅使用导航边，其他指导需要显式指定末段意图。启动应用、回到主页和点按都可以建立导航边。对于点按，反思模型必须判断它只切换了页面，没有保存、删除数据等其他效果。执行操作前，Agent 必须在实时画面中验证地标。可用地标的简短列表只出现在新对话的初始状态消息。成功的记忆工具调用使用单独的有限额度。

运行生成最终回复后，UTG 可以发起一次尽力而为的后台反思请求，超时为 30 秒。同一个 Agent 会跳过重叠的反思。反思使用已完成对话的快照和有限的、可归因到单个操作的控制器转换记录。如果本次用户请求或中途追加指令附带设备截图，且第一步操作产生了新的画面观察，UTG 就可以学习这一步。缺少初始截图时不会沿用上一轮的截图。命令链中的多个 UI 操作不会被当成独立边学习。

Skill-UTG 可以学习任意应用的地标，无需预先注册。标签由稳定的应用标识和页面类别组成，例如 `zhihu_main` 和 `zhihu_detail`。页面类别和操作指导仍使用固定词表。标签、操作指导和粗粒度截图指纹存放在 `<config-dir>/memory/skill-utg/<platform>.json`，按本地 Agent 配置和目标平台隔离。图谱不保存原始截图或命令参数。原生和环境桥接运行均可用，建议为不同设备和敏感工作使用单独的配置。图谱不会自动返回主页或执行建议路线。

Agent Web UI 的调试链接打开 `/debug`。在 **Coordinate** 中可检查截图或发送归一化点按，在 **UTG**（`/debug#utg`）中可查看已保存的地标、转换和提示。UTG 页面只读，可在有近期截图时与其匹配。刷新页面不会触发截图或设备操作。
