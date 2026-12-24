package agent

import (
	"context"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
)

// CanStartVoiceStep is shared by planning and dispatch. Background lookups
// do not own the phone. An unspecified task kind defaults to GUI.
func CanStartVoiceStep(candidates []DelegationCandidate) bool {
	for _, candidate := range candidates {
		if candidate.Kind != agenttask.KindBackground {
			return false
		}
	}
	return true
}

// Match the delegation's current objective in either language. The reply
// locale does not determine what language the caller or provider uses.
func (r *Runtime) canPlanVoiceStep(event realtimevoice.Event, candidates []DelegationCandidate) bool {
	d := event.Delegation
	return event.Kind == realtimevoice.EventDelegationCreated && !d.Supplement && CanStartVoiceStep(candidates) && r.canUseVoiceRules(d.Objective)
}

func (r *Runtime) canUseVoiceRules(text string) bool {
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > 120 || strings.IndexFunc(text, unicode.IsControl) >= 0 {
		return false
	}
	shell, _ := r.toolSnapshot().Get("shell")
	if _, ok := shell.(*ShellTool); !ok {
		return false
	}
	platform := r.devicePlatformFromState()
	return platform == "ios" || platform == "android"
}

func voicePhrase(raw string) string {
	s := strings.Map(func(c rune) rune {
		if c >= '！' && c <= '～' {
			c -= '！' - '!'
		}
		return unicode.ToLower(c)
	}, strings.Join(strings.Fields(raw), " "))
	s = strings.TrimRight(s, "。.!，, ")
	for range 2 {
		prefix, rest := splitVoicePrefix(s, "请帮我", "請幫我", "麻烦帮我", "麻煩幫我", "帮我", "幫我", "麻烦你", "麻煩你", "麻烦", "麻煩",
			"给我", "給我", "我想", "我要", "请", "請", "好的", "好", "嗯",
			"hey aico", "ok aico", "okay aico", "aico", "please", "okay", "ok", "hey")
		if prefix == "" {
			break
		}
		s = rest
	}
	return s
}

// Require a word boundary for English verbs. Chinese verbs can run
// straight into an app name, including one spelled in Latin characters.
func splitVoicePrefix(s string, prefixes ...string) (string, string) {
	for _, prefix := range prefixes {
		rest, ok := strings.CutPrefix(s, prefix)
		if !ok || rest == "" {
			continue
		}
		if c, _ := utf8.DecodeRuneInString(rest); prefix[0] < utf8.RuneSelf && !strings.ContainsRune(" ,:，：", c) {
			continue
		}
		return prefix, strings.TrimLeft(rest, " ，,:：")
	}
	return "", s
}

// Each launch target is a Phone Bridge alias or a display name usable in
// system search. Never interpolate a caller's text into a shell command.
var voiceAppNames, voiceAppCommands = indexVoiceApps()

func indexVoiceApps() (map[string]string, map[string]string) {
	names := make(map[string]string)
	commands := make(map[string]string)
	add := func(app string, aliases ...string) {
		commands["device-cli "+voiceOpenCommand(app)] = app
		names[strings.ToLower(app)] = app
		for _, alias := range aliases {
			names[alias] = app
		}
	}

	// System apps
	add("Calculator", "计算器", "计算机", "計算機", "calc")
	add("Settings", "设置", "系统设置", "設定", "系統設定", "系统设定", "system settings")
	add("Photos", "相册", "相冊", "照片", "图库", "圖庫", "gallery")
	add("Camera", "相机", "相機", "拍照", "照相机", "照相機")
	add("Clock", "时钟", "時鐘", "闹钟", "鬧鐘", "计时器", "計時器", "alarm", "timer")
	add("Notes", "备忘录", "備忘錄", "记事本", "記事本")
	add("Messages", "信息", "訊息", "短信", "簡訊", "imessage", "sms", "短訊")
	add("Phone", "电话", "電話")
	add("Maps", "地图", "地圖", "苹果地图", "蘋果地圖", "apple maps")
	add("Safari", "浏览器", "瀏覽器", "browser", "safari浏览器", "safari瀏覽器", "safari 浏览器", "safari 瀏覽器")
	add("Weather", "天气", "天氣")
	add("Calendar", "日历", "行事曆", "日曆")
	add("Reminders", "提醒事项", "提醒事項")
	add("Mail", "邮件", "郵件", "邮箱", "郵箱", "apple mail")
	add("Music", "音乐", "音樂", "苹果音乐", "apple music", "蘋果音樂")
	add("App Store", "应用商店", "應用商店", "商店", "appstore")
	add("Files", "文件", "檔案")
	add("Shortcuts", "快捷指令", "捷徑")
	add("Contacts", "通讯录", "聯絡人", "联系人")
	add("Wallet", "钱包", "錢包")
	add("Health", "健康")
	add("Find My", "查找", "尋找", "findmy")
	add("Voice Memos", "语音备忘录", "語音備忘錄", "录音", "錄音")
	add("Translate", "翻译", "翻譯")
	add("Podcasts", "播客")
	add("Stocks", "股市", "股票")
	add("Fitness", "健身")
	add("Home", "家庭")
	add("Freeform", "无边记", "無邊記")
	add("FaceTime")
	add("TestFlight")

	// Chinese apps
	add("WeChat", "微信", "weixin")
	add("Alipay", "支付宝", "支付寶")
	add("Taobao", "淘宝", "淘寶")
	add("JD", "京东", "京東", "京东商城", "京東商城", "jingdong", "jd.com", "j d")
	add("Pinduoduo", "拼多多", "pdd")
	add("Meituan", "美团", "美團")
	add("美团外卖", "美團外賣", "meituan waimai", "meituanwaimai")
	add("Eleme", "饿了么", "餓了麼", "淘宝闪购", "淘寶閃購", "ele.me")
	add("大众点评", "大眾點評", "点评", "點評", "dianping")
	add("Xiaohongshu", "小红书", "小紅書", "红书", "紅書", "rednote", "red", "red note")
	add("Douyin", "抖音")
	add("快手", "kuaishou")
	add("Bilibili", "哔哩哔哩", "嗶哩嗶哩", "b站", "b 站", "小破站")
	add("Weibo", "微博", "新浪微博")
	add("Zhihu", "知乎")
	add("闲鱼", "閒魚", "xianyu")
	add("Amap", "高德", "高德地图", "高德地圖")
	add("百度地图", "百度地圖", "baidu maps", "baidu map")
	add("Didi", "滴滴", "滴滴出行")
	add("铁路12306", "12306", "鐵路12306", "railway 12306", "railway12306")
	add("Ctrip", "携程", "攜程", "携程旅行", "攜程旅行", "trip.com")
	add("网易云音乐", "网易云", "網易雲", "網易雲音樂", "netease cloud music", "netease music")
	add("QQ音乐", "qq音樂", "qq 音乐", "qq music", "qq 音樂", "qqmusic")
	add("QQ")
	add("钉钉", "釘釘", "dingtalk")
	add("飞书", "飛書", "feishu", "lark")
	add("企业微信", "企業微信", "企微", "wecom")
	add("百度", "baidu")
	add("腾讯视频", "騰訊視頻", "tencent video")
	add("爱奇艺", "愛奇藝", "iqiyi")
	add("优酷", "優酷", "youku")
	add("腾讯会议", "騰訊會議", "tencent meeting", "voov")
	add("豆包", "doubao")
	add("DeepSeek", "深度求索")
	add("剪映", "capcut")
	add("百度网盘", "百度網盤", "baidu netdisk")
	add("酷狗音乐", "酷狗", "酷狗音樂", "kugou", "kugou music")
	add("汽水音乐", "汽水音樂")

	// International apps
	add("ChatGPT", "gpt")
	add("Claude")
	add("Notion")
	add("YouTube", "油管", "yt")
	add("X", "twitter", "推特")
	add("Instagram", "ig", "ins")
	add("WhatsApp")
	add("Signal")
	add("Telegram", "电报", "電報", "tg")
	add("Spotify")
	add("TikTok")
	add("Chrome", "google chrome", "谷歌浏览器", "谷歌瀏覽器")
	add("Gmail", "谷歌邮箱", "谷歌郵箱")
	add("Google Maps", "谷歌地图", "谷歌地圖")
	add("Google Translate", "谷歌翻译", "谷歌翻譯")
	add("Slack")
	add("Discord")
	add("Netflix", "奈飞", "網飛", "奈飛", "网飞")
	add("Reddit")
	add("Uber", "优步")
	add("Uber Eats")
	add("Amazon", "亚马逊", "亞馬遜")
	add("Zoom")
	add("Teams", "microsoft teams")
	add("Outlook", "microsoft outlook")
	add("LinkedIn", "领英", "領英")
	add("Facebook", "脸书", "臉書")
	add("Messenger")
	add("Threads")
	add("Snapchat")
	add("Pinterest")
	add("Airbnb", "爱彼迎")
	add("PayPal")
	add("DoorDash")
	add("Lyft")
	add("Yelp")
	add("Starbucks", "星巴克")
	add("Asana")

	return names, commands
}

func voiceOpenCommand(app string) string {
	if strings.Contains(app, " ") {
		return "open '" + app + "'"
	}
	return "open " + app
}

func voiceAppName(target string) string {
	_, target = splitVoicePrefix(target, "一下", "一个", "一個", "下", "the")
	for _, suffix := range []string{"吧", "一下", "应用程序", "應用程式", "应用", "應用", "软件", "軟體", " app"} {
		target = strings.TrimSpace(strings.TrimSuffix(target, suffix))
	}
	// Chinese captions often join the name and "App" without a space.
	if c, _ := utf8.DecodeRuneInString(target); unicode.Is(unicode.Han, c) {
		target = strings.TrimSuffix(target, "app")
	}
	return voiceAppNames[target]
}

// Aico can launch Settings, but needs the Worker to navigate to a subpage.
// Require an explicit settings noun to distinguish opening a page from
// switching a radio on or off.
var voiceSettingsPage = regexp.MustCompile(`^(wi-fi|wifi|无线局域网|無線網路|bluetooth|蓝牙|藍牙|hotspot|个人热点|個人熱點|vpn|notifications|通知|display|显示与亮度|螢幕顯示與亮度|battery|电池|電池|privacy|隐私|隱私權|accessibility|辅助功能|輔助使用) *(设置|設定|settings)$`)

func voiceSummary(s string) (string, string) {
	// Live providers may wrap a short command in a third-person summary.
	// Match only explicit wrappers, never search for a verb inside a goal.
	return splitVoicePrefix(s, "用户希望", "用户要求", "用户请求", "用户想要", "用户想", "帮用户", "为用户",
		"用戶希望", "用戶要求", "用戶請求", "幫用戶", "為用戶", "the user wants to", "the user asks to")
}

func voiceLaunch(s string) (app string, more bool) {
	_, s = voiceSummary(s)
	_, s = splitVoicePrefix(s, "在手机上", "在当前手机上", "在设备上", "在当前设备上", "在用户手机上",
		"在手機上", "在目前裝置上", "在裝置上", "on the phone")
	verb, target := splitVoicePrefix(s, "打开", "打開", "启动", "啟動", "开启", "開啟", "进入", "進入", "open", "launch", "start")
	if verb == "" {
		if verb, target := splitVoicePrefix(s, "开", "開", "回到", "你回到", "切换到", "切換到"); verb != "" {
			return voiceAppName(target), false
		}
		return "", false
	}
	_, target = splitVoicePrefix(target, "手机上的", "手機上的", "设备上的", "裝置上的")
	target = strings.TrimSuffix(strings.TrimSuffix(target, " on the phone"), " on my phone")
	if app = voiceAppName(target); app != "" {
		return app, false
	}
	if voiceSettingsPage.MatchString(target) {
		return "Settings", true
	}
	// Only split an explicit launch followed by in-app work. Never
	// interpret a longer app name, alternative or condition as a prefix.
	for _, sep := range []string{"然后", "然後", "接着", "接著", " and then ", " then ", " and ", "，", ","} {
		name, rest, ok := strings.Cut(target, sep)
		if !ok {
			continue
		}
		app = voiceAppName(strings.TrimRight(name, " ,，"))
		if app == "" {
			continue
		}
		verb, arg := splitVoicePrefix(strings.TrimSpace(rest), "搜索", "搜尋", "查找", "找到", "查看", "找", "search", "find", "look up")
		if verb != "" && arg != "" {
			return app, true
		}
	}
	return "", false
}

func voiceShortcut(s string) string {
	switch s {
	case "返回", "后退", "後退", "返回上一页", "返回上一頁", "上一页", "上一頁", "back", "go back", "previous page",
		"go back to the previous screen", "go back to the previous page", "return to the previous screen":
		return "back"
	case "回桌面", "回到桌面", "返回桌面", "回主屏", "回到主屏", "回主屏幕", "返回主屏幕", "回到主屏幕", "回主螢幕", "回到主螢幕", "回到手机桌面",
		"home", "go home", "home screen", "go to home screen", "go to the home screen", "return to the home screen":
		return "home"
	case "打开多任务", "打開多工", "打开最近任务", "show recent apps", "open app switcher", "open the app switcher", "open the multitask screen":
		return "app_switch"
	case "打开通知中心", "打開通知中心", "打开通知栏", "open notification center", "open the notification center", "show notifications":
		return "notification_center"
	case "打开控制中心", "打開控制中心", "open control center":
		return "control_center"
	}
	return ""
}

func voiceSwipe(s string) (direction, distance string) {
	s = strings.TrimSuffix(s, " on the screen")
	for _, suffix := range []string{"一点", "一點", " a little", " slightly"} {
		if prefix, ok := strings.CutSuffix(s, suffix); ok {
			s, distance = prefix, "short"
			break
		}
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, "一下"), "一次")
	switch s {
	case "向下滚动", "向下滾動", "往下滚动", "往下滾動", "往下滚", "往下滾", "往下滑", "下滑", "往下翻", "往下翻一页", "往下翻一頁",
		"翻下一页", "翻下一頁", "下一页", "下一頁", "scroll down", "page down", "swipe up", "手指向上滑", "向上滑":
		return "up", distance
	case "向上滚动", "向上滾動", "往上滚动", "往上滾動", "往上滚", "往上滾", "往上滑", "上滑", "往上翻", "往上翻一页", "往上翻一頁",
		"翻上一页", "翻上一頁", "scroll up", "page up", "swipe down", "手指向下滑", "向下滑":
		return "down", distance
	case "左滑", "向左滑", "往左滑", "swipe left":
		return "left", distance
	case "右滑", "向右滑", "往右滑", "swipe right":
		return "right", distance
	}
	return "", ""
}

func swipeCommand(direction, distance string) string {
	start, end := "750", "250"
	switch distance {
	case "", "normal":
	case "short":
		start, end = "600", "400"
	default:
		return ""
	}
	if direction == "right" || direction == "down" {
		start, end = end, start
	}
	switch direction {
	case "up", "down":
		return "swipe 500 " + start + " 500 " + end
	case "left", "right":
		return "swipe " + start + " 500 " + end + " 500"
	}
	return ""
}

func (r *Runtime) voiceStep(command string, more bool) *agenttask.DeviceStep {
	if command == "" {
		return nil
	}
	command = "device-cli " + command
	args := directDeviceArgs(command)
	tools := r.toolSnapshot()
	platform := r.devicePlatformFromState()
	if tools == nil || len(args) == 0 {
		return nil
	}
	tool := "touch_gesture"
	switch args[0] {
	case "open":
		tool = "open_app"
	case "quick", "home", "back":
		tool = "quick_action"
		id := args[len(args)-1]
		_, binding, ok := globalQuickActions.lookup(id, platform)
		if !ok || bindingStatus(binding) != quickActionStatusActive {
			return nil
		}
	}
	if _, ok := tools.Get(tool); !ok {
		return nil
	}
	phone := tools.phoneBridge.HIDConnectionPhoneID()
	return &agenttask.DeviceStep{Command: command, Continue: more, Check: func(context.Context) bool {
		switch {
		case r.toolSnapshot() != tools:
			logging.Infof("agent", "realtime", "delegation_guard reason=tools_changed")
		case r.devicePlatformFromState() != platform:
			logging.Infof("agent", "realtime", "delegation_guard reason=platform_changed")
		case tools.phoneBridge.HIDConnectionPhoneID() != phone:
			logging.Infof("agent", "realtime", "delegation_guard reason=phone_changed")
		default:
			return true
		}
		return false
	}}
}

func localVoiceCommand(s string) (string, bool) {
	cmd := voiceShortcut(s)
	more := false
	switch cmd {
	case "":
		if app, remainder := voiceLaunch(s); app != "" && (!remainder || !voiceUnsafeShortcut.MatchString(s)) {
			cmd, more = voiceOpenCommand(app), remainder
		} else {
			cmd = swipeCommand(voiceSwipe(s))
		}
	case "home", "back":
	default:
		cmd = "quick " + cmd
	}
	return cmd, more
}

// VoiceCommandKey compares a provider's summary with a local step. This
// normalization never authorizes execution of the provider's text.
func VoiceCommandKey(objective string) string {
	if utf8.RuneCountInString(objective) > 120 || strings.IndexFunc(objective, unicode.IsControl) >= 0 {
		return ""
	}
	_, s := voiceSummary(voicePhrase(objective))
	cmd, more := localVoiceCommand(s)
	if more {
		return ""
	}
	if cmd == "" && voiceCanSuggest(s) {
		if app := voiceHelperApp(s); app != "" {
			cmd = voiceOpenCommand(app)
		}
	}
	if cmd == "" {
		return ""
	}
	return "device-cli " + cmd
}

// MatchVoiceTranscript accepts only a self-contained instruction. Leave
// reported speech, follow-up goals and all helper decisions to delegation.
func (r *Runtime) MatchVoiceTranscript(text string) (DelegationAction, bool) {
	if !r.canUseVoiceRules(text) {
		return DelegationAction{}, false
	}
	s := voicePhrase(text)
	if prefix, _ := voiceSummary(s); prefix != "" {
		return DelegationAction{}, false
	}
	action, ok := r.localVoiceAction(text, s)
	if !ok || action.Step.Continue {
		return DelegationAction{}, false
	}
	return action, true
}

func (r *Runtime) localVoiceAction(objective, s string) (DelegationAction, bool) {
	cmd, more := localVoiceCommand(s)
	step := r.voiceStep(cmd, more)
	if step == nil {
		return DelegationAction{}, false
	}
	task := objective + "\nPerform the requested action once. Verify its effect from the resulting screen and report any uncertainty. Do not repeat an input that may have been sent."
	if more {
		task = objective + "\nAfter confirming the requested app is visible, continue with the remaining goal. Do not repeat a successful launch."
	}
	return DelegationAction{Action: "create", Kind: "gui", Task: task, Step: step, Local: true}, true
}
