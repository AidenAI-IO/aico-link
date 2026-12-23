package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/feed"
	"aico-agent/internal/routines"
)

func proactiveFeedDir(cfg Config) string { return filepath.Join(cfg.ConfigDir, "feed") }

// StartProactiveFeed starts the proactive feed. Call it after the routines
// manager is prepared so the feed can wake the board from sleep.
func (r *Runtime) StartProactiveFeed() error {
	if r == nil {
		return nil
	}
	r.proactiveFeedMu.Lock()
	defer r.proactiveFeedMu.Unlock()
	if r.proactiveFeed != nil {
		return nil
	}
	cfg := r.ConfigSnapshot()
	if cfg.ConfigDir == "" {
		return errors.New("proactive feed requires a configured runtime directory")
	}
	plane, ok := r.memoryPlane.(*FilesystemMemoryPlane)
	if !ok || plane.longTerm == nil {
		return errors.New("proactive feed requires the filesystem memory plane")
	}
	dir := proactiveFeedDir(cfg)
	store, err := feed.Open(dir, time.Now)
	if err != nil {
		return err
	}
	service := newProactiveFeedService(dir, store)
	service.config = r.ConfigSnapshot
	service.logger = r.logger
	service.gate = plane.Foreground()
	temporary := NewLongTermMemoryStore(filepath.Join(plane.memoryDir, "temporary"), WithLifecycleDir(filepath.Join(plane.memoryDir, "lifecycle")))
	collector := func(cfg Config) feedCollector {
		// Material comes from the conversation the user speaks in, as for
		// memory documents.
		folder := agentpath.ContextManagerSessionFolder(cfg.ConfigDir)
		if r.userController != nil || cfg.InputModeOrDefault() == "realtime" {
			folder = agentpath.UserContextManagerSessionFolder(cfg.ConfigDir)
		}
		collector := feedCollector{
			folders: []string{folder}, docs: r.memoryDocStore(),
			longTerm: plane.longTerm, temporary: temporary,
			sources: cfg.ProactiveFeed.Sources, location: service.location(cfg),
		}
		if r.phoneBridge != nil {
			collector.phone = bridgeFeedReader{bridge: r.phoneBridge}
		}
		if r.routines != nil {
			collector.schedules = func() []routines.Routine {
				list, _ := r.routines.List()
				return list
			}
		}
		return collector
	}
	service.gather = func(ctx context.Context, cfg Config, req feedCollectRequest) (*feedMaterial, error) {
		return collector(cfg).collect(ctx, req)
	}
	service.phoneFor = func(ctx context.Context, cfg Config, item feed.Item, now time.Time, location *time.Location) map[string]feedPhoneSnapshot {
		return collector(cfg).refreshPhone(ctx, item, now, location)
	}
	service.phoneWanted = func(cfg Config, full bool) bool {
		return collector(cfg).wantsPhone(full)
	}
	service.sharing = func(cfg Config, item feed.Item) feedSharing { return collector(cfg).sharing(item) }
	service.evaluate = r.runFeedEvaluation
	service.refresh = r.runFeedRefresh
	if r.phoneBridge != nil {
		service.notifier = bridgeFeedNotifier{bridge: r.phoneBridge}
		service.phoneReported = func() bool { return r.phoneBridge.CompanionAppFacts().Current }
	}
	if r.routines != nil {
		service.system = r.routines
	}
	store.OnChange(r.proactiveFeedChanged)
	r.proactiveFeed = service
	service.start()
	return nil
}

// ProactiveFeed returns the running feed, or nil before it starts.
func (r *Runtime) ProactiveFeed() *proactiveFeedService {
	if r == nil {
		return nil
	}
	r.proactiveFeedMu.Lock()
	defer r.proactiveFeedMu.Unlock()
	return r.proactiveFeed
}

// OnProactiveFeedChange registers a listener for any change of the feed.
func (r *Runtime) OnProactiveFeedChange(fn func()) {
	if r == nil || fn == nil {
		return
	}
	r.proactiveFeedMu.Lock()
	r.proactiveFeedListeners = append(r.proactiveFeedListeners, fn)
	r.proactiveFeedMu.Unlock()
}

func (r *Runtime) proactiveFeedChanged() {
	r.proactiveFeedMu.Lock()
	listeners := slices.Clone(r.proactiveFeedListeners)
	r.proactiveFeedMu.Unlock()
	for _, fn := range listeners {
		fn()
	}
}

func (r *Runtime) stopProactiveFeed() {
	if service := r.ProactiveFeed(); service != nil {
		service.stop()
	}
}

// clearProactiveFeed clears the feed with the history. Without a running feed
// it removes the files directly.
func (r *Runtime) clearProactiveFeed() error {
	if service := r.ProactiveFeed(); service != nil {
		return service.Clear()
	}
	cfg := r.ConfigSnapshot()
	if cfg.ConfigDir == "" {
		return nil
	}
	if err := os.RemoveAll(proactiveFeedDir(cfg)); err != nil {
		return fmt.Errorf("clear proactive feed: %w", err)
	}
	return nil
}
