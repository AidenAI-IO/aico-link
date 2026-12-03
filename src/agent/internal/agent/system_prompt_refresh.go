package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
)

// userProfileSectionHeader opens the section of the system message that lists
// the user's saved profile, preference, and rule memories. The section is
// always the last part of the system message so it can be replaced without
// rebuilding the rest of the prompt, whose skills have their own refresh
// path.
const userProfileSectionHeader = "\n\n## User profile\n" +
	"The user saved these profile entries, preferences, and rules. Apply them whenever relevant without asking again. " +
	"The user's words in this conversation take precedence. This list is partial: facts and sensitive memories are never listed here, so use recall_memory for anything else the user may have saved.\n"

// userMemoryDocsSectionHeader replaces userProfileSectionHeader when memory
// documents are on. The documents are the consolidated memory of the user, so
// the model answers from them instead of trusting an empty recall result.
const userMemoryDocsSectionHeader = "\n\n## User profile\n" +
	"These documents are what you remember about the user, kept up to date across conversations. Answer from them directly whenever they cover the question. " +
	"recall_memory only searches older saved records and notification facts; an empty result there does not mean the user never told you, so rely on these documents first. " +
	"For what was said in earlier conversations, such as codes, names, or details from an earlier session, use recall_session_chunks. " +
	"Sensitive memories are not listed here; use recall_memory for those. " +
	"When the user changes or corrects something listed here, call save_memory with the new statement and pass the old line, copied as shown, as replaces_id, so the old line is removed.\n"

// currentUserProfileSectionHeader returns the header for the active memory mode.
func currentUserProfileSectionHeader() string {
	if memoryDocsEnabled() {
		return userMemoryDocsSectionHeader
	}
	return userProfileSectionHeader
}

// userProfileSectionStart returns where either profile section header begins
// in systemMessage and its length, or -1.
func userProfileSectionStart(systemMessage string) (int, int) {
	for _, header := range []string{userProfileSectionHeader, userMemoryDocsSectionHeader} {
		if index := strings.Index(systemMessage, header); index >= 0 {
			return index, len(header)
		}
	}
	return -1, 0
}

// withUserProfileSection returns the system message with its user profile
// section replaced by profile, or removed when profile is empty.
func withUserProfileSection(systemMessage, profile string) string {
	if index, _ := userProfileSectionStart(systemMessage); index >= 0 {
		systemMessage = systemMessage[:index]
	}
	if profile = strings.TrimSpace(profile); profile == "" {
		return systemMessage
	}
	return systemMessage + currentUserProfileSectionHeader() + profile
}

// WithUserProfileSection appends the user profile section to a prompt that
// has none, such as the realtime voice instructions, using the same section the
// backend system prompt carries.
func WithUserProfileSection(prompt, profile string) string {
	return withUserProfileSection(prompt, profile)
}

// SyncUserProfileSection makes the conversation's system message carry the
// user profile section of prompt, the instructions a realtime session was
// opened with. Prompts that differ only in that section compare equal, so
// without this the stored record would keep an outdated profile.
func SyncUserProfileSection(manager *contextmanager.ContextManager, prompt string) error {
	return refreshUserProfileSection(manager, userProfileSection(prompt))
}

// userProfileSection returns the profile entries carried by systemMessage.
func userProfileSection(systemMessage string) string {
	if index, length := userProfileSectionStart(systemMessage); index >= 0 {
		return systemMessage[index+length:]
	}
	return ""
}

// refreshUserProfileSection rewrites the session's system message when the
// saved user profile differs from the one it carries, for example after the
// user saved, changed, or forgot a profile memory. The conversation continues
// in a new revision, the same way context compaction rewrites it, so the old
// transcript stays on disk and scheduled tasks keep following the session
// lineage. An unchanged profile leaves the session, and any provider prompt
// cache, untouched.
func refreshUserProfileSection(manager *contextmanager.ContextManager, profile string) error {
	if manager == nil {
		return nil
	}
	messageList, version := manager.MessageSnapshot()
	if len(messageList) == 0 || messageList[0].Role != messages.MessageRoleSystem {
		return nil
	}
	updated := withUserProfileSection(messageList[0].Content, profile)
	if updated == messageList[0].Content {
		return nil
	}
	messageList[0].Content = updated
	// A revision starts a fresh provider conversation; a Responses ID would
	// chain the rewritten transcript onto stale provider state.
	for i := range messageList {
		messageList[i].ResponsesResponseID = ""
	}
	candidate, err := contextmanager.NewContextManagerRevisionFromMessageListAtVersion(manager, messageList, version)
	if err != nil {
		return err
	}
	return manager.Activate(candidate)
}

// startTaskConversation gives a run a conversation of its own: a revision that
// keeps only the system message. The previous transcript stays on disk, and the
// revision links to it, so scheduled tasks created earlier still find their
// session through the lineage. A conversation that already holds only the
// system message is kept as is. Archive the removed turns before activation so
// the next task can recall their results without carrying them in every prompt.
func startTaskConversation(ctx context.Context, manager *contextmanager.ContextManager, writer *SessionChunkWriter) error {
	if manager == nil {
		return nil
	}
	messageList, version := manager.MessageSnapshot()
	if len(messageList) < 2 || messageList[0].Role != messages.MessageRoleSystem {
		return nil
	}
	if err := writer.WriteChunk(ctx, manager.GetSessionID(), messageList[1:], taskConversationSummary(messageList[1:])); err != nil {
		return fmt.Errorf("archive previous task: %w", err)
	}
	system := messageList[0]
	system.ResponsesResponseID = ""
	candidate, err := contextmanager.NewContextManagerRevisionFromMessageListAtVersion(manager, []messages.Message{system}, version)
	if err != nil {
		return err
	}
	return manager.Activate(candidate)
}

// Restore the suspended task's transcript, but keep the current session as the
// revision parent so schedules created by intervening tasks retain their lineage.
func restoreTaskConversation(ctx context.Context, manager *contextmanager.ContextManager, id string, writer *SessionChunkWriter) error {
	matches, err := manager.HasSessionAncestor(id)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("task session was cleared or replaced")
	}
	if manager.GetSessionID() == id {
		return nil
	}
	previous, err := contextmanager.LoadContextManagerFromSessionID(manager.GetSessionFolder(), id)
	if err != nil {
		return err
	}
	current, version := manager.MessageSnapshot()
	restored := previous.CloneMessageList()
	if len(current) == 0 || len(restored) == 0 || current[0].Role != messages.MessageRoleSystem || restored[0].Role != messages.MessageRoleSystem {
		return fmt.Errorf("task session has no system message")
	}
	// Settings may have changed while the task was paused.
	restored[0] = current[0]
	for i := range restored {
		restored[i].ResponsesResponseID = ""
	}
	if err := writer.WriteChunk(ctx, manager.GetSessionID(), current[1:], taskConversationSummary(current[1:])); err != nil {
		return fmt.Errorf("archive intervening task: %w", err)
	}
	candidate, err := contextmanager.NewContextManagerRevisionFromMessageListAtVersion(manager, restored, version)
	if err != nil {
		return err
	}
	return manager.Activate(candidate)
}

// Keep the task instructions, replies, compaction summaries, and interruption
// notices as recallable evidence. Tool traces and screenshots stay in the chunk
// file; they must not inflate the summary returned by recall_session_chunks.
// This uses the recorded text directly and does not make a summarization call.
func taskConversationSummary(messageList []messages.Message) string {
	var summary strings.Builder
	for _, message := range messageList {
		switch message.Role {
		case messages.MessageRoleUser, messages.MessageRoleAssistant, messages.MessageRoleNotice:
		default:
			continue
		}
		content := strings.TrimSpace(message.Content)
		if content == "" {
			continue
		}
		if !message.Timestamp.IsZero() {
			fmt.Fprintf(&summary, "[%s] ", message.Timestamp.Format(time.RFC3339))
		}
		fmt.Fprintf(&summary, "%s: %s\n", message.Role, content)
	}
	return strings.TrimSpace(summary.String())
}
