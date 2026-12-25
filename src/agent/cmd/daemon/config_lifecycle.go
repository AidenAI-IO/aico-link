package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
	"aico-agent/internal/mcu"
)

// inputLifecycle owns the input listeners and voice loop, independently of the
// HTTP server. A reload drains the current session before replacing the loop.
type inputLifecycle struct {
	mu                sync.Mutex
	dialogMu          sync.Mutex
	dialog            *agent.AudioDialog
	runtime           *agent.Runtime
	server            *agent.Server
	tasks             *agenttask.Manager
	stopIncidents     func()
	taskRecoveryVoice bool
	taskRecoveryQuick bool
	taskReportsStop   context.CancelFunc
	taskReportsDone   chan struct{}
	classicDelivery   *realtimeTaskEvents
	classicStandby    standbyDelivery
	cfg               agent.Config
	stop              chan struct{}
	shutdown          chan os.Signal
	done              chan struct{}
	quick             wakeupWatcher
	closed            bool
	shutdownClosed    bool
	quiescing         atomic.Bool
	newDialog         func(agent.Config) (*agent.AudioDialog, error)
	runVoice          func(agent.Config, *agent.AudioDialog, chan os.Signal, <-chan struct{})
	newWatcher        wakeupWatcherFactory
	newVoiceWatcher   voiceWakeupWatcherFactory
	// classicVoiceDisabled turns the stt input mode into text only: no
	// AudioDialog (and so no VAD or Smart Turn helper) is built and no voice
	// conversation can start from a wakeup or a browser. Typed chat does not
	// use the dialog and keeps working. Realtime is not affected.
	classicVoiceDisabled bool
	// speakReport replaces the dialog's SpeakReport in tests.
	speakReport func(context.Context, string) error
	// reports is shared by the idle report loop and Classic voice sessions.
	reportsMu sync.Mutex
	reports   *classicReports
	// sessionSpeaker plays results inside the running Classic voice session.
	// The session goroutine sets it for the session's lifetime; the idle
	// loop does not run meanwhile, because a session is not idle.
	// sessionSpeakerMu keeps that handoff off c.mu, so shutdown can wait for
	// the session while the session clears the speaker.
	sessionSpeakerMu sync.Mutex
	sessionSpeaker   func(context.Context, string) error
	// pendingSessionFinish is session-end cleanup that could not take c.mu.
	// The idle report loop runs it before choosing another result.
	pendingSessionFinish *classicSessionReports
}

func resolveMCUServiceSocket() string {
	if v := strings.TrimSpace(os.Getenv("AICO_MCU_SERVICE_SOCKET")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("AIDEN_MCU_SERVICE_SOCKET")); v != "" {
		return v
	}
	return mcu.DefaultSocket
}

func mcuServiceSocketAvailable(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// Env opt-in for GPIO 33/32 voice wakeup when the MCU socket is missing.
// Never use that fallback on Aico Link SCH v1: those pins drive HDMI power/reset.
const (
	envLegacyGPIOVoiceWakeup    = "AICO_LEGACY_GPIO_VOICE_WAKEUP"
	envLegacyGPIOVoiceWakeupAlt = "AIDEN_LEGACY_GPIO_VOICE_WAKEUP"
	deviceTreeModelPath         = "/proc/device-tree/model"
	deviceTreeModelPathFallback = "/sys/firmware/devicetree/base/model"
)

// readDeviceTreeModel is overridable in tests.
var readDeviceTreeModel = func() string {
	for _, path := range []string{deviceTreeModelPath, deviceTreeModelPathFallback} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		return strings.TrimRight(string(data), "\x00\n\r\t ")
	}
	return ""
}

func envTruthy(name string) (set bool, value bool) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off", "":
		return true, false
	default:
		return true, false
	}
}

func boardUsesSCHV1HDMIOnGPIO32_33(model string) bool {
	upper := strings.ToUpper(model)
	return strings.Contains(upper, "SCH V1") || strings.Contains(upper, "AICO LINK SCH")
}

func boardAllowsLegacyGPIOVoiceKeys(model string) bool {
	return strings.Contains(strings.ToLower(model), "pico zero")
}

// legacyGPIOVoiceWakeupAllowed decides whether GPIO 33/32 may replace MCU wakeup.
// SCH v1 always denies. Otherwise allow Pico Zero boards or an explicit env opt-in.
func legacyGPIOVoiceWakeupAllowed() bool {
	model := readDeviceTreeModel()
	if boardUsesSCHV1HDMIOnGPIO32_33(model) {
		return false
	}
	if set, value := envTruthy(envLegacyGPIOVoiceWakeup); set {
		return value
	}
	if set, value := envTruthy(envLegacyGPIOVoiceWakeupAlt); set {
		return value
	}
	return boardAllowsLegacyGPIOVoiceKeys(model)
}

func usesLegacyGPIOVoiceWakeup() bool {
	return !mcuServiceSocketAvailable(resolveMCUServiceSocket()) && legacyGPIOVoiceWakeupAllowed()
}

// multiWakeupWatcher starts/stops several GPIO (or other) watchers as one unit.
type multiWakeupWatcher struct {
	watchers []wakeupWatcher
}

func (m *multiWakeupWatcher) Start() error {
	for i, w := range m.watchers {
		if err := w.Start(); err != nil {
			for j := 0; j < i; j++ {
				m.watchers[j].Stop()
			}
			return err
		}
	}
	return nil
}

func (m *multiWakeupWatcher) Stop() {
	for i := len(m.watchers) - 1; i >= 0; i-- {
		m.watchers[i].Stop()
	}
}

// newLegacyGPIOVoiceWatcher watches GPIO 33 then 32 (legacy Pico Zero voice keys).
func newLegacyGPIOVoiceWatcher(callback func()) (wakeupWatcher, error) {
	pins := []int{33, 32}
	watchers := make([]wakeupWatcher, 0, len(pins))
	for _, pin := range pins {
		w, err := agent.NewGPIOWatcher(pin, callback)
		if err != nil {
			for i := len(watchers) - 1; i >= 0; i-- {
				watchers[i].Stop()
			}
			return nil, fmt.Errorf("create GPIO %d watcher: %w", pin, err)
		}
		watchers = append(watchers, w)
	}
	return &multiWakeupWatcher{watchers: watchers}, nil
}

func newInputLifecycle(runtime *agent.Runtime, server *agent.Server) *inputLifecycle {
	socket := resolveMCUServiceSocket()
	c := &inputLifecycle{runtime: runtime, server: server, newWatcher: newGPIOWatcher}
	// Classic Mode B keeps the mic open for the whole voice session. Runtime.Run
	// preempts on every turn start, so this hook must only stop TTS — never the
	// session recording. Listen/session code owns StartRecording/StopRecording.
	switch {
	case mcuServiceSocketAvailable(socket):
		source := newMCUWakeupSource(mcu.Client{Socket: socket}, defaultMCUVoiceCursorPath)
		c.newVoiceWatcher = func(callback func()) (wakeupWatcher, error) {
			return source.newWatcher(c.cfg, callback)
		}
	case legacyGPIOVoiceWakeupAllowed():
		logging.Warnf("agent", "wakeup", "MCU service socket %s unavailable; using gated GPIO 33/32 fallback (model=%q)", socket, readDeviceTreeModel())
		c.newVoiceWatcher = newLegacyGPIOVoiceWatcher
	default:
		logging.Warnf("agent", "wakeup", "MCU service socket %s unavailable; GPIO 33/32 fallback disabled (unsafe on SCH v1 HDMI). Prefer the MCU event service, or set %s=1 only on boards where those pins are voice keys", socket, envLegacyGPIOVoiceWakeup)
		source := newMCUWakeupSource(mcu.Client{Socket: socket}, defaultMCUVoiceCursorPath)
		c.newVoiceWatcher = func(callback func()) (wakeupWatcher, error) {
			return source.newWatcher(c.cfg, callback)
		}
	}
	runtime.RegisterPreemptHook(func() {
		c.dialogMu.Lock()
		defer c.dialogMu.Unlock()
		if c.dialog != nil {
			c.dialog.InterruptOutput()
		}
	})
	return c
}

func voiceConfig(cfg agent.Config) agent.Config {
	// Runtime replaces the ordinary model at the next Agent task boundary.
	// Including it here would wait for an unrelated, potentially long-lived
	// voice session before the new provider can serve any task.
	return agent.Config{
		HID: cfg.HID, Device: cfg.Device, Search: cfg.Search,
		ScreenStableTimeoutMs: cfg.ScreenStableTimeoutMs, ScreenStableMs: cfg.ScreenStableMs, ScreenStableDiffThreshold: cfg.ScreenStableDiffThreshold,
		InputMode: cfg.InputMode, Audio: cfg.Audio, STT: cfg.STT, TTS: cfg.TTS, VoiceModel: cfg.VoiceModel,
		Locale: cfg.Locale, Timezone: cfg.Timezone, Instruction: cfg.Instruction, Prompt: cfg.Prompt,
		AudioArchive: cfg.AudioArchive, VADBackend: cfg.VADBackend, VADModelPath: cfg.VADModelPath, VADHelperPath: cfg.VADHelperPath,
		VADSpeechThreshold: cfg.VADSpeechThreshold, SilenceMs: cfg.SilenceMs, MinSpeechMs: cfg.MinSpeechMs,
		TurnDetectionModelPath: cfg.TurnDetectionModelPath, TurnDetectionHelperPath: cfg.TurnDetectionHelperPath,
		TurnDetectionThreshold: cfg.TurnDetectionThreshold, TurnDetectionAnalyzeSilenceMs: cfg.TurnDetectionAnalyzeSilenceMs,
		TurnDetectionSilenceFallbackMs: cfg.TurnDetectionSilenceFallbackMs,
		VoiceFollowupEnabled:           cfg.VoiceFollowupEnabled, VoiceFollowupTimeoutMs: cfg.VoiceFollowupTimeoutMs,
		VoiceFirstTurnTimeoutMs: cfg.VoiceFirstTurnTimeoutMs, VoiceMaxTurns: cfg.VoiceMaxTurns,
		VoiceInterruptOnWakeup: cfg.VoiceInterruptOnWakeup,
		TapWakeupEnabled:       cfg.TapWakeupEnabled, KeywordWakeupEnabled: cfg.KeywordWakeupEnabled,
		VoiceStreamingTTSEnabled: cfg.VoiceStreamingTTSEnabled,
		VoiceToolCallSpeech:      cfg.VoiceToolCallSpeech, VoiceProgressSpeechEnabled: cfg.VoiceProgressSpeechEnabled,
		// Speaker paths/max rebuild the embedder/store; enable+threshold also
		// sync live per utterance, but including them here keeps the wakeup
		// loop cfg from going permanently stale after a threshold-only edit.
		VoiceSpeakerGateEnabled: cfg.VoiceSpeakerGateEnabled,
		VoiceSpeakerThreshold:   cfg.VoiceSpeakerThreshold,
		VoiceSpeakerToolsDir:    cfg.VoiceSpeakerToolsDir,
		VoiceSpeakerModelDir:    cfg.VoiceSpeakerModelDir,
		VoiceSpeakerStoreDir:    cfg.VoiceSpeakerStoreDir,
		VoiceSpeakerMaxProfiles: cfg.VoiceSpeakerMaxProfiles,
	}
}

func activeVoiceConfig(cfg agent.Config) agent.Config {
	active := voiceConfig(cfg)
	active.InputMode = cfg.InputModeOrDefault()
	if active.InputMode == "skydive" {
		// The selected model record owns the subscription login.
		active.Model = cfg.Model
	}
	switch active.InputMode {
	case "stt":
		active.VoiceModel = agent.VoiceModelConfig{}
	case "realtime":
		// These clients are published independently by Server and Runtime.
		// Editing them must not wait for a live realtime conversation to end.
		active.STT = agent.STTConfig{}
		active.TTS = agent.TTSConfig{}
	default:
		active.STT = agent.STTConfig{}
		active.TTS = agent.TTSConfig{}
		active.VoiceModel = agent.VoiceModelConfig{}
	}
	return active
}

// classicVoiceGated reports whether cfg selects Classic (stt) input while
// Classic voice is disabled.
func (c *inputLifecycle) classicVoiceGated(cfg agent.Config) bool {
	return c.classicVoiceDisabled && cfg.InputModeOrDefault() == "stt"
}

func (c *inputLifecycle) buildDialog(cfg agent.Config) (*agent.AudioDialog, error) {
	if c.classicVoiceGated(cfg) {
		return nil, nil
	}
	if c.newDialog != nil {
		return c.newDialog(cfg)
	}
	if cfg.InputModeOrDefault() != "stt" {
		return nil, nil
	}
	dialog, err := agent.NewAudioDialogWithConfig(c.runtime, cfg)
	if err != nil {
		return nil, err
	}
	dialog.SetMessagePublisher(c.server.BroadcastMessage)
	dialog.SetVoiceActivitySink(c.server.RealtimeEventSink())
	dialog.SetStorageManager(c.runtime.Storage())
	dialog.SetStorageMonitor(c.runtime.StorageMonitor())
	return dialog, nil
}

func (c *inputLifecycle) startVoice(cfg agent.Config, dialog *agent.AudioDialog) {
	if c.runtime != nil {
		c.runtime.NextUserAgentEngineEpoch()
		if !cfg.UsesLiveSession() {
			c.server.SetRealtimeChatHandler(nil)
		}
	}
	dialog.WarmInput()
	cfg.Benchmark = c.runtime.ConfigSnapshot().Benchmark
	c.cfg = cfg
	c.stop = make(chan struct{})
	c.shutdown = make(chan os.Signal)
	c.shutdownClosed = false
	c.done = make(chan struct{})
	stop, shutdown, done := c.stop, c.shutdown, c.done
	c.dialogMu.Lock()
	c.dialog = dialog
	c.dialogMu.Unlock()
	gated := c.classicVoiceGated(cfg)
	go func() {
		defer close(done)
		if gated {
			select {
			case <-stop:
			case <-shutdown:
			}
			return
		}
		if c.runVoice != nil {
			c.runVoice(cfg, dialog, shutdown, stop)
			return
		}
		switch cfg.InputModeOrDefault() {
		case "stt":
			var voice classicVoiceControl
			if c.server != nil {
				voice = c.server
			}
			runWakeupModeWithLifecycle(cfg, dialog, c.runtime, voice, shutdown, c.newVoiceWatcher, c, stop)
		case "realtime":
			runRealtimeWakeupModeWithServer(cfg, shutdown, c.server, c.runtime, c.tasks, c.newVoiceWatcher, stop)
		case "skydive":
			// Existing Workers survive a mode switch, but this foreground
			// engine neither delegates nor consumes their delivery queue.
			runRealtimeWakeupModeWithServer(cfg, shutdown, c.server, c.runtime, nil, c.newVoiceWatcher, stop)
		default:
			select {
			case <-stop:
			case <-shutdown:
			}
		}
	}()
}

func (c *inputLifecycle) Start(cfg agent.Config) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	dialog, err := c.buildDialog(cfg)
	if err != nil {
		return err
	}
	if c.tasks == nil {
		if err := c.startTasks(cfg); err != nil {
			return err
		}
	}
	reportCtx, cancel := context.WithCancel(context.Background())
	c.taskReportsStop = cancel
	c.taskReportsDone = make(chan struct{})
	go func() { defer close(c.taskReportsDone); c.runClassicTextReports(reportCtx) }()
	if err := c.runtime.SelectUserAgentMode(context.Background(), cfg); err != nil {
		return err
	}
	c.startQuickCapture(cfg)
	c.startVoice(cfg, dialog)
	return nil
}

// The daemon owns one existing task manager and queue across engine changes.
// The manager is the runtime's process-lifetime one, shared with memory
// maintenance, so it is attached and suspended here but never closed.
func (c *inputLifecycle) startTasks(cfg agent.Config) error {
	tasks := newAgentTaskManager(c.runtime, c.server.BackgroundTaskActivity())
	tasks.SetCardSink(c.server.PublishTaskCard)
	if err := attachDeliveryQueue(tasks, c.runtime, cfg.ConfigDir); err != nil {
		tasks.Suspend()
		return err
	}
	c.tasks = tasks
	c.stopIncidents = agent.StartServiceIncidents(tasks.DeliveryQueue())
	c.runtime.SetWorkerTasks(tasks, classicTaskTools(c.runtime, tasks)...)
	c.server.SetAgentTasks(tasks)
	if recorder := c.server.CollaborationRecorder(); recorder != nil {
		tasks.SetEventSink(recorder)
	}
	return nil
}

// Remove all references before retrying a failed queue reopen. Call with mu held.
func (c *inputLifecycle) stopTasks() {
	if c.stopIncidents != nil {
		c.stopIncidents()
		c.stopIncidents = nil
	}
	c.classicStandby.finish(c.classicDelivery)
	c.classicStandby = standbyDelivery{}
	if c.tasks != nil {
		c.tasks.Suspend()
	}
	c.tasks = nil
	c.runtime.SetWorkerTasks(nil)
	c.server.SetAgentTasks(nil)
}

func (c *inputLifecycle) startQuickCapture(cfg agent.Config) {
	if cfg.Benchmark.RealtimeText {
		return
	}
	quick, err := startQuickCaptureGPIOWatcher(cfg, c.server, c.newWatcher)
	if err != nil {
		logging.Warnf("agent", "quick_capture", "GPIO trigger disabled: %v", err)
	}
	c.quick = quick
}

func (c *inputLifecycle) Prepare(ctx context.Context, cfg agent.Config) (func(bool), error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("input controller is closing")
	}
	if c.tasks == nil && c.taskReportsStop != nil {
		c.mu.Unlock()
		return nil, errors.New("task delivery is recovering; retry the configuration change shortly")
	}
	serverFinish, err := c.server.PrepareConfig(ctx, cfg)
	if err != nil {
		c.mu.Unlock()
		return nil, err
	}
	old := c.cfg
	if c.runtime != nil {
		modeFinish, err := c.runtime.PrepareUserAgentMode(ctx, cfg)
		if err != nil {
			serverFinish(false)
			c.mu.Unlock()
			return nil, err
		}
		finishServer := serverFinish
		serverFinish = func(commit bool) { modeFinish(commit); finishServer(commit) }
	}
	c.dialogMu.Lock()
	oldDialog := c.dialog
	c.dialogMu.Unlock()
	voiceChanged := !reflect.DeepEqual(activeVoiceConfig(old), activeVoiceConfig(cfg))
	quickChanged := old.QuickCapture.GPIOPin != cfg.QuickCapture.GPIOPin || old.QuickCapture.EnabledOrDefault() != cfg.QuickCapture.EnabledOrDefault()
	if voiceChanged {
		c.classicStandby.finish(c.classicDelivery)
		close(c.stop)
		if c.runtime != nil {
			c.server.StopRealtimeTextSession()
		}
		select {
		case <-c.done:
		case <-ctx.Done():
			c.shutdownVoice()
			<-c.done
		}
		// Either channel can win when the drain and cancellation coincide.
		if err := ctx.Err(); err != nil {
			if !c.quiescing.Load() {
				// Timeout rollback: the runtime keeps serving, so the drained
				// loop must resume. During shutdown the loop stays stopped and
				// Close finishes tearing it down.
				c.startVoice(old, oldDialog)
			}
			serverFinish(false)
			c.mu.Unlock()
			return nil, err
		}
	}
	var dialog *agent.AudioDialog
	var commitInput func()
	if voiceChanged {
		dialog, err = c.buildDialog(cfg)
		if err == nil {
			commitInput, err = dialog.PrepareInputReplacement(oldDialog)
		}
	}
	var quick wakeupWatcher
	var quickReady atomic.Bool
	if err == nil && quickChanged {
		// Reserve the new GPIO before committing, but ignore events until the
		// runtime snapshot and clients have been published.
		quick, err = startQuickCaptureGPIOWatcher(cfg, c.server, func(pin int, callback func()) (wakeupWatcher, error) {
			return c.newWatcher(pin, func() {
				if quickReady.Load() {
					callback()
				}
			})
		})
	}
	restore := func() {
		if dialog != nil {
			_ = dialog.Close()
		}
		if quick != nil {
			quick.Stop()
		}
		if voiceChanged {
			// The drained dialog still owns its original VAD and clients. Keep
			// it intact until commit so rollback never needs to initialize again.
			c.startVoice(old, oldDialog)
		}
	}
	if err != nil {
		serverFinish(false)
		restore()
		c.mu.Unlock()
		return nil, fmt.Errorf("prepare input components: %w", err)
	}
	return func(commit bool) {
		defer c.mu.Unlock()
		serverFinish(commit)
		if !commit {
			restore()
			return
		}
		if quickChanged {
			if c.quick != nil {
				c.quick.Stop()
			}
			c.quick = quick
			quickReady.Store(true)
		}
		if voiceChanged {
			c.dialogMu.Lock()
			c.dialog = nil
			if commitInput != nil {
				commitInput()
			}
			c.dialogMu.Unlock()
			if oldDialog != nil {
				_ = oldDialog.Close()
			}
			c.startVoice(cfg, dialog)
		} else {
			c.cfg = cfg
		}
	}, nil
}

// clearHistory drains the realtime consumer and joins its task manager before
// replacing queue state. Keep the loop stopped until the history clear ends.
func (c *inputLifecycle) clearHistory(ctx context.Context, clear func(context.Context) error) (clearErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.quiescing.Load() {
		return fmt.Errorf("input controller is closing")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg := c.cfg
	voiceStopped := cfg.UsesLiveSession() && c.shutdown != nil
	if voiceStopped {
		c.shutdownVoice()
		<-c.done
	}
	if c.tasks != nil {
		c.stopTasks()
		defer func() {
			if c.quiescing.Load() {
				return
			}
			if err := c.startTasks(cfg); err != nil {
				c.taskRecoveryVoice = voiceStopped
				clearErr = errors.Join(clearErr, fmt.Errorf("reopen task delivery after history clear: %w", err))
			} else if voiceStopped {
				c.startVoice(cfg, c.dialog)
			}
		}()
	}
	path := agentpath.RealtimeEventQueueFile(cfg.ConfigDir)
	if _, err := os.Stat(path); err == nil {
		if err := eventqueue.ResetFile(path); err != nil {
			return fmt.Errorf("clear realtime event queue: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect realtime event queue: %w", err)
	}
	return clear(ctx)
}

// handoffReset stops inputs while the old user's data is cleared. Config Web
// restarts the daemon on success. On failure the current input loop can resume.
func (c *inputLifecycle) handoffReset(ctx context.Context, reset func(context.Context) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed {
		return reset(ctx)
	}
	if c.quick != nil {
		c.quick.Stop()
		c.quick = nil
	}
	if c.shutdown != nil {
		c.shutdownVoice()
		<-c.done
	}
	c.stopTasks()
	if err := reset(ctx); err != nil {
		if !c.quiescing.Load() {
			if restartErr := c.startTasks(c.cfg); restartErr != nil {
				c.taskRecoveryQuick, c.taskRecoveryVoice = true, true
				return errors.Join(err, fmt.Errorf("reopen task delivery after failed reset: %w", restartErr))
			}
			c.startQuickCapture(c.cfg)
			c.startVoice(c.cfg, c.dialog)
		}
		return err
	}
	c.closeLocked()
	return nil
}

// StopForShutdown marks the lifecycle as closing so a configuration
// preparation cancelled by Runtime.StopConfigReloads leaves the drained voice
// loop stopped instead of restarting it. Call before StopConfigReloads.
func (c *inputLifecycle) StopForShutdown() {
	c.quiescing.Store(true)
}

func (c *inputLifecycle) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}

func (c *inputLifecycle) closeLocked() {
	if c.closed {
		return
	}
	c.closed = true
	c.quiescing.Store(true)
	if c.taskReportsStop != nil {
		c.taskReportsStop()
		<-c.taskReportsDone
	}
	if c.quick != nil {
		c.quick.Stop()
	}
	if c.shutdown != nil {
		c.shutdownVoice()
		<-c.done
	}
	c.dialogMu.Lock()
	dialog := c.dialog
	c.dialog = nil
	c.dialogMu.Unlock()
	if dialog != nil {
		_ = dialog.Close()
	}
	c.stopTasks()
}

func reloadStop(channels []<-chan struct{}) <-chan struct{} {
	if len(channels) > 0 {
		return channels[0]
	}
	return nil
}
func reloadRequested(channels []<-chan struct{}) bool {
	select {
	case <-reloadStop(channels):
		return true
	default:
		return false
	}
}

func (c *inputLifecycle) shutdownVoice() {
	if c.shutdown != nil && !c.shutdownClosed {
		close(c.shutdown)
		c.shutdownClosed = true
	}
}
