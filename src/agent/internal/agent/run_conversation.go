package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/routines"
	langtools "github.com/tmc/langchaingo/tools"
)

// runConversation is the transcript a device run appends to. The run reads
// and writes only manager, so a worker never touches the shared backend
// conversation.
type runConversation struct {
	manager *contextmanager.ContextManager
	// scope adds what tools need to know about this conversation to the run
	// context. Nil leaves the context unchanged.
	scope func(context.Context) context.Context
	// done settles the conversation after the run. Nil means nothing to do.
	done func(runErr error) error
}

func (c runConversation) ctx(ctx context.Context) context.Context {
	if c.scope == nil {
		return ctx
	}
	return c.scope(ctx)
}

func (c runConversation) finish(runErr error) error {
	if c.done == nil {
		return nil
	}
	return c.done(runErr)
}

// openForegroundConversation prepares the shared backend conversation: it
// settles an offline model change, recovers an interrupted run, applies a
// pending rotation or system prompt refresh, restores the conversation a
// scheduled task was created in, and brings the user profile up to date.
func (r *Runtime) openForegroundConversation(ctx context.Context, req RunRequest, cfg Config, systemPrompt, userProfile string, profileErr error) (runConversation, error) {
	folder := agentpath.ContextManagerSessionFolder(cfg.ConfigDir)
	// At startup, settle an offline model change before interrupted-run
	// recovery loads the previous conversation. Recovery then sees the new
	// conversation as current and only marks the interruption in the old
	// transcript, as it does after history is cleared.
	startup := r.contextManager == nil
	if startup {
		if err := startConversationForIdentity(folder, modelConversationIdentity(cfg.Model), systemPrompt); err != nil {
			return runConversation{}, err
		}
	}
	if recovered, err := recoverPendingBackendRunManager(folder, r.contextManager); err != nil {
		return runConversation{}, err
	} else if recovered != nil {
		if recovered != r.contextManager {
			recovered.AddAppendMessageHook(r.foregroundStateHook(recovered))
		}
		r.contextManager = recovered
	}

	// A model or provider change starts a new conversation at the next task
	// boundary, preserving the complete old transcript and its
	// provider-specific continuation metadata.
	hadContextManager := r.contextManager != nil
	if r.contextManager == nil {
		manager, err := r.initializeContextManager(cfg, systemPrompt)
		if err != nil {
			return runConversation{}, err
		}
		r.contextManager = manager
	}
	if r.configContextRotate.Load() && hadContextManager {
		candidate, err := contextmanager.NewContextManagerCandidate(folder, systemPrompt)
		if err != nil {
			return runConversation{}, err
		}
		if err := r.contextManager.Activate(candidate); err != nil {
			return runConversation{}, err
		}
	} else if (r.configPromptRefresh.Load() || startup) && hadContextManager {
		// A prompt setting saved since the last task, such as the response
		// locale or time zone, rewrites the system message and keeps the
		// conversation. At startup, a conversation supplied by interrupted-run
		// recovery skipped InitializeContextManager, and no live flag reports a
		// change saved while the Agent was stopped, so compare it here.
		if err := syncSessionSystemPrompt(r.contextManager, systemPrompt); err != nil {
			return runConversation{}, fmt.Errorf("refresh session system prompt: %w", err)
		}
	}
	r.configContextRotate.Store(false)
	// Scheduled work continues the latest revision of the conversation it was
	// created in. A history clear breaks that lineage and fails the run.
	if req.ResumeSessionID != "" {
		if err := restoreTaskConversation(ctx, r.contextManager, req.ResumeSessionID, r.sessionChunkWriter()); err != nil {
			return runConversation{}, fmt.Errorf("restore scheduled task conversation: %w", err)
		}
	}
	if err := recordConversationIdentity(folder, modelConversationIdentity(cfg.Model)); err != nil {
		return runConversation{}, err
	}
	r.configPromptRefresh.Store(false)
	// The profile only enriches the prompt, so a read or refresh failure keeps
	// the section the session already carries instead of failing the run.
	if profileErr == nil {
		if err := r.applyMemoryDocsProfile(userProfile); err != nil && r.logger != nil {
			r.logger.Warn("[memory] refresh user profile section failed: %v", err)
		}
	}
	return runConversation{manager: r.contextManager}, nil
}

// openGUIWorkerConversation opens a GUI worker's own transcript: a new one, the
// one a paused task resumes, or the one a scheduled occurrence continues.
// When the run ends the new messages are archived as a searchable chunk, and
// the transcript is kept while a user action or a schedule still needs it.
func (r *Runtime) openGUIWorkerConversation(ctx context.Context, req RunRequest, cfg Config, systemPrompt string) (runConversation, error) {
	writer := r.sessionChunkWriter()
	origin := routines.GUIOrigin{ModelIdentity: modelConversationIdentity(cfg.Model)}
	if req.guiOrigin != nil {
		if req.guiOrigin.ModelIdentity != origin.ModelIdentity || !safeRunSessionID(req.guiOrigin.Folder) {
			return runConversation{}, errors.New("scheduled GUI conversation was replaced; reschedule it in the current conversation")
		}
		origin = *req.guiOrigin
	} else {
		if safeRunSessionID(req.TaskConversationID) {
			origin.Folder = req.TaskConversationID
		}
		for _, tool := range req.Worker.Tools {
			if tool.Implementation == nil {
				origin.Tools = append(origin.Tools, tool.Name())
			}
		}
	}
	manager, err := writer.openGUIConversation(ctx, systemPrompt, origin.Folder)
	if err != nil {
		return runConversation{}, err
	}
	if req.ResumeSessionID != "" {
		matches, err := manager.HasSessionAncestor(req.ResumeSessionID)
		if err == nil && !matches {
			err = errors.New("scheduled task session was cleared or replaced; reschedule it in the current conversation")
		}
		if err != nil {
			return runConversation{}, errors.Join(err, writer.archiveGUIConversation(context.WithoutCancel(ctx), manager))
		}
	}
	manager.AddAppendMessageHook(r.workerStateHook(manager))
	resumed := origin.Folder != ""
	origin.Folder = filepath.Base(manager.GetSessionFolder())
	if resumed && req.guiOrigin == nil {
		// The paused task is running again; it re-marks the transcript if it
		// pauses once more.
		if err := releaseGUIConversation(manager.GetSessionFolder(), guiOwnerPaused); err != nil {
			return runConversation{}, errors.Join(err, writer.archiveGUIConversation(context.WithoutCancel(ctx), manager))
		}
	}
	if r.logger != nil {
		r.logger.Info("worker run: task=%s kind=%s conversation=%s resumed=%t scheduled=%t tools=%d",
			req.StreamScope.TaskID, req.Worker.Kind, origin.Folder, resumed, req.guiOrigin != nil, len(req.Worker.Tools))
	}
	var userActionRequested atomic.Bool
	return runConversation{
		manager: manager,
		scope: func(ctx context.Context) context.Context {
			if handler := userActionHandlerFromContext(ctx); handler != nil {
				ctx = WithUserActionHandler(ctx, func(hctx context.Context, handoff HumanHandoffRequest) error {
					// Mark ownership before the action is published, so neither a
					// crash nor a retried archive removes what the resume needs.
					if err := markGUIConversation(manager.GetSessionFolder(), guiOwnerPaused); err != nil {
						return err
					}
					userActionRequested.Store(true)
					handoff.ConversationID = origin.Folder
					return handler(hctx, handoff)
				})
			}
			// A schedule created in this run continues this transcript.
			return context.WithValue(ctx, guiScheduleContextKey{}, guiScheduleContext{manager: manager, origin: origin})
		},
		done: func(error) error {
			if userActionRequested.Load() && req.OnTaskConversationComplete != nil {
				req.OnTaskConversationComplete(origin.Folder)
			}
			// The device actions already ran, so a failed archive must not
			// turn the task into a failure and discard its answer. The pending
			// record stays, and the next GUI run retries the archive first.
			if err := writer.archiveGUIConversation(context.WithoutCancel(ctx), manager); err != nil && r.logger != nil {
				r.logger.Warn("[worker] archive GUI conversation %s failed; the next GUI run retries it: %v", origin.Folder, err)
			}
			return nil
		},
	}, nil
}

// runTools resolves the tools a device run exposes. The foreground agent gets
// every registered tool and all run-local ConAct tools (nil names). A GUI
// worker gets the tools its task names. ConAct tools are created with the
// device session, so their names are returned separately.
func (r *Runtime) runTools(worker *agenttask.Request) ([]langtools.Tool, []string, error) {
	registered := r.availableTools()
	if worker == nil {
		return registered, nil, nil
	}
	var defs []agenttask.Tool
	conact := []string{}
	for _, tool := range worker.Tools {
		switch tool.Name() {
		case conactFold, conactSearch, conactGoto:
			if tool.Implementation == nil {
				conact = append(conact, tool.Name())
				continue
			}
		}
		defs = append(defs, tool)
	}
	tools, err := resolveWorkerTools(defs, registered)
	return tools, conact, err
}

// ValidateGUIConversation reports whether a paused GUI task's private
// conversation can still be resumed. Clearing history removes it.
func (r *Runtime) ValidateGUIConversation(folder string) error {
	writer := r.sessionChunkWriter()
	if writer == nil || !safeRunSessionID(folder) {
		return errGUIConversationGone
	}
	id, err := contextmanager.ReadCurrentSessionID(filepath.Join(writer.sessionFolder, "gui-worker", folder))
	if err != nil || id == "" {
		return errGUIConversationGone
	}
	return nil
}

var errGUIConversationGone = errors.New("the conversation for this task was cleared or replaced; start the task again")
