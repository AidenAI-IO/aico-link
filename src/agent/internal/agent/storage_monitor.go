package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const storageMegabyte = uint64(1024 * 1024)

// StorageLevel is the final storage alert level after remediation.
type StorageLevel string

const (
	StorageLevelNormal    StorageLevel = "normal"
	StorageLevelWarning   StorageLevel = "warning"
	StorageLevelCritical  StorageLevel = "critical"
	StorageLevelEmergency StorageLevel = "emergency"
)

type CheckReason string

const (
	CheckReasonStartup  CheckReason = "startup"
	CheckReasonPeriodic CheckReason = "periodic"
	CheckReasonWrite    CheckReason = "write_failure"
	CheckReasonManual   CheckReason = "manual"
)

type StorageCapability string

const (
	StorageCapabilityLLMHTTPLog          StorageCapability = "llm_http_log"
	StorageCapabilityAudioArchive        StorageCapability = "audio_archive"
	StorageCapabilitySessionArchive      StorageCapability = "session_archive"
	StorageCapabilitySessionPersistence  StorageCapability = "session_persistence"
	StorageCapabilityAgentLog            StorageCapability = "agent_log"
	StorageCapabilityNotificationContext StorageCapability = "notification_context"
)

// StorageSample is a point-in-time filesystem sample.
type StorageSample struct {
	TotalBytes     uint64
	AvailableBytes uint64
}

// StorageSampler samples a storage path. Tests can inject deterministic samples.
type StorageSampler interface {
	Sample(ctx context.Context, path string) (StorageSample, error)
}

type statfsStorageSampler struct{}

func (statfsStorageSampler) Sample(_ context.Context, path string) (StorageSample, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return StorageSample{}, fmt.Errorf("statfs %q: %w", path, err)
	}
	return StorageSample{
		TotalBytes:     stat.Blocks * uint64(stat.Bsize),
		AvailableBytes: stat.Bavail * uint64(stat.Bsize),
	}, nil
}

type StorageCleanupResult struct {
	Timestamp  time.Time `json:"timestamp"`
	Cleaner    string    `json:"cleaner"`
	FreedBytes uint64    `json:"freed_bytes"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
}

// StorageMonitorStatus is a consistent snapshot of the final state after remediation.
type StorageMonitorStatus struct {
	Path                     string                 `json:"path"`
	TotalBytes               uint64                 `json:"total_bytes"`
	UsedBytes                uint64                 `json:"used_bytes"`
	AvailableBytes           uint64                 `json:"available_bytes"`
	PercentUsed              float64                `json:"percent_used"`
	Level                    StorageLevel           `json:"alert_level"`
	UnavailableCapabilities  []StorageCapability    `json:"unavailable_capabilities"`
	Revision                 uint64                 `json:"status_revision"`
	LastCleanupAt            time.Time              `json:"last_cleanup,omitempty"`
	LastCleanupFreedBytes    uint64                 `json:"last_cleanup_freed_bytes"`
	CleanupHistory           []StorageCleanupResult `json:"cleanup_history,omitempty"`
	LastCleanupResults       []StorageCleanupResult `json:"-"`
	CurrentCleanupFreedBytes uint64                 `json:"-"`
	CheckedAt                time.Time              `json:"checked_at"`
}

type StorageCheckRequest struct {
	Reason  CheckReason
	Force   bool
	Targets []string
}

// StorageCleaner deletes one class of reclaimable files.
type StorageCleaner interface {
	Name() string
	Priority() int
	EstimateReclaimable(ctx context.Context) (uint64, error)
	Clean(ctx context.Context) (freed uint64, err error)
}

// Some cleaners also maintain metadata without freeing any bytes. Let them
// report pending work in the same read-only pass as their space estimate.
func storageCleanupNeeded(ctx context.Context, cleaner StorageCleaner) (bool, error) {
	if c, ok := cleaner.(interface {
		needsCleanup(context.Context) (bool, error)
	}); ok {
		return c.needsCleanup(ctx)
	}
	size, err := cleaner.EstimateReclaimable(ctx)
	return size > 0, err
}

type forceStorageCleaner interface {
	ForceClean(ctx context.Context) (freed uint64, err error)
}

// emergencyStorageCleaner performs cleanup that is only safe at the highest
// automatic storage alert level. Manual force requests do not activate it while
// storage is below Emergency.
type emergencyStorageCleaner interface {
	EmergencyClean(ctx context.Context) (freed uint64, err error)
}

type storageCleanerLevel interface {
	MinimumLevel() StorageLevel
}

type StorageDegradedModeConfig struct {
	DisableLLMHTTPLog     bool `toml:"disable_llm_http_log"`
	DisableAudioArchive   bool `toml:"disable_audio_archive"`
	DisableSessionArchive bool `toml:"disable_session_archive"`
	MaxAgentLogMB         int  `toml:"max_agent_log_mb,omitempty"`
}

type StorageCleanupConfig struct {
	Enabled                          bool  `toml:"enabled"`
	LLMHTTPLogRetentionDays          []int `toml:"llm_http_log_retention_days,omitempty"`
	AudioArchiveRetentionDays        []int `toml:"audio_archive_retention_days,omitempty"`
	SessionArchiveRetentionDays      []int `toml:"session_archive_retention_days,omitempty"`
	NotificationContextRetentionDays []int `toml:"notification_context_retention_days,omitempty"`
	CleanupRetryIntervalSeconds      int   `toml:"cleanup_retry_interval_seconds,omitempty"`
}

// StorageMonitorConfig controls persistent storage monitoring and remediation.
type StorageMonitorConfig struct {
	Enabled              bool                      `toml:"monitor_enabled"`
	RootPath             string                    `toml:"root_path,omitempty"`
	CheckIntervalSeconds int                       `toml:"check_interval_seconds,omitempty"`
	WarningThresholdMB   uint64                    `toml:"warning_threshold_mb,omitempty"`
	CriticalThresholdMB  uint64                    `toml:"critical_threshold_mb,omitempty"`
	EmergencyThresholdMB uint64                    `toml:"emergency_threshold_mb,omitempty"`
	RecoveryHysteresisMB uint64                    `toml:"recovery_hysteresis_mb,omitempty"`
	DegradedMode         StorageDegradedModeConfig `toml:"degraded_mode,omitempty"`
	Cleanup              StorageCleanupConfig      `toml:"cleanup,omitempty"`
}

func DefaultStorageConfig() StorageMonitorConfig {
	return StorageMonitorConfig{
		Enabled:              true,
		RootPath:             "/userdata",
		CheckIntervalSeconds: 300,
		WarningThresholdMB:   50,
		CriticalThresholdMB:  10,
		EmergencyThresholdMB: 5,
		RecoveryHysteresisMB: 5,
		DegradedMode: StorageDegradedModeConfig{
			DisableLLMHTTPLog:     true,
			DisableAudioArchive:   true,
			DisableSessionArchive: true,
			MaxAgentLogMB:         1,
		},
		Cleanup: StorageCleanupConfig{
			Enabled:                          true,
			LLMHTTPLogRetentionDays:          []int{7, 3, 1, 0},
			AudioArchiveRetentionDays:        []int{30, 7, 0},
			SessionArchiveRetentionDays:      []int{30},
			NotificationContextRetentionDays: []int{14, 7, 1, 0},
			CleanupRetryIntervalSeconds:      60,
		},
	}
}

func (c StorageMonitorConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.RootPath) == "" {
		return fmt.Errorf("storage.root_path is required when storage.monitor_enabled=true")
	}
	if c.CheckIntervalSeconds <= 0 {
		return fmt.Errorf("storage.check_interval_seconds must be > 0, got %d", c.CheckIntervalSeconds)
	}
	if c.EmergencyThresholdMB == 0 || c.CriticalThresholdMB <= c.EmergencyThresholdMB || c.WarningThresholdMB <= c.CriticalThresholdMB {
		return fmt.Errorf("storage thresholds must satisfy emergency < critical < warning, got %d < %d < %d", c.EmergencyThresholdMB, c.CriticalThresholdMB, c.WarningThresholdMB)
	}
	if c.Cleanup.CleanupRetryIntervalSeconds < 0 {
		return fmt.Errorf("storage.cleanup.cleanup_retry_interval_seconds must be >= 0, got %d", c.Cleanup.CleanupRetryIntervalSeconds)
	}
	if c.DegradedMode.MaxAgentLogMB <= 0 {
		return fmt.Errorf("storage.degraded_mode.max_agent_log_mb must be > 0, got %d", c.DegradedMode.MaxAgentLogMB)
	}
	retentionFields := []struct {
		name   string
		values []int
	}{
		{name: "llm_http_log_retention_days", values: c.Cleanup.LLMHTTPLogRetentionDays},
		{name: "audio_archive_retention_days", values: c.Cleanup.AudioArchiveRetentionDays},
		{name: "session_archive_retention_days", values: c.Cleanup.SessionArchiveRetentionDays},
		{name: "notification_context_retention_days", values: c.Cleanup.NotificationContextRetentionDays},
	}
	for _, field := range retentionFields {
		for _, value := range field.values {
			if value < 0 {
				return fmt.Errorf("storage.cleanup.%s must contain values >= 0, got %d", field.name, value)
			}
		}
	}
	return nil
}

// StorageMonitor owns storage sampling, remediation and final-state projection.
type StorageMonitor struct {
	config         StorageMonitorConfig
	sampler        StorageSampler
	logger         *Logger
	cleaners       []StorageCleaner
	notifier       VoiceNotificationSink
	levelStatePath string

	checkMu  sync.Mutex
	statusMu sync.RWMutex
	status   StorageMonitorStatus

	notificationActive bool
	notifiedLevel      StorageLevel
	lastNotifiedEvent  VoiceNotificationEvent
	lastCleanupAttempt time.Time
	writeCheckMu       sync.Mutex
	writeCheckPending  bool

	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	startMu      sync.Mutex
	started      bool
	reconfigured chan struct{}
}

func NewStorageMonitor(config StorageMonitorConfig, sampler StorageSampler, logger *Logger, cleaners []StorageCleaner, notifier VoiceNotificationSink) *StorageMonitor {
	if sampler == nil {
		sampler = statfsStorageSampler{}
	}
	cleaners = append([]StorageCleaner(nil), cleaners...)
	sort.SliceStable(cleaners, func(i, j int) bool { return cleaners[i].Priority() < cleaners[j].Priority() })
	ctx, cancel := context.WithCancel(context.Background())
	return &StorageMonitor{
		config:       config,
		reconfigured: make(chan struct{}, 1),
		sampler:      sampler,
		logger:       logger,
		cleaners:     cleaners,
		notifier:     notifier,
		ctx:          ctx,
		cancel:       cancel,
	}
}

func (m *StorageMonitor) Status() StorageMonitorStatus {
	m.statusMu.RLock()
	defer m.statusMu.RUnlock()
	return cloneStorageStatus(m.status)
}

func cloneStorageStatus(status StorageMonitorStatus) StorageMonitorStatus {
	status.UnavailableCapabilities = append([]StorageCapability(nil), status.UnavailableCapabilities...)
	status.CleanupHistory = append([]StorageCleanupResult(nil), status.CleanupHistory...)
	status.LastCleanupResults = append([]StorageCleanupResult(nil), status.LastCleanupResults...)
	return status
}

func (m *StorageMonitor) CheckAndRemediate(ctx context.Context, request StorageCheckRequest) (StorageMonitorStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	if !m.config.Enabled && request.Reason != CheckReasonManual {
		m.statusMu.Lock()
		m.status = StorageMonitorStatus{}
		m.statusMu.Unlock()
		return m.Status(), m.clearLevelStateLocked()
	}

	path := strings.TrimSpace(m.config.RootPath)
	if path == "" {
		path = "/userdata"
	}
	if m.logger != nil {
		m.logger.Debug("storage_monitor: check started reason=%s path=%s", request.Reason, path)
	}
	previous := m.Status()
	initial, err := m.sampleStatus(ctx, path)
	if err != nil {
		return StorageMonitorStatus{}, err
	}
	if m.logger != nil && initial.Level != StorageLevelNormal {
		m.logger.Warn("storage_monitor: %s %s (%dMB available), warning threshold: %dMB", path, initial.Level, initial.AvailableBytes/storageMegabyte, m.config.WarningThresholdMB)
	}
	final := initial
	var cleanupHistory []StorageCleanupResult
	var totalFreed uint64

	retryInterval := time.Duration(m.config.Cleanup.CleanupRetryIntervalSeconds) * time.Second
	cleanupDue := m.lastCleanupAttempt.IsZero() || retryInterval <= 0 || time.Since(m.lastCleanupAttempt) >= retryInterval
	bypassRetry := request.Force || request.Reason == CheckReasonManual || request.Reason == CheckReasonWrite
	maintenanceCheck := request.Reason == CheckReasonStartup || request.Reason == CheckReasonPeriodic
	shouldClean := m.config.Cleanup.Enabled && (request.Force || request.Reason == CheckReasonManual || initial.Level != StorageLevelNormal || maintenanceCheck) && (cleanupDue || bypassRetry)
	if shouldClean {
		m.lastCleanupAttempt = time.Now()
		for _, cleaner := range m.cleaners {
			if !cleanerSelected(cleaner.Name(), request.Targets) {
				continue
			}
			currentLevel := m.applyRecoveryHysteresis(previous.Level, final.AvailableBytes, final.Level)
			if leveled, ok := cleaner.(storageCleanerLevel); ok && !request.Force {
				minimumLevel := leveled.MinimumLevel()
				if request.Reason == CheckReasonManual {
					if minimumLevel == StorageLevelEmergency && storageLevelRank(currentLevel) < storageLevelRank(StorageLevelEmergency) {
						continue
					}
				} else if storageLevelRank(currentLevel) < storageLevelRank(minimumLevel) {
					continue
				}
			}
			var freed uint64
			var cleanErr error
			if m.logger != nil {
				m.logger.Info("storage_cleanup: running cleaner %s (priority %d)", cleaner.Name(), cleaner.Priority())
			}
			if emergencyCleaner, ok := cleaner.(emergencyStorageCleaner); ok && currentLevel == StorageLevelEmergency {
				freed, cleanErr = emergencyCleaner.EmergencyClean(ctx)
			} else if request.Force {
				if forceCleaner, ok := cleaner.(forceStorageCleaner); ok {
					freed, cleanErr = forceCleaner.ForceClean(ctx)
				} else {
					freed, cleanErr = cleaner.Clean(ctx)
				}
			} else {
				needed, estimateErr := storageCleanupNeeded(ctx, cleaner)
				if estimateErr != nil {
					cleanupHistory = append(cleanupHistory, StorageCleanupResult{Timestamp: time.Now(), Cleaner: cleaner.Name(), Status: "failed", Error: estimateErr.Error()})
					if m.logger != nil {
						m.logger.Warn("storage_cleanup: cleaner %s estimate failed: %v", cleaner.Name(), estimateErr)
					}
					continue
				}
				if !needed {
					continue
				}
				freed, cleanErr = cleaner.Clean(ctx)
			}
			result := StorageCleanupResult{Timestamp: time.Now(), Cleaner: cleaner.Name(), FreedBytes: freed, Status: "success"}
			if cleanErr != nil {
				result.Status = "failed"
				result.Error = cleanErr.Error()
			}
			if m.logger != nil {
				if cleanErr != nil {
					m.logger.Warn("storage_cleanup: cleaner %s failed after freeing %dMB: %v", cleaner.Name(), freed/storageMegabyte, cleanErr)
				} else {
					m.logger.Info("storage_cleanup: %s freed %dMB", cleaner.Name(), freed/storageMegabyte)
				}
			}
			cleanupHistory = append(cleanupHistory, result)
			totalFreed += freed

			resampled, sampleErr := m.sampleStatus(ctx, path)
			if sampleErr != nil {
				return StorageMonitorStatus{}, fmt.Errorf("resample after cleaner %q: %w", cleaner.Name(), sampleErr)
			}
			final = resampled
			effectiveLevel := m.applyRecoveryHysteresis(previous.Level, final.AvailableBytes, final.Level)
			if effectiveLevel == StorageLevelNormal && !request.Force {
				break
			}
		}
	}

	final.Level = m.applyRecoveryHysteresis(previous.Level, final.AvailableBytes, final.Level)
	final.UnavailableCapabilities = m.unavailableCapabilities(final.Level)
	final.Revision = previous.Revision + 1
	if len(cleanupHistory) > 0 {
		final.LastCleanupFreedBytes = totalFreed
		final.CurrentCleanupFreedBytes = totalFreed
		final.LastCleanupResults = append([]StorageCleanupResult(nil), cleanupHistory...)
		final.LastCleanupAt = cleanupHistory[len(cleanupHistory)-1].Timestamp
		final.CleanupHistory = append(append([]StorageCleanupResult(nil), previous.CleanupHistory...), cleanupHistory...)
		if len(final.CleanupHistory) > 50 {
			final.CleanupHistory = append([]StorageCleanupResult(nil), final.CleanupHistory[len(final.CleanupHistory)-50:]...)
		}
	} else {
		final.LastCleanupAt = previous.LastCleanupAt
		final.LastCleanupFreedBytes = previous.LastCleanupFreedBytes
		final.CleanupHistory = previous.CleanupHistory
		final.LastCleanupResults = nil
		final.CurrentCleanupFreedBytes = 0
	}

	m.statusMu.Lock()
	m.status = cloneStorageStatus(final)
	m.statusMu.Unlock()
	m.publishLevelState(final.Level)
	if m.logger != nil && (previous.Level != final.Level || len(cleanupHistory) > 0) {
		m.logger.Info("storage_monitor: final level %s, %s %dMB available", final.Level, final.Path, final.AvailableBytes/storageMegabyte)
	}
	if m.logger != nil && !reflect.DeepEqual(previous.UnavailableCapabilities, final.UnavailableCapabilities) {
		if len(final.UnavailableCapabilities) == 0 {
			m.logger.Info("storage_monitor: storage capabilities recovered")
		} else {
			m.logger.Warn("storage_monitor: degraded capabilities=%v", final.UnavailableCapabilities)
		}
	}
	m.publishStatusTransition(ctx, final, request.Reason == CheckReasonPeriodic)
	return cloneStorageStatus(final), nil
}

func (m *StorageMonitor) publishStatusTransition(ctx context.Context, status StorageMonitorStatus, refreshActive bool) {
	if m.notifier == nil {
		return
	}
	if status.Level == StorageLevelNormal {
		if !m.notificationActive {
			return
		}
		event := m.notificationEvent(status, VoiceNotificationResolved, m.notifiedLevel)
		if err := m.notifier.Publish(ctx, event); err != nil {
			if m.logger != nil {
				m.logger.Warn("storage notification publish failed: %v", err)
			}
			return
		}
		m.notificationActive = false
		m.notifiedLevel = StorageLevelNormal
		m.lastNotifiedEvent = VoiceNotificationEvent{}
		if m.logger != nil {
			m.logger.Info("storage_alert: published code=storage state=resolved dedupe_key=storage:device")
		}
		return
	}
	event := m.notificationEvent(status, VoiceNotificationActive, status.Level)
	if m.notificationActive && m.notifiedLevel == status.Level && reflect.DeepEqual(m.lastNotifiedEvent.Params, event.Params) && !refreshActive {
		return
	}
	if err := m.notifier.Publish(ctx, event); err != nil {
		if m.logger != nil {
			m.logger.Warn("storage notification publish failed: %v", err)
		}
		return
	}
	m.notificationActive = true
	m.notifiedLevel = status.Level
	m.lastNotifiedEvent = event
	if m.logger != nil {
		m.logger.Info("storage_alert: published code=storage severity=%s dedupe_key=storage:device", status.Level)
	}
}

func (m *StorageMonitor) notificationEvent(status StorageMonitorStatus, state string, severity StorageLevel) VoiceNotificationEvent {
	return VoiceNotificationEvent{
		Code:      "storage",
		DedupeKey: "storage:device",
		Severity:  storageNotificationSeverity(severity),
		State:     state,
		Params: map[string]string{
			"path":                     status.Path,
			"available_mb":             strconv.FormatUint(status.AvailableBytes/storageMegabyte, 10),
			"cleanup_result":           storageNotificationJSON(status.LastCleanupResults),
			"unavailable_capabilities": storageNotificationJSON(status.UnavailableCapabilities),
		},
	}
}

func storageNotificationSeverity(level StorageLevel) NotificationSeverity {
	switch level {
	case StorageLevelWarning:
		return SeverityWarning
	case StorageLevelCritical:
		return SeverityCritical
	case StorageLevelEmergency:
		return SeverityEmergency
	default:
		return SeverityInfo
	}
}

func storageNotificationJSON(value interface{}) string {
	payload, err := json.Marshal(value)
	if err != nil {
		return "[]"
	}
	return string(payload)
}

func cleanerSelected(name string, targets []string) bool {
	if len(targets) == 0 {
		return true
	}
	for _, target := range targets {
		target = strings.TrimSpace(target)
		if target != "" && (name == target || strings.HasPrefix(name, target+"_")) {
			return true
		}
	}
	return false
}

func (m *StorageMonitor) ValidateCleanupTargets(targets []string) error {
	for _, target := range targets {
		target = strings.TrimSpace(target)
		if target == "" {
			return fmt.Errorf("storage cleanup target must not be empty")
		}
		if isStorageCleanupCategory(target) {
			continue
		}
		matched := false
		for _, cleaner := range m.cleaners {
			if cleaner.Name() == target {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("unknown storage cleanup target %q", target)
		}
	}
	return nil
}

func isStorageCleanupCategory(target string) bool {
	switch StorageCapability(target) {
	case StorageCapabilityLLMHTTPLog, StorageCapabilityAudioArchive, StorageCapabilitySessionArchive, StorageCapabilityNotificationContext:
		return true
	default:
		return false
	}
}

func (m *StorageMonitor) sampleStatus(ctx context.Context, path string) (StorageMonitorStatus, error) {
	sample, err := m.sampler.Sample(ctx, path)
	if err != nil {
		return StorageMonitorStatus{}, fmt.Errorf("sample storage: %w", err)
	}
	used := uint64(0)
	if sample.TotalBytes >= sample.AvailableBytes {
		used = sample.TotalBytes - sample.AvailableBytes
	}
	percent := float64(0)
	if sample.TotalBytes > 0 {
		percent = float64(used) / float64(sample.TotalBytes) * 100
	}
	now := time.Now()
	return StorageMonitorStatus{
		Path:           path,
		TotalBytes:     sample.TotalBytes,
		UsedBytes:      used,
		AvailableBytes: sample.AvailableBytes,
		PercentUsed:    percent,
		Level:          m.levelForAvailable(sample.AvailableBytes),
		CheckedAt:      now,
	}, nil
}

func (m *StorageMonitor) levelForAvailable(availableBytes uint64) StorageLevel {
	switch {
	case availableBytes <= m.config.EmergencyThresholdMB*storageMegabyte:
		return StorageLevelEmergency
	case availableBytes <= m.config.CriticalThresholdMB*storageMegabyte:
		return StorageLevelCritical
	case availableBytes <= m.config.WarningThresholdMB*storageMegabyte:
		return StorageLevelWarning
	default:
		return StorageLevelNormal
	}
}

func (m *StorageMonitor) applyRecoveryHysteresis(previous StorageLevel, availableBytes uint64, raw StorageLevel) StorageLevel {
	if previous == "" || previous == StorageLevelNormal || storageLevelRank(raw) >= storageLevelRank(previous) {
		return raw
	}
	var thresholdMB uint64
	switch previous {
	case StorageLevelWarning:
		thresholdMB = m.config.WarningThresholdMB
	case StorageLevelCritical:
		thresholdMB = m.config.CriticalThresholdMB
	case StorageLevelEmergency:
		thresholdMB = m.config.EmergencyThresholdMB
	default:
		return raw
	}
	if availableBytes <= (thresholdMB+m.config.RecoveryHysteresisMB)*storageMegabyte {
		return previous
	}
	return raw
}

func storageLevelRank(level StorageLevel) int {
	switch level {
	case StorageLevelWarning:
		return 1
	case StorageLevelCritical:
		return 2
	case StorageLevelEmergency:
		return 3
	default:
		return 0
	}
}

func (m *StorageMonitor) unavailableCapabilities(level StorageLevel) []StorageCapability {
	if level != StorageLevelCritical && level != StorageLevelEmergency {
		return nil
	}
	capabilities := make([]StorageCapability, 0, 5)
	if m.config.DegradedMode.DisableLLMHTTPLog {
		capabilities = append(capabilities, StorageCapabilityLLMHTTPLog)
	}
	if m.config.DegradedMode.DisableAudioArchive {
		capabilities = append(capabilities, StorageCapabilityAudioArchive)
	}
	if m.config.DegradedMode.DisableSessionArchive {
		capabilities = append(capabilities, StorageCapabilitySessionArchive)
	}
	capabilities = append(capabilities, StorageCapabilitySessionPersistence)
	capabilities = append(capabilities, StorageCapabilityNotificationContext)
	return capabilities
}

func (m *StorageMonitor) Start() error {
	m.startMu.Lock()
	if m.started {
		m.startMu.Unlock()
		return nil
	}
	m.started = true
	m.startMu.Unlock()

	m.checkMu.Lock()
	enabled := m.config.Enabled
	m.checkMu.Unlock()
	var initialErr error
	if enabled {
		_, initialErr = m.CheckAndRemediate(m.ctx, StorageCheckRequest{Reason: CheckReasonStartup})
	} else {
		initialErr = m.clearLevelState()
	}
	m.wg.Add(1)
	go m.monitorLoop()
	return initialErr
}

func (m *StorageMonitor) monitorLoop() {
	defer m.wg.Done()
	intervalForConfig := func() time.Duration {
		m.checkMu.Lock()
		defer m.checkMu.Unlock()
		interval := time.Duration(m.config.CheckIntervalSeconds) * time.Second
		if interval <= 0 {
			interval = 5 * time.Minute
		}
		return interval
	}
	interval := intervalForConfig()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.reconfigured:
			ticker.Reset(intervalForConfig())
			_, _ = m.checkIfEnabled()
		case <-ticker.C:
			if _, err := m.checkIfEnabled(); err != nil && m.logger != nil {
				m.logger.Warn("storage monitor periodic check failed: %v", err)
			}
		}
	}
}

func (m *StorageMonitor) Stop() {
	m.cancel()
	m.wg.Wait()
	if err := m.clearLevelState(); err != nil && m.logger != nil {
		m.logger.Warn("storage_monitor: clear level state failed: %v", err)
	}
}

func (m *StorageMonitor) SetVoiceNotificationSink(notifier VoiceNotificationSink) {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	m.notifier = notifier
}

// SetLevelStatePath publishes the final storage level for deployment-side guards.
func (m *StorageMonitor) SetLevelStatePath(path string) {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	m.levelStatePath = strings.TrimSpace(path)
}

func (m *StorageMonitor) publishLevelState(level StorageLevel) {
	path := m.levelStatePath
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		if m.logger != nil {
			m.logger.Warn("storage_monitor: create level state directory failed: %v", err)
		}
		return
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(string(level)+"\n"), 0o644); err != nil {
		if m.logger != nil {
			m.logger.Warn("storage_monitor: write level state failed: %v", err)
		}
		return
	}
	if err := os.Rename(tmpPath, path); err != nil && m.logger != nil {
		m.logger.Warn("storage_monitor: publish level state failed: %v", err)
	}
}

func (m *StorageMonitor) clearLevelState() error {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	return m.clearLevelStateLocked()
}

func (m *StorageMonitor) clearLevelStateLocked() error {
	if m.levelStatePath == "" {
		return nil
	}
	for _, path := range []string{m.levelStatePath, m.levelStatePath + ".tmp"} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove storage level state %q: %w", path, err)
		}
	}
	return nil
}

func (m *StorageMonitor) ForceCleanup(path string) error {
	m.checkMu.Lock()
	rootPath := m.config.RootPath
	m.checkMu.Unlock()
	if strings.TrimSpace(path) != "" && path != rootPath {
		return fmt.Errorf("storage monitor only manages %q", rootPath)
	}
	_, err := m.CheckAndRemediate(context.Background(), StorageCheckRequest{Reason: CheckReasonManual, Force: true})
	return err
}

func (m *StorageMonitor) AllowWrite(capability StorageCapability) bool {
	status := m.Status()
	for _, unavailable := range status.UnavailableCapabilities {
		if unavailable == capability {
			return false
		}
	}
	return true
}

// HandleWriteError schedules an immediate remediation check for storage exhaustion or write protection.
func (m *StorageMonitor) HandleWriteError(err error) bool {
	if m == nil || (!errors.Is(err, syscall.ENOSPC) && !errors.Is(err, syscall.EROFS)) {
		return false
	}
	m.writeCheckMu.Lock()
	if m.writeCheckPending {
		m.writeCheckMu.Unlock()
		return true
	}
	m.writeCheckPending = true
	m.writeCheckMu.Unlock()
	go func() {
		defer func() {
			m.writeCheckMu.Lock()
			m.writeCheckPending = false
			m.writeCheckMu.Unlock()
		}()
		_, _ = m.CheckAndRemediate(context.Background(), StorageCheckRequest{Reason: CheckReasonWrite})
	}()
	return true
}

// Reconfigure preserves the write gate and all consumers of this monitor.
func (m *StorageMonitor) Reconfigure(cfg StorageMonitorConfig, cleaners []StorageCleaner) {
	m.checkMu.Lock()
	m.config = cfg
	m.cleaners = append([]StorageCleaner(nil), cleaners...)
	m.checkMu.Unlock()
	select {
	case m.reconfigured <- struct{}{}:
	default:
	}
}

func (m *StorageMonitor) checkIfEnabled() (StorageMonitorStatus, error) {
	return m.CheckAndRemediate(m.ctx, StorageCheckRequest{Reason: CheckReasonPeriodic})
}
