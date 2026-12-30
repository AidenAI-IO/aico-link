package agent

import (
	"strings"

	"aico-agent/internal/agenttask"
)

// Live Activity stages. A stage is the one display state the phone lays out:
// it picks the colour, the icon, and whether a timer or progress bar shows.
// All words the phone shows come with the stage from the board.
const (
	LiveActivityStageThinking   = "thinking"
	LiveActivityStageActing     = "acting"
	LiveActivityStageObserving  = "observing"
	LiveActivityStageRecovering = "recovering"
	LiveActivityStageAnswering  = "answering"
	LiveActivityStageWaitingApp = "waiting_app"
	// LiveActivityStageWaitingUser is finished work that needs the user.
	LiveActivityStageWaitingUser = "waiting_user"
	LiveActivityStageCompleted   = "completed"
	LiveActivityStageFailed      = "failed"
	LiveActivityStageCanceled    = "canceled"
	LiveActivityStageCanceling   = "canceling"
	// LiveActivityStageStandby is the idle snapshot: no task to show.
	LiveActivityStageStandby = "standby"
	// The phone enters its USB connection stages itself, in the words of the
	// board's local_display: the board cannot describe a link it is not on.
	LiveActivityStageConnecting   = "connecting"
	LiveActivityStageConnected    = "connected"
	LiveActivityStageDisconnected = "disconnected"
)

// Status occupies its own compact region with at most four Chinese characters.
const (
	liveActivityShortMaxZH = 4
	liveActivityShortMaxEN = 10
)

// liveActivityCopy holds one display string in both Agent languages.
type liveActivityCopy struct {
	zh string
	en string
}

func (c liveActivityCopy) in(locale string) string {
	if locale == localeSimplifiedChinese {
		return c.zh
	}
	return c.en
}

// liveActivityLocale maps the Agent locale to the language the phone shows.
func liveActivityLocale(locale string) string {
	if strings.EqualFold(strings.TrimSpace(locale), localeSimplifiedChinese) {
		return localeSimplifiedChinese
	}
	return localeEnglishUS
}

type liveActivityStageCopy struct {
	title liveActivityCopy
	short liveActivityCopy
}

var liveActivityStages = map[string]liveActivityStageCopy{
	LiveActivityStageThinking:     {title: liveActivityCopy{"思考中", "Thinking"}, short: liveActivityCopy{"思考", "Think"}},
	LiveActivityStageActing:       {title: liveActivityCopy{"操作中", "Working"}, short: liveActivityCopy{"操作", "Working"}},
	LiveActivityStageObserving:    {title: liveActivityCopy{"查看屏幕", "Checking screen"}, short: liveActivityCopy{"看屏幕", "Screen"}},
	LiveActivityStageRecovering:   {title: liveActivityCopy{"操作受阻", "Action blocked"}, short: liveActivityCopy{"受阻", "Blocked"}},
	LiveActivityStageAnswering:    {title: liveActivityCopy{"整理结果", "Preparing results"}, short: liveActivityCopy{"整理结果", "Summarize"}},
	LiveActivityStageWaitingApp:   {title: liveActivityCopy{"打开 Aico App", "Open Aico App"}, short: liveActivityCopy{"点我跳转", "Open app"}},
	LiveActivityStageCompleted:    {title: liveActivityCopy{"任务完成", "Task completed"}, short: liveActivityCopy{"完成", "Done"}},
	LiveActivityStageFailed:       {title: liveActivityCopy{"任务失败", "Task failed"}, short: liveActivityCopy{"失败", "Failed"}},
	LiveActivityStageCanceled:     {title: liveActivityCopy{"已停止", "Stopped"}, short: liveActivityCopy{"已停止", "Stopped"}},
	LiveActivityStageCanceling:    {title: liveActivityCopy{"正在停止任务", "Stopping task"}, short: liveActivityCopy{"停止中", "Stopping"}},
	LiveActivityStageStandby:      {title: liveActivityCopy{"Aico", "Aico"}, short: liveActivityCopy{"待命", "Ready"}},
	LiveActivityStageConnecting:   {title: liveActivityCopy{"正在连接 Aico App", "Connecting to Aico App"}, short: liveActivityCopy{"连接中", "Linking"}},
	LiveActivityStageConnected:    {title: liveActivityCopy{"Aico App 已连接", "Aico App connected"}, short: liveActivityCopy{"已连接", "Linked"}},
	LiveActivityStageDisconnected: {title: liveActivityCopy{"硬件已断开", "Hardware disconnected"}, short: liveActivityCopy{"未连接", "Offline"}},
}

// liveActivityTakeovers words the waiting_user stage by what the user has to
// do. The user answers an approval or a choice in the App, after a tap.
var liveActivityTakeovers = map[agenttask.TakeoverType]liveActivityStageCopy{
	agenttask.TakeoverUserAction: {title: liveActivityCopy{"需要你操作", "Your turn"}, short: liveActivityCopy{"待操作", "Your turn"}},
	agenttask.TakeoverApproval:   {title: liveActivityCopy{"请求批准", "Approval needed"}, short: liveActivityCopy{"请求批准", "Approval"}},
	agenttask.TakeoverChoice:     {title: liveActivityCopy{"需要你选择", "Choose an option"}, short: liveActivityCopy{"点我选择", "Choose"}},
}

// Words for what the phone shows on its own (see LiveActivityLocalDisplay).
// The voice session is not a stage: the phone draws it over the board's state.
var (
	liveActivityConnectingDetail   = liveActivityCopy{"正在建立本地连接", "Establishing local connection"}
	liveActivityConnectedDetail    = liveActivityCopy{"已连接", "Connected"}
	liveActivityDisconnectedDetail = liveActivityCopy{"重新连接 Aico App 后即可继续", "Reopen Aico App to continue"}
	liveActivityVoiceSpeaking      = liveActivityStageCopy{title: liveActivityCopy{"正在播报", "Speaking"}, short: liveActivityCopy{"播报中", "Speaking"}}
	liveActivityVoiceActive        = liveActivityCopy{"语音会话进行中", "Voice conversation active"}
	liveActivityEndVoice           = liveActivityCopy{"挂断语音", "End voice"}
	liveActivityEndingVoice        = liveActivityCopy{"正在挂断", "Ending voice"}
	liveActivityStopTask           = liveActivityCopy{"终止任务", "Stop task"}
)

// liveActivityTool is how one tool appears on the phone: its name in the chat
// and the Live Activity, the compact word, and the step while it runs and
// after it succeeds.
type liveActivityTool struct {
	stage string
	label liveActivityCopy
	short liveActivityCopy
	step  liveActivityCopy
	done  liveActivityCopy
}

var (
	liveActivityActionSent = liveActivityCopy{"操作已发送，正在确认结果", "Action sent; checking result"}
	liveActivityAppOpened  = liveActivityCopy{"应用已打开", "App opened"}
	liveActivityRecalling  = liveActivityTool{
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"回忆", "Recall"},
		short: liveActivityCopy{"回忆", "Recall"},
		step:  liveActivityCopy{"正在回忆上下文", "Recalling context"},
	}
	liveActivityMemory = liveActivityTool{
		stage: LiveActivityStageActing,
		short: liveActivityCopy{"记忆", "Memory"},
		step:  liveActivityCopy{"正在更新记忆", "Updating memory"},
	}
	liveActivitySkills = liveActivityTool{
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"读取技能", "Read skill"},
		short: liveActivityCopy{"技能", "Skills"},
		step:  liveActivityCopy{"正在使用技能", "Using skills"},
	}
	liveActivityTouch = liveActivityTool{
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"触屏操作", "Touch"},
		short: liveActivityCopy{"触屏", "Touch"},
		step:  liveActivityCopy{"正在操作手机", "Controlling the phone"},
		done:  liveActivityActionSent,
	}
	liveActivityTyping = liveActivityTool{
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"输入文字", "Type text"},
		short: liveActivityCopy{"输入", "Type"},
		step:  liveActivityCopy{"正在输入文字", "Typing text"},
		done:  liveActivityActionSent,
	}
	liveActivityOpenApp = liveActivityTool{
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"打开应用", "Open app"},
		short: liveActivityCopy{"打开应用", "Open app"},
		step:  liveActivityCopy{"正在打开应用", "Opening app"},
		done:  liveActivityAppOpened,
	}
	// A tool missing from the catalog (an MCP tool, say) still reads as words.
	liveActivityUnknownTool = liveActivityTool{
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"使用工具", "Use tool"},
		short: liveActivityCopy{"工具", "Tool"},
		step:  liveActivityCopy{"正在使用工具", "Using a tool"},
	}
)

func withLabel(tool liveActivityTool, label liveActivityCopy) liveActivityTool {
	tool.label = label
	return tool
}

var liveActivityTools = map[string]liveActivityTool{
	"screenshot": {
		stage: LiveActivityStageObserving,
		label: liveActivityCopy{"看屏幕", "Look at screen"},
		short: liveActivityCopy{"看屏幕", "Screen"},
		step:  liveActivityCopy{"正在查看屏幕", "Checking the screen"},
		done:  liveActivityCopy{"已查看屏幕", "Screen checked"},
	},
	"wait_for_stable_screen": {
		stage: LiveActivityStageObserving,
		label: liveActivityCopy{"等待屏幕稳定", "Wait for screen"},
		short: liveActivityCopy{"等页面", "Wait"},
		step:  liveActivityCopy{"正在等待页面稳定", "Waiting for the screen"},
		done:  liveActivityCopy{"页面已稳定", "Screen is ready"},
	},
	toolReadImage: {
		stage: LiveActivityStageObserving,
		label: liveActivityCopy{"查看图片", "Read image"},
		short: liveActivityCopy{"看图片", "Image"},
		step:  liveActivityCopy{"正在查看图片", "Reading the image"},
	},
	"touch_gesture": liveActivityTouch,
	"quick_action":  withLabel(liveActivityTouch, liveActivityCopy{"快捷操作", "Quick action"}),
	"mouse_move": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"移动光标", "Move pointer"},
		short: liveActivityCopy{"光标", "Pointer"},
		step:  liveActivityCopy{"正在移动光标", "Moving the pointer"},
		done:  liveActivityActionSent,
	},
	"mouse_scroll": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"滚动页面", "Scroll"},
		short: liveActivityCopy{"滚动", "Scroll"},
		step:  liveActivityCopy{"正在滚动页面", "Scrolling"},
		done:  liveActivityActionSent,
	},
	"keyboard_text": liveActivityTyping,
	"enter_text":    liveActivityTyping,
	"keyboard_tap": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"按键操作", "Press keys"},
		short: liveActivityCopy{"按键", "Keys"},
		step:  liveActivityCopy{"正在按键", "Pressing keys"},
		done:  liveActivityActionSent,
	},
	toolOpenApp:       liveActivityOpenApp,
	toolBridgeOpenApp: liveActivityOpenApp,
	toolSearchLaunchApp: withLabel(liveActivityTool{
		stage: LiveActivityStageActing,
		short: liveActivityCopy{"打开应用", "Open app"},
		step:  liveActivityCopy{"正在查找并打开应用", "Finding and opening the app"},
		done:  liveActivityAppOpened,
	}, liveActivityCopy{"查找并打开应用", "Find and open app"}),
	toolOpenURL: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"打开链接", "Open link"},
		short: liveActivityCopy{"打开链接", "Link"},
		step:  liveActivityCopy{"正在打开链接", "Opening link"},
		done:  liveActivityCopy{"链接已打开", "Link opened"},
	},
	toolFinish: {
		stage: LiveActivityStageAnswering,
		label: liveActivityCopy{"整理结果", "Finish"},
		short: liveActivityCopy{"整理结果", "Summarize"},
		step:  liveActivityCopy{"正在整理结果", "Preparing results"},
	},
	toolRequestPhoneUnlock: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"请求解锁手机", "Request phone unlock"},
		short: liveActivityCopy{"请求解锁", "Unlock"},
		step:  liveActivityCopy{"正在请求你解锁手机", "Asking you to unlock your phone"},
	},
	toolWaitForWakeup: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"等待唤醒", "Wait for wake-up"},
		short: liveActivityCopy{"等唤醒", "Wake"},
		step:  liveActivityCopy{"正在等待唤醒", "Waiting for wake-up"},
	},
	toolBridgeClipboard: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"剪贴板", "Clipboard"},
		short: liveActivityCopy{"剪贴板", "Clipboard"},
		step:  liveActivityCopy{"正在使用剪贴板", "Using clipboard"},
	},
	toolBridgeCalendar: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"日历", "Calendar"},
		short: liveActivityCopy{"日历", "Calendar"},
		step:  liveActivityCopy{"正在更新日历", "Updating calendar"},
	},
	toolBridgeContacts: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"联系人", "Contacts"},
		short: liveActivityCopy{"联系人", "Contacts"},
		step:  liveActivityCopy{"正在查看联系人", "Checking contacts"},
	},
	toolBridgeNotification: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"通知", "Notification"},
		short: liveActivityCopy{"通知", "Notify"},
		step:  liveActivityCopy{"正在使用通知", "Using notifications"},
	},
	toolBridgeLocation: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"位置", "Location"},
		short: liveActivityCopy{"位置", "Location"},
		step:  liveActivityCopy{"正在查看位置", "Checking location"},
	},
	toolBridgeHealth: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"健康数据", "Health data"},
		short: liveActivityCopy{"健康", "Health"},
		step:  liveActivityCopy{"正在读取健康数据", "Reading health data"},
	},
	"web_search": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"搜索", "Search"},
		short: liveActivityCopy{"搜索", "Search"},
		step:  liveActivityCopy{"正在搜索", "Searching"},
	},
	"web_scraper": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"读取网页", "Read page"},
		short: liveActivityCopy{"读网页", "Web page"},
		step:  liveActivityCopy{"正在读取网页", "Reading the page"},
	},
	"wikipedia": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"查百科", "Wikipedia"},
		short: liveActivityCopy{"查百科", "Wiki"},
		step:  liveActivityCopy{"正在查百科", "Searching Wikipedia"},
	},
	toolAicoStatus: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"硬件状态", "Hardware status"},
		short: liveActivityCopy{"状态", "Status"},
		step:  liveActivityCopy{"正在查看 Aico Link 状态", "Checking Aico Link status"},
	},
	"weather": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"查天气", "Weather"},
		short: liveActivityCopy{"天气", "Weather"},
		step:  liveActivityCopy{"正在查天气", "Checking the weather"},
	},
	"get_current_time": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"查时间", "Time"},
		short: liveActivityCopy{"时间", "Time"},
		step:  liveActivityCopy{"正在查时间", "Checking the time"},
	},
	"recall_memory":         liveActivityRecalling,
	"recall_session_chunks": liveActivityRecalling,
	"recall_device_memory":  liveActivityRecalling,
	"inspect_episode":       liveActivityRecalling,
	conactSearch:            liveActivityRecalling,
	conactGoto:              liveActivityRecalling,
	"save_memory":           withLabel(liveActivityMemory, liveActivityCopy{"记住", "Remember"}),
	"forget_memory":         withLabel(liveActivityMemory, liveActivityCopy{"忘记", "Forget"}),
	"skill_read":            liveActivitySkills,
	"skill_list":            liveActivitySkills,
	"skill_manage":          withLabel(liveActivitySkills, liveActivityCopy{"管理技能", "Manage skills"}),
	"skill_mark_used":       withLabel(liveActivitySkills, liveActivityCopy{"使用技能", "Use skill"}),
	"schedule": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"定时任务", "Schedule"},
		short: liveActivityCopy{"定时", "Schedule"},
		step:  liveActivityCopy{"正在设置定时任务", "Updating the schedule"},
	},
	"config_get": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"读取设置", "Read settings"},
		short: liveActivityCopy{"设置", "Settings"},
		step:  liveActivityCopy{"正在读取设置", "Reading settings"},
	},
	"config_update": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"修改设置", "Change settings"},
		short: liveActivityCopy{"设置", "Settings"},
		step:  liveActivityCopy{"正在修改设置", "Changing settings"},
	},
	"audio_volume": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"调节音量", "Volume"},
		short: liveActivityCopy{"音量", "Volume"},
		step:  liveActivityCopy{"正在调节音量", "Adjusting the volume"},
	},
	"shell": {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"执行命令", "Run command"},
		short: liveActivityCopy{"命令", "Command"},
		step:  liveActivityCopy{"正在执行命令", "Running a command"},
	},
	conactFold: {
		stage: LiveActivityStageActing,
		label: liveActivityCopy{"整理上下文", "Organize context"},
		short: liveActivityCopy{"整理", "Organize"},
		step:  liveActivityCopy{"正在整理上下文", "Organizing context"},
	},
}

func liveActivityToolFor(name string) liveActivityTool {
	if tool, ok := liveActivityTools[strings.ToLower(strings.TrimSpace(name))]; ok {
		return tool
	}
	return liveActivityUnknownTool
}

// The operation is safe display metadata; coordinates and text stay private.
func liveActivityToolForCall(name, input string) liveActivityTool {
	tool := liveActivityToolFor(name)
	payload, _ := liveActivityJSONObject(input)
	if name == "touch_gesture" {
		switch liveActivityString(payload, "type") {
		case "tap", "tap_sequence":
			tool.short = liveActivityCopy{"点击", "Tap"}
			tool.step = liveActivityCopy{"正在点击屏幕", "Tapping the screen"}
		case "long_press":
			tool.short = liveActivityCopy{"长按", "Hold"}
			tool.step = liveActivityCopy{"正在长按屏幕", "Holding the screen"}
		case "swipe":
			tool.short = liveActivityCopy{"滑动", "Swipe"}
			tool.step = liveActivityCopy{"正在滑动屏幕", "Swiping the screen"}
		}
	}
	return tool
}

// liveActivityToolLabel is the tool's name for the chat and the Live
// Activity; it never shows a raw tool identifier.
func liveActivityToolLabel(name, locale string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	return liveActivityToolFor(name).label.in(liveActivityLocale(locale))
}

// Tool progress keys. A tool reports a key; the board's catalog supplies the
// stage and words, so no progress step reaches the phone untranslated.
const (
	toolProgressRestoreCompanionApp = "restore_companion_app"
	toolProgressOpenTargetApp       = "open_target_app"
	toolProgressWaitStableScreen    = "wait_stable_screen"
	toolProgressReadScreen          = "read_screen"
	toolProgressMarkScreen          = "mark_screen"
	toolProgressBrowserSearch       = "open_browser_search"
	toolProgressEnterAddress        = "enter_address"
)

type liveActivityProgress struct {
	stage  string
	short  liveActivityCopy
	detail liveActivityCopy
}

var liveActivityProgressSteps = map[string]liveActivityProgress{
	toolProgressRestoreCompanionApp: {
		stage:  LiveActivityStageActing,
		short:  liveActivityCopy{"跳转", "Switch"},
		detail: liveActivityCopy{"即将跳转，正在唤回 Aico App", "Preparing to switch apps; restoring Aico App"},
	},
	toolProgressOpenTargetApp: {
		stage:  LiveActivityStageActing,
		short:  liveActivityCopy{"跳转", "Switch"},
		detail: liveActivityCopy{"即将跳转，正在打开目标应用", "Preparing to switch apps; opening the target app"},
	},
	toolProgressWaitStableScreen: {
		stage:  LiveActivityStageObserving,
		short:  liveActivityCopy{"等页面", "Wait"},
		detail: liveActivityCopy{"操作已发送，正在等待页面稳定", "Action sent; waiting for the screen to settle"},
	},
	toolProgressReadScreen: {
		stage:  LiveActivityStageObserving,
		short:  liveActivityCopy{"看屏幕", "Screen"},
		detail: liveActivityCopy{"正在读取操作后的屏幕", "Reading the screen after the action"},
	},
	toolProgressMarkScreen: {
		stage:  LiveActivityStageObserving,
		short:  liveActivityCopy{"看屏幕", "Screen"},
		detail: liveActivityCopy{"正在标注屏幕上的界面元素", "Marking interface elements on the screen"},
	},
	toolProgressBrowserSearch: {
		stage:  LiveActivityStageActing,
		short:  liveActivityCopy{"打开链接", "Link"},
		detail: liveActivityCopy{"正在通过系统搜索打开浏览器", "Opening the browser through system search"},
	},
	toolProgressEnterAddress: {
		stage:  LiveActivityStageActing,
		short:  liveActivityCopy{"输入网址", "Address"},
		detail: liveActivityCopy{"正在地址栏输入链接", "Entering the link in the address bar"},
	},
}

// Step details that are not a single tool's own.
var (
	liveActivityProcessingRequest  = liveActivityCopy{"正在处理请求", "Processing request"}
	liveActivityAnalyzingTask      = liveActivityCopy{"正在分析任务并准备下一步", "Analyzing the task and preparing the next step"}
	liveActivityAnalyzingScreen    = liveActivityCopy{"正在分析屏幕并准备下一步", "Reading the screen and preparing the next step"}
	liveActivityPreparingAnswer    = liveActivityCopy{"正在整理结果", "Preparing the results"}
	liveActivityPlanningPrefix     = liveActivityCopy{"规划：", "Planning: "}
	liveActivityUpdatingPlan       = liveActivityCopy{"正在根据你的输入调整计划", "Updating the plan from your input"}
	liveActivityOpenAicoApp        = liveActivityCopy{"打开 Aico App 以继续", "Open Aico App to continue"}
	liveActivityVerifyingLaunch    = liveActivityCopy{"已请求打开，正在确认目标页面", "Launch requested; checking the target screen"}
	liveActivityFinishedPrefix     = liveActivityCopy{"已完成：", "Finished: "}
	liveActivityProblemPrefix      = liveActivityCopy{"出现问题：", "Problem: "}
	liveActivityOpeningTarget      = liveActivityCopy{"正在打开%s", "Opening %s"}
	liveActivityOpeningWebpage     = liveActivityCopy{"正在打开网页", "Opening webpage"}
	liveActivityOpeningMessages    = liveActivityCopy{"正在打开短信编辑", "Opening message composer"}
	liveActivityOpeningMail        = liveActivityCopy{"正在打开邮件编辑", "Opening email composer"}
	liveActivityOpeningPhone       = liveActivityCopy{"正在打开拨号", "Opening phone"}
	liveActivityReadingClipboard   = liveActivityCopy{"正在读取剪贴板", "Reading clipboard"}
	liveActivityWritingClipboard   = liveActivityCopy{"正在写入剪贴板", "Writing clipboard"}
	liveActivityCreatingEvent      = liveActivityCopy{"正在创建日历事件", "Creating calendar event"}
	liveActivityCheckingCalendar   = liveActivityCopy{"正在查看日历", "Checking calendar"}
	liveActivityDeletingEvent      = liveActivityCopy{"正在删除日历事件", "Deleting calendar event"}
	liveActivityCreatingContact    = liveActivityCopy{"正在创建联系人", "Creating contact"}
	liveActivityUpdatingContact    = liveActivityCopy{"正在更新联系人", "Updating contact"}
	liveActivityCheckingNotices    = liveActivityCopy{"正在查看通知", "Checking notifications"}
	liveActivitySendingNotice      = liveActivityCopy{"正在发送通知", "Sending notification"}
	liveActivityCompleted          = liveActivityCopy{"已完成", "Completed"}
	liveActivityFailedDetail       = liveActivityCopy{"任务没有完成，详情见 App", "The task didn't finish; see the app"}
	liveActivityFinishingOperation = liveActivityCopy{"正在结束当前操作", "Finishing the current operation"}
	liveActivityCanceled           = liveActivityCopy{"已取消", "Canceled"}
	liveActivityDefaultTitle       = liveActivityCopy{"Aico 任务", "Aico task"}
)
