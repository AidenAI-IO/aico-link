// History loading and server-sent event synchronization.
//
// The page holds a window of the board history instead of the whole
// conversation: the newest page on load, new messages appended by
// incremental refreshes, and older pages fetched when the user scrolls up.
const historyPageLimit = 50;
const historyRefreshLimit = 200;
let historyWindow = null;
// Bumped on a clear. A request made before it may hold the cleared
// conversation and is dropped, even when the window was already empty.
let historyGeneration = 0;
let historyLoadInFlight = false;
let historyLoadPending = false;
let olderHistoryLoading = false;
let historyRefreshAfterReveal = false;
let semanticEventCursor = '';

async function fetchHistoryPage(params) {
    const res = await fetch('/api/history?' + new URLSearchParams(params).toString());
    if (!res.ok) throw new Error(await res.text() || 'Failed to load context history');
    const page = await res.json();
    if (!page || !Array.isArray(page.messages)) throw new Error('History response is not a page');
    return page;
}

function historyWindowFromPage(page) {
    return {sessionId: page.session_id || '', start: page.start || 0, end: page.end || 0, messages: page.messages};
}

function resetHistoryWindow() {
    historyWindow = null;
    historyGeneration++;
    historyRefreshAfterReveal = false;
}

function chatRunActive() {
    return typeof currentChatRequestId !== 'undefined' && !!currentChatRequestId;
}

function liveAssistantDraftActive() {
    return Object.keys(streamingAssistantDrafts).length > 0;
}

function deferHistoryForTextReveal() {
    if (!assistantTextReveal.hasPending()) return false;
    historyRefreshAfterReveal = true;
    return true;
}

function resumeHistoryAfterTextReveal() {
    if (!historyRefreshAfterReveal) return;
    historyRefreshAfterReveal = false;
    refreshHistoryFromContext();
}

async function loadHistory() {
    if (window.AicoWebUIState?.rawConversation) return window.AicoWebUIState.loadConversation();
    if (chatRunActive() || liveAssistantDraftActive() || deferHistoryForTextReveal()) return;
    if (historyLoadInFlight) {
        historyLoadPending = true;
        return;
    }
    historyLoadInFlight = true;
    try {
        do {
            historyLoadPending = false;
            const current = historyWindow;
            const generation = historyGeneration;
            const page = await fetchHistoryPage(current
                ? {after: current.end, session_id: current.sessionId, limit: historyRefreshLimit}
                : {limit: historyPageLimit});
            // A run that started meanwhile renders its own live messages, and
            // this page would remove them; the refresh after the run catches up.
            if (chatRunActive() || liveAssistantDraftActive() || deferHistoryForTextReveal()) return;
            // An older page or a clear replaced the window meanwhile; ask again
            // from the new window instead of appending to a stale one.
            if (generation !== historyGeneration || current !== historyWindow) {
                historyLoadPending = true;
                continue;
            }
            if (!current || page.reset || page.session_id !== current.sessionId) {
                historyWindow = historyWindowFromPage(page);
            } else if (page.messages.length > 0 || page.end !== current.end) {
                historyWindow = Object.assign({}, current, {
                    end: page.end,
                    messages: current.messages.concat(page.messages)
                });
            }
            renderHistory(historyWindow.messages);
            fillConversationWithOlderHistory();
        } while (historyLoadPending && !chatRunActive());
    } catch (err) {
        console.error('Failed to load history:', err);
    } finally {
        historyLoadInFlight = false;
        historyLoadPending = false;
    }
}

async function loadOlderHistory() {
    if (window.AicoWebUIState?.rawConversation) {
        await window.AicoWebUIState.loadOlderConversation();
        return;
    }
    if (olderHistoryLoading || chatRunActive() || liveAssistantDraftActive() || deferHistoryForTextReveal()) return;
    olderHistoryLoading = true;
    let loaded = false;
    try {
        for (;;) {
            const current = historyWindow;
            if (!current || current.start <= 0) return;
            const generation = historyGeneration;
            const page = await fetchHistoryPage({before: current.start, session_id: current.sessionId, limit: historyPageLimit});
            // Like a refresh, do not re-render over a run's live messages, and
            // drop a page fetched before a clear.
            if (chatRunActive() || liveAssistantDraftActive() || generation !== historyGeneration || deferHistoryForTextReveal()) return;
            // A refresh replaced the window meanwhile; ask again from its start,
            // since a reader already at the top will not scroll there again.
            if (current !== historyWindow) continue;
            if (page.reset || page.session_id !== current.sessionId) {
                historyWindow = historyWindowFromPage(page);
                renderHistory(historyWindow.messages);
                return;
            }
            historyWindow = Object.assign({}, current, {
                start: page.start,
                messages: page.messages.concat(current.messages)
            });
            // Keep the messages the user is reading in place while older ones
            // are inserted above them.
            const previousHeight = conversationEl.scrollHeight;
            const previousTop = conversationEl.scrollTop;
            renderHistory(historyWindow.messages);
            conversationEl.scrollTop = previousTop + (conversationEl.scrollHeight - previousHeight);
            loaded = true;
            break;
        }
    } catch (err) {
        console.error('Failed to load earlier history:', err);
    } finally {
        olderHistoryLoading = false;
    }
    if (loaded) fillConversationWithOlderHistory();
}

// Older pages load when the user scrolls near the top. A window too short to
// scroll cannot get there, so keep loading until it fills the view or the
// start of the conversation is reached.
function fillConversationWithOlderHistory() {
    const hasOlder = window.AicoWebUIState?.rawConversation
        ? window.AicoWebUIState.hasOlderConversation()
        : historyWindow && historyWindow.start > 0;
    if (!hasOlder) return;
    // A hidden pane measures 0 and would pull in the whole history.
    if (conversationEl.clientHeight > 0 && conversationEl.scrollHeight <= conversationEl.clientHeight) loadOlderHistory();
}

function loadOlderHistoryNearTop() {
    if (conversationEl.scrollTop < 80) loadOlderHistory();
}

let historyRefreshTimer = null;
function refreshHistoryFromContext() {
    if (chatRunActive() || liveAssistantDraftActive() || deferHistoryForTextReveal()) return;
    if (historyRefreshTimer) clearTimeout(historyRefreshTimer);
    historyRefreshTimer = setTimeout(function() {
        historyRefreshTimer = null;
        loadHistory();
    }, 80);
}

function connectSSE() {
    if (eventSource) {
        eventSource.close();
    }

    // The v2 endpoint keeps the legacy projection as a fallback. Older
    // daemons ignore the query parameter and still send the public message
    // envelope, which is handled below by handleServerEvent.
    const since = semanticEventCursor || 'latest';
    eventSource = new EventSource('/api/events?version=2&since=' + encodeURIComponent(since));

    eventSource.onopen = function() {
        console.log('[SSE] Connected');
    };

    eventSource.onmessage = function(e) {
        try {
            const data = JSON.parse(e.data);
            if (isSemanticEvent(data)) {
                handleSemanticEvent(data);
                if (e.lastEventId) {
                    semanticEventCursor = e.lastEventId;
                } else if (data.type === 'resync_required' ||
                    (data.type === 'connected' && !semanticEventCursor)) {
                    semanticEventCursor = data.session_epoch + ':' + data.sequence;
                }
            } else {
                handleServerEvent(data);
            }
        } catch (err) {
            console.error('[SSE] Parse error:', err);
        }
    };

    eventSource.onerror = function(e) {
        console.error('[SSE] Connection error, will retry...');
    };
}

function isSemanticEvent(data) {
    return !!data && Number(data.schema_version) >= 2 &&
        (typeof data.kind === 'string' || data.type === 'resync_required' || data.type === 'connected');
}

function semanticField(value, ...names) {
    if (!value || typeof value !== 'object') return '';
    for (const name of names) {
        if (value[name] !== undefined && value[name] !== null) return value[name];
    }
    return '';
}

function semanticRequestID(event, payload) {
    return semanticField(event, 'turn_id', 'run_id', 'request_id') ||
        semanticField(payload, 'request_id', 'RequestID', 'run_id', 'RunID') ||
        semanticField(event, 'response_id', 'item_id', 'stream_id') ||
        semanticField(payload, 'response_id', 'ResponseID', 'item_id', 'ItemID', 'session_id', 'SessionID');
}

function semanticEpisodeID(event, payload) {
    return semanticField(payload, 'episode_id', 'EpisodeID') ||
        semanticField(event, 'turn_id', 'run_id', 'response_id', 'item_id') ||
        semanticField(payload, 'response_id', 'ResponseID', 'item_id', 'ItemID', 'session_id', 'SessionID');
}

// occurred_at is the provider's time and is often unset; Go encodes an unset
// time as year 1 rather than omitting it, so fall back past it.
function semanticTimestamp(event) {
    for (const name of ['occurred_at', 'received_at']) {
        const value = semanticField(event, name);
        if (value && Date.parse(value) > 0) return value;
    }
    return new Date().toISOString();
}

function semanticText(payload) {
    return String(semanticField(payload, 'text', 'Text', 'content', 'Content', 'reasoning_content', 'ReasoningContent') || '');
}

// Convert the small subset of v2 events that can be rendered immediately to
// the existing live-message helpers. Other semantic events still trigger a
// history refresh, preserving the legacy public projection and ordering.
function handleSemanticEvent(event) {
    if (window.AicoWebUIState?.rawConversation) {
        if (typeof handleRealtimeVoiceEvent === 'function') handleRealtimeVoiceEvent(event);
        // Presentation messages come exclusively from the raw conversation
        // feed. Semantic events still drive voice playback and device state.
        return;
    }
    if (!event || event.type === 'connected') return;
    if (event.type === 'resync_required') {
        Object.keys(streamingAssistantDrafts).forEach(function(key) {
            if (key === currentChatRequestId || ndjsonOwnedRequestIds.has(key)) return;
            removeRenderedMessage(messageIdentity(streamingAssistantDrafts[key]));
            delete streamingAssistantDrafts[key];
        });
        for (const key of assistantDraftBlockedByTool) {
            if (key !== currentChatRequestId && !ndjsonOwnedRequestIds.has(key)) {
                assistantDraftBlockedByTool.delete(key);
            }
        }
        loadHistory();
        return;
    }

    // voice.js is absent from the unit tests that load this file.
    if (typeof handleRealtimeVoiceEvent === 'function') handleRealtimeVoiceEvent(event);
    const payload = event.payload || {};
    const requestId = semanticRequestID(event, payload);
    const episodeId = semanticEpisodeID(event, payload);
    const timestamp = semanticTimestamp(event);
    switch (event.kind) {
        case 'text.delta':
            if (currentChatRequestId === requestId || ndjsonOwnedRequestIds.has(requestId)) return;
            appendAssistantDelta({
                request_id: requestId,
                episode_id: episodeId,
                delta: semanticText(payload)
            });
            return;
        case 'reasoning.delta':
            if (currentChatRequestId === requestId || ndjsonOwnedRequestIds.has(requestId)) return;
            appendAssistantReasoningDelta({
                request_id: requestId,
                episode_id: episodeId,
                reasoning_content: semanticText(payload)
            });
            return;
        case 'reasoning.reset':
            if (currentChatRequestId === requestId || ndjsonOwnedRequestIds.has(requestId)) return;
            resetAssistantReasoning({request_id: requestId, episode_id: episodeId});
            return;
        case 'text.final':
            if (currentChatRequestId === requestId || ndjsonOwnedRequestIds.has(requestId)) return;
            // Tool-call text is finalized from tool.call_ready, which associates
            // it with its durable call rather than the run's final answer.
            if (semanticField(payload, 'type', 'Type') === 'role_output' ||
                assistantDraftBlockedByTool.has(requestId)) return;
            finalizeAssistantMessage({
                type: 'assistant',
                request_id: requestId,
                episode_id: episodeId,
                content: semanticText(payload),
                reasoning_content: String(semanticField(payload, 'reasoning_content', 'ReasoningContent') || ''),
                timestamp
            });
            refreshHistoryFromContext();
            return;
        case 'transcript.segment_final': {
            // The reply usually starts streaming before the provider has
            // transcribed what the user said, and history refreshes wait for
            // a live reply to finish. Show the user's words now, above that
            // reply, instead of after it; the refresh at the end of the
            // response replaces this with the stored message.
            const text = semanticText(payload).trim();
            if (text) addLiveUserTranscript({type: 'user', content: text, source: 'voice', timestamp});
            refreshHistoryFromContext();
            return;
        }
        case 'state.updated':
            // State is persisted before the model starts, but history refreshes
            // are paused during a run to protect live assistant drafts. Render
            // the semantic state message directly so its divider appears as
            // soon as the context hook inserts it.
            if (payload && typeof payload === 'object') addMessage(payload, requestId);
            return;
        case 'tool.call_ready':
            if (currentChatRequestId === requestId || ndjsonOwnedRequestIds.has(requestId)) return;
            // A realtime voice reply speaks around its tool calls within one
            // response: the text that follows the call is the rest of the
            // same reply, not a late delta, and no tool.completed event
            // reopens the draft. Keep streaming it.
            if (event.origin === 'realtimevoice') return;
            retireAssistantDraft({
                type: 'tool_call', request_id: requestId, episode_id: episodeId,
                content: semanticText(payload),
                reasoning_content: String(semanticField(payload, 'reasoning_content', 'ReasoningContent') || ''),
                tool_name: semanticField(payload, 'tool_name', 'ToolName'),
                tool_input: semanticField(payload, 'tool_input', 'ToolInput'),
                timestamp: semanticField(payload, 'timestamp', 'Timestamp') || timestamp
            });
            return;
        case 'tool.completed':
        case 'tool.failed':
            if (currentChatRequestId === requestId || ndjsonOwnedRequestIds.has(requestId)) return;
            assistantDraftBlockedByTool.delete(requestId);
            refreshHistoryFromContext();
            return;
        case 'response.terminal':
        case 'run.terminal':
        case 'session.closed':
            // A request streamed over NDJSON owns its draft until its own
            // stream ends. SSE and NDJSON are separate connections, so this
            // event can overtake the request's last deltas; releasing the
            // draft here would let those deltas start a new one.
            if (requestId) {
                if (currentChatRequestId === requestId || ndjsonOwnedRequestIds.has(requestId)) return;
                delete streamingAssistantDrafts[requestId];
                assistantDraftBlockedByTool.delete(requestId);
            } else {
                Object.keys(streamingAssistantDrafts).forEach(function(key) {
                    if (key === currentChatRequestId || ndjsonOwnedRequestIds.has(key)) return;
                    delete streamingAssistantDrafts[key];
                });
                // A tool call retires its draft but keeps the request blocked,
                // so markers are released on their own, not only with drafts.
                for (const key of assistantDraftBlockedByTool) {
                    if (key !== currentChatRequestId && !ndjsonOwnedRequestIds.has(key)) {
                        assistantDraftBlockedByTool.delete(key);
                    }
                }
            }
            // Clear a run indicator this page restored without waiting for the poll.
            if (externalActiveRequestId) refreshCurrentLiveActivity();
            refreshHistoryFromContext();
            return;
        default:
            if (semanticEventNeedsHistoryRefresh(event.kind)) refreshHistoryFromContext();
    }
}

function semanticEventNeedsHistoryRefresh(kind) {
    return kind === 'text.final' ||
        kind === 'transcript.segment_final' ||
        kind === 'turn.committed' ||
        kind === 'response.terminal' ||
        kind === 'run.terminal' ||
        kind === 'tool.call_ready' ||
        kind === 'tool.completed' ||
        kind === 'tool.failed' ||
        kind === 'task.updated' ||
        kind === 'stream.error' ||
        kind === 'message.appended' ||
        kind === 'session.closed';
}

function handleServerEvent(data) {
    if (window.AicoWebUIState?.rawConversation) return;
    if (!data || data.type === 'connected') return;
    // Context markers are durable messages, but they are also produced before
    // the model starts generating a response. Render them from the live event
    // immediately so the state divider does not wait for the final history
    // refresh at run completion.
    if (data.type === 'state' || data.type === 'notice') {
        addMessage(data, data.type === 'state' ? currentChatRequestId : '');
        return;
    }
    if (data.type === 'assistant' && data.status === 'streaming') {
        const key = assistantStreamKey(data);
        let draft = streamingAssistantDrafts[key];
        if (!draft) {
            draft = Object.assign({}, data, {content: data.content || '', reasoning_content: data.reasoning_content || ''});
            streamingAssistantDrafts[key] = draft;
        } else {
            if (data.content) draft.content = data.content;
            if (data.reasoning_content) draft.reasoning_content = data.reasoning_content;
            draft.source = data.source || draft.source;
            draft.timestamp = data.timestamp || draft.timestamp;
        }
        addMessage(draft);
        return;
    }
    if (data.type) refreshHistoryFromContext();
}

document.addEventListener('visibilitychange', function() {
    // Animation frames pause in background tabs; finish the received text so
    // returning to the page never waits for an old presentation backlog.
    if (document.hidden) assistantTextReveal.flush();
    if (!document.hidden) loadHistory();
    if (!document.hidden && (!eventSource || eventSource.readyState === EventSource.CLOSED)) {
        connectSSE();
    }
});
