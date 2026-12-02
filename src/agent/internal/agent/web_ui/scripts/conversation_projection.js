// Generated from src/agent/webui/src/conversation/compat.ts. Run npm run build in src/agent/webui.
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
	// src/conversation/markdown.ts
	var mdFencePattern = /^ {0,3}(`{3,}|~{3,})\s*([^`\s]*)[^`]*$/;
	var mdHeadingPattern = /^ {0,3}(#{1,6})\s+(.*?)(?:\s+#+)?\s*$/;
	var mdRulePattern = /^ {0,3}([-*_])(?:[ \t]*\1){2,}[ \t]*$/;
	var mdQuotePattern = /^ {0,3}> ?(.*)$/;
	var mdListPattern = /^( *)([-*+]|\d{1,9}[.)])(?:[ \t]+(.*))?$/;
	var mdTableDelimiterPattern = /^ *\|? *:?-+:? *(?:\| *:?-+:? *)*\|? *$/;
	function parseMarkdown(text) {
		return parseMarkdownBlocks(String(text || "").replace(/\r\n?/g, "\n").split("\n"));
	}
	function parseMarkdownBlocks(lines, depth = 0) {
		if (depth >= 32) return [{
			type: "paragraph",
			inline: [{
				type: "text",
				text: lines.join("\n")
			}]
		}];
		const blocks = [];
		let i = 0;
		while (i < lines.length) {
			const line = lines[i].replace(/\t/g, "    ");
			if (!line.trim()) {
				i++;
				continue;
			}
			let match = line.match(mdFencePattern);
			if (match) {
				const closing = new RegExp("^ {0,3}" + match[1][0] + "{" + match[1].length + ",}\\s*$");
				const body = [];
				let closed = false;
				for (i++; i < lines.length; i++) {
					if (closing.test(lines[i])) {
						closed = true;
						i++;
						break;
					}
					body.push(lines[i]);
				}
				blocks.push({
					type: "code",
					lang: match[2] || "",
					text: body.join("\n"),
					open: !closed
				});
				continue;
			}
			match = line.match(mdHeadingPattern);
			if (match) {
				blocks.push({
					type: "heading",
					level: match[1].length,
					inline: parseMarkdownInline(match[2])
				});
				i++;
				continue;
			}
			if (mdRulePattern.test(line)) {
				blocks.push({ type: "rule" });
				i++;
				continue;
			}
			if (mdQuotePattern.test(line)) {
				const body = [];
				while (i < lines.length && (match = lines[i].match(mdQuotePattern))) {
					body.push(match[1]);
					i++;
				}
				blocks.push({
					type: "quote",
					blocks: parseMarkdownBlocks(body, depth + 1)
				});
				continue;
			}
			if (isMarkdownTableStart(lines, i)) {
				const header = splitMarkdownRow(line);
				const align = splitMarkdownRow(lines[i + 1]).map(function(cell) {
					const left = cell.startsWith(":");
					const right = cell.endsWith(":");
					return left && right ? "center" : right ? "right" : left ? "left" : "";
				});
				const rows = [];
				for (i += 2; i < lines.length && lines[i].trim() && lines[i].includes("|") && !startsMarkdownBlock(lines[i]); i++) {
					const cells = splitMarkdownRow(lines[i]);
					rows.push(header.map((_, column) => parseMarkdownInline(cells[column] || "")));
				}
				blocks.push({
					type: "table",
					align: header.map((_, column) => align[column] || ""),
					header: header.map((cell) => parseMarkdownInline(cell)),
					rows
				});
				continue;
			}
			if (mdListPattern.test(line)) {
				const list = parseMarkdownList(lines, i, depth);
				blocks.push(list.block);
				i = list.next;
				continue;
			}
			const paragraph = [line.trim()];
			for (i++; i < lines.length && lines[i].trim() && !startsMarkdownBlock(lines[i]) && !isMarkdownTableStart(lines, i); i++) paragraph.push(lines[i].trim());
			blocks.push({
				type: "paragraph",
				inline: parseMarkdownInline(paragraph.join("\n"))
			});
		}
		return blocks;
	}
	function startsMarkdownBlock(line) {
		return mdFencePattern.test(line) || mdHeadingPattern.test(line) || mdRulePattern.test(line) || mdQuotePattern.test(line) || mdListPattern.test(line);
	}
	function isMarkdownTableStart(lines, index) {
		return index + 1 < lines.length && lines[index].includes("|") && lines[index + 1].includes("|") && mdTableDelimiterPattern.test(lines[index + 1]) && splitMarkdownRow(lines[index]).length === splitMarkdownRow(lines[index + 1]).length;
	}
	function splitMarkdownRow(line) {
		return line.trim().replace(/^\|/, "").replace(/(?<!\\)\|$/, "").split(/(?<!\\)\|/).map((cell) => cell.trim().replace(/\\\|/g, "|"));
	}
	function leadingSpaces(line) {
		return line.length - line.trimStart().length;
	}
	function parseMarkdownList(lines, start, depth) {
		const structural = (line) => line.replace(/^[ \t]*/, (indent) => indent.replace(/\t/g, "    "));
		const first = structural(lines[start]).match(mdListPattern);
		const indent = first[1].length;
		const ordered = /\d/.test(first[2]);
		const isSibling = function(line) {
			const match = structural(line).match(mdListPattern);
			return !!match && match[1].length === indent && /\d/.test(match[2]) === ordered;
		};
		const items = [];
		let i = start;
		while (i < lines.length && isSibling(lines[i])) {
			const marker = structural(lines[i]).match(mdListPattern);
			const contentIndent = indent + marker[2].length + 1;
			const body = [marker[3] || ""];
			for (i++; i < lines.length;) {
				const line = lines[i];
				if (!line.trim()) {
					let next = i + 1;
					while (next < lines.length && !lines[next].trim()) next++;
					if (next < lines.length && leadingSpaces(lines[next]) >= contentIndent) {
						for (; i < next; i++) body.push("");
						continue;
					}
					if (next < lines.length && isSibling(lines[next])) i = next;
					break;
				}
				const nested = structural(line).match(mdListPattern);
				if (nested && nested[1].length <= indent) break;
				const spaces = leadingSpaces(line);
				if (spaces >= contentIndent || nested) body.push(line.slice(Math.min(spaces, contentIndent)));
				else if (!startsMarkdownBlock(line)) body.push(line.trim());
				else break;
				i++;
			}
			items.push(parseMarkdownBlocks(body, depth + 1));
		}
		return {
			block: {
				type: "list",
				ordered,
				start: ordered ? parseInt(first[2], 10) : 1,
				items
			},
			next: i
		};
	}
	var mdEmphasisDelimiters = [
		["***", "combined"],
		["___", "combined"],
		["**", "strong"],
		["__", "strong"],
		["~~", "del"],
		["*", "em"],
		["_", "em"]
	];
	var mdWordCharacter = /[\p{L}\p{N}]/u;
	function parseMarkdownInline(text, allowLinks = true, depth = 0) {
		text = String(text || "");
		if (depth >= 32) return [{
			type: "text",
			text
		}];
		const nodes = [];
		let buffer = "";
		const flush = function() {
			if (buffer) nodes.push({
				type: "text",
				text: buffer
			});
			buffer = "";
		};
		let i = 0;
		while (i < text.length) {
			const character = text[i];
			if (character === "\\" && /[\\`*_{}[\]()#+\-.!|~>]/.test(text[i + 1] || "")) {
				buffer += text[i + 1];
				i += 2;
				continue;
			}
			if (character === "\n") {
				flush();
				nodes.push({ type: "break" });
				i++;
				continue;
			}
			if (character === "`") {
				const run = text.slice(i).match(/^`+/)[0];
				const closing = /`+/g;
				closing.lastIndex = i + run.length;
				let candidate;
				let end = -1;
				while (candidate = closing.exec(text)) if (candidate[0].length === run.length) {
					end = candidate.index;
					break;
				}
				if (end > i) {
					flush();
					let code = text.slice(i + run.length, end);
					if (/^ .* $/.test(code)) code = code.slice(1, -1);
					nodes.push({
						type: "code",
						text: code
					});
					i = end + run.length;
					continue;
				}
				buffer += run;
				i += run.length;
				continue;
			}
			if (character === "*" || character === "_" || character === "~") {
				const span = matchMarkdownEmphasis(text, i);
				if (span) {
					flush();
					const children = parseMarkdownInline(span.inner, allowLinks, depth + 1);
					nodes.push(span.type === "combined" ? {
						type: "strong",
						children: [{
							type: "em",
							children
						}]
					} : {
						type: span.type,
						children
					});
					i = span.end;
					continue;
				}
			}
			if (allowLinks && (character === "[" || character === "!" && text[i + 1] === "[")) {
				const offset = character === "!" ? 1 : 0;
				const link = text.slice(i + offset).match(/^\[([^\]\n]+)\]\(((?:[^()\s]|\([^()\s]*\))+)(?:\s+"[^"]*")?\)/);
				if (link) {
					flush();
					const href = safeMarkdownUrl(link[2]);
					const children = parseMarkdownInline(link[1], false, depth + 1);
					if (href) nodes.push({
						type: "link",
						href,
						children
					});
					else nodes.push.apply(nodes, children);
					i += offset + link[0].length;
					continue;
				}
			}
			if (allowLinks && character === "/" && text.startsWith("/share/", i) && !/[\w/:.%-]/.test(text[i - 1] || "")) {
				const match = text.slice(i).match(/^\/share\/[^\s<>"'`()[\]]+/);
				const path = match ? match[0].replace(/[.,;:!?。，；：！？、]+$/, "") : "";
				if (path && !path.endsWith("/")) {
					flush();
					nodes.push({
						type: "link",
						href: path,
						children: [{
							type: "text",
							text: path
						}]
					});
					i += path.length;
					continue;
				}
			}
			if (allowLinks && character === "h" && text.startsWith("http", i) && !mdWordCharacter.test(text[i - 1] || "")) {
				const match = text.slice(i).match(/^https?:\/\/[^\s<>"'`]+/);
				if (match) {
					let url = match[0].replace(/[.,;:!?。，；：！？]+$/, "");
					while (url.endsWith(")") && (url.match(/\(/g) || []).length < (url.match(/\)/g) || []).length) url = url.slice(0, -1);
					flush();
					nodes.push({
						type: "link",
						href: url,
						children: [{
							type: "text",
							text: url
						}]
					});
					i += url.length;
					continue;
				}
			}
			buffer += character;
			i++;
		}
		flush();
		return nodes;
	}
	function matchMarkdownEmphasis(text, start) {
		for (const [delimiter, type] of mdEmphasisDelimiters) {
			if (!text.startsWith(delimiter, start)) continue;
			const underscore = delimiter[0] === "_";
			if (underscore && mdWordCharacter.test(text[start - 1] || "")) continue;
			const open = start + delimiter.length;
			if (!text[open] || /\s/.test(text[open])) continue;
			for (let search = open;;) {
				const end = text.indexOf(delimiter, search);
				if (end < 0) break;
				search = end + 1;
				let escapes = 0;
				for (let before = end - 1; before >= 0 && text[before] === "\\"; before--) escapes++;
				if (escapes % 2) continue;
				const inner = text.slice(open, end);
				if (!inner || /\s$/.test(inner)) continue;
				if (delimiter.length === 1 && (text[end + 1] === delimiter || text[end - 1] === delimiter)) continue;
				if (underscore && mdWordCharacter.test(text[end + delimiter.length] || "")) continue;
				return {
					type,
					inner,
					end: end + delimiter.length
				};
			}
		}
		return null;
	}
	function safeMarkdownUrl(value) {
		const url = String(value || "").trim();
		if (Array.from(url).some((character) => character.charCodeAt(0) < 32 || character.charCodeAt(0) === 127)) return "";
		if (/^(https?:|mailto:)/i.test(url)) return url;
		if (url[0] === "#" || url[0] === "/" && url[1] !== "/" && url[1] !== "\\") return url;
		return "";
	}
	// src/conversation/presentation.ts
	var speechTagPairs = [["<tts>", "</tts>"], ["[tts]", "[/tts]"]];
	function splitSpeechText(text, streaming = true) {
		const segments = [];
		let rest = String(text || "");
		while (rest) {
			const code = markdownCodeRanges(rest);
			let start = -1;
			let pair = null;
			for (const candidate of speechTagPairs) {
				const index = indexOutsideCode(rest, candidate[0], 0, code);
				if (index >= 0 && (start < 0 || index < start)) {
					start = index;
					pair = candidate;
				}
			}
			if (start < 0 || !pair) {
				segments.push({
					speech: false,
					text: streaming ? trimPartialTag(rest, speechTagPairs.map((p) => p[0])) : rest
				});
				break;
			}
			if (start > 0) segments.push({
				speech: false,
				text: rest.slice(0, start)
			});
			rest = rest.slice(start + pair[0].length);
			const end = indexOutsideCode(rest, pair[1], 0, markdownCodeRanges(rest));
			if (end < 0) {
				segments.push({
					speech: true,
					open: true,
					text: streaming ? trimPartialTag(rest, [pair[1]]) : rest
				});
				break;
			}
			segments.push({
				speech: true,
				text: rest.slice(0, end)
			});
			rest = rest.slice(end + pair[1].length);
		}
		return segments.filter((segment) => segment.speech || segment.text);
	}
	function markdownCodeRanges(text) {
		const ranges = [];
		let active = null;
		let offset = 0;
		for (const line of text.split("\n")) {
			let content = line;
			let quoteDepth = 0;
			let quote;
			while (quote = content.match(/^ {0,3}> ?/)) {
				content = content.slice(quote[0].length);
				quoteDepth++;
			}
			if (active && quoteDepth < active.quoteDepth) {
				ranges.push([active.start, offset]);
				active = null;
			}
			if (active) {
				if (quoteDepth === active.quoteDepth && new RegExp(`^ {0,3}${active.marker}{${active.length},}[ \t]*$`).test(content)) {
					ranges.push([active.start, offset + line.length]);
					active = null;
				}
			} else {
				const fence = content.match(/^ {0,3}(`{3,}|~{3,})[^\n]*$/);
				if (fence) active = {
					start: offset,
					marker: fence[1][0],
					length: fence[1].length,
					quoteDepth
				};
			}
			offset += line.length + 1;
		}
		if (active) ranges.push([active.start, text.length]);
		let match;
		const inline = /`+/g;
		while (match = inline.exec(text)) {
			const start = match.index;
			const fenced = ranges.find(([from, end]) => start >= from && start < end);
			if (fenced) {
				inline.lastIndex = fenced[1];
				continue;
			}
			const run = match[0];
			let close;
			let end = -1;
			while (close = inline.exec(text)) {
				const fenced = ranges.find(([from, end]) => close.index >= from && close.index < end);
				if (fenced) {
					inline.lastIndex = fenced[1];
					continue;
				}
				if (close[0].length === run.length) {
					end = close.index + run.length;
					break;
				}
			}
			if (end < 0) {
				inline.lastIndex = start + run.length;
				continue;
			}
			if (!ranges.some((range) => start >= range[0] && start < range[1])) ranges.push([start, end]);
		}
		return ranges;
	}
	function indexOutsideCode(text, tag, from, ranges) {
		const pattern = new RegExp(tag.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"), "ig");
		pattern.lastIndex = from;
		let match;
		while (match = pattern.exec(text)) {
			const index = match.index;
			if (!ranges.some((range) => index >= range[0] && index < range[1])) return index;
		}
		return -1;
	}
	function trimPartialTag(text, tags) {
		const lower = text.toLowerCase();
		const code = markdownCodeRanges(text);
		for (let length = Math.min(text.length, 6); length > 0; length--) {
			const suffix = lower.slice(-length);
			if (tags.some((tag) => tag.length > length && tag.indexOf(suffix) === 0)) {
				if (code.some(([start, end]) => text.length - length >= start && text.length - length < end)) return text;
				return text.slice(0, -length);
			}
		}
		return text;
	}
	// src/conversation/reveal.ts
	function createStreamingTextReveal(options = {}) {
		options = options || {};
		const requestFrame = options.requestFrame || ((callback) => requestAnimationFrame(callback));
		const cancelFrame = options.cancelFrame || ((id) => cancelAnimationFrame(id));
		const now = options.now || (() => performance.now());
		const immediate = options.immediate || (() => false);
		const segmenter = typeof Intl !== "undefined" && Intl.Segmenter ? new Intl.Segmenter(void 0, { granularity: "grapheme" }) : null;
		const entries = /* @__PURE__ */ new Map();
		const normalRate = 70;
		const catchUpSeconds = .8;
		let frameId = null;
		let frameToken = 0;
		let lastFrameAt = 0;
		let pending = false;
		function characters(text) {
			const last = text.charCodeAt(text.length - 1);
			if (last >= 55296 && last <= 56319) text = text.slice(0, -1);
			return segmenter ? Array.from(segmenter.segment(text), (part) => part.segment) : Array.from(text);
		}
		function fieldPending(field) {
			return field.node && field.visibleCount < field.characters.length;
		}
		function anyPending() {
			for (const entry of entries.values()) if (fieldPending(entry.content) || fieldPending(entry.reasoning)) return true;
			return false;
		}
		function visibleText(field) {
			return field.characters.slice(0, field.visibleCount).join("");
		}
		function writeFields(fields) {
			const updates = fields.filter((field) => field.node && field.node.textContent !== visibleText(field));
			if (!updates.length) return;
			const context = options.beforeFrame ? options.beforeFrame() : void 0;
			updates.forEach((field) => {
				field.node.textContent = visibleText(field);
			});
			if (options.afterFrame) options.afterFrame(context);
		}
		function synchronize() {
			const wasPending = pending;
			pending = anyPending();
			if (pending && frameId === null) {
				if (!wasPending) lastFrameAt = now();
				const token = ++frameToken;
				frameId = requestFrame(function() {
					if (token !== frameToken) return;
					tick();
				});
			} else if (!pending && frameId !== null) {
				cancelFrame(frameId);
				frameId = null;
				frameToken++;
			}
			if (wasPending && !pending && options.onIdle) options.onIdle();
		}
		function tick() {
			frameId = null;
			const timestamp = now();
			const elapsedSeconds = Math.max(0, Math.min(timestamp - lastFrameAt, 100)) / 1e3;
			lastFrameAt = timestamp;
			const showImmediately = immediate();
			const changed = [];
			entries.forEach(function(entry) {
				[entry.content, entry.reasoning].forEach(function(field) {
					if (!fieldPending(field)) return;
					field.credit += elapsedSeconds * field.rate;
					const count = showImmediately ? field.characters.length : Math.floor(field.credit);
					if (count === 0) return;
					field.visibleCount = Math.min(field.characters.length, field.visibleCount + count);
					field.credit -= count;
					if (!fieldPending(field)) {
						field.credit = 0;
						field.rate = normalRate;
					}
					changed.push(field);
				});
			});
			writeFields(changed);
			synchronize();
		}
		function bindField(previous, node, text, showImmediately) {
			const nextText = String(text || "");
			let parts;
			let visibleCount = 0;
			if (previous && nextText === previous.text) {
				parts = previous.characters;
				visibleCount = previous.visibleCount;
			} else if (previous && nextText.startsWith(previous.text)) {
				const stable = Math.max(0, previous.characters.length - 1);
				const last = previous.characters[stable] || "";
				const boundary = previous.segmentedLength - last.length;
				const suffix = characters(nextText.slice(boundary));
				parts = previous.characters;
				parts.length = stable;
				for (const part of suffix) parts.push(part);
				visibleCount = Math.min(previous.visibleCount, stable);
				if (previous.visibleCount > stable && suffix[0] === last) visibleCount++;
			} else {
				parts = characters(nextText);
				while (previous && visibleCount < previous.visibleCount && visibleCount < parts.length && previous.characters[visibleCount] === parts[visibleCount]) visibleCount++;
			}
			if (showImmediately) visibleCount = parts.length;
			const remaining = parts.length - visibleCount;
			return {
				node: node || null,
				characters: parts,
				visibleCount,
				text: nextText,
				segmentedLength: nextText.length - (/^[\uD800-\uDBFF]$/.test(nextText.slice(-1)) ? 1 : 0),
				credit: remaining && previous ? previous.credit : 0,
				rate: remaining ? Math.max(normalRate, previous ? previous.rate : 0, remaining / catchUpSeconds) : normalRate
			};
		}
		function bind(key, nodes = {}, text = {}) {
			if (!key) return;
			nodes = nodes || {};
			text = text || {};
			if (!nodes.content && !nodes.reasoning) {
				remove(key);
				return;
			}
			const previous = entries.get(key);
			const showImmediately = immediate();
			const entry = {
				content: bindField(previous?.content, nodes.content, text.content, showImmediately),
				reasoning: bindField(previous?.reasoning, nodes.reasoning, text.reasoning, showImmediately)
			};
			entries.set(key, entry);
			writeFields([entry.content, entry.reasoning]);
			synchronize();
		}
		function remove(key) {
			entries.delete(key);
			synchronize();
		}
		function rekey(previousKey, nextKey) {
			if (previousKey === nextKey || !entries.has(previousKey)) return;
			entries.set(nextKey, entries.get(previousKey));
			entries.delete(previousKey);
		}
		function clear() {
			entries.clear();
			synchronize();
		}
		function flush() {
			const fields = [];
			entries.forEach(function(entry) {
				[entry.content, entry.reasoning].forEach(function(field) {
					field.visibleCount = field.characters.length;
					field.credit = 0;
					field.rate = normalRate;
					fields.push(field);
				});
			});
			writeFields(fields);
			synchronize();
		}
		return {
			bind,
			has: (key) => entries.has(key),
			hasPending: () => pending,
			rekey,
			remove,
			clear,
			flush
		};
	}
	exports.assistantMessageForToolCall = assistantMessageForToolCall;
	exports.contextMarkerAnchorIndex = contextMarkerAnchorIndex;
	exports.createStreamingTextReveal = createStreamingTextReveal;
	exports.groupConversationItems = groupConversationItems;
	exports.isContextMarkerMessage = isContextMarkerMessage;
	exports.isControlMessage = isControlMessage;
	exports.isToolMessage = isToolMessage;
	exports.messageIdentity = messageIdentity;
	exports.parseMarkdown = parseMarkdown;
	exports.parseMarkdownInline = parseMarkdownInline;
	exports.projectConversationMessages = projectConversationMessages;
	exports.safeMarkdownUrl = safeMarkdownUrl;
	exports.splitSpeechText = splitSpeechText;
	exports.startsUserTurnContext = startsUserTurnContext;
	exports.toolGroupEntries = toolGroupEntries;
	return exports;
})({});
var { messageIdentity, isControlMessage, assistantMessageForToolCall, isContextMarkerMessage, isToolMessage, startsUserTurnContext, groupConversationItems, toolGroupEntries, contextMarkerAnchorIndex, projectConversationMessages, parseMarkdown, parseMarkdownInline, safeMarkdownUrl, splitSpeechText, createStreamingTextReveal } = AicoConversation;
