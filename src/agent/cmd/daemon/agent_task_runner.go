package main

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/stream"
)

// attachDeliveryQueue opens the persisted realtime event queue for tasks and
// restores actions that were waiting for the user when the process stopped.
func attachDeliveryQueue(tasks *agenttask.Manager, configDir string) error {
	queue, err := eventqueue.Open(agentpath.RealtimeEventQueueFile(configDir))
	if err != nil {
		return fmt.Errorf("open event queue: %w", err)
	}
	if err := tasks.SetDeliveryQueue(queue); err != nil {
		return fmt.Errorf("restore waiting actions: %w", err)
	}
	return nil
}

// workerRuntime executes each dequeued task with the resources supplied by its producer.
type workerRuntime interface {
	Run(context.Context, agent.RunRequest) (agent.RunResult, error)
}

// runtimeAgentTaskRunner adapts the legacy agent Runtime to the narrow
// orchestration boundary owned by internal/agenttask.
type runtimeAgentTaskRunner struct {
	runtime workerRuntime
	// activity shows each task's steps on the phone's Live Activity; nil
	// leaves it alone.
	activity      *agent.BackgroundTaskActivity
	pausedFolders *sync.Map
}

func newRealtimeAgentTaskManager(cfg agent.Config, runtime *agent.Runtime, activity *agent.BackgroundTaskActivity) *agenttask.Manager {
	if !cfg.UseBackendAgentEffective() {
		return nil
	}
	return newAgentTaskManager(runtime, activity)
}

func newAgentTaskManager(runtime *agent.Runtime, activity *agent.BackgroundTaskActivity) *agenttask.Manager {
	var worker workerRuntime
	if runtime != nil {
		worker = runtime
	}
	pausedFolders := &sync.Map{}
	runner := runtimeAgentTaskRunner{runtime: worker, activity: activity, pausedFolders: pausedFolders}
	var manager *agenttask.Manager
	if runtime == nil {
		manager = agenttask.NewManager(runner)
	} else {
		manager = runtime.TaskManager()
		manager.SetRunner(runner)
	}
	manager.SetLifecycleObserver(func(task agenttask.Task, phase string) {
		if phase == "terminal" && runtime != nil {
			if folder, ok := pausedFolders.LoadAndDelete(task.ID); ok {
				if name, ok := folder.(string); ok && name != "" {
					runtime.CleanupGUIConversation(name)
				}
			}
			if task.Kind == agenttask.KindRecap {
				runtime.WakeMemoryMaintenance()
			}
		}
		if activity != nil {
			activity.Observe(task, phase)
		}
	})
	return manager
}

// guiConversationValidator reports whether a paused GUI task's private
// conversation still exists. Clearing history removes it.
type guiConversationValidator interface {
	ValidateGUIConversation(folder string) error
}

// ValidateBackendContext binds a recovered or confirmed user action to the
// GUI worker conversation that requested it.
func (r runtimeAgentTaskRunner) ValidateBackendContext(folder string) error {
	if validator, ok := r.runtime.(guiConversationValidator); ok {
		return validator.ValidateGUIConversation(folder)
	}
	return nil
}

func (r runtimeAgentTaskRunner) Run(ctx context.Context, task agenttask.Task, input string) (string, error) {
	if r.runtime == nil {
		return "", errors.New("worker runtime is unavailable")
	}
	conversationFolder, recordFolder := agenttask.ConversationFromContext(ctx)
	prompt := agent.WorkerUserMessage(task.Prompt, input)
	if task.Kind == agenttask.KindGUI && conversationFolder != "" {
		prompt = input
	}
	// Run events advance the task's Live Activity step; the manager's
	// lifecycle observer starts and settles it.
	taskID := task.ID
	if observation, ok := agenttask.TaskObservationFromContext(ctx); ok && observation.Task.ID != "" {
		taskID = observation.Task.ID
	}
	var actionHandler agent.UserActionHandler
	if handler := agenttask.UserActionPublisherFromContext(ctx); handler != nil {
		actionHandler = func(_ context.Context, req agent.HumanHandoffRequest) error {
			return handler(agenttask.UserAction{Reason: req.Reason, Details: req.Details, SuggestedAction: req.SuggestedAction, BackendSessionID: req.ConversationID})
		}
	}
	var onConversationComplete func(string)
	if task.Kind == agenttask.KindGUI && (recordFolder != nil || r.pausedFolders != nil) {
		onConversationComplete = func(folder string) {
			if recordFolder != nil {
				recordFolder(folder)
			}
			if r.pausedFolders != nil && taskID != "" && folder != "" {
				r.pausedFolders.Store(taskID, folder)
			}
		}
	}
	request := agent.RunRequest{
		WaitForIdle:                true,
		Input:                      prompt,
		Turn:                       agent.NewTextTurnInput(prompt, nil),
		AsyncEpisodeMaintenance:    true,
		UserActionHandler:          actionHandler,
		TaskConversationID:         conversationFolder,
		OnTaskConversationComplete: onConversationComplete,
		// A new worker: its context is only the task system prompt and this
		// user message. The shared backend conversation is left untouched.
		Worker: &task.Request,
	}
	if observation, ok := agenttask.TaskObservationFromContext(ctx); ok {
		request.StreamScope = stream.EventScope{TaskID: observation.Task.ID}
		request.TaskCreatedAt = observation.Task.CreatedAt
		if observation.StreamSink != nil {
			request.StreamSink = &backendCollaborationSink{sink: observation.StreamSink, taskContext: ctx}
		}
	}
	var suppliedMu sync.Mutex
	var suppliedSteer agenttask.SteerMessage
	// Successful tool results, so a cancelled run can report effects it
	// already produced instead of an empty result.
	var completed []agenttask.CompletedStep
	if provider := agenttask.SteerProviderFromContext(ctx); provider != nil {
		request.SteerProvider = func(ctx context.Context) (agent.RunSteerMessage, bool) {
			message, ok := provider(ctx)
			if !ok {
				return agent.RunSteerMessage{}, false
			}
			suppliedMu.Lock()
			suppliedSteer = message
			suppliedMu.Unlock()
			return agent.RunSteerMessage{
				ID:        message.ID,
				Content:   message.Content,
				Timestamp: message.Timestamp,
			}, true
		}
	}
	acknowledge := agenttask.SteerAcknowledgerFromContext(ctx)
	recordStep := agenttask.StepRecorderFromContext(ctx)
	request.EventHandler = func(event agent.RunEvent) {
		r.activity.Event(taskID, event)
		if recordStep != nil {
			if step, ok := agent.TaskTimelineStep(event); ok {
				recordStep(step)
			}
		}
		switch event.Type {
		case "tool_result":
			if !event.IsError {
				// The summary reports which steps already took effect. Private
				// phone data is left out: it also reaches the task timeline.
				output := event.Content
				if agent.PrivateToolOutput(event.ToolName) {
					output = ""
				}
				suppliedMu.Lock()
				completed = append(completed, agenttask.CompletedStep{
					Tool: event.ToolName, Input: event.ToolInput, Output: output})
				suppliedMu.Unlock()
			}
		case "steer":
			if acknowledge == nil {
				return
			}
			suppliedMu.Lock()
			message := suppliedSteer
			suppliedMu.Unlock()
			if message.ID != "" {
				acknowledge(message)
			}
		}
	}
	request.LiveActivityEventHandler = func(event agent.RunEvent) { r.activity.Event(taskID, event) }
	request.SteerInterrupt = agenttask.SteerInterruptFromContext(ctx)
	result, err := r.runtime.Run(ctx, request)
	if err != nil && ctx.Err() != nil {
		suppliedMu.Lock()
		defer suppliedMu.Unlock()
		return agenttask.CancelledResult(completed), err
	}
	return result.Output, err
}

type backendCollaborationSink struct {
	sink        stream.EventSink
	taskContext context.Context
	mu          sync.Mutex
	episodeID   string
}

func (s *backendCollaborationSink) Emit(ctx context.Context, event stream.Event) error {
	observation, _ := agenttask.TaskObservationFromContext(s.taskContext)
	s.mu.Lock()
	defer s.mu.Unlock()
	if event.Kind == stream.EventRunStarted {
		if payload, ok := event.Payload.(map[string]string); ok {
			s.episodeID = payload["episode_id"]
		}
	}
	event.Collaboration = &stream.Collaboration{Version: 1, Actor: "backend",
		GoalRevision: observation.GoalRevision, AppliedRevision: observation.AppliedRevision,
		EpisodeID: s.episodeID}
	return s.sink.Emit(ctx, event)
}
