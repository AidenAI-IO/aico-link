package agent

import (
	"strings"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/realtimevoice"
)

// RealtimeUserMessage builds the stored form of a typed realtime message. It is
// the form Classic chat stores, so both modes share one conversation.
func RealtimeUserMessage(manager *contextmanager.ContextManager, input string, attachments []InputAttachment) messages.Message {
	return userMessageFromInput(manager, input, attachments)
}

// RealtimeChatInput returns what the voice model receives for a typed message.
// A model that accepts images gets them; any other model gets their paths and
// is told to delegate, because it would otherwise answer without seeing them.
func RealtimeChatInput(input string, attachments []InputAttachment, acceptsImages bool) (string, []realtimevoice.Image) {
	text := attachmentAwarePrompt(input, attachments, nil)
	var images []realtimevoice.Image
	var workerPaths []string
	unsaved := false
	for _, attachment := range attachments {
		if attachment.Kind == AttachmentKindImage && acceptsImages && len(attachment.Data) > 0 {
			images = append(images, realtimevoice.Image{MIMEType: attachmentMIMETypeOrDefault(attachment), Data: attachment.Data})
			continue
		}
		if attachment.Path == "" {
			unsaved = true
		} else {
			workerPaths = append(workerPaths, attachment.Path)
		}
	}
	var notes []string
	if len(workerPaths) > 0 {
		notes = append(notes, "If the request depends on any of the following files, delegate now with the request and the relevant paths. You cannot see their content. Do not guess.\n- "+strings.Join(workerPaths, "\n- "))
	}
	if unsaved {
		notes = append(notes, "An image without a path could not be saved, so nobody can open it. Ask the user to send it again.")
	}
	if len(notes) > 0 {
		text += "\n\n[" + strings.Join(notes, " ") + "]"
	}
	return text, images
}

// RealtimeDelegationAttachments lists the attachments a Worker can open.
func RealtimeDelegationAttachments(attachments []InputAttachment) []realtimevoice.DelegationAttachment {
	var files []realtimevoice.DelegationAttachment
	for _, attachment := range attachments {
		if attachment.Path != "" {
			files = append(files, realtimevoice.DelegationAttachment{Path: attachment.Path, MIMEType: attachment.MIMEType})
		}
	}
	return files
}
