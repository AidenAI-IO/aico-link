const conversationEl = document.getElementById('conversation');
const messagesDiv = document.getElementById('messages');
const inputEl = document.getElementById('input');
const sendBtn = document.getElementById('sendBtn');
const draftAttachmentsEl = document.getElementById('draftAttachments');
const composerHintEl = document.getElementById('composerHint');
const loadingDiv = document.getElementById('loading');
const activityLabelEl = document.getElementById('activityLabel');
const activityTimeEl = document.getElementById('activityTime');
const composerShellEl = document.getElementById('composerShell');
const stopRunBtn = document.getElementById('stopRunBtn');
const pendingSteerEl = document.getElementById('pendingSteer');
const pendingSteerTextEl = document.getElementById('pendingSteerText');
const cancelSteerBtn = document.getElementById('cancelSteerBtn');
const emptyStateEl = document.getElementById('emptyState');
const stateModalEl = document.getElementById('stateModal');
const stateModalKickerEl = document.getElementById('stateModalKicker');
const stateModalTitleEl = document.getElementById('stateModalTitle');
const stateModalBodyEl = document.getElementById('stateModalBody');
const stateModalCloseEl = document.getElementById('stateModalClose');
const maxDraftImageAttachments = 4;
const maxDraftAttachments = 16;

let fileUploadPending = false;
let nextAttachmentId = 1;
let draftAttachments = [];
let composerHintTimer = null;
let currentChatRequestId = '';
let externalActiveRequestId = '';
let externalActiveStartedAt = 0;
// Only a run reported by /api/chat/active accepts steers; a Live Activity
// that waits on the phone does not.
let externalActiveSteerable = false;
// Bumped by a steer, a stop, or a run this page starts, so a refresh read
// before the change cannot overwrite it.
let externalActiveGeneration = 0;
let externalActiveRefreshInFlight = false;
let externalActiveRefreshQueued = false;
let currentChatAbortController = null;
let currentChatCancelRequested = false;
let currentChatStartedAt = 0;
let activityStartedAt = 0;
let activityTimer = null;
let composerBusyStopTimer = null;
let composerBusyStartedAt = 0;
let stopRunPointer = null;
let stopRunArmedUntil = 0;
let stopRunArmTimer = null;
let pendingSteer = null;
let pendingSteerSubmitting = false;
let pendingSteerCanceling = false;
let eventSource = null;
let renderedMessageKeys = new Set();
let renderedMessageNodes = new Map();
let streamingAssistantDrafts = {};
let ndjsonOwnedRequestIds = new Set();
let assistantDraftBlockedByTool = new Set();
let renderedStateMessages = new Map();
let renderedToolGroups = new Map();
let activeStateMessageKey = '';
let renderedHistoryFingerprint = null;
// The React bridge supplies a Jotai-backed accessor on the global object.
// `var` also lets the standalone protocol regression harness run without React.
var projectedMessages = [];
