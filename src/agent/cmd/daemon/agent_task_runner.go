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

// attachDeliveryQueue opens the persisted realtime event queue for task results.
func attachDeliveryQueue(tasks *agenttask.Manager, configDir string) error {
	queue, err := eventqueue.Open(agentpath.RealtimeEventQueueFile(configDir))
	if err != nil {
		return fmt.Errorf("open event queue: %w", err)
	}
	if err := tasks.SetDeliveryQueue(queue); err != nil {
		return fmt.Errorf("attach task delivery queue: %w", err)
	}
	return nil
}

// workerRuntime executes each dequeued task as a Worker.
type workerRuntime interface {
	RunWorker(context.Context, string, agent.RunRequest) (agent.RunResult, error)
}

// runtimeAgentTaskRunner adapts Worker execution to the narrow
// orchestration boundary owned by internal/agenttask.
type runtimeAgentTaskRunner struct {
	runtime workerRuntime
	// activity shows each task's steps on the phone's Live Activity; nil
	// leaves it alone.
	activity *agent.BackgroundTaskActivity
}

// newAgentTaskManager attaches the daemon's Worker execution and activity
// reporting to the runtime's process-lifetime task manager, which memory
// maintenance also uses for its recap tasks. It is never replaced or closed
// while the runtime lives.
func newAgentTaskManager(runtime *agent.Runtime, server *agent.Server) *agenttask.Manager {
	var worker workerRuntime
	if runtime != nil {
		worker = runtime
	}
	activity := server.BackgroundTaskActivity()
	runner := runtimeAgentTaskRunner{runtime: worker, activity: activity}
	var manager *agenttask.Manager
	if runtime == nil {
		manager = agenttask.NewManager(runner)
	} else {
		manager = runtime.TaskManager()
		manager.SetRunner(runner)
	}
	manager.SetLifecycleObserver(func(task agenttask.Task, phase string) {
		if server != nil {
			server.ObserveTaskCard(task, phase)
		}
		activity.Observe(task, phase)
		if runtime != nil && phase == "terminal" {
			runtime.FinishWorker(task.ID)
			if task.Kind == agenttask.KindRecap {
				runtime.WakeMemoryMaintenance()
			}
		}
	})
	return manager
}

func (r runtimeAgentTaskRunner) Run(ctx context.Context, task agenttask.Task, input string) (string, error) {
	if r.runtime == nil {
		return "", errors.New("worker runtime is unavailable")
	}
	// Run events advance the task's Live Activity step; the manager's
	// lifecycle observer starts and settles it.
	taskID := task.ID
	if observation, ok := agenttask.TaskObservationFromContext(ctx); ok && observation.Task.ID != "" {
		taskID = observation.Task.ID
	}
	request := agent.RunRequest{
		WaitForIdle:             true,
		Input:                   input,
		Turn:                    agent.NewTextTurnInput(input, nil),
		AsyncEpisodeMaintenance: true,
		Worker:                  &task.Request,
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
	recordCompleted := agenttask.CompletedStepRecorderFromContext(ctx)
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
				if recordCompleted != nil {
					// Only the task's own rerun reads this, so it keeps private
					// output such as the id of a created event.
					recordCompleted(agenttask.CompletedStep{
						Tool: event.ToolName, Input: event.ToolInput, Output: event.Content})
				}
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
	result, err := r.runtime.RunWorker(ctx, taskID, request)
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
