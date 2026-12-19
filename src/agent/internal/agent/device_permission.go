package agent

import (
	"context"
	"sync"
)

// devicePermission serializes workflows, not individual device commands.
// A non-nil done channel represents ownership, even for a Classic turn
// that has no task ID. The owner and channel change under the same lock.
type devicePermission struct {
	mu     sync.Mutex
	done   chan struct{}
	taskID string
}

// workerActive is a display hint only. Input still has to acquire permission
// because the owner can change between showing a frame and receiving a click.
func (p *devicePermission) workerActive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.taskID != ""
}

func (p *devicePermission) tryAcquire(taskID string) (release func(), busy <-chan struct{}, owner string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done != nil {
		return nil, p.done, p.taskID
	}
	p.done = make(chan struct{})
	p.taskID = taskID
	return p.release, nil, ""
}

func (p *devicePermission) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	close(p.done)
	p.done, p.taskID = nil, ""
}

func (p *devicePermission) acquire(ctx context.Context, taskID string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, busy, _ := p.tryAcquire(taskID)
		if release != nil {
			return release, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-busy:
		}
	}
}

type classicDeviceLeaseKey struct{}

type classicDeviceLease struct {
	permission *devicePermission
	unlock     func()
}

// Device CLI callbacks for a shell are serialized and joined before the tool
// returns. The foreground loop executes tool calls sequentially.
func (l *classicDeviceLease) held() bool {
	return l != nil && l.unlock != nil
}

func (l *classicDeviceLease) enter() *ToolError {
	if l.held() {
		return nil
	}
	unlock, _, owner := l.permission.tryAcquire("")
	if unlock == nil {
		message := "device_busy: device is in use"
		var details map[string]any
		if owner != "" {
			message = "device_busy: device is in use by task " + owner
			details = map[string]any{"task_id": owner}
		}
		return NewToolErrorWithDetails(CodeDeviceBusy, message, details)
	}
	l.unlock = unlock
	return nil
}

func (l *classicDeviceLease) release() {
	if l.held() {
		l.unlock()
		l.unlock = nil
	}
}
