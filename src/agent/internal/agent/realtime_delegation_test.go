package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent/model"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/devicecli"
	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func voiceTestFrame(t *testing.T, changed image.Rectangle) string {
	t.Helper()
	data, err := lumaFrameJPEG(tapSequenceTestFrame(32, changed), image.Rect(0, 0, 400, 800))
	if err != nil {
		t.Fatal(err)
	}
	return jsonString(screenshotResult{Width: 400, Height: 800, Format: "jpeg", Data: base64.StdEncoding.EncodeToString(data),
		Grounding: &screenshotGrounding{Elements: []uiGroundingElement{{ID: 17, Center: [2]float64{800, 350}}}}})
}

func TestRealtimeVisualDelegation(t *testing.T) {
	for _, tc := range []struct{ caller, objective, operation, want string }{
		{"", "點右上角的 Search", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"", "Long press the first photo", `{"type":"long_press","point":{"x":800,"y":350}}`, "device-cli long-press 800 350"},
		{"", "在当前手机设置中打开蓝牙页面", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"", "在微信发现页点击进入朋友圈", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"点一加那个通讯录。", "在微信中点击底部的“通讯录”选项卡，进入通讯录页面并确认界面已显示", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"", "点击底部的通讯录，进入通讯录页面并确认界面已显示", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"然後再點一下通訊錄", "在微信發現頁點選通訊錄", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"点开蓝牙页面。", "在当前手机设置中打开蓝牙页面", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"点一下通讯录。", "在微信中点击进入通讯录。", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"关闭一下蓝牙。", "在当前手机的蓝牙设置页面关闭蓝牙", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"把蓝牙关掉。", "在当前手机的设置页面中，关闭“蓝牙”开关", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"", "关掉这个弹窗", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"点开那个带红标的微信。", "在当前手机微信的“发现”页面中，点击带有红标的微信页面", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"", "In Bluetooth settings, turn off Bluetooth", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"", "In settings, open Bluetooth", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"", "tap the home tab in this app", `{"type":"tap","element_id":17}`, "device-cli tap 800 350"},
		{"", "长按第二条", `{"type":"tap","element_id":17}`, ""},
		{"", "tap Search", `{"type":"long_press","element_id":17}`, ""},
		{"", "tap Search", `{"type":"tap","element_id":2}`, ""},
		{"", "tap Search", `{"type":"tap","point":{"x":800}}`, ""},
		{"", "tap Search", `{"type":"tap","point":{"x":1001,"y":350}}`, ""},
		{"", "tap Search", `{"type":"tap","point":{"x":800,"y":350},"element_id":17}`, ""},
		{"", "tap Search", `{"type":"tap","element_id":17,"command":"other"}`, ""},
	} {
		shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
		m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"inspect result","operation":` + tc.operation + `}]}`)}}
		rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot, "shell": &ShellTool{}, "touch_gesture": &stubTool{}}}}
		event := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: tc.objective, CallerText: tc.caller}}
		actions, err := rt.DecideRealtimeDelegation(t.Context(), event, nil)
		if err != nil || len(actions) != 1 || len(m.messages) != 1 || len(m.messages[0][1].Parts) < 2 {
			t.Fatalf("expected one visual decision for %q: %v", tc.objective, err)
		}
		if tc.caller != "" && !strings.Contains(m.messages[0][1].Parts[0].(llms.TextContent).Text, tc.caller) {
			t.Fatalf("visual helper lost caller caption %q for %q", tc.caller, tc.objective)
		}
		step := actions[0].Step
		if tc.want == "" {
			if step != nil {
				t.Errorf("accepted invalid target %s", tc.operation)
			}
			continue
		}
		if step == nil || step.Command != tc.want || !step.Check(t.Context()) {
			t.Fatalf("expected %q, got %+v", tc.want, step)
		}
	}
	// Broad multi-step verbs without current-screen grounding must not incur a
	// synchronous screenshot capture or invite visual tap planning.
	for _, objective := range []string{"播放周杰伦的歌", "关闭闹钟", "关闭微信", "把微信打开", "开启省电模式", "切换账号", "打开微信聊天页面"} {
		shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
		m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"handle request","operation":{"type":"tap","element_id":17}}]}`)}}
		rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot, "shell": &ShellTool{}, "touch_gesture": &stubTool{}, "open_app": &stubTool{}}}}
		ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: objective}}
		actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
		if err != nil || len(actions) != 1 || len(shot.inputs) != 0 || actions[0].Step != nil {
			t.Fatalf("unexpected visual capture or step for %q: shots=%d actions=%+v err=%v", objective, len(shot.inputs), actions, err)
		}
	}
}

type groundingStubTool struct {
	stubTool
	grounded int
	elements []uiGroundingElement
}

func (t *groundingStubTool) groundResult(_ context.Context, result *screenshotResult) {
	t.grounded++
	result.Grounding = &screenshotGrounding{Elements: t.elements}
}

func TestRealtimeVoicePreview(t *testing.T) {
	data, err := lumaFrameJPEG(tapSequenceTestFrame(32, image.Rectangle{}), image.Rect(0, 0, 400, 800))
	if err != nil {
		t.Fatal(err)
	}
	shot := &groundingStubTool{
		stubTool: stubTool{name: "screenshot", output: jsonString(screenshotResult{Width: 400, Height: 800, Format: "jpeg", Data: base64.StdEncoding.EncodeToString(data)})},
		elements: []uiGroundingElement{{ID: 17, Center: [2]float64{800, 350}}},
	}
	m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"inspect result","operation":{"type":"tap","element_id":17}}]}`)}}
	rt := &Runtime{models: m, tools: &ToolSet{
		uiGrounding: func() bool { return true },
		tools: map[string]langtools.Tool{
			"screenshot": shot, "shell": &ShellTool{}, "touch_gesture": &stubTool{},
		},
	}}
	for _, text := range []string{"打开京东", "上一页", "现在几点", "点搜索和收藏", "点确认支付", "How do I tap Search", "tap"} {
		if rt.CanPrewarmVoice(text) {
			t.Fatalf("unexpected prewarm for %q", text)
		}
	}
	if !rt.CanPrewarmVoice("请点搜索") || !rt.CanPrewarmVoice("Press and hold the photo") {
		t.Fatal("expected visual cues to prewarm")
	}
	var wg sync.WaitGroup
	discarded := rt.PrewarmVoice(t.Context(), &wg)
	wg.Wait()
	discarded.Cancel()
	if len(shot.inputs) != 1 || shot.grounded != 0 {
		t.Fatalf("discarded prewarm should capture plain pixels without grounding: captures=%d grounded=%d", len(shot.inputs), shot.grounded)
	}
	preview := rt.PrewarmVoice(t.Context(), &wg)
	ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: "Tap Search", CallerText: "点搜索"}}
	a, err := rt.DecideRealtimeDelegationWithPreview(t.Context(), ev, nil, preview)
	wg.Wait()
	if err != nil || len(a) != 1 || a[0].Step == nil || m.callCount != 1 || len(shot.inputs) != 2 || shot.grounded != 1 {
		t.Fatalf("did not reuse and ground one preview: %+v captures=%d grounded=%d err=%v", a, len(shot.inputs), shot.grounded, err)
	}
	if !a[0].Step.Check(t.Context()) || len(shot.inputs) != 3 || shot.grounded != 1 {
		t.Fatal("preview skipped the required pre-input check")
	}
	for _, stale := range []*voiceFrame{
		{at: time.Now().Add(-voiceFrameTTL), tools: rt.tools, platform: rt.devicePlatformFromState()},
		{at: time.Now(), tools: rt.tools, platform: rt.devicePlatformFromState(), phone: "previous"},
	} {
		p := &VoicePreview{frame: make(chan *voiceFrame, 1)}
		p.frame <- stale
		if fresh := rt.visualDelegationFrame(t.Context(), p); fresh == nil || fresh == stale {
			t.Fatal("stale or mismatched preview was accepted")
		}
	}
}

func TestRealtimeVisualWorker(t *testing.T) {
	for _, changed := range []bool{false, true} {
		cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
		shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
		touch := &stubTool{name: "touch_gesture", output: "ok"}
		m := &scriptedModel{responses: []*llms.ContentResponse{
			contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"Tap the second result once","operation":{"type":"tap","element_id":17}}]}`),
			contentResponse("Cannot confirm the result."),
		}}
		rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{
			"shell": &ShellTool{}, "screenshot": shot, "touch_gesture": touch,
		}}, NewSkillIndex())
		t.Cleanup(func() { _ = rt.Close() })
		ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: "点第二条搜索结果", FromTranscript: true}}
		actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
		if err != nil || len(actions) != 1 || actions[0].Step == nil {
			t.Fatalf("routing: %v %v", actions, err)
		}
		if changed {
			shot.output = voiceTestFrame(t, image.Rect(300, 260, 340, 300))
		}
		task := agenttask.Request{Kind: agenttask.KindGUI, Prompt: actions[0].Task, FirstStep: actions[0].Step}
		_, err = rt.RunWorker(t.Context(), "task-tap", RunRequest{Input: task.Prompt, Worker: &task})
		if err != nil || m.callCount != 2 {
			t.Fatalf("model turns=%d err=%v", m.callCount, err)
		}
		if changed {
			if len(touch.inputs) != 0 || len(m.tools[1]) == 0 {
				t.Fatal("changed target must return control to the Worker without tapping")
			}
		} else if len(touch.inputs) != 1 || !strings.Contains(touch.inputs[0], `"x":800`) || len(m.tools[1]) == 0 || len(shot.inputs) != 3 {
			t.Fatalf("expected one guarded tap and verification, got %v captures=%d", touch.inputs, len(shot.inputs))
		}
	}
}

func TestRealtimePhoneCommands(t *testing.T) {
	for _, tc := range []struct {
		speech, command string
	}{
		{"請幫我返回上一頁。", "back"},
		{"Go Home!", "home"},
		{"Return to the home screen.", "home"},
		{"Go back to the previous screen.", "back"},
		{"Open the multitask screen.", "quick app_switch"},
		{"Open the notification center.", "quick notification_center"},
		{"Scroll down on the screen.", "swipe 500 750 500 250"},
		{"Swipe right on the screen", "swipe 250 500 750 500"},
		{"Scroll up a little on the screen", "swipe 500 400 500 600"},
		{"Scroll down on the screen twice", ""},
		{"Go back to the previous screen and open Maps", ""},
		{"好，回主屏幕", "home"},
		{"帮我打开 WeChat 吧", "open WeChat"},
		{"开微信。", "open WeChat"},
		{"麻烦你打开微信。", "open WeChat"},
		{"你回到微信。", "open WeChat"},
		{"然后你再回到微信。", ""},
		{"返回上一个页面。", "back"},
		{"返回当前手机桌面。", "home"},
		{"回到手机的主画面", "home"},
		{"退回到上一个界面", "back"},
		{"打开手机设置。", "open Settings"},
		{"打开当前手机的系统设置。", "open Settings"},
		{"用户希望在当前设备上打开微信应用程序。", "open WeChat"},
		{"请在手机上打开短信App。", "open Messages"},
		{"在手機上開小紅書。", "open Xiaohongshu"},
		{"打开一下京东。", "open JD"},
		{"哎，打开个京东呀", "open JD"},
		{"那個，打開個京東程式", "open JD"},
		{"open, Calculator!", "open Calculator"},
		{"請打開京東 App", "open JD"},
		{"打开美团", "open Meituan"},
		{"打开美团外卖。", "open 美团外卖"},
		{"Open 美團外賣", "open 美团外卖"},
		{"打开美团外卖商家版", ""},
		{"打开京东金融", ""},
		{"打开京东，确认付款", ""},
		{"Open Google Maps", "open 'Google Maps'"},
		{"打开QQ 音乐", "open QQ音乐"},
		{"打开铁路12306", "open 铁路12306"},
		{"打开京东，然后搜索耳机", "open JD"},
		{"打开京东或者淘宝", ""},
		{"Open WeChat on the phone.", "open WeChat"},
		{"打开宝。", ""}, {"不要开微信", ""}, {"你回到微信支付", ""},
		{"如果在手机上打开短信", ""}, {"用户要求先打开微信再回桌面", ""},
		{"請打開一下相機", "open Camera"},
		{"Okay Aico, open the Photos app", "open Photos"},
		{"Open 微信", "open WeChat"},
		{"打开小紅書，然后搜索猫", "open Xiaohongshu"},
		{"Open 微信 and find 张三", "open WeChat"},
		{"打開藍牙設定", "open Settings"},
		{"open Wi-Fi settings", "open Settings"},
		{"打开蜂窝网络设置", "open Settings"},
		{"打开个人热点设置", "open Settings"},
		{"打开设置里的键盘", "open Settings"},
		{"打開專注模式設定", "open Settings"},
		{"open software update settings", "open Settings"},
		{"打开通知中心", "quick notification_center"},
		{"Scroll down", "swipe 500 750 500 250"},
		{"再往下滑。", "swipe 500 750 500 250"},
		{"继续往下滑", "swipe 500 750 500 250"},
		{"再返回", "back"},
		{"再帮我打开X.", "open X"},
		{"回到桌面首页", "home"},
		{"回到首页", ""},
		{"返回携程旅行首页", ""},
		{"往左切一屏", "swipe 750 500 250 500"},
		{"往右切一屏", "swipe 250 500 750 500"},
		{"往下滾動一點", "swipe 500 600 500 400"},
		{"翻上一页", "swipe 500 250 500 750"},
		{"Swipe down", "swipe 500 250 500 750"},
		{"不要返回", ""}, {"“返回”是什么意思", ""}, {"don't open 微信", ""},
		{"返回上一頁兩次", ""}, {"open WeChat or Maps", ""}, {"打开微信支付", ""},
		{"打开微信，然后不要打开，改成支付宝", ""}, {"做完再打开微信", ""},
		{"打开微信，然后搜索什么", ""}, {"打开蓝牙", ""},
		{"用户希望五分钟后返回桌面", ""}, {"在当前页面向下滑动两屏", ""}, {"往左切两屏", ""},
		{"On the current page, scroll down", "swipe 500 750 500 250"},
		{"Scroll down again", "swipe 500 750 500 250"},
		{"Keep scrolling down", "swipe 500 750 500 250"},
		{"Go back again", "back"},
		{"Return to the phone home screen", "home"},
		{"Go back on my device", "back"},
		{"Open the control center", "quick control_center"},
		{"Open WeChat on my device", "open WeChat"},
		{"Open WeChat please", "open WeChat"},
		{"Scroll down a bit", "swipe 500 600 500 400"},
		{"Scroll down one page", "swipe 500 750 500 250"},
		{"The user would like to go home", "home"},
		{"The user wants to go home in five minutes", ""},
		{"The user wants to go back to the home tab in this app", ""},
		{"用户希望返回应用内首页标签", ""},
		{"The user wants to scroll down to see more posts", "swipe 500 750 500 250"},
		{"The user wants to scroll down to see more posts and open WeChat", ""},
		{"用户想向下滑动一页，查看更多消息", "swipe 500 750 500 250"},
		{"用户想向下滑动一页，查看更多消息并打开微信", ""},
		{"在微信中返回上一页，以看到上一页界面为完成证据并报告结果。若无法确认已返回上一页，立即停止并报告未验证。", "back"},
		{"往下滑一页。", "swipe 500 750 500 250"},
		{"在支付宝界面向下滑动一页，确认界面已下移后停止并报告结果", "swipe 500 750 500 250"},
		{"在支付宝界面向下滑动一页，确认界面已上移后停止并报告结果", ""},
		{"在支付宝界面向下滑动一页。返回上一页，确认操作成功并报告结果", ""},
		{"在支付宝界面向下滑动一页后返回上一页，确认界面已下移并报告结果", ""},
		{"在当前页面向上滑动一页，确认界面已上移后停止并报告结果", "swipe 500 250 500 750"},
		{"在支付宝界面向下滑动一页，确认界面已下移并汇报结果。", "swipe 500 750 500 250"},
		{"在微信中返回上一页，确认操作成功并报告结果，然后打开通讯录", ""},
		{"不要返回上一页，确认操作成功并报告结果", ""},
		{"返回上一页，确认支付并报告结果", ""},
		// Chinese directions describe the content unless a finger is named.
		{"向下滑", "swipe 500 750 500 250"},
		{"向上滑", "swipe 500 250 500 750"},
		{"手指向下滑", "swipe 500 250 500 750"},
		{"在支付宝界面向下滑动一页后返回上一页", ""},
		{"再返回微信。", "open WeChat"},
		// Opening the app would not start the timer or alarm.
		{"启动计时器", ""},
		{"开启闹钟", ""},
		{"Start the timer", ""},
		// Negated provider summaries must never fire locally.
		{"用户希望暂时不返回上一页", ""},
		{"用户希望不向下滑动", ""},
		{"用户希望在微信中不返回上一页", ""},
		{"用户希望不再返回上一页", ""},
		{"用户希望不需要返回上一页", ""},
	} {
		t.Run(tc.speech, func(t *testing.T) {
			m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[]}`)}}
			rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{
				"shell": &ShellTool{deviceCLI: true}, "quick_action": &stubTool{}, "touch_gesture": &stubTool{}, "open_app": &stubTool{},
			}}}
			event := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: tc.speech}}
			actions, err := rt.DecideRealtimeDelegation(t.Context(), event, nil)
			if tc.command == "" {
				if err != nil || len(actions) != 0 || m.callCount != 1 {
					t.Fatalf("expected ordinary routing, got %v, %v", actions, err)
				}
				return
			}
			if err != nil || len(actions) != 1 || actions[0].Step == nil || actions[0].Step.Command != "device-cli "+tc.command || m.callCount != 0 || !strings.Contains(actions[0].Task, tc.speech) {
				t.Fatalf("unexpected routing for %q: %+v err=%v", tc.speech, actions, err)
			}
			continuation := strings.Contains(tc.speech, "搜索") || strings.Contains(tc.speech, "find") ||
				(tc.command == "open Settings" && tc.speech != "打开手机设置。" && tc.speech != "打开当前手机的系统设置。")
			if actions[0].Step.Continue != continuation {
				t.Fatalf("unexpected continuation for %q", tc.speech)
			}
			// Behind active work, only a complete command that means the same
			// on every page may wait. Back and swipes refer to the page the
			// caller saw, so the Worker must look before acting.
			waits := !continuation && tc.command != "back" && !strings.HasPrefix(tc.command, "swipe ")
			actions, err = rt.DecideRealtimeDelegation(t.Context(), event, []DelegationCandidate{{ID: "busy", Kind: agenttask.KindGUI}})
			if err != nil || waits != (len(actions) == 1) || waits != (m.callCount == 0) {
				t.Fatalf("unexpected routing behind active work: %+v calls=%d err=%v", actions, m.callCount, err)
			}
		})
	}
}

func TestRealtimeLeadingAppLaunch(t *testing.T) {
	for _, tc := range []struct{ text, command string }{
		{"打开计算器算五乘五", "open Calculator"},
		{"打开京东搜一下耳机", "open JD"},
		{"打开美团外卖然后搜索披萨", "open 美团外卖"},
		{"Open Notes and write a shopping list", "open Notes"},
		{"Open Google Maps then find Central Park", "open 'Google Maps'"},
		{"打开设置看看电池", "open Settings"},
		{"打开文件夹里的图", ""},
		{"打开京东金融搜索耳机", ""},
		{"打开京东还是淘宝", ""},
		{"打开京东和淘宝", ""},
		{"打开京东并付款", ""},
		{"打开京东搜索什么", ""},
		{"打开计算器算五乘五吗", ""},
		{"Open Notes and delete everything", ""},
		{"Open Notes and write", ""},
	} {
		t.Run(tc.text, func(t *testing.T) {
			m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[]}`)}}
			rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "open_app": &stubTool{}}}}
			if _, ok := rt.MatchVoiceTranscript(tc.text); ok {
				t.Fatal("partial launch took ownership of a compound goal")
			}
			event := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: tc.text, CallerText: tc.text}}
			got, err := rt.DecideRealtimeDelegation(t.Context(), event, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.command == "" {
				if len(got) != 0 || m.callCount != 1 {
					t.Fatalf("unexpected shortcut: %+v", got)
				}
			} else if len(got) != 1 || got[0].Step == nil || !got[0].Step.Continue || got[0].Step.Command != "device-cli "+tc.command || !strings.Contains(got[0].Task, tc.text) || m.callCount != 0 {
				t.Fatalf("wrong first step or lost goal: %+v", got)
			}
		})
	}
}

func TestRealtimeVoiceReportedApps(t *testing.T) {
	env := &PhoneEnvironment{ThirdPartyApps: []AvailableAppInfo{
		{Name: "测试 Reader", Available: true}, {Name: "Unavailable"},
		{Name: "Duplicate", Available: true}, {Name: "duplicate", Available: true},
		{Name: "Bad;cmd", Available: true}, {Name: "Maps and Notes", Available: true},
		{Name: "和平精英", Available: true},
		{Name: "Home Please", Available: true},
		{Name: "Home Again", Available: true},
		{Name: "Cash App", Available: true},
		{Name: "The Weather", Available: true},
	}}
	pb := &PhoneBridge{connected: true, phoneID: "a", hidConnectionPhone: "a", environment: env}
	rt := &Runtime{tools: &ToolSet{phoneBridge: pb, tools: map[string]langtools.Tool{"shell": &ShellTool{}, "open_app": &stubTool{}}}}
	for _, name := range []string{"测试", "Unavailable", "Duplicate", "Bad;cmd", "Maps and Notes"} {
		if _, ok := rt.MatchVoiceTranscript("open " + name); ok {
			t.Fatalf("unsafe or ambiguous app: %s", name)
		}
	}
	a, ok := rt.MatchVoiceTranscript("打开测试 reader")
	if !ok || a.Step == nil || !a.Step.Check(t.Context()) || a.Step.Command != rt.VoiceCommandKey("Open 测试 Reader") {
		t.Fatal("reported display name did not match")
	}
	// Words such as 和 inside a real display name are not compound markers.
	if peace, ok := rt.MatchVoiceTranscript("打开和平精英"); !ok || peace.Step.Command != "device-cli open 和平精英" {
		t.Fatalf("reported name with a marker word did not match: %#v", peace.Step)
	}
	// Complete reported app names must resolve before stripping articles/suffixes.
	for _, name := range []string{"Home Please", "Home Again", "Cash App", "The Weather"} {
		got, ok := rt.MatchVoiceTranscript("Open " + name)
		want := "device-cli open '" + name + "'"
		if !ok || got.Step == nil || got.Step.Command != want || rt.VoiceCommandKey("Open "+name) != want {
			t.Fatalf("reported name %q was shadowed by suffix stripping: got=%#v key=%q", name, got.Step, rt.VoiceCommandKey("Open "+name))
		}
	}
	args := rt.voiceDeviceArgs(a.Step.Command)
	if len(args) != 2 || args[1] != "测试 Reader" || directDeviceArgs(a.Step.Command) != nil {
		t.Fatalf("wrong dispatch for reported name: %v", args)
	}
	pb.connected = false
	if a.Step.Check(t.Context()) || rt.voiceDeviceArgs(a.Step.Command) != nil {
		t.Fatal("disconnected phone supplied a launch name")
	}
}

func TestRealtimeVoiceAppDispatch(t *testing.T) {
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "open_app": &stubTool{}}}}
	for alias, target := range voiceAppNames {
		action, ok := rt.MatchVoiceTranscript("打开" + alias + "。")
		if !ok || action.Step == nil || action.Step.Continue || action.Step.Command != rt.VoiceCommandKey("Open "+target) {
			t.Errorf("%q: transcript and delegated launch disagree for %q", alias, target)
			continue
		}
		calls, err := devicecli.Calls(directDeviceArgs(action.Step.Command))
		if err != nil || len(calls) != 1 || calls[0].Tool != "open_app" || calls[0].Input["app"] != target {
			t.Errorf("%q: expected a single launch of %q, got %v (%v)", alias, target, calls, err)
		}
	}
	for _, command := range []string{"device-cli open 美团外卖; true", "device-cli open 'Google Maps' extra", "device-cli open 'Google Maps'\nexit"} {
		if directDeviceArgs(command) != nil {
			t.Errorf("extended launch command was accepted: %s", command)
		}
	}
}

func TestRealtimeCaptionGuardsSingleStep(t *testing.T) {
	for _, tc := range []struct{ caption, summary, operation string }{
		{"不要返回上一页", "在微信中返回上一页，确认操作成功并报告结果", `{"type":"back"}`},
		{"返回上一页再点搜索", "在微信中返回上一页，确认操作成功并报告结果", `{"type":"back"}`},
		{"返回上一页。读出内容", "在微信中返回上一页，确认操作成功并报告结果", `{"type":"back"}`},
		{"往上滑一页", "在支付宝界面向下滑动一页，确认界面已下移后停止并报告结果", `{"type":"swipe","direction":"up"}`},
		{"点击发现", "在微信中点击发现，进入朋友圈页面并确认界面已显示", `{"type":"tap","element_id":17}`},
		{"点一下发现", "在微信中点击底部的“通讯录”选项卡，进入通讯录页面并确认界面已显示", `{"type":"tap","element_id":17}`},
		{"点击通讯录之后打开群聊", "点击通讯录，进入通讯录页面并确认界面已显示", `{"type":"tap","element_id":17}`},
		{"点击通讯录。打开群聊", "点击通讯录，进入通讯录页面并确认界面已显示", `{"type":"tap","element_id":17}`},
		{"点击发现后点那个通讯录", "点击通讯录，进入通讯录页面并确认界面已显示", `{"type":"tap","element_id":17}`},
		{"点击发现", "点击发现，确认操作成功并报告结果后点击朋友圈", `{"type":"tap","element_id":17}`},
		{"点击群聊", "在微信通讯录中打开群聊标签，查看群聊列表内容并汇报所见结果", `{"type":"tap","element_id":17}`},
		{"现在是微信首页，你不要点发现", "在微信首页点击发现", `{"type":"tap","element_id":17}`},
		{"现在是微信首页，点发现再点朋友圈", "在微信首页点击发现", `{"type":"tap","element_id":17}`},
		{"现在是微信首页，你帮我点发现吗？", "在微信首页点击发现", `{"type":"tap","element_id":17}`},
		{"现在是微信首页，你帮我长按发现", "在微信首页点击发现", `{"type":"tap","element_id":17}`},
		{"现在是微信首页，你帮我点发现", "回到桌面", `{"type":"home"}`},
		{"点第一张照片", "点第二张照片", `{"type":"tap","element_id":17}`},
		{"点第十一张照片", "点第十二张照片", `{"type":"tap","element_id":17}`},
		{"点左上角的按钮", "点右上角的按钮", `{"type":"tap","element_id":17}`},
		{"Tap the left button", "Tap the right button", `{"type":"tap","element_id":17}`},
		{"点我的收藏", "点我的订单", `{"type":"tap","element_id":17}`},
		{"Tap the first contact", "Tap the first photo", `{"type":"tap","element_id":17}`},
		{"Tap Search", "Tap Profile", `{"type":"tap","element_id":17}`},
		{"Tap the first photo", "Tap the second photo", `{"type":"tap","element_id":17}`},
		{"把蓝牙打开", "在当前手机的设置页面关闭蓝牙", `{"type":"tap","element_id":17}`},
		{"我没让你返回上一页", "返回上一页", `{"type":"back"}`},
		{"我没有要求你返回上一页", "返回上一页", `{"type":"back"}`},
		{"我不需要返回上一页", "返回上一页", `{"type":"back"}`},
		{"他让我返回上一页", "返回上一页", `{"type":"back"}`},
		{"我朋友让我返回上一页", "返回上一页", `{"type":"back"}`},
		{"我朋友让我点第一张照片", "点第一张照片", `{"type":"tap","element_id":17}`},
		{"点搜索然后返回", "点搜索", `{"type":"tap","element_id":17}`},
		{"点搜索吗", "Tap Search", `{"type":"tap","element_id":17}`},
		{"不要返回", "go back", `{"type":"back"}`},
		{"Go home and open X", "go home", `{"type":"home"}`},
		{"回到桌面", "返回", `{"type":"back"}`},
		{"回到桌面", "在当前页面关闭蓝牙", `{"type":"tap","element_id":17}`},
		{"长按搜索", "点击搜索", `{"type":"tap","element_id":17}`},
		{"上滑", "Swipe up", `{"type":"swipe","direction":"up"}`},
		{"点一下那个", "点击确认支付按钮", `{"type":"tap","element_id":17}`},
	} {
		t.Run(tc.caption, func(t *testing.T) {
			shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
			m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"full goal","operation":` + tc.operation + `}]}`)}}
			rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{
				"shell": &ShellTool{}, "quick_action": &stubTool{}, "touch_gesture": &stubTool{}, "screenshot": shot,
			}}}
			ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: tc.summary, CallerText: tc.caption}}
			a, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
			if err != nil || len(a) != 1 || a[0].Step != nil || len(shot.inputs) != 0 || m.callCount != 1 {
				t.Fatalf("shortened request triggered a shortcut: %+v err=%v", a, err)
			}
			if !strings.Contains(m.messages[0][1].Parts[0].(llms.TextContent).Text, tc.caption) {
				t.Fatal("the ordinary helper lost the caller's constraints")
			}
		})
	}
	// Partial captions that already contradict the summary must also block
	// both local execution and helper_step shortcuts.
	for _, tc := range []struct{ caption, summary, operation string }{
		{"打开宝", "打开微信", `{"type":"open_app","app":"WeChat"}`},
		{"打开星巴克", "打开微信", `{"type":"open_app","app":"WeChat"}`},
		{"Tap Search", "Long press Search", `{"type":"long_press","element_id":17}`},
		{"点搜索", "点通讯录", `{"type":"tap","element_id":17}`},
	} {
		t.Run("partial/"+tc.caption, func(t *testing.T) {
			shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
			m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"full goal","operation":` + tc.operation + `}]}`)}}
			rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{
				"shell": &ShellTool{}, "open_app": &stubTool{}, "touch_gesture": &stubTool{}, "screenshot": shot,
			}}}
			ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
				Objective: tc.summary, CallerText: tc.caption, CallerPartial: true,
			}}
			a, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
			if err != nil || len(a) != 1 || a[0].Local || a[0].Step != nil || len(shot.inputs) != 0 || m.callCount != 1 {
				t.Fatalf("conflicting partial caption triggered a shortcut: %+v err=%v", a, err)
			}
		})
	}
	// A transcript-only delegation carrying an unfinished caption must not
	// attach a local or helper single-step shortcut before speech completes.
	m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"go home","operation":{"type":"home"}}]}`)}}
	rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "quick_action": &stubTool{}}}}
	ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
		Objective: "回桌面", CallerText: "回桌面", FromTranscript: true, CallerPartial: true,
	}}
	a, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
	if err != nil || len(a) != 1 || a[0].Local || a[0].Step != nil || m.callCount != 1 {
		t.Fatalf("partial transcript delegation should skip shortcuts: %+v calls=%d err=%v", a, m.callCount, err)
	}
}

func TestRealtimeProviderVerification(t *testing.T) {
	const summary = "在微信中返回上一页，确认操作成功并报告结果。"
	const speech = "请帮我返回上一页。"
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[]}`)}}
	rt := &Runtime{models: model, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "quick_action": &stubTool{}}}}
	request := &realtimevoice.Delegation{Objective: summary, CallerText: speech}
	ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: request}
	actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
	if err != nil || len(actions) != 1 || !actions[0].Local || actions[0].Step == nil ||
		actions[0].Step.Command != "device-cli back" || !strings.HasPrefix(actions[0].Task, speech) || model.callCount != 0 {
		t.Fatalf("expected the original spoken command: %+v err=%v", actions, err)
	}
	if request.Objective != summary || rt.VoiceCommandKey(summary) != actions[0].Step.Command {
		t.Fatal("delegation must keep its original text and match the transcript action")
	}
	request.CallerText, request.FromTranscript = "", true
	actions, err = rt.DecideRealtimeDelegation(t.Context(), ev, nil)
	if err != nil || len(actions) != 0 || model.callCount != 1 {
		t.Fatal("a caller's own follow-up must not be stripped")
	}
}

func TestRealtimeScreenDescriptionCaption(t *testing.T) {
	for _, partial := range []bool{true, false} {
		shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
		m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"check result","operation":{"type":"tap","element_id":17}}]}`)}}
		rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{
			"shell": &ShellTool{}, "touch_gesture": &stubTool{}, "screenshot": shot,
		}}}
		ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
			Objective: "在微信首页点击底部的“发现”选项卡", CallerText: "现在是微信首页，你帮我点一下底部的一个发现。", CallerPartial: partial,
		}}
		a, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
		if err != nil || len(a) != 1 || a[0].Local || a[0].Step == nil || a[0].Step.Command != "device-cli tap 800 350" || len(shot.inputs) != 1 {
			t.Fatalf("partial=%t: expected a grounded helper tap, got %+v, err=%v", partial, a, err)
		}
	}
}

func TestRealtimeLaunchCaptionAgreement(t *testing.T) {
	for _, tc := range []struct {
		caption, summary string
		direct           bool
		helperStep       bool
	}{
		{"开微信。", "在手机上打开微信应用", true, false},
		{"Open WeChat", "打开手机上的微信", true, false},
		{"打开一下京东。", "Open JD", true, false},
		{"然后你再回到微信。", "切换回微信", false, true},
		{"Then switch back to WeChat.", "Switch back to WeChat", false, true},
		{"然后你再打开支付宝。", "切换回微信", false, false},
		{"打开美团外卖。", "打开美团", false, false},
		{"", "打开微信", true, false},
		{"打开宝。", "打开微信", false, false},
		{"不要打开微信", "打开微信", false, false},
		{"我没让你打开微信", "打开微信", false, false},
		{"我不需要打开微信", "打开微信", false, false},
		{"他让我打开微信", "打开微信", false, false},
		{"我昨天打开微信", "打开微信", false, false},
		{"I didn't ask you to open WeChat", "Open WeChat", false, false},
		{"He told me to open WeChat", "Open WeChat", false, false},
		{"打开短信", "Could you open WeChat please", false, false},
		{"打开微信，然后找张三", "打开微信", false, false},
	} {
		t.Run(tc.caption, func(t *testing.T) {
			m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"verify intent","operation":{"type":"open_app","app":"WeChat"}}]}`)}}
			rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "open_app": &stubTool{}}}}
			if tc.helperStep {
				if _, ok := rt.MatchVoiceTranscript(tc.caption); ok {
					t.Fatalf("leading connector %q must not bypass delegation via local transcript", tc.caption)
				}
			}
			ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
				Objective: tc.summary, CallerText: tc.caption,
			}}
			a, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
			wantStep := tc.direct || tc.helperStep
			if err != nil || len(a) != 1 || a[0].Local != tc.direct || (a[0].Step != nil) != wantStep || (m.callCount == 0) != tc.direct {
				t.Fatalf("routing: %v calls=%d err=%v", a, m.callCount, err)
			}
			if tc.helperStep && !strings.Contains(m.messages[0][1].Parts[0].(llms.TextContent).Text, tc.caption) {
				t.Fatal("leading connector caption was not passed to helper")
			}
		})
	}
}

func TestRealtimeLeadingConnectorCaption(t *testing.T) {
	for _, tc := range []struct {
		caption string
		partial bool
		want    string
	}{
		{"然后再返回上一个页面", true, "device-cli back"},
		{"然后再返回上一个页面。", false, "device-cli back"},
		{"然后不要返回", true, ""},
	} {
		t.Run(tc.caption, func(t *testing.T) {
			m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"full goal","operation":{"type":"back"}}]}`)}}
			rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "quick_action": &stubTool{}}}}
			ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
				Objective: "在当前手机界面返回上一个页面", CallerText: tc.caption, CallerPartial: tc.partial,
			}}
			a, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
			got := ""
			if len(a) == 1 && a[0].Step != nil {
				got = a[0].Step.Command
			}
			// A leading connector never runs zero-LLM, but must not block the helper step.
			if err != nil || len(a) != 1 || a[0].Local || m.callCount != 1 || got != tc.want {
				t.Fatalf("routing: %+v step=%q calls=%d err=%v", a, got, m.callCount, err)
			}
		})
	}
}

func TestDecodeDelegationActionsRequiresExplicitNoop(t *testing.T) {
	for _, tc := range []struct {
		content, stop, failure string
	}{
		{`{"actions":[]}`, "stop", ""},
		{`{"actions":[]}`, "length", "truncated"},
		{``, "stop", "empty_response"},
		{`{"actions":`, "stop", "malformed_json"},
		{`{}`, "stop", "invalid_schema"},
		{`{"actions":null}`, "stop", "invalid_schema"},
		{`{"actions":{}}`, "stop", "invalid_schema"},
	} {
		actions, err := decodeDelegationActions(&llms.ContentResponse{Choices: []*llms.ContentChoice{
			{Content: tc.content, StopReason: tc.stop},
		}})
		if tc.failure == "" {
			if err != nil || actions == nil || len(actions) != 0 {
				t.Fatalf("explicit no-op: actions=%#v err=%v", actions, err)
			}
		} else if err == nil || DelegationFailureReason(err) != tc.failure || actions != nil {
			t.Errorf("%q (%s): actions=%#v err=%v, want %s", tc.content, tc.stop, actions, err, tc.failure)
		}
	}
}

func TestRealtimeWorkerIOSPlannedInput(t *testing.T) {
	for _, tc := range []struct{ name, command, want string }{
		{"direct", "打开微信", "open"},
		{"search", "打开微信", "open attach type detach"},
		{"pointer", "左滑", "swipe"},
		{"different phone", "打开微信", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			c := newTestIOSKeyboardIsolationController(&events)
			bridge := &PhoneBridge{hidConnected: true, hidConnectionPhone: "original"}
			c.notifyReenumeration = func(context.Context) error {
				bridge.mu.Lock()
				defer bridge.mu.Unlock()
				bridge.applyHIDConnectionStateLocked(false, true)
				return nil
			}
			open := &stubTool{name: "open_app", callFn: func(ctx context.Context, _ string) (string, error) {
				events = append(events, "open")
				if tc.name == "search" {
					return "ok", c.withKeyboard(ctx, false, keyboardAction(&events, "type"))
				}
				return "ok", nil
			}}
			touch := &stubTool{name: "touch_gesture", callFn: func(ctx context.Context, _ string) (string, error) {
				return "ok", newIOSKeyboardIsolationProfileGate(c).WithPointer(ctx, keyboardAction(&events, "swipe"))
			}}
			shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
			m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("Checked.")}}
			rt := NewRuntimeWithDeps(withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}}),
				&testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{
					iosKeyboardIsolation: c, phoneBridge: bridge, tools: map[string]langtools.Tool{
						"shell": &ShellTool{}, "open_app": open, "touch_gesture": touch, "screenshot": shot,
					}}, NewSkillIndex())
			t.Cleanup(func() { _ = rt.Close() })
			ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: tc.command}}
			actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
			if err != nil || len(actions) != 1 || actions[0].Step == nil {
				t.Fatalf("routing: %v %v", actions, err)
			}
			if tc.name == "different phone" {
				bridge.mu.Lock()
				bridge.hidConnectionPhone = "other"
				bridge.mu.Unlock()
			}
			task := agenttask.Request{Kind: agenttask.KindGUI, Prompt: actions[0].Task, FirstStep: actions[0].Step}
			_, err = rt.RunWorker(t.Context(), "task-ios", RunRequest{Input: task.Prompt, Worker: &task})
			// Tool definitions remain available after a planned input; providers
			// reject a tool history without them. A swipe needs no model turn.
			wantCalls := 1
			if tc.name == "pointer" {
				wantCalls = 0
			}
			if err != nil || strings.Join(events, " ") != tc.want || m.callCount != wantCalls || wantCalls > 0 && len(m.tools[0]) == 0 {
				t.Fatalf("events=%v, want %q, model turns=%d, err=%v", events, tc.want, m.callCount, err)
			}
		})
	}
}

func TestRealtimeWorkerExecutesFirstStepOnceBeforeVerification(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	touch := &stubTool{name: "touch_gesture", output: "input-dispatched"}
	shot := &stubTool{name: "screenshot", callFn: func(context.Context, string) (string, error) {
		if len(touch.inputs) == 0 {
			t.Error("unnecessary startup capture before a planned tap")
		}
		return "", errors.New("screen unavailable")
	}}
	m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("Unable to confirm page.")}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{
		"shell": &ShellTool{}, "touch_gesture": touch, "screenshot": shot,
	}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	task := agenttask.Request{Kind: agenttask.KindGUI, Prompt: "Tap Search once", FirstStep: &agenttask.DeviceStep{
		Command: "device-cli tap 800 350", Check: func(context.Context) bool { return true },
	}}
	_, err := rt.RunWorker(t.Context(), "task-tap", RunRequest{Input: task.Prompt, Worker: &task})
	if err != nil || len(touch.inputs) != 1 || !strings.Contains(touch.inputs[0], "tap") || len(m.messages) != 1 || len(m.tools[0]) == 0 || !runtimeModelCallToolResponseContains(m.messages[0], "input-dispatched") {
		t.Fatalf("inputs=%v model turns=%d err=%v", touch.inputs, len(m.messages), err)
	}
	// The verification turn may observe, but replayed inputs and shell
	// session/background actions are refused, while the Worker can still report.
	m.responses = append(m.responses,
		toolCallResponse("replay", "shell", `{"command":"device-cli tap 800 350"}`),
		toolCallResponse("stop-session", "shell", `{"command":"device-cli look","action":"stop","session_id":"s1"}`),
		toolCallResponse("bg-look", "shell", `{"command":"device-cli look","background":true}`),
		toolCallResponse("observe", "shell", `{"command":"device-cli look"}`),
		contentResponse("The tap was sent; the page could not be confirmed."))
	_, err = rt.RunWorker(t.Context(), "task-replay", RunRequest{Input: task.Prompt, Worker: &task})
	if err != nil || len(touch.inputs) != 2 || m.callCount != 6 {
		t.Fatalf("unexpected replay: inputs=%v model turns=%d err=%v", touch.inputs, m.callCount, err)
	}
	refused := 0
	for _, msg := range m.messages[5] {
		for _, part := range msg.Parts {
			if r, ok := part.(llms.ToolCallResponse); ok && strings.Contains(r.Content, "already sent") {
				refused++
			}
		}
	}
	if refused != 3 {
		t.Fatalf("want replay and shell session/background actions refused, got %d refusals", refused)
	}
	// A verification turn may still end with a takeover handoff via finish.
	m.responses = append(m.responses,
		toolCallResponse("handoff", toolFinish, `{"result":"Confirmation popup appeared.","outcome":"takeover","type":"user_action","reason":"payment","instruction":"Confirm on phone?"}`))
	tasks := rt.TaskManager()
	submitted, err := tasks.Submit(task)
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	completed, err := tasks.Wait(waitCtx, submitted.ID)
	if err != nil || completed.Status != agenttask.StatusCompleted || completed.Takeover == nil || completed.Takeover.Instruction != "Confirm on phone?" {
		t.Fatalf("verify-only takeover finish failed: task=%+v err=%v", completed, err)
	}
}

// A planned launch followed by in-app work keeps the turn's memory recall,
// delivered before the first model turn rather than before the launch.
func TestRealtimeWorkerLaunchKeepsMemoryRecall(t *testing.T) {
	server := newDecisionServer(t, `{"answers":{"screen":{"type":"noul","noul":0.95},"recall_memory_0":{"type":"noul","noul":0.9}}}`)
	store := NewLongTermMemoryStore(filepath.Join(t.TempDir(), "long_term"))
	if _, err := store.AddMemory(context.Background(), MemoryItem{
		ID: "mem_1700000000000000000_test", Type: "fact", Priority: 90, Confidence: 1,
		Title: "Zhang San", Content: "Zhang San is saved as 老张", EvidenceExcerpts: []string{"Zhang San"},
	}); err != nil {
		t.Fatal(err)
	}
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	cfg.Decision = DecisionModelConfig{Enabled: true, APIKey: "ts-key", BaseURL: server.URL}
	open := &stubTool{name: "open_app", output: "opened"}
	shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
	m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("Found 老张.")}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(t.TempDir(), WithLongTermMemoryStore(store)), &ToolSet{tools: map[string]langtools.Tool{
		"shell": &ShellTool{}, "open_app": open, "screenshot": shot,
	}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	event := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: "打开微信然后搜索张三"}}
	actions, err := rt.DecideRealtimeDelegation(t.Context(), event, nil)
	if err != nil || len(actions) != 1 || actions[0].Step == nil || !actions[0].Step.Continue {
		t.Fatalf("routing: %#v %v", actions, err)
	}
	task := agenttask.Request{Kind: agenttask.KindGUI, Prompt: actions[0].Task, FirstStep: actions[0].Step}
	if _, err := rt.RunWorker(t.Context(), "task-launch", RunRequest{Input: task.Prompt, Worker: &task}); err != nil {
		t.Fatal(err)
	}
	if len(open.inputs) != 1 || m.callCount != 1 {
		t.Fatalf("launches=%d model turns=%d", len(open.inputs), m.callCount)
	}
	for _, msg := range m.messages[0] {
		for _, part := range msg.Parts {
			if text, ok := part.(llms.TextContent); ok && strings.Contains(text.Text, "老张") {
				return
			}
		}
	}
	t.Fatal("the first model turn after the launch did not receive the recalled memory")
}

type textOnlyRouter struct {
	scriptedModel
	rejected bool
}

func (m *textOnlyRouter) GenerateContent(ctx context.Context, messages []llms.MessageContent, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	if len(messages[1].Parts) > 1 {
		m.rejected = true
		return nil, errors.New("image input unsupported")
	}
	return m.scriptedModel.GenerateContent(ctx, messages, opts...)
}

func TestRealtimeHelperFallback(t *testing.T) {
	for _, tc := range []struct {
		speech, operation, command string
		rejected                   bool
	}{
		{"Could you scroll down just a bit", `{"type":"swipe","direction":"up","distance":"short"}`, "device-cli swipe 500 600 500 400", false},
		{"Could you scroll down just a bit", `{"type":"swipe","direction":"up","distance":"normal"}`, "", false},
		{"Could you scroll down please", `{"type":"swipe","direction":"down"}`, "", false},
		{"Could you scroll down a little please", `{"type":"swipe","direction":"up"}`, "", false},
		{"Could you scroll down a little please", `{"type":"swipe","direction":"up","distance":"short"}`, "device-cli swipe 500 600 500 400", false},
		{"Could you swipe left please", `{"type":"swipe","direction":"right"}`, "", false},
		{"tap the home tab in this app", `{"type":"home"}`, "", true},
		{"go to the home tab in this app", `{"type":"home"}`, "", false},
		{"点击返回按钮", `{"type":"back"}`, "", true},
		{"Tap three buttons", `{"type":"tap","element_id":17}`, "", false},
		{"The user wants to go home in five minutes", `{"type":"home"}`, "", false},
		{"用户希望五分钟后返回桌面", `{"type":"home"}`, "", false},
		{"Go home in 5 minutes", `{"type":"home"}`, "", false},
		{"在当前页面向下滑动两屏", `{"type":"swipe","direction":"up"}`, "", false},
		{"Take me to the home screen", `{"type":"home"}`, "device-cli home", false},
		{"长按文件", `{"type":"tap","point":{"x":10,"y":20}}`, "", true},
		{"点确认付款", `{"type":"tap","point":{"x":10,"y":20}}`, "", false},
		{"In the delete confirmation dialog, tap OK", `{"type":"tap","element_id":17}`, "", false},
		{"In the confirmation dialog, tap OK", `{"type":"tap","element_id":17}`, "", false},
		{"在确认支付弹窗中，点击确定", `{"type":"tap","element_id":17}`, "", false},
		{"点同意", `{"type":"tap","element_id":17}`, "", false},
		{"Double tap Search", `{"type":"tap","element_id":17}`, "", false},
		{"Summarize the press release", `{"type":"tap","element_id":17}`, "", false},
		{"今天的点击量是多少", `{"type":"tap","element_id":17}`, "", false},
		{"点一份外卖", `{"type":"tap","element_id":17}`, "", false},
		{"点第二条然后打开详情", `{"type":"tap","element_id":17}`, "", false},
		{"点搜索并返回", `{"type":"tap","element_id":17}`, "", false},
		{"點搜尋和收藏", `{"type":"tap","element_id":17}`, "", false},
		{"Who can go back", `{"type":"back"}`, "", false},
		{"点3个文件", `{"type":"tap","element_id":17}`, "", false},
		{"scroll down 2 screens", `{"type":"swipe","direction":"up"}`, "", false},
		{"Could you tap 搜索", `{"type":"tap","element_id":17}`, "", true},
		{"Press and hold the first photo", `{"type":"long_press","element_id":17}`, "", true},
		{"不要返回", `{"type":"back"}`, "", false},
		{"他刚说‘go back’", `{"type":"back"}`, "", false},
		{"打开微信支付", `{"type":"open_app","app":"WeChat"}`, "", false},
		{"open the Calendar application", `{"type":"open_app","app":"Photos"}`, "", false},
		{"open the Calendar application", `{"type":"open_app","app":"Calendar"}`, "device-cli open Calendar", false},
		{"Could you open 京东 please", `{"type":"open_app","app":"JD"}`, "device-cli open JD", false},
		{"Could you open Google Maps please", `{"type":"open_app","app":"谷歌地图"}`, "device-cli open 'Google Maps'", false},
		{"scroll down two pages", `{"type":"swipe","direction":"up"}`, "", false},
		{"How do I tap search", `{"type":"tap","element_id":17}`, "", false},
		{"what time is it", `{"type":"back"}`, "", false},
		{"现在几点了", `{"type":"back"}`, "", false},
		{"tap search and send", `{"type":"home"}`, "", false},
		{"open a chat", `{"type":"open_app","app":"WeChat; echo injected"}`, "", false},
		{"go to recent apps", `{"type":"quick_action","action":"send"}`, "", false},
	} {
		t.Run(tc.speech, func(t *testing.T) {
			m := &textOnlyRouter{}
			m.responses = []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"full goal","operation":` + tc.operation + `}]}`)}
			shot := &stubTool{name: "screenshot", output: jsonString(screenshotResult{Width: 5, Height: 6, Data: "AQID"})}
			rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{
				"shell": &ShellTool{}, "quick_action": &stubTool{}, "touch_gesture": &stubTool{}, "open_app": &stubTool{}, "screenshot": shot,
			}}}
			ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: tc.speech}}
			actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
			if err != nil || len(actions) != 1 || actions[0].Task != "full goal" || m.rejected != tc.rejected {
				t.Fatalf("lost normal routing: %+v, image attempted=%v err=%v", actions, m.rejected, err)
			}
			wantCalls := 1
			if tc.rejected {
				wantCalls++
			}
			if actions[0].HelperCalls != wantCalls {
				t.Errorf("helper calls=%d, want %d", actions[0].HelperCalls, wantCalls)
			}
			got := ""
			if actions[0].Step != nil {
				got = actions[0].Step.Command
			}
			if got != tc.command {
				t.Errorf("got %q, want %q", got, tc.command)
			}
		})
	}
}

func TestRealtimeWorkerDeterministicCompletion(t *testing.T) {
	frame := voiceTestFrame(t, image.Rectangle{})
	yes, no := true, false
	settledMoved := waitStableScreenResult{OK: true, Stable: true, FramesDiffered: &yes}
	settledUnchanged := waitStableScreenResult{OK: true, Stable: true, FramesDiffered: &no}
	unsettled := waitStableScreenResult{OK: true, Stable: false, FramesDiffered: &yes}
	for _, tc := range []struct {
		name          string
		objective     string
		visualStep    bool
		openOutput    string
		wait          waitStableScreenResult
		wantModel     int
		wantPostShots int
	}{
		{"bridge open skips cold wait", "打开微信", false, `{"ok":true,"method":"open_app","target":"WeChat"}`, unsettled, 0, 0},
		{"search open confirmed skips verify", "打开微信", false, `{"ok":true,"target":"WeChat","steps":["opened system search","app open confirmed"]}`, settledUnchanged, 0, 0},
		{"search open with popup verifies", "打开微信", false, `{"ok":true,"target":"WeChat","steps":["app open confirmed"],"popup":{"kind":"permission","summary":"allow"}}`, settledMoved, 1, 1},
		{"search open unconfirmed fallback", "打开微信", false, `{"ok":true,"target":"WeChat","steps":["spotlight"]}`, settledMoved, 1, 1},
		{"visual tap moved and settled", "点第二条搜索结果", true, "", settledMoved, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
			shot := &stubTool{name: "screenshot", output: frame}
			wait := &fakeInternalWaitTool{result: tc.wait}
			var responses []*llms.ContentResponse
			if tc.visualStep {
				responses = append(responses, contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"Tap the second result once","operation":{"type":"tap","element_id":17}}]}`))
			}
			responses = append(responses, contentResponse("Inspected resulting screen."))
			m := &scriptedModel{responses: responses}
			rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{
				"shell":                  &ShellTool{},
				"screenshot":             shot,
				"wait_for_stable_screen": wait,
				"quick_action":           &stubTool{name: "quick_action", output: "ok"},
				"touch_gesture":          &stubTool{name: "touch_gesture", output: "ok"},
				"open_app":               &stubTool{name: "open_app", output: tc.openOutput},
			}}, NewSkillIndex())
			t.Cleanup(func() { _ = rt.Close() })
			ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: tc.objective, FromTranscript: tc.visualStep}}
			actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
			if err != nil || len(actions) != 1 || actions[0].Step == nil {
				t.Fatalf("routing: %+v %v", actions, err)
			}
			helperCalls := m.callCount
			preShots := len(shot.inputs)
			task := agenttask.Request{Kind: agenttask.KindGUI, Prompt: actions[0].Task, FirstStep: actions[0].Step}
			res, err := rt.RunWorker(t.Context(), "task-det", RunRequest{Input: task.Prompt, Worker: &task})
			if err != nil || strings.TrimSpace(res.Output) == "" {
				t.Fatalf("worker failed: out=%q err=%v", res.Output, err)
			}
			if workerCalls := m.callCount - helperCalls; workerCalls != tc.wantModel {
				t.Fatalf("worker model calls = %d, want %d (output=%q)", workerCalls, tc.wantModel, res.Output)
			}
			wantTotalShots := preShots + tc.wantPostShots
			if tc.visualStep {
				// Visual steps also take one pre-input freshness check frame.
				wantTotalShots++
			}
			if len(shot.inputs) != wantTotalShots {
				t.Fatalf("screenshot calls = %d, want %d (pre=%d post=%d)", len(shot.inputs), wantTotalShots, preShots, tc.wantPostShots)
			}
		})
	}
}

// USB input has no feedback. A direct gesture gets one short local look at the
// screen, never a model turn, and reports when it saw no effect.
func TestRealtimeDirectGestureCheck(t *testing.T) {
	still := func(int) lumaFrame { return stableTestFrame(image.Rectangle{}, 0) }
	moved := func(i int) lumaFrame {
		if i <= 2 {
			return still(i)
		}
		return stableTestFrame(image.Rect(0, 40, 80, 140), 220)
	}
	for _, tc := range []struct {
		name, speech string
		frame        func(int) lumaFrame
		confirmed    bool
	}{
		{"back changed the screen", "返回", moved, true},
		{"swipe changed the screen", "往下滑", moved, true},
		{"back had no effect", "返回", still, false},
		{"no picture", "返回", func(int) lumaFrame { return lumaFrame{} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := withTestConfigDir(t, Config{Locale: "zh-CN", Model: ModelConfig{Provider: "fake"}})
			shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
			m := &scriptedModel{}
			rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{
				"shell": &ShellTool{}, "screenshot": shot,
				"wait_for_stable_screen": NewWaitStableScreenTool(&changeFrames{frame: tc.frame}, ScreenStableDefaults{}),
				"quick_action":           &stubTool{name: "quick_action", output: "ok"},
				"touch_gesture":          &stubTool{name: "touch_gesture", output: "ok"},
			}}, NewSkillIndex())
			t.Cleanup(func() { _ = rt.Close() })
			action, ok := rt.MatchVoiceTranscript(tc.speech)
			if !ok {
				t.Fatal("not a direct step")
			}
			task := agenttask.Request{Kind: agenttask.KindGUI, Prompt: action.Task, FirstStep: action.Step}
			start := time.Now()
			res, err := rt.RunWorker(t.Context(), "task-gesture", RunRequest{Input: task.Prompt, Worker: &task})
			if err != nil || m.callCount != 0 || len(shot.inputs) != 0 {
				t.Fatalf("direct gesture used the model or a screenshot: calls=%d shots=%d err=%v", m.callCount, len(shot.inputs), err)
			}
			if strings.Contains(res.Output, "未确认") == tc.confirmed {
				t.Fatalf("confirmed=%t, got %q", tc.confirmed, res.Output)
			}
			if held := time.Since(start); held > 4*time.Second {
				t.Fatalf("held the phone for %v", held)
			}
		})
	}
}

// Providers paraphrase short commands. If the summary agrees with the words
// the caller finished saying, those words decide.
func TestRealtimeCallerWordsDecide(t *testing.T) {
	for _, tc := range []struct {
		caller, summary, command string
		partial                  bool
	}{
		{"返回上一页。", "返回上一级页面。", "device-cli back", false},
		{"再返回上一页。", "返回上一级页面。", "device-cli back", false},
		{"返回上一页。", "返回上一级页面。", "", true},
		{"返回上一页。", "返回手机桌面。", "", false},
	} {
		m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[]}`)}}
		rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "quick_action": &stubTool{}}}}
		ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
			Objective: tc.summary, CallerText: tc.caller, CallerPartial: tc.partial,
		}}
		actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
		if err != nil || (len(actions) == 1) != (tc.command != "") || len(actions) == 1 && (!actions[0].Local || actions[0].Step.Command != tc.command) {
			t.Errorf("%q as %q (partial=%t): %+v err=%v", tc.caller, tc.summary, tc.partial, actions, err)
		}
	}
}

// "Tap into Contacts" names a control on the page, not the system app.
func TestRealtimeTapIsNotAppLaunch(t *testing.T) {
	for _, partial := range []bool{true, false} {
		shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
		m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"open the tab","operation":{"type":"tap","element_id":17}}]}`)}}
		rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{
			"shell": &ShellTool{}, "open_app": &stubTool{}, "touch_gesture": &stubTool{}, "screenshot": shot,
		}}}
		ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
			Objective: "在微信中点击进入通讯录。", CallerText: "点一下通讯录", CallerPartial: partial,
		}}
		a, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
		if err != nil || len(a) != 1 || a[0].Step == nil || a[0].Step.Command != "device-cli tap 800 350" {
			t.Fatalf("partial=%t: %+v err=%v", partial, a, err)
		}
	}
}

func TestPhoneCommandNeverAnswersUserAction(t *testing.T) {
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "quick_action": &stubTool{}}}}
	for _, text := range []string{"返回上一页。", "回到桌面。"} {
		action, ok := rt.MatchVoiceTranscript(text)
		if !ok {
			t.Fatalf("%q is not a shortcut", text)
		}
		wait := DelegationCandidate{ID: "w", Status: DelegationWaiting, Kind: agenttask.KindGUI, Question: "请检查连接，并手动返回手机桌面。"}
		if !action.MayAnswerHandoff([]DelegationCandidate{wait}) {
			t.Errorf("%q skipped a question it may answer", text)
		}
		wait.TakeoverType = agenttask.TakeoverUserAction
		if action.MayAnswerHandoff([]DelegationCandidate{wait}) {
			t.Errorf("%q was held for a device request", text)
		}
	}
}

// A helper that never answers must not lose a goal that needs no routing,
// while still blocking fallback when a caller caption is partial or conflicting.
func TestRealtimeHelperTimeout(t *testing.T) {
	waiting := DelegationCandidate{ID: "w", Status: DelegationWaiting, Kind: agenttask.KindGUI, Question: "Which one?"}
	device := waiting
	device.TakeoverType = agenttask.TakeoverUserAction
	for _, tc := range []struct {
		name, objective, caption string
		partial                  bool
		candidates               []DelegationCandidate
		runs                     bool
	}{
		{name: "independent tap", objective: "点击搜索", runs: true},
		{name: "device request pending", objective: "点击搜索", candidates: []DelegationCandidate{device}, runs: true},
		{name: "question pending", objective: "点击搜索", candidates: []DelegationCandidate{waiting}},
		{name: "busy phone", objective: "点击搜索", candidates: []DelegationCandidate{{ID: "g", Kind: agenttask.KindGUI}}},
		{name: "composite goal", objective: "查一下天气然后发给张三"},
		{name: "reference", objective: "打开查询结果"},
		{name: "vetoed by the caller", objective: "点击搜索", caption: "不要点搜索"},
		{name: "partial caption blocks timeout fallback", objective: "点击搜索", caption: "点", partial: true},
		{name: "target mismatch blocks timeout fallback", objective: "点第二张照片", caption: "点第一张照片"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := &Runtime{models: &blockedModel{}, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "touch_gesture": &stubTool{}}}}
				ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
					Objective: tc.objective, CallerText: tc.caption, CallerPartial: tc.partial,
				}}
				actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, tc.candidates)
				if !tc.runs {
					if DelegationFailureReason(err) != "timeout" || len(actions) != 0 {
						t.Fatalf("expected a timeout, got %+v err=%v", actions, err)
					}
					return
				}
				if err != nil || len(actions) != 1 || actions[0].Kind != "gui" || actions[0].Step != nil || !strings.HasPrefix(actions[0].Task, tc.objective) {
					t.Fatalf("lost the goal: %+v err=%v", actions, err)
				}
			})
		})
	}
}

type blockedModel struct{ scriptedModel }

func (*blockedModel) GenerateContent(ctx context.Context, _ []llms.MessageContent, _ ...llms.CallOption) (*llms.ContentResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Keep the adaptive fallback tests independent of additions to the model catalog.
const uncatalogedHelperModel = "test-uncataloged-helper"

func TestFastHelperModelMinimizesReasoning(t *testing.T) {
	codexLogin := codexAccount{path: "/tmp/agent.toml.codex.json", record: "personal"}
	for _, tc := range []struct {
		name       string
		cfg        ModelConfig
		wantHelper bool
		wantModel  string
		wantEffort string
	}{
		{
			name:       "main claude with high thinking drops thinking for routing",
			cfg:        ModelConfig{Provider: "anthropic", Model: "claude-sonnet-4-6", ReasoningEffort: "high", ReasoningBudgetTokens: 4096},
			wantHelper: true, wantModel: "claude-sonnet-4-6", wantEffort: "",
		},
		{
			name:       "qwen3.8 default medium drops to none",
			cfg:        ModelConfig{Provider: "openrouter", Model: "qwen/qwen3.8-27b", ReasoningEffort: "medium"},
			wantHelper: true, wantModel: "qwen/qwen3.8-27b", wantEffort: "none",
		},
		{
			name:       "codex subscription inherits oauth handle when dropping effort",
			cfg:        ModelConfig{Provider: CodexProvider, Model: "gpt-5.5", ReasoningEffort: "medium", codex: codexLogin},
			wantHelper: true, wantModel: "gpt-5.5", wantEffort: "none",
		},
		{
			name:       "separate gemini flash helper pins minimal effort",
			cfg:        ModelConfig{Provider: "gemini", Model: "gemini-2.5-pro", HelperModel: "gemini-3.6-flash", ReasoningEffort: "high"},
			wantHelper: true, wantModel: "gemini-3.6-flash", wantEffort: "minimal",
		},
		{
			name:       "unknown openai-compatible model starts adaptive ladder at none",
			cfg:        ModelConfig{Provider: "openai", Model: uncatalogedHelperModel},
			wantHelper: true, wantModel: uncatalogedHelperModel, wantEffort: "none",
		},
		{
			name:       "unknown gemini model starts adaptive ladder at minimal",
			cfg:        ModelConfig{Provider: "gemini", Model: uncatalogedHelperModel},
			wantHelper: true, wantModel: uncatalogedHelperModel, wantEffort: "minimal",
		},
		{
			name:       "already non-thinking model without helper reuses main",
			cfg:        ModelConfig{Provider: "deepseek", Model: "deepseek-flash", ReasoningEffort: "none"},
			wantHelper: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewModelManager(tc.cfg, ProxyConfig{})
			fast := configuredFastHelper(mgr)
			if !tc.wantHelper {
				if fast != nil {
					t.Fatalf("expected main reuse, got %+v", fast.config)
				}
				return
			}
			if fast == nil || fast.config.Model != tc.wantModel || fast.config.ReasoningEffort != tc.wantEffort || fast.config.ReasoningBudgetTokens != 0 {
				t.Fatalf("fast helper config = %+v, want model=%q effort=%q budget=0", fast, tc.wantModel, tc.wantEffort)
			}
			if fast.config.codex != tc.cfg.codex {
				t.Fatalf("fast helper codex = %v, want %v", fast.config.codex, tc.cfg.codex)
			}
			// Offline workflowModel keeps its own default reasoning policy.
			if regular := configuredHelper(mgr); tc.cfg.HelperModel == "" && regular != nil {
				t.Fatalf("workflow helper unexpectedly diverged when helper_model is unset: %+v", regular.config)
			}
		})
	}
}

func TestRealtimeVoiceWaitingCandidateRouting(t *testing.T) {
	waiting := []DelegationCandidate{{
		ID: "wait-1", Goal: "Clean up messages", Status: DelegationWaiting, Kind: agenttask.KindGUI, Question: "Go back or delete?",
	}, {
		ID: "wait-2", Goal: "Choose a messenger", Status: DelegationWaiting, Kind: agenttask.KindGUI, Question: "Open WeChat or cancel?",
	}, {
		ID: "wait-3", Goal: "Browse list", Status: DelegationWaiting, Kind: agenttask.KindGUI, Question: "还要继续吗？\n下一页\n停止",
		TakeoverType: agenttask.TakeoverChoice, Options: []string{"下一页", "停止"},
	}, {
		ID: "wait-4", Goal: "Pick a letter", Status: DelegationWaiting, Kind: agenttask.KindGUI, Question: "Choose option",
		TakeoverType: agenttask.TakeoverChoice, Options: []string{"A", "B"},
	}}
	for _, tc := range []struct {
		name      string
		objective string
		reply     string
		wantCalls int
		wantStep  bool
		wantCmd   string
	}{
		{
			name:      "local command answering waiting takeover defers to helper and strips continuation step",
			objective: "返回",
			reply:     `{"actions":[{"action":"create","kind":"gui","continues":"wait-1","task":"User chose to go back","operation":{"type":"back"}}]}`,
			wantCalls: 1,
			wantStep:  false,
		},
		{
			name:      "choice option label defers swipe shortcut to helper",
			objective: "下一页",
			reply:     `{"actions":[{"action":"create","kind":"gui","continues":"wait-3","task":"Continue to next page"}]}`,
			wantCalls: 1,
			wantStep:  false,
		},
		{
			name:      "provider verification does not bypass a waiting handoff",
			objective: "在微信中返回上一页，确认操作成功并报告结果。",
			reply:     `{"actions":[{"action":"create","kind":"gui","continues":"wait-1","task":"User chose to go back","operation":{"type":"back"}}]}`,
			wantCalls: 1,
		},
		{
			name:      "independent launch bypasses unrelated waits",
			objective: "打开支付宝。",
			wantStep:  true,
			wantCmd:   "device-cli open Alipay",
		},
		{
			name:      "single-letter choice option does not block unrelated app launch",
			objective: "Open Safari",
			wantStep:  true,
			wantCmd:   "device-cli open Safari",
		},
		{
			name:      "an app offered by a waiting question must reach the helper across languages",
			objective: "打开微信",
			reply:     `{"actions":[{"action":"create","kind":"gui","continues":"wait-2","task":"Open WeChat","operation":{"type":"open_app","app":"WeChat"}}]}`,
			wantCalls: 1,
		},
		{
			name:      "unrelated helper-routed request keeps helper single-step fast path",
			objective: "退回到前一个画面",
			reply:     `{"actions":[{"action":"create","kind":"gui","task":"Return to previous screen","operation":{"type":"back"}}]}`,
			wantCalls: 1,
			wantStep:  true,
		},
		{
			name:      "takeover continuation never attaches single-step input",
			objective: "继续回到前一个画面",
			reply:     `{"actions":[{"action":"create","kind":"gui","continues":"wait-1","task":"User chose to go back","operation":{"type":"back"}}]}`,
			wantCalls: 1,
			wantStep:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
			var responses []*llms.ContentResponse
			if tc.reply != "" {
				responses = []*llms.ContentResponse{contentResponse(tc.reply)}
			}
			m := &scriptedModel{responses: responses}
			rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{
				"shell":         &ShellTool{},
				"quick_action":  &stubTool{name: "quick_action", output: "ok"},
				"touch_gesture": &stubTool{name: "touch_gesture", output: "ok"},
				"open_app":      &stubTool{name: "open_app", output: `{"method":"open_app","target":"WeChat"}`},
			}}, NewSkillIndex())
			t.Cleanup(func() { _ = rt.Close() })
			ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: tc.objective}}
			actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, waiting)
			if err != nil || len(actions) != 1 {
				t.Fatalf("routing failed: actions=%+v err=%v", actions, err)
			}
			if m.callCount != tc.wantCalls {
				t.Fatalf("helper model calls = %d, want %d", m.callCount, tc.wantCalls)
			}
			if tc.wantCalls == 0 && (!actions[0].Local || actions[0].Step == nil || actions[0].Step.Command != tc.wantCmd) {
				t.Fatalf("unrelated handoff changed the requested launch: %+v", actions)
			}
			if (actions[0].Step != nil) != tc.wantStep {
				t.Fatalf("step = %+v, wantStep=%t", actions[0].Step, tc.wantStep)
			}
		})
	}
}

func TestRealtimeBackgroundLookupKeepsExplicitDependencies(t *testing.T) {
	for _, tc := range []struct{ caption, objective, goal string }{
		{"等天气查完后再切到支付宝首页", "切换到支付宝首页", "等后台天气任务完成后再切到支付宝首页。"},
		{"", "After the weather lookup, switch to the Alipay home tab", "Wait for the existing forecast before opening the Alipay home tab."},
		{"", "打开查询结果", "在手机上展示之前查到的广州天气。"},
		{"", "Open it", "Show the Guangzhou forecast on the phone."},
	} {
		t.Run(tc.objective, func(t *testing.T) {
			m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"` + tc.goal + `"}]}`)}}
			rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, "open_app": &stubTool{}}}}
			ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
				Objective: tc.objective, CallerText: tc.caption,
			}}
			actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, []DelegationCandidate{{ID: "weather", Kind: agenttask.KindBackground, Goal: "查询天气"}})
			if err != nil || len(actions) != 1 || actions[0].Task != tc.goal || actions[0].Step != nil {
				t.Fatalf("lost explicit dependency: %+v err=%v", actions, err)
			}
		})
	}
}

func TestAdaptiveFastHelperStepsDownAndCachesEffort(t *testing.T) {
	var seen []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, body.ReasoningEffort)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if body.ReasoningEffort == "none" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Unsupported value: 'reasoning_effort' does not support 'none'"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"actions\":[{\"action\":\"create\",\"kind\":\"gui\",\"task\":\"check screen\"}]}"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	mgr := NewModelManager(ModelConfig{
		Provider: "openai", BaseURL: server.URL + "/v1", APIKey: "test-key",
		Model: uncatalogedHelperModel, APIMode: "chat_completions",
	}, ProxyConfig{})
	rt := &Runtime{models: mgr, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}}}}
	ev := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: "check what is on screen"}}
	for i, wantCalls := range []int{2, 1} {
		actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, nil)
		if err != nil || len(actions) != 1 || actions[0].HelperCalls != wantCalls {
			t.Fatalf("call %d: actions=%+v err=%v, want HelperCalls=%d", i+1, actions, err, wantCalls)
		}
	}
	mu.Lock()
	got := append([]string(nil), seen...)
	mu.Unlock()
	if strings.Join(got, ",") != "none,minimal,minimal" {
		t.Fatalf("efforts tried = %v, want [none minimal minimal]", got)
	}
	for _, body := range []string{
		`{"error":{"message":"image input unsupported"}}`,
		`{"error":{"message":"Invalid value for 'response_format': 'json_object' is not supported"}}`,
		`{"error":{"message":"Unsupported value 'none' for tool_choice"}}`,
	} {
		if isUnsupportedReasoningEffortError(newProviderHTTPError(http.StatusBadRequest, []byte(body))) {
			t.Fatalf("non-effort rejection misclassified as reasoning_effort rejection: %s", body)
		}
	}
	// HTTP 503 retries inside withProviderRetry must also be reflected in HelperCalls.
	var httpAttempts atomic.Int64
	retryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if httpAttempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"unavailable"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-2","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"actions\":[{\"action\":\"create\",\"kind\":\"gui\",\"task\":\"check screen\"}]}"},"finish_reason":"stop"}]}`))
	}))
	defer retryServer.Close()
	retryMgr := NewModelManager(ModelConfig{
		Provider: "openai", BaseURL: retryServer.URL + "/v1", APIKey: "test-key",
		Model: uncatalogedHelperModel, APIMode: "chat_completions",
	}, ProxyConfig{})
	retryRT := &Runtime{models: retryMgr, tools: &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}}}}
	retryActions, err := retryRT.DecideRealtimeDelegation(t.Context(), ev, nil)
	if err != nil || len(retryActions) != 1 || retryActions[0].HelperCalls != int(httpAttempts.Load()) || retryActions[0].HelperCalls != 2 {
		t.Fatalf("HTTP retry count: actions=%+v httpAttempts=%d err=%v", retryActions, httpAttempts.Load(), err)
	}
}

func TestVoiceCommandKeyDeduplicatesParaphrasedSummaries(t *testing.T) {
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{
		"shell": &ShellTool{deviceCLI: true}, "quick_action": &stubTool{}, "touch_gesture": &stubTool{}, "open_app": &stubTool{},
	}}}
	for _, tc := range []struct{ objective, want string }{
		{"在当前页面向下滑动", "device-cli swipe 500 750 500 250"},
		{"向下滚动列表", "device-cli swipe 500 750 500 250"},
		{"切换回微信应用", "device-cli open WeChat"},
		{"帮用户回到微信", "device-cli open WeChat"},
		{"回到手机桌面", "device-cli home"},
		{"在当前页面返回上一页", "device-cli back"},
		{"向左切换一屏", "device-cli swipe 750 500 250 500"},
		{"先往下滑再点第一个", ""},
		{"返回携程旅行首页", ""},
		{"打开微信然后向下滑动", ""},
	} {
		if got := rt.VoiceCommandKey(tc.objective); got != tc.want {
			t.Errorf("VoiceCommandKey(%q) = %q, want %q", tc.objective, got, tc.want)
		}
	}
}

func TestRealtimeDelegationCodexJSONMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req responsesRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Text == nil || req.Text.Format["type"] != "json_object" || req.Instructions == "" {
			t.Error("missing JSON mode or delegation instructions")
		}
		// Codex checks input messages, not top-level instructions.
		mentionsJSON := false
		var userData string
		for _, item := range req.Input {
			text, _ := item.Content.(string)
			mentionsJSON = mentionsJSON || strings.Contains(strings.ToLower(text), "json")
			if item.Role == "user" {
				userData = text
			}
		}
		if !json.Valid([]byte(userData)) || !strings.Contains(userData, "Open Clock") {
			t.Errorf("missing or invalid delegation data: %q", userData)
		}
		if !mentionsJSON {
			http.Error(w, "input messages must mention JSON", http.StatusBadRequest)
			return
		}
		const decision = `{"actions":[{"action":"create","kind":"gui","task":"Open Clock"}]}`
		fmt.Fprintf(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}]}}`+"\n\n", decision)
	}))
	defer server.Close()

	model := newResponsesModel(server.URL, "test-model", "", server.Client(), responsesModelOptions{dialect: responsesDialectCodex})
	rt := &Runtime{models: &testModelResolver{model: model}}
	event := realtimevoice.Event{
		Kind:       realtimevoice.EventDelegationCreated,
		Delegation: &realtimevoice.Delegation{Objective: "Open Clock"},
	}
	actions, err := rt.DecideRealtimeDelegation(t.Context(), event, nil)
	if err != nil || len(actions) != 1 || actions[0].Action != "create" {
		t.Fatalf("delegation actions = %#v, err = %v", actions, err)
	}
}

func TestDirectDeviceBackPreDispatchFailureAllowsRetry(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	var quickCalls int
	quick := &stubTool{name: "quick_action", callFn: func(ctx context.Context, _ string) (string, error) {
		quickCalls++
		if quickCalls == 1 {
			te := NewToolErrorWithDetails(CodeSubtoolFailed, "hid disconnected before send", map[string]any{
				actionDispatchedDetail: false,
			})
			SetToolError(ctx, te)
			return toolErrorString(te), nil
		}
		return `{"ok":true}`, nil
	}}
	shot := &stubTool{name: "screenshot", output: voiceTestFrame(t, image.Rectangle{})}
	m := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("retry-back", "shell", `{"command":"device-cli back"}`),
		contentResponse("Retried back and succeeded."),
	}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{
		"shell": &ShellTool{deviceCLI: true}, "quick_action": quick, "screenshot": shot,
	}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	task := agenttask.Request{Kind: agenttask.KindGUI, Prompt: "Go back", FirstStep: &agenttask.DeviceStep{
		Command: "device-cli back", Check: func(context.Context) bool { return true },
	}}
	res, err := rt.RunWorker(t.Context(), "task-back-retry", RunRequest{Input: task.Prompt, Worker: &task})
	if err != nil {
		t.Fatalf("RunWorker failed: %v", err)
	}
	_ = rt.Close()
	if quickCalls != 2 {
		t.Fatalf("expected retry after pre-dispatch failure (quickCalls=2), got %d; output=%q", quickCalls, res.Output)
	}
	for _, callMsgs := range m.messages {
		for _, msg := range callMsgs {
			for _, part := range msg.Parts {
				if r, ok := part.(llms.ToolCallResponse); ok && strings.Contains(r.Content, "already sent") {
					t.Fatalf("pre-dispatch failure must not lock loop to verifyOnly: %q", r.Content)
				}
			}
		}
	}
}

func TestFastRoutingEffortCandidatesOpenRouterClaudeUsesExplicitLowEffort(t *testing.T) {
	openRouter := fastRoutingEffortCandidates(ModelConfig{Provider: "openrouter", Model: "anthropic/claude-opus-5"}, model.ModelSpec{})
	if len(openRouter) != 1 || openRouter[0] != "low" {
		t.Fatalf("openrouter claude-opus-5 candidates = %v, want [low]", openRouter)
	}
	native := fastRoutingEffortCandidates(ModelConfig{Provider: "anthropic", Model: "claude-opus-5"}, model.ModelSpec{})
	if len(native) != 1 || native[0] != "" {
		t.Fatalf("native anthropic claude-opus-5 candidates = %v, want [\"\"]", native)
	}
}

func TestRealtimeSeparateGoalPreservesCallerCorrectedTarget(t *testing.T) {
	m := &scriptedModel{responses: []*llms.ContentResponse{
		contentResponse(`{"actions":[{"action":"create","kind":"gui","task":"切到微信首页"}]}`),
	}}
	rt := &Runtime{models: m, tools: &ToolSet{tools: map[string]langtools.Tool{
		"shell": &ShellTool{deviceCLI: true}, "open_app": &stubTool{},
	}}}
	ev := realtimevoice.Event{
		Kind: realtimevoice.EventDelegationCreated,
		Delegation: &realtimevoice.Delegation{
			Objective:  "切到支付宝首页",
			CallerText: "切到微信首页",
		},
	}
	actions, err := rt.DecideRealtimeDelegation(t.Context(), ev, []DelegationCandidate{
		{ID: "bg-1", Kind: agenttask.KindBackground, Goal: "查询天气"},
	})
	if err != nil || len(actions) != 1 {
		t.Fatalf("actions=%+v err=%v", actions, err)
	}
	if !strings.HasPrefix(actions[0].Task, "切到微信首页") || strings.Contains(actions[0].Task, "支付宝") || !strings.Contains(actions[0].Task, separateGoalRule) {
		t.Fatalf("expected caller-grounded task with separateGoalRule, got %q", actions[0].Task)
	}
}

func TestVoiceLaunchCompleteAppNameBeforeDeviceSuffixAndSummarySwipeRemainder(t *testing.T) {
	env := &PhoneEnvironment{ThirdPartyApps: []AvailableAppInfo{
		{Name: "Notes on my phone", Available: true},
	}}
	bridge := &PhoneBridge{connected: true, phoneID: "a", hidConnectionPhone: "a", environment: env}
	rtWithApp := &Runtime{tools: &ToolSet{
		phoneBridge: bridge,
		tools: map[string]langtools.Tool{
			"shell": &ShellTool{deviceCLI: true}, "open_app": &stubTool{}, "touch_gesture": &stubTool{}, "quick_action": &stubTool{},
		},
	}}
	if got := rtWithApp.VoiceCommandKey("open Notes on my phone"); got != "device-cli "+voiceOpenCommand("Notes on my phone") {
		t.Fatalf("inventory match before suffix strip: got %q, want %q", got, "device-cli "+voiceOpenCommand("Notes on my phone"))
	}
	if action, ok := rtWithApp.MatchVoiceTranscript("open Notes on my phone"); !ok || action.Step == nil || action.Step.Command != "device-cli "+voiceOpenCommand("Notes on my phone") {
		t.Fatalf("MatchVoiceTranscript inventory match: action=%+v ok=%t", action, ok)
	}
	rtDefault := &Runtime{tools: &ToolSet{
		tools: map[string]langtools.Tool{
			"shell": &ShellTool{deviceCLI: true}, "open_app": &stubTool{}, "touch_gesture": &stubTool{}, "quick_action": &stubTool{},
		},
	}}
	if got := rtDefault.VoiceCommandKey("open Notes on my phone"); got != "device-cli "+voiceOpenCommand("Notes") {
		t.Fatalf("fallback built-in Notes match: got %q, want %q", got, "device-cli "+voiceOpenCommand("Notes"))
	}
	if action, ok := rtDefault.MatchVoiceTranscript("open Notes on my phone"); !ok || action.Step == nil || action.Step.Command != "device-cli "+voiceOpenCommand("Notes") {
		t.Fatalf("MatchVoiceTranscript fallback Notes match: action=%+v ok=%t", action, ok)
	}
	for _, tc := range []struct{ summary, want string }{
		{"在当前页面向下滑到第十条动态", ""},
		{"在当前页面向下滑3秒", ""},
		{"On the current page, scroll down to the tenth post", ""},
		{"在当前页面向下滑一屏", swipeCommand("up", "")},
		{"在当前页面向下滑一点", swipeCommand("up", "short")},
		{"在当前页面向下滑动页面", swipeCommand("up", "")},
	} {
		if got := voiceSummaryCommand(tc.summary); got != tc.want {
			t.Errorf("voiceSummaryCommand(%q) = %q, want %q", tc.summary, got, tc.want)
		}
	}
}
