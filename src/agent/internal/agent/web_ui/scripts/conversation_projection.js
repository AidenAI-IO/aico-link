// Generated from src/agent/webui/src/conversation/projection.ts. Run npm run build in src/agent/webui.
var AicoConversation = (function(exports) {
	Object.defineProperty(exports, Symbol.toStringTag, { value: "Module" });
	// src/conversation/projection.ts
	function normalizeType(type) {
		return type || "assistant";
	}
	function contextMarkerType(message) {
		return message.type === "notice" || message.role === "notice" ? "notice" : "state";
	}
	function messageIdentity(message = {}) {
		if (message.id) return message.id;
		const type = isContextMarkerMessage(message) ? contextMarkerType(message) : normalizeType(message.type);
		if (type === "assistant" && message.tool_text_key) return ["tool-text", message.tool_text_key].join("");
		const content = message.content || "";
		const requestId = message.request_id || "";
		if (requestId && (type === "tool_call" || type === "tool_result")) return [
			"request",
			requestId,
			type,
			message.tool_name || "",
			message.tool_input || "",
			content,
			message.timestamp || ""
		].join("");
		if (requestId && (type === "assistant" || type === "state" || type === "notice")) return [
			"request",
			requestId,
			type
		].join("");
		if (requestId && type === "user") return [
			"request",
			requestId,
			type,
			content
		].join("");
		const episodeId = message.episode_id || "";
		if (episodeId && type === "assistant") return [
			"episode",
			episodeId,
			type
		].join("");
		if (episodeId) return [
			"episode",
			episodeId,
			type,
			message.role || "",
			message.tool_name || "",
			message.tool_input || "",
			content,
			message.timestamp || ""
		].join("");
		return [
			"local",
			type,
			content,
			message.timestamp || ""
		].join("");
	}
	function isControlMessage(message) {
		return message.type === "todo_closed";
	}
	function assistantMessageForToolCall(message) {
		if (message.id || message.type !== "tool_call" || !message.content && !message.reasoning_content) return null;
		return {
			type: "assistant",
			request_id: message.request_id || "",
			episode_id: message.episode_id || "",
			tool_text_key: messageIdentity(message),
			content: message.content || "",
			reasoning_content: message.reasoning_content || "",
			source: message.source,
			timestamp: message.timestamp
		};
	}
	function isContextMarkerMessage(message = {}) {
		return message.type === "state" || message.type === "notice" || message.role === "state" || message.role === "notice";
	}
	function isToolMessage(message) {
		return message.type === "tool_call" || message.type === "tool_result";
	}
	function startsUserTurnContext(messages, index) {
		for (let at = index; at < messages.length; at++) if (!isContextMarkerMessage(messages[at])) return messages[at].type === "user" || messages[at].type === "steer";
		return false;
	}
	function groupConversationItems(messages) {
		const items = [];
		let group = null;
		messages.forEach((message, index) => {
			if (isToolMessage(message) || group && isContextMarkerMessage(message) && contextMarkerType(message) === "state" && !startsUserTurnContext(messages, index)) {
				if (!group) {
					group = {
						type: "tools",
						key: messageIdentity(message),
						messages: []
					};
					items.push(group);
				}
				group.messages.push(message);
			} else {
				group = null;
				items.push({
					type: "message",
					message
				});
			}
		});
		return items;
	}
	function toolGroupEntries(messages) {
		const entries = [];
		for (const message of messages) {
			const type = normalizeType(message.type);
			if (type === "tool_result") {
				const name = message.tool_name || "";
				const entry = entries.find((candidate) => candidate.kind === "tool" && Boolean(candidate.call) && !candidate.result && (!name || candidate.call?.tool_name === name));
				if (entry) entry.result = message;
				else entries.push({
					kind: "tool",
					key: messageIdentity(message),
					call: null,
					result: message
				});
			} else if (type === "tool_call") entries.push({
				kind: "tool",
				key: messageIdentity(message),
				call: message,
				result: null
			});
			else entries.push({
				kind: "marker",
				key: messageIdentity(message),
				message
			});
		}
		return entries;
	}
	function contextMarkerAnchorIndex(messages, beforeRequestId) {
		if (!beforeRequestId) return -1;
		const index = messages.findIndex((message) => message.type === "user" && message.request_id === beforeRequestId);
		if (index < 0) return -1;
		return messages.slice(index + 1).every(isContextMarkerMessage) ? index : -1;
	}
	function projectConversationMessages(current, action) {
		if (action.type === "history") {
			const seen = /* @__PURE__ */ new Set();
			return action.messages.flatMap((message) => {
				const text = assistantMessageForToolCall(message);
				return text ? [text, message] : [message];
			}).filter((message) => {
				const key = messageIdentity(message);
				if (isControlMessage(message) || seen.has(key)) return false;
				seen.add(key);
				return true;
			});
		}
		if (action.type === "remove") {
			const remaining = current.filter((message) => messageIdentity(message) !== action.key);
			return remaining.length === current.length ? current : remaining;
		}
		const message = action.message;
		if (isControlMessage(message)) return current;
		const key = messageIdentity(message);
		const index = current.findIndex((item) => messageIdentity(item) === key);
		if (action.type === "final") return (index < 0 ? current : current.filter((item) => messageIdentity(item) !== key)).concat(message);
		const projected = normalizeType(message.type) === "assistant" ? { ...message } : message;
		const anchor = isContextMarkerMessage(message) ? contextMarkerAnchorIndex(current, action.beforeRequestId) : -1;
		if (index < 0) {
			if (anchor < 0) return current.concat(projected);
			return [
				...current.slice(0, anchor),
				projected,
				...current.slice(anchor)
			];
		}
		if (anchor >= 0 && index > anchor) {
			const next = current.slice();
			next.splice(index, 1);
			next.splice(anchor, 0, message);
			return next;
		}
		if (normalizeType(message.type) !== "assistant") return current;
		const next = current.slice();
		next[index] = projected;
		return next;
	}
	exports.assistantMessageForToolCall = assistantMessageForToolCall;
	exports.contextMarkerAnchorIndex = contextMarkerAnchorIndex;
	exports.groupConversationItems = groupConversationItems;
	exports.isContextMarkerMessage = isContextMarkerMessage;
	exports.isControlMessage = isControlMessage;
	exports.isToolMessage = isToolMessage;
	exports.messageIdentity = messageIdentity;
	exports.projectConversationMessages = projectConversationMessages;
	exports.startsUserTurnContext = startsUserTurnContext;
	exports.toolGroupEntries = toolGroupEntries;
	return exports;
})({});
var { messageIdentity, isControlMessage, assistantMessageForToolCall, isContextMarkerMessage, isToolMessage, startsUserTurnContext, groupConversationItems, toolGroupEntries, contextMarkerAnchorIndex, projectConversationMessages } = AicoConversation;
