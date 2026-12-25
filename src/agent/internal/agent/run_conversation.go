package agent

import (
	"context"
	"fmt"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agenttask"
	langtools "github.com/tmc/langchaingo/tools"
)

// openExecutionConversation prepares this Runtime's conversation: it settles
// an offline model change, recovers an interrupted run, applies a pending
// rotation or system prompt refresh and brings the user profile up to date.
// Only scheduled work needs an explicit anchor. Each GUI Worker already
// has its own Runtime and keeps its conversation across goal revisions.
func (r *Runtime) openExecutionConversation(ctx context.Context, req RunRequest, cfg Config, systemPrompt, userProfile string, profileErr error) (*contextmanager.ContextManager, error) {
	folder := r.executionSessionFolder()
	// At startup, settle an offline model change before interrupted-run
	// recovery loads the previous conversation. Recovery then sees the new
	// conversation as current and only marks the interruption in the old
	// transcript, as it does after history is cleared.
	startup := r.contextManager == nil
	if startup {
		if r.userController != nil {
			if err := portableUserContext(folder); err != nil {
				return nil, err
			}
		}
		if err := startConversationForIdentity(folder, r.conversationIdentity(), systemPrompt); err != nil {
			return nil, err
		}
	}
	if recovered, err := recoverPendingBackendRunManager(folder, r.contextManager); err != nil {
		return nil, err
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
			return nil, err
		}
		r.contextManager = manager
	}
	if r.configContextRotate.Load() && hadContextManager {
		candidate, err := contextmanager.NewContextManagerCandidate(folder, systemPrompt)
		if err != nil {
			return nil, err
		}
		if err := r.contextManager.Activate(candidate); err != nil {
			return nil, err
		}
	} else if (r.configPromptRefresh.Load() || startup) && hadContextManager {
		// A prompt setting saved since the last task, such as the response
		// locale or time zone, rewrites the system message and keeps the
		// conversation. At startup, a conversation supplied by interrupted-run
		// recovery skipped InitializeContextManager, and no live flag reports a
		// change saved while the Agent was stopped, so compare it here.
		if err := syncSessionSystemPrompt(r.contextManager, systemPrompt); err != nil {
			return nil, fmt.Errorf("refresh session system prompt: %w", err)
		}
	}
	r.configContextRotate.Store(false)
	switch {
	case req.ResumeSessionID != "":
		// Scheduled work continues the latest revision of the conversation it
		// was created in. A history clear breaks that lineage and fails it.
		if err := restoreTaskConversation(ctx, r.contextManager, req.ResumeSessionID, r.sessionChunkWriter()); err != nil {
			return nil, fmt.Errorf("restore scheduled task conversation: %w", err)
		}
	case req.FreshConversation:
		if err := startTaskConversation(ctx, r.contextManager, r.sessionChunkWriter()); err != nil {
			return nil, fmt.Errorf("start task conversation: %w", err)
		}
	}
	if err := recordConversationIdentity(folder, r.conversationIdentity()); err != nil {
		return nil, err
	}
	r.configPromptRefresh.Store(false)
	// The profile only enriches the prompt, so a read or refresh failure keeps
	// the section the session already carries instead of failing the run.
	if profileErr == nil && req.Worker == nil {
		if err := r.applyMemoryDocsProfile(userProfile); err != nil && r.logger != nil {
			r.logger.Warn("[memory] refresh user profile section failed: %v", err)
		}
	}
	return r.contextManager, nil
}

// runTools resolves the tools a run exposes. A Worker gets the tools its task
// names. Classic foreground runs and GUI Workers without named tools use the live
// runtime-filtered catalog. Realtime builds its own provider tool schemas.
// ConAct tools are created with the device session, so a
// Worker's ConAct names are returned separately; nil exposes all run-local
// ConAct tools. A named ConAct tool is unavailable while ConAct is off.
func (r *Runtime) runTools(worker *agenttask.Request) ([]langtools.Tool, []string, error) {
	if worker == nil || (worker.Kind != agenttask.KindBackground && len(worker.Tools) == 0) {
		tools := r.availableTools()
		if worker == nil && r.userController != nil {
			r.userConfigMu.RLock()
			tools = append(tools, r.classicTaskTools...)
			r.userConfigMu.RUnlock()
		}
		return tools, nil, nil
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
