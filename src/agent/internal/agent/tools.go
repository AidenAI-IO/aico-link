package agent

import (
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/screenprovider"

	langtools "github.com/tmc/langchaingo/tools"
)

// ToolSet is a fixed collection of built-in tools, keyed by name.
type ToolSet struct {
	tools               map[string]langtools.Tool
	screen              *screen.ScreenState
	screenProvider      screenprovider.Provider
	mnkProvider         mnk.Provider // MNK Provider for input control
	phoneBridge         *PhoneBridge
	phoneBridgeRestorer *PhoneBridgeRestorer
	textInputHW         *textInputHardwareDeps
	// decider is shared by the text-input and app-open vision so the decision
	// model config is read live by all of them.
	decider              *decisionAdvisor
	iosKeyboardIsolation *iosKeyboardIsolationController
	// touchpadTurn keeps the iOS touchpad turned with a landscape screen.
	touchpadTurn *touchpadTurnCorrector
	// Environment bridges own the target device and cannot toggle the local
	// board's USB gadget profile, so bridge input bypasses local iOS isolation.
	iosKeyboardIsolationOptional bool
	searchOpenTool               *appSearchOpenTool
	// enterTextBridge is shared by value copies of this ToolSet, so
	// RegisterPhoneBridge on any copy reaches enter_text's clipboard route.
	enterTextBridge    *textInputBridge
	skillInstallClient *http.Client
	// uiGrounding reports the live ui_grounding_enabled setting to every
	// post-action screenshot tool, including ones registered later.
	uiGrounding func() bool
}

type runtimeDeviceTypeConfigurable interface {
	SetDeviceTypeFunc(func() string)
}

// NewBuiltinToolSet returns all built-in tools. Tools are not configurable;
// everything is registered here with its runtime dependencies already wired up.
type BuiltinToolSetOption func(*builtinToolSetOptions)

type builtinToolSetOptions struct {
	waitForWakeupController     *WaitForWakeupController
	screenStable                ScreenStableDefaults
	screenState                 *screen.ScreenState
	screenProvider              screenprovider.Provider
	mnkProvider                 mnk.Provider
	shellTemporaryDirectory     string
	disableIOSKeyboardIsolation bool
}

func WithWaitForWakeupController(controller *WaitForWakeupController) BuiltinToolSetOption {
	return func(options *builtinToolSetOptions) {
		options.waitForWakeupController = controller
	}
}

func WithScreenStableDefaults(defaults ScreenStableDefaults) BuiltinToolSetOption {
	return func(options *builtinToolSetOptions) {
		options.screenStable = defaults
	}
}

func WithShellTemporaryDirectory(dir string) BuiltinToolSetOption {
	return func(options *builtinToolSetOptions) {
		options.shellTemporaryDirectory = dir
	}
}

func withIOSKeyboardIsolationDisabled(options *builtinToolSetOptions) {
	options.disableIOSKeyboardIsolation = true
}

func shouldEnableIOSKeyboardIsolation(cfg Config) bool {
	return !(cfg.EnvironmentBridge.Enabled && strings.TrimSpace(cfg.EnvironmentBridge.Endpoint) != "")
}

// WithScreenState makes the tools publish visual observations to a shared
// ScreenState. When omitted, a private state is created for backwards
// compatibility with callers that only need the tool set itself.
func WithScreenState(state *screen.ScreenState) BuiltinToolSetOption {
	return func(options *builtinToolSetOptions) {
		options.screenState = state
	}
}

func WithScreenProvider(provider screenprovider.Provider) BuiltinToolSetOption {
	return func(options *builtinToolSetOptions) {
		options.screenProvider = provider
	}
}

func WithMNKProvider(provider mnk.Provider) BuiltinToolSetOption {
	return func(options *builtinToolSetOptions) {
		options.mnkProvider = provider
	}
}

func NewBuiltinToolSet(hidCfg HIDConfig, audioCfg AudioConfig, searchCfg SearchConfig, proxyCfg ProxyConfig, options ...BuiltinToolSetOption) *ToolSet {
	return newHardwareToolSet(hidCfg, audioCfg, searchCfg, proxyCfg, options...)
}

func NewBuiltinToolSetFromConfig(cfg Config, proxyCfg ProxyConfig, options ...BuiltinToolSetOption) *ToolSet {
	cfg.EnvironmentBridge.Endpoint = strings.TrimSpace(cfg.EnvironmentBridge.Endpoint)
	defaultOptions := make([]BuiltinToolSetOption, 0, len(options)+2)
	if cfg.EnvironmentBridge.Enabled && cfg.EnvironmentBridge.Endpoint != "" {
		defaultOptions = append(defaultOptions,
			WithScreenProvider(screenprovider.NewHTTP(cfg.EnvironmentBridge.Endpoint, cfg.EnvironmentBridge.BenchmarkTaskID)),
			WithMNKProvider(mnk.NewHTTPProvider(mnk.HTTPProviderConfig{
				BaseURL: cfg.EnvironmentBridge.Endpoint,
				TaskID:  cfg.EnvironmentBridge.BenchmarkTaskID,
			})),
		)
	}
	if !shouldEnableIOSKeyboardIsolation(cfg) {
		defaultOptions = append(defaultOptions, withIOSKeyboardIsolationDisabled)
	}
	options = append(defaultOptions, options...)
	return newHardwareToolSet(cfg.HIDConfigForDevice(), cfg.Audio, cfg.Search, proxyCfg, options...)
}

func screenProviderFromRuntime(runtime *Runtime) screenprovider.Provider {
	if runtime != nil && runtime.toolSnapshot() != nil {
		if provider := runtime.toolSnapshot().ScreenProvider(); provider != nil {
			return provider
		}
	}
	socketPath := ""
	if runtime != nil {
		socketPath = runtime.ConfigSnapshot().HID.FrameSocketOrDefault()
	}
	return NewScreenCaptureClient(socketPath)
}

func newHardwareToolSet(hidCfg HIDConfig, audioCfg AudioConfig, searchCfg SearchConfig, proxyCfg ProxyConfig, options ...BuiltinToolSetOption) *ToolSet {
	toolOptions := builtinToolSetOptions{}
	for _, option := range options {
		if option != nil {
			option(&toolOptions)
		}
	}

	kbDev := mnk.NewHIDDevice(hidCfg.KeyboardDeviceOrDefault())
	androidKbDev := mnk.NewHIDDevice(hidCfg.AndroidKeyboardDeviceOrDefault())
	screen := toolOptions.screenState
	if screen == nil {
		screen = newToolScreenState()
	}
	pointer := newPointerController(hidCfg)
	var iosKeyboardIsolation *iosKeyboardIsolationController
	if !toolOptions.disableIOSKeyboardIsolation {
		iosKeyboardIsolation = newIOSKeyboardIsolationController(hidCfg, kbDev, pointer.dev, androidKbDev)
	}
	pointer.iosKeyboardIsolation = iosKeyboardIsolation
	var adbInput *ADBInputController
	if hidCfg.InputBackendADB() {
		adbInput = NewADBInputController()
	}

	mnkProvider := toolOptions.mnkProvider
	if mnkProvider == nil {
		// Local HID path reuses the same device FDs as isolation.
		mnkFactory := mnk.NewProviderFactory(screen)
		var mnkErr error
		if hidCfg.InputBackendADB() {
			mnkProvider, mnkErr = mnkFactory.CreateADBProvider()
		} else if hidCfg.PointerModeOrDefault() == "touchpad" {
			mnkProvider, mnkErr = mnkFactory.CreateTouchpadHIDProviderWithDevices(
				asMNKDevice(pointer.dev),
				asMNKDevice(kbDev),
				asMNKDevice(androidKbDev),
				hidCfg.KeyboardLayoutOrDefault(),
				newIOSKeyboardIsolationProfileGate(iosKeyboardIsolation),
			)
		} else {
			mnkProvider, mnkErr = mnkFactory.CreateHIDProviderWithDevices(
				asMNKDevice(pointer.dev),
				asMNKDevice(kbDev),
				asMNKDevice(androidKbDev),
				hidCfg.PointerModeOrDefault() == "touchscreen",
				hidCfg.KeyboardLayoutOrDefault(),
				newIOSKeyboardIsolationProfileGate(iosKeyboardIsolation),
			)
		}
		if mnkErr != nil {
			touchscreenRCALogf("WARNING: failed to create MNK provider: %v; keyboard/pointer tools will report module unavailable", mnkErr)
			mnkProvider = nil
		}
	}

	touchscreenRCALogf(
		"newHardwareToolSet pointer_mode=%q pointer_device=%q keyboard_device=%q keyboard_layout=%q android_keyboard_device=%q frame_socket=%q",
		hidCfg.PointerModeOrDefault(),
		hidCfg.MouseDeviceOrDefault(),
		hidCfg.KeyboardDeviceOrDefault(),
		hidCfg.KeyboardLayoutOrDefault(),
		hidCfg.AndroidKeyboardDeviceOrDefault(),
		hidCfg.FrameSocketOrDefault(),
	)
	provider := toolOptions.screenProvider
	if provider == nil {
		provider = NewScreenCaptureClient(hidCfg.FrameSocketOrDefault())
	}
	screenshot := NewScreenshotTool(provider, screen)
	screenStable := toolOptions.screenStable.Resolved()
	waitStable := NewWaitStableScreenTool(provider, screenStable, screen)
	keyboardTap := &KeyboardTapTool{mnkProvider: mnkProvider}
	keyboardText := &KeyboardTextTool{dev: kbDev, adb: adbInput, keyboardLayout: hidCfg.KeyboardLayoutOrDefault(), iosKeyboardIsolation: iosKeyboardIsolation}
	keyboardText.textProvider, _ = mnkProvider.(mnk.TextProvider)
	decider := &decisionAdvisor{}
	frameCapture := newFrameCapturer(provider)
	// Only the iOS touchpad reports in panel coordinates; the touchscreen and
	// absolute mouse already follow the upright picture.
	var turn *touchpadTurnCorrector
	if hidCfg.PointerModeOrDefault() == "touchpad" {
		turn = newTouchpadTurnCorrector(mnkProvider, frameCapture, screen)
		if turn != nil {
			turn.orientation = func() (bool, error) {
				return capturedPictureLandscape(provider, screen)
			}
		}
	}
	touchGesture := &TouchGestureTool{
		mnkProvider:    mnkProvider,
		screen:         screen,
		touchscreen:    hidCfg.PointerTouchscreen(),
		directTouch:    hidCfg.PointerDirectTouch(),
		captureFrame:   frameCapture,
		confirmTargets: newTapSequenceConfirmer(decider),
		turn:           turn,
	}
	quickAction := &QuickActionTool{keyboard: keyboardTap, touch: touchGesture, iosKeyboardIsolation: iosKeyboardIsolation, decider: decider, screenshot: screenshot}
	quickAction.systemActions, _ = mnkProvider.(mnk.SystemActionProvider)
	textInputHW := &textInputHardwareDeps{
		pointerMode:  hidCfg.PointerModeOrDefault(),
		touchGesture: touchGesture,
		keyboardTap:  keyboardTap,
		keyboardText: keyboardText,
		quickAction:  quickAction,
		screenshot:   screenshot,
	}
	textInputHW.textInsertion, _ = mnkProvider.(mnk.TextInsertionProvider)

	// Direct touch (touchscreen, touchpad) leaves no pointer on screen; an
	// absolute mouse does.
	var pointerTrack *pointerTracker
	if !hidCfg.PointerDirectTouch() {
		pointerTrack = &pointerTracker{}
	}
	waitStable.pointer = pointerTrack
	tools := map[string]langtools.Tool{
		"keyboard_tap":           newPostActionStableScreenshotTool(keyboardTap, waitStable, screenshot, postActionScreenshotDelay, screenStable),
		"mouse_move":             newPostActionStableScreenshotTool(&MouseMoveTool{mnkProvider: mnkProvider}, waitStable, screenshot, postActionScreenshotDelay, screenStable).(*postActionScreenshotTool).withPointerTracker(pointerTrack).withTurnedScreenGuard(screen),
		"mouse_scroll":           newPostActionStableScreenshotTool(&MouseScrollTool{mnkProvider: mnkProvider}, waitStable, screenshot, postActionScreenshotDelay, screenStable),
		"touch_gesture":          newPostActionStableScreenshotTool(touchGesture, waitStable, screenshot, postActionScreenshotDelay, screenStable).(*postActionScreenshotTool).withPointerTracker(pointerTrack).withTurnedScreenGuard(screen),
		"quick_action":           newPostActionStableScreenshotTool(quickAction, waitStable, screenshot, postActionScreenshotDelay, screenStable),
		"screenshot":             screenshot,
		"wait_for_stable_screen": waitStable,
		"audio_volume":           NewAudioVolumeTool(audioCfg.SocketOrDefault()),
		toolAicoStatus:           AicoStatusTool{},
		"shell": &ShellTool{execution: shellExecutionConfig{
			proxy:              proxyCfg,
			temporaryDirectory: toolOptions.shellTemporaryDirectory,
			screenshot:         newShellScreenshotExport(screen, ""),
		}},
		"weather":     NewWeatherTool(proxyCfg),
		"web_search":  NewWebSearchTool(searchCfg, proxyCfg),
		"wikipedia":   NewWikipediaTool(proxyCfg),
		"web_scraper": NewWebScraperTool(proxyCfg),
		toolReadImage: NewReadImageTool(),
	}
	if toolOptions.waitForWakeupController != nil {
		tools[toolWaitForWakeup] = NewWaitForWakeupTool(toolOptions.waitForWakeupController)
	}

	toolSet := &ToolSet{
		tools:                        tools,
		screen:                       screen,
		screenProvider:               provider,
		mnkProvider:                  mnkProvider,
		phoneBridgeRestorer:          NewPhoneBridgeRestorer(nil, pointer),
		textInputHW:                  textInputHW,
		decider:                      decider,
		iosKeyboardIsolation:         iosKeyboardIsolation,
		touchpadTurn:                 touchGesture.turn,
		iosKeyboardIsolationOptional: toolOptions.disableIOSKeyboardIsolation,
		skillInstallClient:           newSkillInstallHTTPClient(proxyCfg),
	}
	touchGesture.primeScreenMapping = toolSet.PrimeScreenMapping
	return toolSet
}

func newToolScreenState() *screen.ScreenState {
	return &screen.ScreenState{}
}

func (s *ToolSet) RegisterEnterTextTool(models model.Model, deviceTypeFn func() string) {
	if s == nil || s.textInputHW == nil || models == nil {
		return
	}
	if s.decider == nil {
		s.decider = &decisionAdvisor{}
	}
	engine := newTextInputEngine(*s.textInputHW, newDecidingTextInputVision(models, s.decider))
	bridgeTool := &textInputBridge{
		hw:       s.textInputHW,
		vision:   newDecidingTextInputVision(models, s.decider),
		restorer: s.phoneBridgeRestorer,
	}
	bridgeTool.setBridge(s.phoneBridge)
	s.enterTextBridge = bridgeTool
	entryTool := &EnterTextTool{
		engine:                          engine,
		bridgeTool:                      bridgeTool,
		iosKeyboardIsolation:            s.iosKeyboardIsolation,
		allowIOSKeyboardIsolationBypass: s.iosKeyboardIsolationOptional,
	}
	entryTool.SetDeviceTypeFunc(deviceTypeFn)
	searchOpenTool := &appSearchOpenTool{
		hw:                   s.textInputHW,
		vision:               newDecidingTextInputVision(models, s.decider),
		deviceTypeFn:         deviceTypeFn,
		entryTool:            entryTool,
		launchDelay:          appSearchOpenLaunchDelay,
		iosKeyboardIsolation: s.iosKeyboardIsolation,
	}
	s.searchOpenTool = searchOpenTool
	s.refreshOpenAppTool()
	s.refreshOpenURLTool()
	s.tools["enter_text"] = newPostActionScreenshotTool(entryTool, s.textInputHW.screenshot, 300*time.Millisecond)
	s.applyUIGrounding()
}

// SetUIGroundingFunc installs the live ui_grounding_enabled setting. Every
// screenshot the Agent takes by itself for the model (after input, bridge and
// launch tools) is grounded while it reports true; the screenshot tool
// follows only its own grounding argument.
func (s *ToolSet) SetUIGroundingFunc(enabled func() bool) {
	if s == nil {
		return
	}
	s.uiGrounding = enabled
	s.applyUIGrounding()
}

// UIGroundingEnabled reports the live setting; false when none is installed.
func (s *ToolSet) UIGroundingEnabled() bool {
	return s != nil && s.uiGrounding != nil && s.uiGrounding()
}

// applyUIGrounding hands the live setting to every registered post-action
// screenshot tool. Callers that register such a tool later call it again.
func (s *ToolSet) applyUIGrounding() {
	if s == nil {
		return
	}
	for _, tool := range s.tools {
		if action, ok := tool.(*postActionScreenshotTool); ok {
			action.SetUIGroundingFunc(s.uiGrounding)
		}
	}
}

func (s *ToolSet) Get(name string) (langtools.Tool, bool) {
	if s == nil {
		return nil, false
	}
	t, ok := s.tools[name]
	return t, ok
}

func (s *ToolSet) ScreenProvider() screenprovider.Provider {
	if s == nil {
		return nil
	}
	return s.screenProvider
}

// MNKProvider returns the mouse/keyboard provider used by HID tools, if configured.
func (s *ToolSet) MNKProvider() mnk.Provider {
	if s == nil {
		return nil
	}
	return s.mnkProvider
}

func mnkProviderFromRuntime(runtime *Runtime) mnk.Provider {
	if runtime != nil && runtime.toolSnapshot() != nil {
		return runtime.toolSnapshot().MNKProvider()
	}
	return nil
}

func (s *ToolSet) All() []langtools.Tool {
	if s == nil {
		return nil
	}
	names := s.Names()
	result := make([]langtools.Tool, 0, len(names))
	for _, name := range names {
		if t, ok := s.tools[name]; ok {
			result = append(result, t)
		}
	}
	return result
}

func (s *ToolSet) Names() []string {
	if s == nil {
		return nil
	}
	names := make([]string, 0, len(s.tools))
	for name := range s.tools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *ToolSet) CurrentEnvironmentHints(maxAge time.Duration) CurrentEnvironmentHints {
	if s == nil || s.screen == nil {
		return CurrentEnvironmentHints{}
	}
	width, height, age, ok := s.screen.DimensionsWithAge()
	if !ok {
		return CurrentEnvironmentHints{}
	}
	if maxAge > 0 && age > maxAge {
		return CurrentEnvironmentHints{}
	}
	return CurrentEnvironmentHints{
		ScreenshotWidth:  width,
		ScreenshotHeight: height,
	}
}

func (s *ToolSet) UpdateDeviceEnvironment(env *PhoneEnvironment) {
	if s == nil || s.screen == nil {
		return
	}
	if env == nil {
		s.screen.ClearPhoneScreenInfo()
		return
	}
	s.screen.UpdatePhoneScreenInfo(env.Screen)
	if fallback := s.screen.PhoneScreenFallback(); fallback != nil {
		fallback.Remember(env.Screen, 0, 0)
	}
}

// RegisterMemoryTools wires the memory recall/write tools. configDir locates the
// ContextManager session folder that holds conversation chunks; memoryDir is the
// filesystem memory root for the long-term, device, and episode planes.
func (s *ToolSet) RegisterMemoryTools(configDir, memoryDir string, longTermStore *LongTermMemoryStore) {
	if memoryDir == "" {
		return
	}
	// User Agent and Worker runtimes bind their own execution folders later.
	multiSessionStore := NewMultiSessionChunkStore(agentpath.ContextManagerSessionFolder(configDir))
	if longTermStore == nil {
		longTermStore = NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"), WithLifecycleDir(filepath.Join(memoryDir, "lifecycle")))
	}
	temporaryStore := NewLongTermMemoryStore(filepath.Join(memoryDir, "temporary"), WithLifecycleDir(filepath.Join(memoryDir, "lifecycle")))
	deviceStore := NewDeviceMemoryStore(filepath.Join(memoryDir, "device"))
	episodeStore := NewTaskEpisodeStore(filepath.Join(memoryDir, "episodes"))
	multiSessionStore.transcriptFolder = agentpath.UserContextManagerSessionFolder(configDir)
	s.tools["recall_session_chunks"] = NewRecallSessionChunksTool(multiSessionStore)
	s.tools["recall_memory"] = NewRecallMemoryToolWithTemporary(longTermStore, temporaryStore)
	s.tools["save_memory"] = NewSaveMemoryTool(longTermStore)
	s.tools["forget_memory"] = NewForgetMemoryToolWithTemporary(longTermStore, temporaryStore)
	s.tools["recall_device_memory"] = NewRecallDeviceMemoryTool(deviceStore)
	s.tools["inspect_episode"] = NewInspectEpisodeTool(episodeStore)
}

func (s *ToolSet) RegisterSkillTools(skillsDir, manifestPath string, onModify ...func()) {
	s.registerSkillTools(skillsDir, manifestPath, nil, nil, onModify...)
}

func (s *ToolSet) RegisterSkillToolsWithDeviceType(skillsDir, manifestPath string, deviceTypeFn func() string, onModify ...func()) {
	s.registerSkillTools(skillsDir, manifestPath, deviceTypeFn, nil, onModify...)
}

func (s *ToolSet) registerSkillTools(skillsDir, manifestPath string, deviceTypeFn func() string, lookup skillLookup, onModify ...func()) {
	usagePath := usagePathForManifest(manifestPath)
	listTool := NewSkillListTool(skillsDir, usagePath)
	readTool := NewSkillReadTool(skillsDir, usagePath)
	markUsedTool := NewSkillMarkUsedTool(skillsDir, usagePath)
	if lookup != nil {
		readTool.lookup, markUsedTool.lookup = lookup, lookup
	}
	listTool.SetDeviceTypeFunc(deviceTypeFn)
	readTool.SetDeviceTypeFunc(deviceTypeFn)
	s.tools["skill_list"] = listTool
	s.tools["skill_read"] = readTool
	manageTool := NewSkillManageTool(skillsDir, manifestPath, onModify...)
	if s.skillInstallClient != nil {
		manageTool.SetHTTPClient(s.skillInstallClient)
	}
	s.tools["skill_manage"] = manageTool
	s.tools["skill_mark_used"] = markUsedTool
}

// SetDecisionConfigFn installs the live [model_settings.decision] source for
// the decisions the optional decision model can answer.
func (s *ToolSet) SetDecisionConfigFn(cfg func() DecisionModelConfig) {
	if s == nil {
		return
	}
	if s.decider == nil {
		s.decider = &decisionAdvisor{}
	}
	s.decider.setConfig(cfg)
}

func (s *ToolSet) SetRuntimeDeviceTypeFn(deviceTypeFn func() string) {
	if s == nil {
		return
	}
	if s.textInputHW != nil {
		s.textInputHW.deviceTypeFn = deviceTypeFn
	}
	for _, name := range []string{"enter_text", "keyboard_tap", "quick_action", "screenshot", "touch_gesture", "wait_for_stable_screen"} {
		tool, ok := s.tools[name]
		if !ok {
			continue
		}
		if configurable, ok := tool.(runtimeDeviceTypeConfigurable); ok {
			configurable.SetDeviceTypeFunc(deviceTypeFn)
		}
	}
	if s.searchOpenTool != nil {
		s.searchOpenTool.SetDeviceTypeFunc(deviceTypeFn)
	}
	if tool, ok := s.tools["skill_list"].(*SkillListTool); ok {
		tool.SetDeviceTypeFunc(deviceTypeFn)
	}
	if tool, ok := s.tools["skill_read"].(*SkillReadTool); ok {
		tool.SetDeviceTypeFunc(deviceTypeFn)
	}
}

func usagePathForManifest(manifestPath string) string {
	if manifestPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(manifestPath), "usage.json")
}

func (s *ToolSet) closeInputDevices() {
	if s != nil {
		if closer, ok := s.mnkProvider.(interface{ Close() }); ok {
			closer.Close()
		}
	}
}
