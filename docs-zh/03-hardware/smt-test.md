# 贴片测试工位

`smt-test/` 是用于新贴片 Aico Link 开发板首次检测的主机程序。它需要与被测板建立两路 USB 连接：
接在 MCU SWD 接口上的 CMSIS-DAP 调试器，以及接在 RV1106 调试串口上的 USB 转串口。
检测过程不使用网络、SSH 或 USB gadget 连接。

操作员双击 `smt-test/start-smt-test.command`，在弹出的网页上选择两个串口，可选扫描板号，
然后按“开始检测”。检测过程中，网页实时显示当前检测项目、整体进度和每一条结果；
结束时给出 PASS/FAIL 总结以及失败项和警告列表。“下一块”会为下一块板重置页面，并保留串口选择。

## 接线

调试器和串口转接板通过接口 FPC（V2）连接，FPC 上的 16 脚排针 J17 引出了板上的 J2。SWD 和 GX8002
的引脚经过板上的模式切换开关，所以两个页面都需要把 MODE 拉高：

| 连接 | FPC J17 | 板上 J2 |
| --- | --- | --- |
| MODE 拉高 | 8 接 15（MCU_3V3） | 12 接 20（MCU_3V3） |
| MCU SWD | 12 SWCLK、13 SWDIO、16 GND | 16 SWCLK、17 SWDIO、21 GND |
| RV1106 调试串口 | 2 RV1106 TX（接转接板 RX）、3 RV1106 RX（接转接板 TX） | 3、4 |
| GX8002 UART0（仅烧录） | 9 GX8002 RX（接转接板 TX）、10 GX8002 TX（接转接板 RX） | 13、14 |

引脚按最终版 V2 原理图（`AIDEN_Sch_v2_FinalNew_20261201`）。按 SCH V2.19 生产的板子 SWDIO 和 SWCLK
正好相反：SWDIO 在 J17-12 / J2-16，SWCLK 在 J17-13 / J2-17。J17-1 是充电芯片的系统电源轨（VCHG），
不是 3.3 V，不要连接。

## 被测板准备

- MCU 运行正常固件；工位只读取 MCU，休眠检测中驱动的唤醒引脚除外（见[休眠与唤醒](#休眠与唤醒)）。
- RV1106 的 eMMC 上已有镜像并能启动。工位会等待登录提示，所以开始检测前后给板子上电都可以。
- 工位在调试串口上以 `aico` 登录，密码取自高级设置（默认 `Aico1234`），并使用 `sudo`。
  正式镜像在用户设置设备密码之前会锁定 `aico` 账户，因此板子用工厂测试镜像检测
  （见[工厂测试镜像](#工厂测试镜像)），出货前再烧录正式镜像。

### 工厂测试镜像

工厂测试镜像就是在 userdata 中预置了设备密码的正式镜像。启动时 `aico-lan-access-sync`
像处理 Config Web 设置的密码一样，把它应用到 `aico` 账户上，因此可以用它在串口登录并使用
`sudo`。boot、rootfs 和正式的 `update.img` 都不变。在 Linux 构建机上完成 `images` 和
`config` 之后构建：

```bash
AICO_FACTORY_TEST_PASSWORD=Aico1234 scripts/debian-system/build.sh factory-test
```

它生成 `output/debian-system/image-factory-test/update-factory-test.img`。
`AICO_FACTORY_TEST_PASSWORD` 默认为 `Aico1234`，规则与设备密码相同（6 到 72 字节）；
使用其他值时，也要在工位的高级设置中填写。镜像中还带有标记文件
`/userdata/system/factory-test`。正式镜像的审计在 userdata 中出现设备密码或该标记时失败，
工位的“板卡信息”步骤发现该标记时给出警告。

生产流程是：烧录工厂测试镜像，运行检测，再烧录正式的 `update.img`。烧录会替换 userdata，
所以已知密码不会留在出货的板子上。

## 检测项目

一次检测是固定的步骤序列。前置步骤未通过的步骤会被记为跳过，避免一个故障引起一连串失败。

| 步骤 | 前置条件 | 检测内容 |
| --- | --- | --- |
| 串口确认 | – | 选择了两个不同的串口 |
| MCU 连接（SWD） | 串口 | 该串口属于某个 CMSIS-DAP 调试器（按 USB 序列号匹配）；先以 1 MHz、再以 100 kHz 进行 SWD attach；Cortex-M23 CPUID；从 GD32 存储容量字读出 128 KiB Flash / 24 KiB SRAM；内核处于运行或睡眠状态，而不是 lockup |
| MCU 固件 | MCU 连接 | Flash 中有有效的向量表；当 `smt-test/firmware/mcu/aico-power-hub.bin`（或高级设置中指定的文件）存在时，Flash 内容与其一致 |
| MCU 运行状态 | MCU 连接 | RAM 调试日志（通过日志头定位）在 6.5 秒内有增长；板型识别行；最近一次电池刷新：充电芯片与 BQ27220 电量计的 I2C 应答 |
| RV1106 启动 | 串口 | 在启动等待时间（默认 150 秒）内出现登录或 shell 提示；出现两次 `Booting Linux` 视为反复重启，该步骤失败，并给出内核 `voltage jitter detected` 报告次数 |
| RV1106 登录 | 启动 | 登录并通过 `sudo` 获取 root；检测期间关闭内核控制台消息（`dmesg -n 1`），结束后恢复 |
| RV1106 板卡信息 | 登录 | 设备树型号为 Aico Link；系统与内核版本；存在 eMMC；内存；`systemctl is-system-running`；板上是工厂测试镜像时给出警告 |
| 上传检测脚本 | 登录 | 通过串口把当前检出的 `scripts/board/` 连同 `overlay-debian/usr/bin/aico-power` 上传到 `/tmp/aico-smt/board`（base64 传输，SHA-256 校验） |
| 基础冒烟 … 休眠唤醒 | 上传 | [开发板硬件测试](board-hardware-tests.md)中选中的检测套件，以 `board_hw_test.sh --only <suite>` 运行 |

SWD 连接以 attach 方式进行，不暂停、不复位 MCU，所以 MCU 全程保持 RV1106 供电。只有“休眠唤醒”步骤会写目标内存，
用来驱动一个引脚。检测过程不烧录任何芯片；烧录在单独的“固件烧录”页完成，见[固件烧录](#固件烧录)。

需要人工参与的步骤（说话、LED 确认、触摸按键、插拔线缆）只有在检测项目下方勾选“人工参与的检测”时才会执行；
它默认不勾选，这时这些步骤报告 `[SKIP]`。勾选后，检测套件带 `--interactive` 运行：给操作员的操作说明显示在步骤列表上方的提示条中，
板子等待回答的问题会显示“继续”，或“是”和“否”按钮，工位把回答输入到板子的控制台。等待回答的时间不计入卡死超时。
HDMI 套件需要在输入口接 HDMI 信号源。套件输出的每一条 `[PASS]`、`[WARN]`、`[FAIL]` 和 `[SKIP]`
都会成为网页上的一条结果，并带上所属小节名。

只要有任何一条结果失败，结论即为 FAIL，否则为 PASS；警告不会判定板子不合格。
“停止检测”会中断正在执行的命令，跳过其余步骤，并把本次检测记为已中止。

### 休眠与唤醒

“休眠唤醒”步骤带 `--suspend` 运行[休眠套件](board-hardware-tests.md#休眠board_hw_sleepsh)，检查 MCU 能否唤醒挂起的 RV1106。
它的轮次为：s2idle 和深度睡眠各由 EXT_WAKE_IN 唤醒一次，深度睡眠再由 MCU 唤醒定时器唤醒一次；勾选“人工参与的检测”时，
还会追加一轮由触摸按键唤醒的深度睡眠。没有 SWD 连接时只执行定时器轮次。深度睡眠需要有 MCU 到 RV 唤醒线的开发板（SCH V2.19 及以后）。

在 EXT_WAKE_IN 轮次中，工位扮演扩展接口上的外设。J17-14 只有在用户模式下才是 EXT_WAKE_IN，而 SWD 调试器要求 MODE 拉高，
所以工位直接驱动 MCU 的 PA8：等待 RV1106 进入睡眠（深度睡眠时等到 rv1106_pm 在调试串口上打印 `-WFI-`），
通过 SWD 把 PA8 切换为输出并拉高 200 ms，然后把引脚恢复原状。MCU 全程保持运行。之后该步骤检查：

- 通过 SWD 读到 MCU 在 PA12（连到 RV1106 GPIO0_A4 的唤醒线）上发出脉冲；
- 深度睡眠时，rv1106_pm 在调试串口上打印的唤醒报告指出是 GPIO0_A4 上的 GPIO0 中断；
- 板端与每一轮相同的检查：睡眠时长、MCU 上报的 `external_input` 唤醒事件、`mcu-wake` 中断计数，以及恢复后的 MCU 链路和挂起恢复。

唤醒失败的板子会在大约一分钟后由备用唤醒定时器唤醒，因此检测可以继续进行。

## 固件烧录

“固件烧录”页一次烧录固件包中的三份固件：依次为 MCU、GX8002、RV1106，每一项都可以取消勾选。
需要把 CMSIS-DAP 调试器接到 MCU SWD、USB 转串口接到 GX8002 UART0，两者都要求 MODE 拉高（见[接线](#接线)），
并连接板子的 RV1106 USB-C 口，RV1106 处于 Maskrom 或 Loader 模式。

操作员通过“选择文件夹…”选择固件目录，它会在工位电脑上打开系统的文件夹选择窗口；选好后页面会标出目录中有哪些固件，工位也会记住这次选择。固件目录包含：

| 文件 | 用途 |
| --- | --- |
| `mcu/aico-power-hub.bin` | MCU 固件 |
| `mcu/GigaDevice.GD32L23x_DFP.2.3.0.pack` | GigaDevice Flash 算法（SHA-256 固定；从 aico-mcu 的 `third_party/packs/` 复制） |
| `gx8002/mcu_nor.bin` | GX8002 固件 |
| `gx8002/bootx` | NationalChip bootx v1.12.15（SHA-256 固定；来自 gx8002-lvp-tws 的 `tools/bootx/`） |
| `rv1106/update.img` | RV1106 正式镜像 |
| `rv1106/update-factory-test.img` | RV1106 工厂测试镜像（见[工厂测试镜像](#工厂测试镜像)） |
| `SHA256SUMS` | 各固件的校验值，烧录前检查 |

操作员在“RV1106 镜像”中选择要烧录的 RV1106 镜像：检测前烧录工厂测试镜像，出货前烧录正式镜像。
工位会记住这个选择；初始为正式镜像。

步骤：

| 步骤 | 内容 |
| --- | --- |
| 固件包检查 | 按 `SHA256SUMS` 校验固件，检查 MCU 固件的向量表、GX8002 固件大小（不超过 512 KiB）、器件包、bootx、Docker 和 `upgrade_tool` |
| MCU 固件烧录 | 与 aico-mcu `scripts/flash.py` 相同的流程：读取两遍整片 Flash 并比对一致后保存为备份，复位暂停并关闭中断，只按扇区写入固件，整片回读并检查选项字节，复位，确认内核在运行。MCU 中已是该固件时不重复烧录 |
| GX8002 固件烧录 | bootx 先读出整片 1 MiB Flash 作为备份；没有振荡器校准记录（`0xFF000` 处的 `GRUS`）时立即停止。之后 bootx 从偏移 0 写入固件、回读、再次读取校准记录并重启芯片；最后在 GX8002 启动日志中查找 `osc_trim=1` |
| RV1106 固件烧录 | 最多等待 300 秒，直到出现 Maskrom 或 Loader 模式的 Rockchip 设备，然后用所选镜像运行 `upgrade_tool uf`。全新板会自动进入 Maskrom；已有系统的板需要按住 BOOT 键再插入 USB-C。这会清空 eMMC 上的全部数据（包括 userdata），页面会要求确认 |

bootx 只有 Linux x86-64 版本，所以工位在 `linux/amd64` 容器（`python:3.12-slim`，首次使用时下载；
需要 Docker Desktop 在运行）中运行它，并把它的串口转发到所选的转接板，同时跟随 bootx 切换波特率。
转接板需要支持 bootx 选用的波特率。GX8002 ROM 只在上电后立刻响应 bootx，所以工位通过 SWD 控制 MCU 的
PA1 和 PB0 给 GX8002 断电再上电（不暂停 MCU），结束后恢复这两个引脚。

备份保存在本次的报告目录中：`mcu-backup/flash.bin` 和 `option-bytes.bin`，以及 `gx8002/backup.bin`
和 `readback.bin`、`trim-after.bin`、`boot.log`。从备份恢复需要用厂商工具手动完成。

## 报告

每次检测写入 `smt-test/reports/<日期>-<时间>[-<板号>]/`：

| 文件 | 内容 |
| --- | --- |
| `summary.txt` | 结论、计数以及按步骤分组的全部结果 |
| `report.json` | 相同内容的结构化数据，附带本次检测设置（从不包含密码） |
| `run.log` | 网页“实时输出”中显示的全部内容 |
| `rv-console.log` | RV1106 调试串口收到的原始字节 |
| `mcu-log.txt` | 通过 SWD 读出的 MCU RAM 调试日志 |

检测套件自己的证据包保留在板子的 `/tmp/aico-smt/evidence` 下；`run.log` 记录了它们的路径和 SHA-256。

## 运行要求与限制

- Python 3.10 或更新版本。启动脚本首次启动时创建 `smt-test/.venv`，并安装
  `smt-test/requirements.txt`（pyserial 以及 MCU 项目锁定的 pyOCD 版本）。
- 网页只在 `127.0.0.1` 上提供，工位会拒绝其他来源页面发送的控制请求。
- 工位一次只检测一块板。
- Windows 启动脚本 `start-smt-test.bat` 尚未实际试用。

## 开发

`smt-test/tests/test_smt_test.py` 用替身对象覆盖串口命令分帧、日志解析、结果路由和步骤调度；
清单中的 `smt-test` 套件会运行它。工位逻辑位于 `smt-test/smt_test/`：`plan.py` 定义步骤序列，
`mcu.py` 和 `rv.py` 实现检测，`wake.py` 是休眠检测的工位端，`runner.py` 负责执行引擎、操作员提示和报告，`server.py` 与 `static/` 提供网页。
