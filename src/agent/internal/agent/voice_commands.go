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

// CanStartVoiceStep is shared by planning and dispatch. Background lookups and
// finished waiting_for_user handoffs do not own the phone. An unspecified task
// kind defaults to GUI.
func CanStartVoiceStep(candidates []DelegationCandidate) bool {
	for _, candidate := range candidates {
		if candidate.Status != DelegationWaiting && candidate.Kind != agenttask.KindBackground {
			return false
		}
	}
	return true
}

// CanStart reports whether the step can start now or safely wait its turn.
func (a DelegationAction) CanStart(candidates []DelegationCandidate) bool {
	return a.Step != nil && (a.Step.AnyScreen || CanStartVoiceStep(candidates))
}

// EndsSoon reports a direct step that can start now, so its real outcome is
// worth waiting for.
func (a DelegationAction) EndsSoon(candidates []DelegationCandidate) bool {
	return isDirectStep(a.Step) && CanStartVoiceStep(candidates)
}

// MayAnswerHandoff keeps possible replies on the helper route so it can
// bind "continues". An unrelated shortcut leaves the handoff pending.
func (a DelegationAction) MayAnswerHandoff(candidates []DelegationCandidate) bool {
	spokenLine, _, _ := strings.Cut(a.Task, "\n")
	spokenPhrase := voicePhrase(spokenLine)
	for _, candidate := range candidates {
		if candidate.Status != DelegationWaiting || candidate.TakeoverType == agenttask.TakeoverUserAction {
			continue
		}
		question := strings.ToLower(candidate.Question)
		if (question == "" && len(candidate.Options) == 0) || a.Step == nil {
			return true
		}
		cmd := strings.TrimPrefix(a.Step.Command, "device-cli ")
		for _, option := range candidate.Options {
			if voiceOptionMatchesAction(option, spokenPhrase, cmd, true) {
				return true
			}
		}
		for _, line := range strings.Split(candidate.Question, "\n") {
			if voiceOptionMatchesAction(line, spokenPhrase, cmd, false) {
				return true
			}
		}
		switch {
		case strings.HasPrefix(cmd, "open "):
			app := strings.Trim(strings.TrimPrefix(cmd, "open "), "'")
			if strings.Contains(question, strings.ToLower(app)) || voiceAppChoice.MatchString(question) {
				return true
			}
			for alias, target := range voiceAppNames {
				if target == app && strings.Contains(question, alias) {
					return true
				}
			}
		case cmd == "home", strings.HasPrefix(cmd, "quick "), strings.HasPrefix(cmd, "swipe "):
			kind, _, _ := strings.Cut(strings.TrimPrefix(cmd, "quick "), " ")
			if cue := voiceNavigationCues[kind]; cue == nil || cue.MatchString(question) {
				return true
			}
		default:
			// A bare "back" may be the user's way of declining.
			return true
		}
	}
	return false
}

func voiceOptionMatchesAction(option, spokenPhrase, cmd string, structured bool) bool {
	opt := voicePhrase(option)
	if opt == "" {
		return false
	}
	if spokenPhrase != "" {
		if spokenPhrase == opt {
			return true
		}
		if structured && voicePhraseContainsLabel(spokenPhrase, opt) {
			return true
		}
	}
	switch sc := voiceShortcut(opt); sc {
	case "":
		if swipe := swipeCommand(voiceSwipe(opt)); swipe != "" && swipe == cmd {
			return true
		}
		if strings.HasPrefix(cmd, "open ") {
			app := strings.Trim(strings.TrimPrefix(cmd, "open "), "'")
			if voiceAppName(opt) == app {
				return true
			}
		}
	case "home", "back":
		if sc == cmd {
			return true
		}
	default:
		if "quick "+sc == cmd {
			return true
		}
	}
	return false
}

func voicePhraseContainsLabel(spoken, label string) bool {
	if utf8.RuneCountInString(label) < 2 {
		return false
	}
	if label[0] < utf8.RuneSelf {
		return strings.Contains(" "+spoken+" ", " "+label+" ")
	}
	return strings.Contains(spoken, label) || strings.Contains(label, spoken)
}

var voiceAppChoice = regexp.MustCompile(`(?:哪个|哪個|什么|什麼|选择|選擇).{0,8}(?:应用|應用|软件|軟體|app)|\b(?:which|what|choose|select) (?:an? |the )?(?:app|application)\b`)

// Match the delegation's current objective in either language. The reply
// locale does not determine what language the caller or provider uses.
func (r *Runtime) canPlanVoiceStep(event realtimevoice.Event) bool {
	d := event.Delegation
	return event.Kind == realtimevoice.EventDelegationCreated && d.TargetID == "" && !d.Supplement && r.canUseVoiceRules(d.Objective)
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
	for range 3 {
		prefix, rest := splitVoicePrefix(s, "请帮我", "請幫我", "麻烦帮我", "麻煩幫我", "帮我", "幫我", "麻烦你", "麻煩你", "麻烦", "麻煩",
			"给我", "給我", "我想", "我要", "那个", "那個", "那你", "你就", "那", "你", "请", "請", "好的", "好", "嗯", "哎",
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
	add("Clock", "时钟", "時鐘")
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
	add("Voice Memos", "语音备忘录", "語音備忘錄")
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

func trimVoiceApp(target string) string {
	_, target = splitVoicePrefix(target, "一下", "一个", "一個", "下", "个", "個", "the")
	for _, suffix := range []string{"吧", "呀", "啊", "呢", "一下", "应用程序", "應用程式", "应用", "應用", "软件", "軟體", "程序", "程式", " app"} {
		target = strings.TrimSpace(strings.TrimSuffix(target, suffix))
	}
	// Chinese captions often join the name and "App" without a space.
	if c, _ := utf8.DecodeRuneInString(target); unicode.Is(unicode.Han, c) {
		target = strings.TrimSuffix(target, "app")
	}
	return target
}

func voiceAppName(target string) string {
	return voiceAppNames[trimVoiceApp(target)]
}

// Only a unique, available display name reported by the connected phone
// may extend the catalog. Never interpret package names or URLs as commands.
var voiceDisplayName = regexp.MustCompile(`^[\pL\pN][\pL\pN ._+-]{0,47}$`)

// The match is exact against the live inventory, so ordinary words in a
// real app name (for example 和平精英 or 什么值得买) are not treated as
// speech markers. A name that also reads as two catalog apps stays ambiguous.
func (r *Runtime) reportedVoiceApp(name string) string {
	tools := r.toolSnapshot()
	if tools == nil || tools.phoneBridge == nil || !voiceDisplayName.MatchString(name) || voiceNamesTwoApps(name) {
		return ""
	}
	pb := tools.phoneBridge
	pb.mu.Lock()
	defer pb.mu.Unlock()
	env := pb.environment
	if !pb.connected || env == nil || pb.phoneID == "" || (pb.hidConnectionPhone != "" && pb.phoneID != pb.hidConnectionPhone) {
		return ""
	}
	var match string
	thirdParty := env.ThirdPartyApps
	if len(thirdParty) == 0 {
		thirdParty = env.AvailableApps
	}
	for _, apps := range [][]AvailableAppInfo{env.SystemApps, thirdParty} {
		for _, app := range apps {
			if app.Available && strings.EqualFold(name, app.Name) {
				if match != "" || !voiceDisplayName.MatchString(app.Name) {
					return ""
				}
				match = app.Name
			}
		}
	}
	return match
}

func voiceNamesTwoApps(name string) bool {
	name = strings.ToLower(name)
	for _, loc := range voiceCompound.FindAllStringIndex(name, -1) {
		if voiceAppName(strings.TrimSpace(name[:loc[0]])) != "" || voiceAppName(strings.TrimSpace(name[loc[1]:])) != "" {
			return true
		}
	}
	return false
}

func (r *Runtime) exactVoiceApp(target string) string {
	target = strings.TrimSpace(target)
	if target == "" {
		return ""
	}
	if app := voiceAppNames[target]; app != "" {
		return app
	}
	if app := r.reportedVoiceApp(target); app != "" {
		return app
	}
	trimmed := trimVoiceApp(target)
	if trimmed == "" || trimmed == target {
		return ""
	}
	if app := voiceAppNames[trimmed]; app != "" {
		return app
	}
	return r.reportedVoiceApp(trimmed)
}

// Keep the ordinary parser strict. A display name with spaces or non-ASCII
// letters needs a live phone match to become a single CLI argument.
func (r *Runtime) voiceDeviceArgs(command string) []string {
	args := directDeviceArgs(command)
	if args != nil || !strings.HasPrefix(command, "device-cli open ") {
		return args
	}
	name := strings.Trim(strings.TrimPrefix(command, "device-cli open "), "'")
	if name != "" && command == "device-cli "+voiceOpenCommand(name) && r.reportedVoiceApp(name) == name {
		return []string{"open", name}
	}
	return nil
}

// Aico can launch Settings, but needs the Worker to navigate to a subpage.
// Require an explicit settings noun to distinguish opening a page from
// switching a radio on or off.
var voiceSettingsPage = regexp.MustCompile(`^(wi-fi|wifi|无线局域网|无线网|無線網路|bluetooth|蓝牙|藍牙|cellular|蜂窝网络|移动数据|行動服務|hotspot|个人热点|個人熱點|vpn|notifications|通知|sounds|声音|声音与触感|聲音與觸覺回饋|focus|专注模式|专心模式|專注模式|screen time|屏幕使用时间|螢幕使用時間|general|通用|一般|about|关于本机|關於本機|software update|软件更新|系統更新|軟體更新|keyboard|键盘|鍵盤|display|显示与亮度|螢幕顯示與亮度|battery|电池|電池|privacy|隐私|隱私權|隐私与安全性|隱私權與安全性|accessibility|辅助功能|輔助使用|wallpaper|墙纸|背景圖片|location|定位服务|定位服務)$`)

func settingsLaunch(target string) bool {
	for _, word := range []string{"设置", "設定", "settings"} {
		if page, ok := strings.CutSuffix(target, word); ok && voiceSettingsPage.MatchString(strings.TrimSpace(page)) {
			return true
		}
		if _, page := splitVoicePrefix(target, word); page != target {
			_, page = splitVoicePrefix(page, "里面的", "裡面的", "里的", "裡的", "中的", "的")
			return voiceSettingsPage.MatchString(page)
		}
	}
	return false
}

func voiceSummary(s string) (string, string) {
	// Live providers may wrap a short command in a third-person summary.
	// Match only explicit wrappers, never search for a verb inside a goal.
	return splitVoicePrefix(s, "用户希望", "用户要求", "用户请求", "用户想要", "用户想", "帮用户", "为用户",
		"用戶希望", "用戶要求", "用戶請求", "幫用戶", "為用戶",
		"the user wants to", "the user asks to", "the user would like to", "the user is asking to", "the user requests to",
		"user wants to", "user asks to", "user would like to", "help the user to", "help the user")
}

var (
	voiceDeviceQualifier = regexp.MustCompile(`^(?:当前|當前|目前)?(?:手机|手機|设备|設備|裝置)上?(?:的)?\s*`)
	voiceDevicePrefixEN  = regexp.MustCompile(`^on (?:the |my )?(?:current )?(?:phone|device)[ ,]+`)
	voiceDeviceSuffixEN  = regexp.MustCompile(` on (?:the |my )?(?:current )?(?:phone|device)$`)
)

func (r *Runtime) exactVoiceAppWithDeviceQualifier(target string) string {
	if app := r.exactVoiceApp(target); app != "" {
		return app
	}
	trimmed := strings.TrimSpace(voiceDeviceQualifier.ReplaceAllString(target, ""))
	trimmed = strings.TrimSpace(voiceDeviceSuffixEN.ReplaceAllString(trimmed, ""))
	if trimmed != "" && trimmed != target {
		if app := r.exactVoiceApp(trimmed); app != "" {
			return app
		}
	}
	// Strip trailing polite/repeat suffixes only after the complete target
	// fails to match any built-in or phone-reported app (e.g. "Home Please",
	// "Home Again").
	for _, candidate := range []string{target, trimmed} {
		for _, suffix := range []string{" please", " again"} {
			if stripped, ok := strings.CutSuffix(candidate, suffix); ok {
				stripped = strings.TrimRight(stripped, " ,，")
				if stripped == "" {
					continue
				}
				if app := r.exactVoiceApp(stripped); app != "" {
					return app
				}
				stripped = strings.TrimSpace(voiceDeviceQualifier.ReplaceAllString(stripped, ""))
				stripped = strings.TrimSpace(voiceDeviceSuffixEN.ReplaceAllString(stripped, ""))
				if stripped != "" {
					if app := r.exactVoiceApp(stripped); app != "" {
						return app
					}
				}
			}
		}
	}
	return ""
}

func (r *Runtime) voiceLaunch(s string) (app string, more bool) {
	_, s = voiceSummary(s)
	_, s = splitVoicePrefix(s, "在手机上", "在当前手机上", "在设备上", "在当前设备上", "在用户手机上",
		"在手機上", "在目前裝置上", "在裝置上")
	s = strings.TrimSpace(voiceDevicePrefixEN.ReplaceAllString(s, ""))
	s = trimLeadingRepeat(s)
	_, s = splitVoicePrefix(s, "帮我", "幫我", "给我", "給我", "请", "請")
	verb, target := splitVoicePrefix(s, "打开", "打開", "启动", "啟動", "开启", "開啟", "进入", "進入", "open", "launch", "start")
	if verb == "" {
		if verb, target := splitVoicePrefix(s, "开", "開", "回到", "返回到", "返回", "切回", "切换回", "切换到", "切換回", "切換到", "switch back to", "switch to", "return to", "go back to"); verb != "" {
			return r.exactVoiceAppWithDeviceQualifier(target), false
		}
		return "", false
	}
	if app = r.exactVoiceAppWithDeviceQualifier(target); app != "" {
		return app, false
	}
	target = strings.TrimSpace(voiceDeviceSuffixEN.ReplaceAllString(target, ""))
	if stripped := strings.TrimSpace(voiceDeviceQualifier.ReplaceAllString(target, "")); stripped != "" && stripped != target {
		target = stripped
	}
	if settingsLaunch(target) || settingsLaunch(trimVoiceApp(target)) {
		return "Settings", true
	}
	app = r.leadingVoiceApp(target)
	return app, app != ""
}

// Only split at a recognized in-app verb after an exact app name. A longer
// product name or a second launch is not evidence of work in the first app.
var voiceFollowUp = regexp.MustCompile(`搜索|搜尋|查找|找到|查看|看看|计算|計算|播放|输入|輸入|写下|寫下|记录|記錄|点开|點開|点击|點擊|搜|找|算|\b(search|find|look up|calculate|play|type|write|view|tap|click)\b`)

func (r *Runtime) leadingVoiceApp(target string) string {
	for _, loc := range voiceFollowUp.FindAllStringIndex(target, -1) {
		head := strings.TrimRight(target[:loc[0]], " ,，。;；、")
		tail := strings.TrimSpace(target[loc[1]:])
		if head == "" || tail == "" || voiceUnsafeShortcut.MatchString(tail) {
			continue
		}
		for _, sep := range []string{"然后", "然後", "接着", "接著", "再", "并且", "並且", "并", "並", "顺便", "順便", " and then", " then", " and", " to"} {
			if name, ok := strings.CutSuffix(head, sep); ok {
				head = strings.TrimRight(name, " ,，。;；、")
				break
			}
		}
		name := trimVoiceApp(head)
		switch name {
		case "home", "red", "files", "文件", "檔案", "家庭", "商店", "健康":
			continue
		}
		app := r.exactVoiceApp(head)
		if app == "" {
			continue
		}
		// A bare 算 is a useful boundary in 计算器算五乘五 but can
		// also be part of an unrelated product name.
		if target[loc[0]:loc[1]] == "算" && app != "Calculator" {
			continue
		}
		return app
	}
	return ""
}

func voiceShortcut(s string) string {
	s = trimTrailingRepeatAndPolite(trimLeadingRepeat(s))
	switch s {
	case "返回", "后退", "後退", "返回上一页", "返回上一頁", "返回上一个页面", "返回上一個頁面", "返回上一页面", "返回上一頁面",
		"回到上一页", "回到上一頁", "回到上一个页面", "回到上一個頁面", "回到上一页面", "回到上一頁面",
		"上一页", "上一頁", "上一个页面", "上一個頁面", "上一页面", "上一頁面", "back", "go back", "previous page", "previous screen",
		"go back to the previous screen", "go back to the previous page", "return to the previous screen", "return to the previous page",
		"go back a page", "go back one page":
		return "back"
	case "回桌面", "回到桌面", "返回桌面", "回到桌面首页", "回桌面首页", "返回桌面首页", "回到主桌面", "返回主桌面",
		"回主屏", "回到主屏", "回主屏幕", "返回主屏幕", "回到主屏幕", "回到主屏首页", "回主螢幕", "回到主螢幕", "回到手机桌面",
		"home", "go home", "home screen", "go to home screen", "go to the home screen", "return to home screen", "return to the home screen",
		"go back to the home screen", "back to home screen", "back to the home screen":
		return "home"
	case "打开多任务", "打開多工", "打开最近任务", "show recent apps", "open app switcher", "open the app switcher", "open the multitask screen":
		return "app_switch"
	case "打开通知中心", "打開通知中心", "打开通知栏", "open notification center", "open the notification center", "show notifications":
		return "notification_center"
	case "打开控制中心", "打開控制中心", "open control center", "open the control center":
		return "control_center"
	}
	// Structural forms with an optional device qualifier (e.g. 返回当前手机桌面,
	// 回到手机的主画面, 退回到上一个界面, return to the phone home screen).
	switch {
	case voiceHomePhrase.MatchString(s) || voiceHomePhraseEN.MatchString(s):
		return "home"
	case voiceBackPhrase.MatchString(s) || voiceBackPhraseEN.MatchString(s):
		return "back"
	}
	return ""
}

var (
	voiceHomePhrase   = regexp.MustCompile(`^(?:回|返回|回到|返回到|退回到?)(?:当前|當前|目前)?(?:手机|手機|设备|設備|裝置)?(?:上)?(?:的)?(?:桌面|主桌面|主屏幕?|主螢幕|主画面|主畫面)(?:首页|首頁)?$`)
	voiceBackPhrase   = regexp.MustCompile(`^(?:返回|回到|退回)(?:到)?上一(?:个|個)?(?:页面|頁面|页|頁|界面|屏|级|級)$`)
	voiceHomePhraseEN = regexp.MustCompile(`^(?:(?:go |return |back |go back )to (?:the )?(?:(?:current |my )?(?:phone|device) )?home(?: screen)?(?: on (?:the |my )?(?:current )?(?:phone|device))?|(?:go )?home on (?:the |my )?(?:current )?(?:phone|device))$`)
	voiceBackPhraseEN = regexp.MustCompile(`^(?:(?:go )?(?:back|return)(?: to (?:the )?previous (?:screen|page))? on (?:the |my )?(?:current )?(?:phone|device)|(?:go back|return) to (?:the )?previous (?:screen|page))$`)
)

var voiceSwipeSuffixEN = regexp.MustCompile(`(?: (?:one|a) (?:page|screen))?(?: on (?:the|this|my) (?:current )?(?:screen|page|phone|device))?$`)

// Chinese up and down say where to read next, whichever verb is used. Only an
// explicitly named finger and the English "swipe" describe the gesture.
func voiceSwipe(s string) (direction, distance string) {
	s = trimTrailingRepeatAndPolite(trimLeadingRepeat(s))
	s = strings.TrimSpace(voiceSwipeSuffixEN.ReplaceAllString(s, ""))
	for _, suffix := range []string{"一点", "一點", " just a bit", " a little bit", " a little", " a bit", " slightly"} {
		if prefix, ok := strings.CutSuffix(s, suffix); ok {
			s, distance = prefix, "short"
			break
		}
	}
	s = strings.TrimSpace(voiceSwipeSuffixEN.ReplaceAllString(s, ""))
	s = strings.TrimSuffix(strings.TrimSuffix(s, "一下"), "一次")
	switch s {
	case "向下滚动", "向下滾動", "往下滚动", "往下滾動", "往下滚", "往下滾", "往下滑", "往下滑一屏", "下滑", "下滑一屏", "往下翻", "往下翻一页", "往下翻一頁",
		"向下滑动一页", "向下滑動一頁", "往下滑动一页", "往下滑動一頁",
		"往下滑一页", "往下滑一頁", "翻下一页", "翻下一頁", "滑到下一页", "滑到下一頁", "滑下一页", "滑下一頁", "下一页", "下一頁", "scroll down", "page down", "swipe up", "手指向上滑", "向下滑":
		return "up", distance
	case "向上滚动", "向上滾動", "往上滚动", "往上滾動", "往上滚", "往上滾", "往上滑", "往上滑一屏", "上滑", "上滑一屏", "往上翻", "往上翻一页", "往上翻一頁",
		"向上滑动一页", "向上滑動一頁", "往上滑动一页", "往上滑動一頁",
		"往上滑一页", "往上滑一頁", "翻上一页", "翻上一頁", "滑到上一页", "滑到上一頁", "滑上一页", "滑上一頁", "scroll up", "page up", "swipe down", "手指向下滑", "向上滑":
		return "down", distance
	case "左滑", "向左滑", "往左滑", "往左切一屏", "向左切一屏", "左切一屏", "往左切换一屏", "向左切换一屏",
		"往左翻一页", "向左翻一页", "往左滑一屏", "向左滑一屏", "swipe left":
		return "left", distance
	case "右滑", "向右滑", "往右滑", "往右切一屏", "向右切一屏", "右切一屏", "往右切换一屏", "向右切换一屏",
		"往右翻一页", "向右翻一页", "往右滑一屏", "向右滑一屏", "swipe right":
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

// voicePhoneChanged reports whether a planned step's target phone switched or
// disconnected. After USB re-enumeration (for example iOS keyboard detach),
// hidConnectionPhone temporarily clears and is repopulated by the next
// companion poll; learning an identity from empty is not a phone switch.
func voicePhoneChanged(planned string, pb *PhoneBridge) bool {
	current := pb.HIDConnectionPhoneID()
	if current == planned {
		return false
	}
	return planned != ""
}

func (r *Runtime) voiceStep(command string, more bool) *agenttask.DeviceStep {
	if command == "" {
		return nil
	}
	command = "device-cli " + command
	args := r.voiceDeviceArgs(command)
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
	dynamic := args[0] == "open" && voiceAppCommands[command] == ""
	anyScreen := !more && (args[0] == "open" || args[0] == "home" || args[0] == "quick")
	return &agenttask.DeviceStep{Command: command, Continue: more, AnyScreen: anyScreen, Check: func(context.Context) bool {
		switch {
		case r.toolSnapshot() != tools:
			logging.Infof("agent", "realtime", "delegation_guard reason=tools_changed")
		case r.devicePlatformFromState() != platform:
			logging.Infof("agent", "realtime", "delegation_guard reason=platform_changed")
		case voicePhoneChanged(phone, tools.phoneBridge):
			logging.Infof("agent", "realtime", "delegation_guard reason=phone_changed")
		case dynamic && r.reportedVoiceApp(args[1]) != args[1]:
			logging.Infof("agent", "realtime", "delegation_guard reason=app_unavailable")
		default:
			return true
		}
		return false
	}}
}

func (r *Runtime) localVoiceCommand(s string) (string, bool) {
	cmd := voiceShortcut(s)
	more := false
	switch cmd {
	case "":
		if app, remainder := r.voiceLaunch(s); app != "" {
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

func (r *Runtime) isLocalVoiceCommand(s string) bool {
	command, _ := r.localVoiceCommand(s)
	return command != ""
}

// VoiceCommandKey compares a provider's summary with a local step. This
// normalization never authorizes execution of the provider's text.
func (r *Runtime) VoiceCommandKey(objective string) string {
	if utf8.RuneCountInString(objective) > 120 || strings.IndexFunc(objective, unicode.IsControl) >= 0 {
		return ""
	}
	_, s := voiceSummary(r.voiceProviderAction(voicePhrase(objective)))
	cmd, more := r.voiceObjectiveCommand(s)
	if cmd == "" && !more {
		cmd = voiceSummaryCommand(s)
	}
	if cmd == "" || more {
		return ""
	}
	return "device-cli " + cmd
}

const voiceReportResult = `(?:后停止)?并(?:报告|汇报)结果`

var (
	voiceResultCheck = regexp.MustCompile(`^(?:确认操作成功` + voiceReportResult + `|確認操作成功並報告結果|verify the result and report back)$`)
	voiceBackCheck   = regexp.MustCompile(`^(?:以看到上一页(?:界面)?为完成证据|确认已返回上一页)` + voiceReportResult + `(?:。若无法确认已返回上一页, *立即停止并报告未验证)?$`)
	voiceScrollCheck = regexp.MustCompile(`^确认(?:界面|页面)已([上下])移` + voiceReportResult + `$`)
	voiceTabCheck    = regexp.MustCompile(`^进入([\p{Han}a-z0-9]{1,20})页面并确认(?:界面|页面)已显示$`)
	// ASR can render 点一下那个 as 点一加那个. Match the whole prefix,
	// never just a trailing label that could belong to a second action.
	voiceTabTap = regexp.MustCompile(`^(?:点击|点一下|点一加那个|点)(?:(?:顶部|底部)的?)?(?:一个|这个|那个)?([\p{Han}a-z0-9]{1,20}?)(?:选项卡|标签)?$`)
)

func voiceTabLabel(s string) string {
	if m := voiceTabTap.FindStringSubmatch(normalizeVoiceVisualPhrase(s)); m != nil {
		return m[1]
	}
	return ""
}

// A provider may add a location or expand a tab label into a destination
// page. A different spoken label must still veto the suggested tap.
func voiceExpandedCaptionConflict(caller, summary string) bool {
	if strings.ContainsAny(caller, "。.!") {
		return true
	}
	target := voiceTabLabel(summary)
	if target == "" {
		return false
	}
	spoken := voiceTabLabel(caller)
	return voiceTaskReference.MatchString(caller) || spoken != "" && spoken != target
}

// Some providers append a stopping condition to the objective. Recognize
// only a complete verification clause for the same action. The caller's
// transcript never goes through this function.
func (r *Runtime) voiceProviderAction(s string) string {
	head, tail, ok := strings.Cut(s, ",")
	if !ok || strings.ContainsAny(head, "。.!") || voiceCompound.MatchString(head) || !voiceSingleClause(head) {
		return s
	}
	head, tail = strings.TrimSpace(head), strings.TrimSpace(tail)
	body := stripVoiceContext(head)
	if voiceResultCheck.MatchString(tail) {
		cmd, more := r.localVoiceCommand(body)
		if cmd != "" && !more || voiceTabLabel(head) != "" {
			return head
		}
	}
	if voiceBackCheck.MatchString(tail) && voiceShortcut(body) == "back" {
		return head
	}
	if m := voiceScrollCheck.FindStringSubmatch(tail); m != nil {
		// The check describes content travel, opposite to finger travel.
		dir, _ := voiceSwipe(body)
		if dir == "up" && m[1] == "下" || dir == "down" && m[1] == "上" {
			return head
		}
	}
	if m := voiceTabCheck.FindStringSubmatch(tail); m != nil && voiceTabLabel(head) == m[1] {
		return head
	}
	return s
}

var (
	voiceLocationPrefix        = regexp.MustCompile(`^(?:在[^\s，,。；;]{1,28}?(?:(?:设置|設定)?(?:页面|頁面|界面|列表|首页|首頁|屏幕|螢幕)(?:里|裡|中|上)?|(?:设置|設定)(?:里|裡|中|上)|里|裡|中|上)[，, ]*|(?:on|in) (?:the |this )?(?:current )?(?:[a-z0-9-]{1,20} ){0,2}(?:screen|page|view|list|settings|menu|dialog|popup)[ ,，:：]+)`)
	voiceSummarySwipeDown      = regexp.MustCompile(`(向下|往下)(滑动|滑動|滑|滚动|滾動|滚|滾|翻页|翻頁|翻)|(^|[^往向])下滑|手指向上滑|\b(scroll down|page down|swipe up)\b`)
	voiceSummarySwipeUp        = regexp.MustCompile(`(向上|往上)(滑动|滑動|滑|滚动|滾動|滚|滾|翻页|翻頁|翻)|(^|[^往向])上滑|手指向下滑|\b(scroll up|page up|swipe down)\b`)
	voiceSummarySwipeLeft      = regexp.MustCompile(`(向左|往左)(滑动|滑動|滑|切一屏|切换一屏|切換一屏|翻一页|翻一頁)|(^|[^往向])左滑|\bswipe left\b`)
	voiceSummarySwipeRight     = regexp.MustCompile(`(向右|往右)(滑动|滑動|滑|切一屏|切换一屏|切換一屏|翻一页|翻一頁)|(^|[^往向])右滑|\bswipe right\b`)
	voiceSummaryShort          = regexp.MustCompile(`一点|一點|\b(a little bit|a little|just a bit|a bit|slightly)\b`)
	voiceSummarySwipeRemainder = regexp.MustCompile(`^(?:(?:(?:一下|一次|一屏|一页|一頁|半屏|一点点|一點點|一点|一點|屏幕|螢幕|页面|頁面|界面|列表|内容|內容)\s*)*|(?:(?:just a bit|a little bit|a little|a bit|slightly|once|(?:one|a) (?:page|screen)|(?:the |this )?(?:current )?(?:screen|page|view|list))(?:\s+(?:on|in) (?:the |this |my )?(?:current )?(?:screen|page|phone|device))?|(?:on|in) (?:the |this |my )?(?:current )?(?:screen|page|phone|device)))$`)
	voiceSummaryBack           = regexp.MustCompile(`(返回|退回|回到)(上一页|上一頁|上一个页面|上一個頁面|上一页面|上一頁面|上一界面|上一屏|上一级|上一級)|\b(go back|previous screen|previous page)\b`)
	voiceSummaryHome           = regexp.MustCompile(`(回|返回)(到)?.*(桌面|主屏|主螢幕|主画面|主畫面)|\b(home screen|go home)\b`)
	voiceSummaryOpenVerb       = regexp.MustCompile(`打开|打開|启动|啟動|开启|開啟|进入|進入|\b(open|launch|start)\b`)
	voiceSummaryNonAction      = regexp.MustCompile(`检查|檢查|核实|核實|判断|判斷|是否|有没有|有沒有|到底|最底|顶部|最顶|末尾|尽头|一直|直到|为止|為止|全部|所有|已经|已經|刚刚|剛剛|刚才|剛才|\b(check|verify|whether|already|until|bottom|top|all)\b`)
)

// Match paraphrased single-clause provider summaries (for example "在当前页面向下滑动"
// or "在小红书首页再往下滑一屏") for deduplication, caption agreement and safe
// single-step navigation/swipe execution.
func voiceSummaryCommand(s string) string {
	if voiceHasUnsafeContext(s) {
		return ""
	}
	s = stripVoiceAffirmativeIntro(trimTrailingRepeatAndPolite(stripVoiceContext(s)))
	if !voiceSingleClause(s) || isVoiceVisualCue(s) || voiceSummaryOpenVerb.MatchString(s) ||
		voiceFollowUp.MatchString(s) || voiceSummaryNonAction.MatchString(s) {
		return ""
	}
	// Use the same direction as the transcript for an exact command
	// before falling back to the looser paraphrase patterns.
	if cmd := swipeCommand(voiceSwipe(s)); cmd != "" {
		return cmd
	}
	var dir string
	var matchedLoc []int
	for _, entry := range []struct {
		direction string
		re        *regexp.Regexp
	}{
		{"up", voiceSummarySwipeDown},
		{"down", voiceSummarySwipeUp},
		{"left", voiceSummarySwipeLeft},
		{"right", voiceSummarySwipeRight},
	} {
		if loc := entry.re.FindStringIndex(s); loc != nil {
			if dir != "" {
				return "" // Conflicting directions.
			}
			dir, matchedLoc = entry.direction, loc
		}
	}
	if dir != "" {
		if matchedLoc[0] > 0 {
			return "" // Unrecognized prefix before the action verb.
		}
		if rest := strings.TrimSpace(s[matchedLoc[1]:]); rest != "" && !voiceSummarySwipeRemainder.MatchString(rest) {
			return "" // Destination, count, duration, or extra goal after swipe verb.
		}
		if voiceSummaryBack.MatchString(s) || voiceSummaryHome.MatchString(s) {
			return "" // Two actions joined without a connector.
		}
		distance := ""
		if voiceSummaryShort.MatchString(s) {
			distance = "short"
		}
		return swipeCommand(dir, distance)
	}
	if !voiceInAppTarget.MatchString(s) {
		if loc := voiceSummaryHome.FindStringIndex(s); loc != nil && loc[0] == 0 && !voiceSummaryBack.MatchString(s) {
			return "home"
		}
		if loc := voiceSummaryBack.FindStringIndex(s); loc != nil && loc[0] == 0 && !voiceSummaryHome.MatchString(s) {
			return "back"
		}
	}
	return ""
}

func (r *Runtime) voiceObjectiveCommand(s string) (string, bool) {
	cmd, more := r.localVoiceCommand(s)
	// An explicit tap names a control on the page, even one called Contacts.
	if cmd == "" && voiceSingleClause(s) && !isVoiceVisualCue(s) {
		if app := r.voiceHelperApp(s); app != "" {
			cmd = voiceOpenCommand(app)
		}
	}
	return cmd, more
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
	action, ok := r.localVoiceAction(text, s, false)
	if !ok || action.Step.Continue {
		return DelegationAction{}, false
	}
	return action, true
}

func (r *Runtime) localVoiceAction(objective, s string, providerSummary bool) (DelegationAction, bool) {
	cmd, more := r.localVoiceCommand(s)
	if cmd == "" && providerSummary && voiceHasProviderWrapper(s) {
		cmd = voiceSummaryCommand(s)
	}
	step := r.voiceStep(cmd, more)
	if step == nil {
		return DelegationAction{}, false
	}
	return DelegationAction{Action: "create", Kind: "gui", Task: voiceStepTask(objective, more), Step: step, Local: true}, true
}

func voiceStepTask(objective string, more bool) string {
	if more {
		return objective + "\nAfter confirming the requested app is visible, continue with the remaining goal. Do not repeat a successful launch."
	}
	return objective + "\nPerform the requested action once. Verify its effect from the resulting screen and report any uncertainty. Do not repeat an input that may have been sent."
}

// Compare canonical commands across languages, including polite app
// launches that still need a helper. Never let a summary drop a follow-up,
// and never treat two distinct visual tap phrases as identical.
func (r *Runtime) voiceGoalsAgree(caller, summary string) bool {
	if prefix, _ := voiceSummary(caller); prefix != "" {
		return false
	}
	spoken, rest := r.voiceObjectiveCommand(caller)
	planned, more := r.voiceObjectiveCommand(summary)
	if planned == "" && !more {
		planned = voiceSummaryCommand(summary)
	}
	if spoken != "" || planned != "" {
		return spoken == planned && rest == more
	}
	return caller == summary && !voiceHasUnsafeContext(caller)
}

// voiceHasProviderWrapper reports whether a provider summary explicitly wraps
// a command with third-person or current-screen framing, so loose summary
// matching never steals nuanced user phrasing (e.g. "scroll down just a bit")
// from Helper planning.
func voiceHasProviderWrapper(s string) bool {
	if prefix, _ := voiceSummary(s); prefix != "" {
		return true
	}
	return voiceLocationPrefix.MatchString(s)
}

// stripLeadingVoiceConnector strips a leading conversational "然后/然後/then"
// only for Helper caption comparison (never for zero-LLM local transcript
// matching, where a split-ASR second clause must not fire blindly).
func stripLeadingVoiceConnector(s string) string {
	if _, rest := splitVoicePrefix(s, "然后", "然後", "and then", "then"); rest != s {
		return voicePhrase(rest)
	}
	return s
}

// Leave explicit dependencies, references and composite goals to the helper.
// An app's home tab is a phone goal even when opening the app alone is
// insufficient. This check never authorizes a device input.
func (r *Runtime) independentPhoneGoal(s string) bool {
	_, s = voiceSummary(s)
	s = stripLeadingVoiceConnector(s)
	if !voiceSingleClause(s) || voiceTaskReference.MatchString(s) {
		return false
	}
	if r.isLocalVoiceCommand(s) || r.isVoiceScreenTapIntent("", s) {
		return true
	}
	// Require a named destination. "Open it" needs the helper to resolve
	// the reference. Accept a repeated 首 in speech without editing the goal.
	launch := voiceHomeTabSuffix.ReplaceAllString(s, "")
	if _, target := splitVoicePrefix(launch, "切到", "切至"); target != launch {
		return r.exactVoiceAppWithDeviceQualifier(target) != ""
	}
	return r.voiceHelperApp(launch) != ""
}

var (
	voiceTaskReference = regexp.MustCompile(`等到|等你|结束后|結束後|完[成了]?[后後]|之后|之後|结果|結果|刚才|剛才|上一个|上一個|前面|之前|这件事|這件事|\b(once|until|when|previous|earlier|result|results|that task|it finishes)\b`)
	voiceHomeTabSuffix = regexp.MustCompile(`(?:的?(?:首{1,2}[页頁]|主[页頁])|(?:'s)? home (?:screen|page|tab))$`)
)

// voiceCaptionConflict reports a safety or intent contradiction between the
// caller's spoken caption and the provider's summary that must block both
// zero-LLM local shortcuts and helper-suggested operations. Harmless
// rephrasing (e.g. "点开蓝牙页面" -> "在当前手机设置中打开蓝牙页面") or a
// leading conversational "然后" (when the rest matches a clean single clause)
// is NOT a hard conflict: it skips zero-LLM local execution while letting the
// Helper LLM inspect both caller_caption and objective for helper_step.
func (r *Runtime) voiceCaptionConflict(caller, summary string, partial bool) bool {
	if prefix, _ := voiceSummary(caller); prefix != "" {
		return true
	}
	if !partial && r.voiceGoalsAgree(caller, summary) {
		return false
	}
	callerBody := stripLeadingVoiceConnector(caller)
	if !voiceSingleClause(callerBody) {
		return true
	}
	spoken, rest := r.voiceObjectiveCommand(callerBody)
	planned, more := r.voiceObjectiveCommand(summary)
	if planned == "" && !more {
		planned = voiceSummaryCommand(summary)
	}
	// An explicit on-screen gesture cannot authorize a system shortcut
	// just because a location preamble was removed from the caption.
	if isVoiceVisualCue(callerBody) && planned != "" && !isVoiceVisualCue(summary) {
		return true
	}
	if r.isVoiceScreenTapIntent("", summary) &&
		(r.isVoiceScreenTapIntent(callerBody, "") || voiceScreenControlVerb.MatchString(normalizeVoiceVisualPhrase(callerBody))) &&
		voiceVisualTargetConflict(callerBody, summary, partial) {
		return true
	}
	if partial {
		callerLong := voiceLongPress.MatchString(callerBody)
		summaryLong := voiceLongPress.MatchString(summary)
		if callerLong && !summaryLong {
			return true
		}
		if !callerLong && summaryLong && voiceExplicitTap.MatchString(normalizeVoiceVisualPhrase(callerBody)) {
			return true
		}
		if spoken != "" {
			return !r.voiceGoalsAgree(callerBody, summary)
		}
		if strings.HasPrefix(planned, "open ") && !r.isVoiceScreenTapIntent(callerBody, "") &&
			r.voicePartialOpenAppConflict(callerBody, strings.Trim(strings.TrimPrefix(planned, "open "), "'")) {
			return true
		}
		if isVoiceVisualCue(callerBody) {
			return planned != "" || !r.isVoiceScreenTapIntent(callerBody, summary)
		}
		return false
	}
	if voiceLongPress.MatchString(callerBody) != voiceLongPress.MatchString(summary) {
		return true
	}
	if spoken != "" && planned != "" && (spoken != planned || rest != more) {
		return true
	}
	// If the caller explicitly gave a standalone local command (e.g. "回到桌面"
	// or "上滑") while the summary planned no matching command, treat it as a
	// conflict. Only a compound app+subpage continuation (e.g. "打开蓝牙设置"
	// when already inside Settings) may map to an on-screen tap.
	if spoken != "" && planned == "" && (!rest || !r.isVoiceScreenTapIntent(callerBody, summary)) {
		return true
	}
	// If the summary planned a standalone command while the caller's complete
	// speech did not form an anchored affirmative command (for example an
	// unrecognized app "打开宝" or reported speech "我朋友让我返回上一页"),
	// block both local and helper_step.
	if spoken == "" && planned != "" && !r.isVoiceScreenTapIntent(callerBody, "") {
		if strings.HasPrefix(planned, "open ") && voiceNavigationCues["open_app"].MatchString(callerBody) {
			return true
		}
		if !voiceCallerStartsCommand(callerBody, planned) {
			return true
		}
	}
	// If the summary planned a screen tap while the caller's complete speech
	// does not start with any visual/control verb (e.g. reported speech),
	// leave routing to ordinary Helper planning.
	if planned == "" && r.isVoiceScreenTapIntent("", summary) &&
		!r.isVoiceScreenTapIntent(callerBody, "") && !voiceScreenControlVerb.MatchString(normalizeVoiceVisualPhrase(callerBody)) {
		return true
	}
	return false
}

func voiceCallerStartsCommand(callerBody, planned string) bool {
	s := stripVoiceAffirmativeIntro(stripVoiceContext(callerBody))
	kind := planned
	switch {
	case strings.HasPrefix(planned, "open "):
		kind = "open_app"
	case strings.HasPrefix(planned, "swipe "):
		kind = "swipe"
	case strings.HasPrefix(planned, "quick "):
		kind = strings.TrimPrefix(planned, "quick ")
	}
	re := voiceNavigationCues[kind]
	if re == nil {
		return false
	}
	loc := re.FindStringIndex(s)
	return loc != nil && loc[0] == 0
}

func (r *Runtime) voicePartialOpenAppConflict(callerBody, app string) bool {
	s := stripVoiceAffirmativeIntro(callerBody)
	verb, target := splitVoicePrefix(s, "打开", "打開", "启动", "啟動", "开启", "開啟", "进入", "進入",
		"开", "開", "回到", "返回到", "返回", "切回", "切换回", "切换到", "切換回", "切換到",
		"open", "launch", "start", "switch back to", "switch to", "return to", "go back to")
	if verb == "" {
		// A non-imperative prefix before an open verb (e.g. reported speech)
		// cannot authorize a local launch even in a partial caption.
		return voiceNavigationCues["open_app"].MatchString(callerBody)
	}
	target = trimVoiceApp(strings.TrimSpace(target))
	if target == "" {
		return false
	}
	targetScript := voiceTextScript(target)
	if targetScript == "" {
		return false
	}
	lowerApp := strings.ToLower(app)
	sameScriptCandidate := false
	check := func(name string) bool {
		if voiceTextScript(name) == targetScript {
			sameScriptCandidate = true
		}
		return strings.HasPrefix(name, target)
	}
	if check(lowerApp) {
		return false
	}
	for alias, canonical := range voiceAppNames {
		if canonical == app && check(alias) {
			return false
		}
	}
	return sameScriptCandidate
}

// CanSettleDelegation reports whether a confirmed local command matches an
// in-flight delegation's objective closely enough to settle routing early.
func (r *Runtime) CanSettleDelegation(objective string, action DelegationAction) bool {
	if action.Step == nil || action.Step.Continue {
		return false
	}
	summary := voicePhrase(objective)
	if summary == "" || voiceHasUnsafeContext(summary) {
		return false
	}
	cmd := strings.TrimPrefix(action.Step.Command, "device-cli ")
	if key := r.VoiceCommandKey(objective); key != "" {
		return key == action.Step.Command
	}
	switch {
	case strings.HasPrefix(cmd, "open "):
		if !voiceNavigationCues["open_app"].MatchString(summary) {
			return false
		}
		app := strings.Trim(strings.TrimPrefix(cmd, "open "), "'")
		if strings.Contains(summary, strings.ToLower(app)) {
			return true
		}
		for alias, target := range voiceAppNames {
			if target == app && strings.Contains(summary, alias) {
				return true
			}
		}
		return false
	case cmd == "back":
		return voiceNavigationCues["back"].MatchString(summary) &&
			!voiceNavigationCues["home"].MatchString(summary) &&
			!voiceNavigationCues["swipe"].MatchString(summary) &&
			!voiceInAppTarget.MatchString(summary)
	case cmd == "home":
		return voiceNavigationCues["home"].MatchString(summary) &&
			!voiceNavigationCues["back"].MatchString(summary) &&
			!voiceNavigationCues["swipe"].MatchString(summary) &&
			!voiceInAppTarget.MatchString(summary)
	case strings.HasPrefix(cmd, "quick "):
		kind := strings.TrimPrefix(cmd, "quick ")
		cue := voiceNavigationCues[kind]
		return cue != nil && cue.MatchString(summary)
	case strings.HasPrefix(cmd, "swipe "):
		if !voiceNavigationCues["swipe"].MatchString(summary) {
			return false
		}
		if wantDir, _ := voiceRequestedSwipe(summary); wantDir != "" {
			return swipeCommand(wantDir, "") == cmd || swipeCommand(wantDir, "short") == cmd
		}
		return true
	default:
		return false
	}
}

// CaptionContradictsObjective reports whether a late final transcript appears
// to negate a pending delegation objective that references the same action cue.
func (r *Runtime) CaptionContradictsObjective(callerText, objective string) bool {
	caller, summary := voicePhrase(callerText), voicePhrase(objective)
	if caller == "" || summary == "" || !voiceHasUnsafeContext(caller) {
		return false
	}
	for _, cue := range voiceNavigationCues {
		if cue.MatchString(caller) && cue.MatchString(summary) {
			return true
		}
	}
	return isVoiceVisualCue(summary) && voiceVisualCue.MatchString(caller)
}
