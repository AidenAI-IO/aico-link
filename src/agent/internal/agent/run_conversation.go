package agent

import (
	"context"
	"fmt"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agenttask"
	langtools "github.com/tmc/langchaingo/tools"
)

// runConversation is the transcript a run appends to: the conversation of
// the Runtime executing it. The user agent and each Worker execution session
// have their own Runtime and therefore their own conversation.
type runConversation struct {
	manager *contextmanager.ContextManager
	// done settles the conversation after the run. Nil means nothing to do.
	done func(runErr error) error
}

func (c runConversation) finish(runErr error) error {
	if c.done == nil {
		return nil
	}
	return c.done(runErr)
}

// openExecutionConversation prepares this Runtime's conversation: it settles
// an offline model change, recovers an interrupted run, applies a pending
// rotation or system prompt refresh, restores the conversation a schedule or
// a paused task continues, starts a fresh task conversation, and brings the
// user profile up to date. A Worker carries its own system prompt; the user
// profile reaches it in its first state message instead.
func (r *Runtime) openExecutionConversation(ctx context.Context, req RunRequest, cfg Config, systemPrompt, userProfile string, profileErr error) (runConversation, error) {
	folder := r.executionSessionFolder()
	// At startup, settle an offline model change before interrupted-run
	// recovery loads the previous conversation. Recovery then sees the new
	// conversation as current and only marks the interruption in the old
	// transcript, as it does after history is cleared.
	startup := r.contextManager == nil
	if startup {
		if r.userController != nil {
			if err := portableUserContext(folder); err != nil {
				return runConversation{}, err
			}
		}
		if err := startConversationForIdentity(folder, r.conversationIdentity(), systemPrompt); err != nil {
			return runConversation{}, err
		}
	}
	if recovered, err := recoverPendingBackendRunManager(folder, r.contextManager); err != nil {
		return runConversation{}, err
	} else if recovered != nil {
		if recovered != r.contextManager {
			recovered.AddAppendMessageHook(r.stateHookFor(recovered))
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
	switch {
	case req.ResumeSessionID != "":
		// Scheduled work continues the latest revision of the conversation it
		// was created in. A history clear breaks that lineage and fails it.
		if err := restoreTaskConversation(ctx, r.contextManager, req.ResumeSessionID, r.sessionChunkWriter()); err != nil {
			return runConversation{}, fmt.Errorf("restore scheduled task conversation: %w", err)
		}
	case req.TaskConversationID != "":
		if err := restoreTaskConversation(ctx, r.contextManager, req.TaskConversationID, r.sessionChunkWriter()); err != nil {
			return runConversation{}, fmt.Errorf("restore task conversation: %w", err)
		}
	case req.FreshConversation:
		if err := startTaskConversation(ctx, r.contextManager, r.sessionChunkWriter()); err != nil {
			return runConversation{}, fmt.Errorf("start task conversation: %w", err)
		}
	}
	if err := recordConversationIdentity(folder, r.conversationIdentity()); err != nil {
		return runConversation{}, err
	}
	r.configPromptRefresh.Store(false)
	// The profile only enriches the prompt, so a read or refresh failure keeps
	// the section the session already carries instead of failing the run.
	if profileErr == nil && req.Worker == nil {
		if err := r.applyMemoryDocsProfile(userProfile); err != nil && r.logger != nil {
			r.logger.Warn("[memory] refresh user profile section failed: %v", err)
		}
	}
	manager := r.contextManager
	conversation := runConversation{manager: manager}
	if req.OnTaskConversationComplete != nil {
		conversation.done = func(error) error {
			req.OnTaskConversationComplete(manager.GetSessionID())
			return nil
		}
	}
	return conversation, nil
}

// runTools resolves the tools a run exposes. A Worker gets the tools its task
// names, or the catalog current when it runs if the task names none. The user
// agent gets its focused foreground tools; a Runtime without one gets every
// registered tool. ConAct tools are created with the device session, so a
// Worker's ConAct names are returned separately; nil exposes all run-local
// ConAct tools. A named ConAct tool is unavailable while ConAct is off.
func (r *Runtime) runTools(worker *agenttask.Request) ([]langtools.Tool, []string, error) {
	if worker != nil && len(worker.Tools) == 0 {
		return r.availableTools(), nil, nil
	}
	if worker == nil {
		if r.userController != nil {
			r.userConfigMu.RLock()
			defer r.userConfigMu.RUnlock()
			return append([]langtools.Tool{}, r.foregroundTools...), nil, nil
		}
		return r.availableTools(), nil, nil
	}
	var defs []agenttask.Tool
	conact := []string{}
	for _, tool := range worker.Tools {
		switch tool.Name() {
		case conactFold, conactSearch, conactGoto:
			if tool.Implementation == nil {
				if !r.ConfigSnapshot().supportsConact() {
					return nil, nil, fmt.Errorf("worker tool %q is unavailable", tool.Name())
				}
				conact = append(conact, tool.Name())
				continue
			}
		}
		defs = append(defs, tool)
	}
	tools, err := resolveWorkerTools(defs, r.availableTools())
	return tools, conact, err
}
