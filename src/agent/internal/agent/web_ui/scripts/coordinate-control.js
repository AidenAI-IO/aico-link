(() => {
    'use strict';
    window.AicoVideoControl = (canvas, signal) => {
        const enabled = document.getElementById('videoControlEnabled');
        const status = document.getElementById('videoControlStatus');
        const watermark = document.getElementById('videoViewOnly');
        let viewOnly = false;
        function setViewOnly(value) {
            if (viewOnly === value) return;
            viewOnly = value;
            if (watermark) watermark.hidden = !value;
            status.hidden = value;
            canvas.inert = value;
            if (value) closeControl();
            else reconnectAt = 0;
        }
        const navigation = document.getElementById('videoNavigation');
        const pinchOverlay = document.getElementById('videoPinchOverlay');
        const pinchDots = [document.getElementById('videoPinchFirst'), document.getElementById('videoPinchSecond')];
        const pinchCenter = document.getElementById('videoPinchCenter');
        // Only the narrow Inspector needs to fit the active phone rather
        // than the whole HDMI desktop. Keep the video and pinch overlay in
        // the same scaled coordinate space; point() still uses the full rect.
        const surface = canvas.closest?.('.device-surface');
        function fitPhone({ crop, mapping: { active_area: area } }) {
            if (!surface) return;
            const width = Math.min(crop.width, area.width), height = Math.min(crop.height, area.height);
            surface.style.width = `min(${100 * crop.width / width}cqw, ${100 * crop.width / height}cqh)`;
            surface.style.transform = `translate(${100 * ((crop.width - width) / 2 + crop.x - area.x) / crop.width}%, ${100 * ((crop.height - height) / 2 + crop.y - area.y) / crop.height}%)`;
        }
        const buttons = { back: document.getElementById('videoBack'), home: document.getElementById('videoHome'),
            app_switch: document.getElementById('videoAppSwitch') };
        let playing = false, displayed = null, pointer = null, socket = null, ready = null;
        let queue = [], inFlight = null, sequence = 0, timeout = null, heartbeat = null, reconnectAt = 0;
        let heartbeatID = null, heartbeatTimeout = null, focused = document.hasFocus?.() ?? true;
        let hover = null, optionHeld = false, optionCenter = null;
        let pinchEnd = null;
        const maxFrameAge = 2000;
        const currentFrame = () => displayed && performance.now() - displayed.at <= maxFrameAge;
        function initialVector(center) {
            const xRoom = Math.min(center[0], 1000 - center[0]), yRoom = Math.min(center[1], 1000 - center[1]);
            if (xRoom >= 20) return [Math.min(100, xRoom), 0];
            if (yRoom >= 20) return [0, Math.min(100, yRoom)];
            return null;
        }
        function contactPair(center, vector) {
            return [1, -1].map(sign => center.map((value, axis) => Math.round(value + sign * vector[axis])));
        }
        function optionPair(position) {
            if (!position || !optionCenter) return null;
            const vector = position.map((value, axis) => Math.max(-Math.min(optionCenter[axis], 1000 - optionCenter[axis]),
                Math.min(Math.min(optionCenter[axis], 1000 - optionCenter[axis]), value - optionCenter[axis])));
            const separated = Math.hypot(...vector) >= 12 ? vector : initialVector(optionCenter);
            return separated ? contactPair(optionCenter, separated) : null;
        }
        function showPinch(position, frame = displayed, contacts = null, center = pointer?.center || optionCenter) {
            if (!pinchOverlay) return;
            contacts ||= optionPair(position);
            const visible = position && contacts && frame && playing && enabled.checked && ready?.pinch && currentFrame();
            pinchOverlay.hidden = !visible;
            if (!visible) return;
            const active = frame.mapping.active_area;
            [...contacts, center].forEach((position, index) => {
                const dot = index === 2 ? pinchCenter : pinchDots[index];
                if (!dot || !position) return;
                const [x, y] = position;
                const sourceX = active.x + x / 1000 * (active.width - 1);
                const sourceY = active.y + y / 1000 * (active.height - 1);
                dot.style.left = (sourceX - frame.crop.x) / (frame.crop.width - 1) * 100 + '%';
                dot.style.top = (sourceY - frame.crop.y) / (frame.crop.height - 1) * 100 + '%';
            });
        }

        function updateButtons() {
            navigation.hidden = !enabled.checked || !ready || !ready.actions.length;
            for (const [action, button] of Object.entries(buttons)) {
                button.hidden = !ready || !ready.actions.includes(action);
                button.disabled = !playing || !ready || !currentFrame() || !!pointer;
            }
        }

        function readyStatus() {
            const message = ready?.keyboard ? 'Control ready · Keyboard enabled' : 'Control ready';
            if (status.textContent !== message) status.textContent = message;
        }

        function releaseCapture() {
            const previous = pointer;
            pointer = null;
            clearTimeout(pinchEnd);
            pinchEnd = null;
            if (previous?.id != null && canvas.hasPointerCapture(previous.id)) canvas.releasePointerCapture(previous.id);
            showPinch(null);
        }

        function closeControl(message) {
            const previous = socket;
            socket = null;
            ready = null;
            queue = [];
            inFlight = null;
            clearTimeout(timeout);
            clearInterval(heartbeat);
            clearTimeout(heartbeatTimeout);
            heartbeatID = heartbeatTimeout = null;
            timeout = heartbeat = null;
            releaseCapture();
            hover = null;
            optionHeld = false;
            optionCenter = null;
            canvas.classList.remove('controllable');
            if (previous) previous.close();
            reconnectAt = performance.now() + 1000;
            if (message) status.textContent = message;
            updateButtons();
        }

        function flush() {
            if (!socket || !ready || inFlight || !queue.length) return;
            if (!currentFrame()) { closeControl('Pointer canceled: wait for a current video frame.'); return; }
            inFlight = queue.shift();
            inFlight.id = ++sequence;
            try { socket.send(JSON.stringify(inFlight)); }
            catch (_) { closeControl('Control connection failed. Check the video before trying again.'); return; }
            timeout = setTimeout(() => closeControl('Control timed out; release requested. Check the video before trying again.'), 5000);
            updateButtons();
        }

        function send(event) {
            if (!socket || !ready) return false;
            const pending = queue.at(-1);
            // Replace only an unsent move. Button transitions always remain ordered.
            if (event.type === 'keyboard_text' && pending?.type === 'keyboard_text' &&
                pending.text.length + event.text.length <= 16 && JSON.stringify(pending.mapping) === JSON.stringify(event.mapping)) {
                pending.text += event.text;
            }
            else if (['pointer_move', 'pinch_move'].includes(event.type) && pending?.type === event.type) queue[queue.length - 1] = event;
            else queue.push(event);
            if (queue.length > 16) {
                closeControl('Control queue is full; pointer canceled. Check the connection.');
                return false;
            }
            flush();
            return !!socket && !!ready;
        }

        function sendHeartbeat() {
            if (!socket || !ready || heartbeatID !== null || inFlight || queue.length) return;
            heartbeatID = ++sequence;
            try { socket.send(JSON.stringify({ type: 'ping', id: heartbeatID })); }
            catch (_) { closeControl('Control connection failed.'); return; }
            heartbeatTimeout = setTimeout(() => closeControl('Control heartbeat timed out; release requested.'), 5000);
        }

        function connect() {
            if (viewOnly || socket || !enabled.checked || !playing || document.hidden || !focused || performance.now() < reconnectAt) return;
            const ws = new WebSocket((location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/api/coordinate-debug/control/ws');
            socket = ws;
            status.textContent = 'Connecting remote control…';
            timeout = setTimeout(() => closeControl('Control connection timed out.'), 5000);
            ws.onmessage = event => {
                if (socket !== ws) return;
                let result;
                try { result = JSON.parse(event.data); } catch (_) { closeControl('Invalid control response.'); return; }
                if (!result || typeof result !== 'object' || Array.isArray(result)) { closeControl('Invalid control response.'); return; }
                if (result.type === 'ready') {
                    clearTimeout(timeout);
                    if (!result.live || !Array.isArray(result.actions)) {
                        closeControl('Live pointer control is unavailable for this input provider.');
                        return;
                    }
                    ready = result;
                    readyStatus();
                    heartbeat = setInterval(() => {
                        if (pointer && (!currentFrame() || performance.now() - pointer.started >= 30000)) {
                            closeControl('Pointer canceled: video is stale or the 30-second hold limit was reached.');
                        } else sendHeartbeat();
                        updateButtons();
                        if (!currentFrame()) showPinch(null);
                    }, 2000);
                    if (displayed) canvas.classList.add('controllable');
                    updateButtons();
                    return;
                }
                if (result.type === 'ack' && result.id === heartbeatID) {
                    clearTimeout(heartbeatTimeout);
                    heartbeatID = heartbeatTimeout = null;
                    if (!result.success) closeControl('Control heartbeat failed: ' + (result.error || 'connection changed'));
                    return;
                }
                if (result.type !== 'ack' || !inFlight || result.id !== inFlight.id) {
                    closeControl('Control event order was interrupted; pointer canceled.');
                    return;
                }
                clearTimeout(timeout);
                inFlight = null;
                if (!result.success) {
                    closeControl('Control failed: ' + (result.error || 'unknown result') + '. Check the video before trying again.');
                    return;
                }
                readyStatus();
                flush();
                updateButtons();
            };
            ws.onclose = ws.onerror = () => {
                if (socket === ws) closeControl('Control disconnected; release requested. Waiting to reconnect…');
            };
        }

        function disconnected() {
            displayed = null;
            closeControl(enabled.checked ? 'Waiting for a current video frame…' : 'Control is off.');
        }

        function readFrame({ headers, width, height, presentedAt }) {
            const value = name => Number(headers['x-frame-' + name]);
            const sourceWidth = value('source-width'), sourceHeight = value('source-height');
            const crop = { x: value('crop-x'), y: value('crop-y'), width: value('crop-width'), height: value('crop-height') };
            const active = { x: value('active-x'), y: value('active-y'), width: value('active-width'), height: value('active-height'), valid: true };
            const inside = r => Object.values(r).filter(v => typeof v === 'number').every(Number.isSafeInteger) &&
                r.x >= 0 && r.y >= 0 && r.width >= 2 && r.height >= 2 && r.x + r.width <= sourceWidth && r.y + r.height <= sourceHeight;
            if (!Number.isSafeInteger(sourceWidth) || !Number.isSafeInteger(sourceHeight) || sourceWidth > 8192 || sourceHeight > 8192 ||
                width !== value('width') || height !== value('height') || width < 2 || height < 2 || !inside(crop) || !inside(active) ||
                !/^\d{1,20}$/.test(headers['x-frame-seq'] ?? '')) return null;
            const mapping = { source_width: sourceWidth, source_height: sourceHeight, active_area: active };
            if (headers['x-frame-touchpad-turn'] !== undefined) {
                const turn = value('touchpad-turn');
                if (![0, 1, 2].includes(turn)) return null;
                mapping.touchpad_turn = turn;
            }
            return { mapping, crop, width, height, sequence: headers['x-frame-seq'], at: Number.isFinite(presentedAt) ? Math.min(performance.now(), presentedAt) : performance.now(),
                key: JSON.stringify([mapping, crop, width, height]) };
        }

        function frame(data) {
            if (!playing || !enabled.checked) return;
            setViewOnly(data.headers['x-frame-view-only'] === '1');
            const next = readFrame(data);
            if (!next) { disconnected(); status.textContent = 'Control unavailable: invalid coordinate mapping.'; return; }
            if (displayed && !currentFrame() && (pointer || inFlight || queue.length)) {
                closeControl('Pointer canceled: video became stale.');
            }
            if (displayed && displayed.key !== next.key) { optionCenter = null; hover = null; }
            // A just-released contact may still be queued or executing on the device.
            if (displayed && displayed.key !== next.key && (pointer || inFlight || queue.length)) {
                closeControl('Pointer canceled: screen geometry or touchpad direction changed.');
            }
            if (displayed?.key !== next.key) fitPhone(next);
            displayed = next;
            if (viewOnly) return;
            connect();
            if (ready) canvas.classList.add('controllable');
            showPinch(pointer?.pinch ? pointer.last : optionHeld ? hover : null, pointer?.frame || displayed, pointer?.points);
            updateButtons();
        }

        function point(event, frame, clamp) {
            const rect = canvas.getBoundingClientRect();
            if (rect.width <= 0 || rect.height <= 0) return null;
            const sourceX = frame.crop.x + (event.clientX - rect.left) / rect.width * (frame.crop.width - 1);
            const sourceY = frame.crop.y + (event.clientY - rect.top) / rect.height * (frame.crop.height - 1);
            const active = frame.mapping.active_area;
            const x = (sourceX - active.x) / (active.width - 1) * 1000;
            const y = (sourceY - active.y) / (active.height - 1) * 1000;
            if (!clamp && (x < 0 || x > 1000 || y < 0 || y > 1000)) return null;
            return [Math.round(Math.max(0, Math.min(1000, x))), Math.round(Math.max(0, Math.min(1000, y)))];
        }

        function pointerEvent(type, current, position) {
            const down = type === 'pointer_down';
            return { type: current.pinch ? type.replace('pointer_', 'pinch_') : type,
                frame_seq: current.frame.sequence, mapping: current.frame.mapping,
                ...(current.pinch ? { points: current.points.map(([x, y]) => ({ x, y })) } : { x: position[0], y: position[1] }),
                elapsed_ms: down ? 0 : Math.min(30000, Math.round(performance.now() - current.started)),
                ...(down ? { button: current.button } : {}) };
        }

        canvas.addEventListener('pointerdown', event => {
            if (!enabled.checked || !playing || event.isPrimary === false || ![0, 1, 2].includes(event.button)) return;
            event.preventDefault();
            if (pointer) return;
            if (!ready || !currentFrame()) {
                status.textContent = 'Control paused: wait for a current video frame and control connection.';
                connect();
                return;
            }
            if (event.altKey && (!ready.pinch || event.button !== 0)) {
                status.textContent = ready.pinch ? 'Use Option/Alt with the left mouse button to pinch.' : 'Two-finger input is unavailable for this input provider. Android HID requires the updated USB descriptor.';
                return;
            }
            if (event.button === 1 && ready.right_click === 'long_press') {
                status.textContent = 'Middle button is unavailable on touch devices.';
                return;
            }
            const position = point(event, displayed, false);
            if (!position) { status.textContent = 'Select a point inside the phone screen; black bars are excluded.'; return; }
            canvas.focus?.({ preventScroll: true });
            if (event.altKey) optionCenter ||= [...position];
            const contacts = event.altKey ? optionPair(position) : null;
            if (event.altKey && !contacts) { optionCenter = null; status.textContent = 'Move slightly inside the phone screen to place two fingers around the cursor.'; return; }
            pointer = { id: event.pointerId, frame: displayed, button: ['left', 'middle', 'right'][event.button],
                buttonMask: [1, 4, 2][event.button], pinch: !!event.altKey, last: position, started: performance.now(),
                ...(contacts ? { center: [...optionCenter], points: contacts, mouseStart: position,
                    vectorStart: contacts[0].map((value, axis) => value - optionCenter[axis]) } : {}) };
            canvas.setPointerCapture(event.pointerId);
            showPinch(pointer.pinch ? position : null, pointer.frame, pointer.points);
            send(pointerEvent('pointer_down', pointer, position));
        });

        canvas.addEventListener('pointermove', event => {
            if (!pointer) {
                hover = displayed ? point(event, displayed, false) : null;
                optionHeld = !!event.altKey;
                if (!optionHeld) optionCenter = null;
                else if (!optionCenter && hover) optionCenter = [...hover];
                showPinch(optionHeld ? hover : null);
                return;
            }
            if (!pointer || pointer.id !== event.pointerId) return;
            event.preventDefault();
            if (pointer.pinch && event.altKey === false) { finishPointer(event); return; }
            // Chorded mouse buttons report intermediate releases as moves.
            if (Number.isInteger(event.buttons) && !(event.buttons & pointer.buttonMask)) {
                finishPointer(event);
                return;
            }
            if (!currentFrame()) { closeControl('Pointer canceled: wait for a current video frame.'); return; }
            const position = point(event, pointer.frame, true);
            if (position && (position[0] !== pointer.last[0] || position[1] !== pointer.last[1])) {
                pointer.last = position;
                if (pointer.pinch) updateOptionPoints(pointer, position);
                showPinch(pointer.pinch ? position : null, pointer.frame, pointer.points);
                send(pointerEvent('pointer_move', pointer, position));
            }
        });

        function updateOptionPoints(current, position) {
            const vector = current.center.map((value, axis) => {
                const room = Math.min(value, 1000 - value);
                return Math.max(-room, Math.min(room, current.vectorStart[axis] + position[axis] - current.mouseStart[axis]));
            });
            // Preserve separation while crossing the anchor, without moving it.
            const previous = current.points[0].map((value, axis) => value - current.center[axis]);
            const previousLength = Math.hypot(...previous);
            const separated = Math.hypot(...vector) >= 12 ? vector : previous.map(value => value / previousLength * 12);
            current.points = contactPair(current.center, separated);
        }

        function finishPointer(event) {
            if (!pointer || pointer.id !== event.pointerId) return;
            event.preventDefault();
            if (!currentFrame()) { closeControl('Pointer canceled: wait for a current video frame.'); return; }
            const current = pointer;
            const position = point(event, current.frame, true) || current.last;
            if (current.pinch) updateOptionPoints(current, position);
            releaseCapture();
            send(pointerEvent('pointer_up', current, position));
        }

        canvas.addEventListener('pointerup', event => {
            if (pointer && Number.isInteger(event.buttons) && (event.buttons & pointer.buttonMask)) return;
            finishPointer(event);
        });
        canvas.addEventListener('pointerleave', () => { if (!pointer) { hover = null; showPinch(null); } });

        function endTrackpadPinch() {
            if (!pointer?.trackpad) return;
            const current = pointer;
            releaseCapture();
            send(pointerEvent('pointer_up', current, current.last));
        }
        function startTrackpadPinch(event, source) {
            if (pointer) return pointer.trackpad === source;
            if (!ready?.pinch || !currentFrame()) {
                status.textContent = 'Trackpad zoom needs a current frame and two-finger input support.';
                connect();
                return false;
            }
            const position = Number.isFinite(event.clientX) && Number.isFinite(event.clientY)
                ? point(event, displayed, false) : hover || [500, 500];
            if (!position) return false;
            const center = [...position], vector = initialVector(center);
            if (!vector) { status.textContent = 'Move slightly inside the phone screen to pinch.'; return false; }
            const radius = Math.hypot(...vector), axis = vector[0] ? 0 : 1;
            pointer = { id: null, frame: displayed, button: 'left', pinch: true, trackpad: source,
                center, radius, axis, scale: 1, started: performance.now(), last: center,
                points: contactPair(center, vector) };
            send(pointerEvent('pointer_down', pointer, pointer.last));
            return pointer?.trackpad === source;
        }
        function moveTrackpadPinch(scale) {
            if (!pointer?.trackpad) return;
            if (!currentFrame()) { closeControl('Pinch canceled: wait for a current video frame.'); return; }
            const current = pointer, extent = current.center[current.axis];
            current.scale = Math.max(12 / current.radius, Math.min(Math.min(extent, 1000 - extent) / current.radius, scale));
            const distance = current.radius * current.scale;
            current.points = contactPair(current.center, current.axis === 0 ? [distance, 0] : [0, distance]);
            current.last = current.points[0];
            showPinch(current.last, current.frame, current.points);
            if (!send(pointerEvent('pointer_move', current, current.last))) return;
            clearTimeout(pinchEnd);
            // Chromium emits Ctrl+wheel for physical trackpad pinches; WebKit
            // exposes gesture events and an explicit end. Neither includes a
            // second hardware cursor, so synthesize a bounded pair of fingers.
            pinchEnd = setTimeout(endTrackpadPinch, current.trackpad === 'wheel' ? 250 : 1500);
        }
        canvas.addEventListener('wheel', event => {
            if (!event.ctrlKey || !enabled.checked || !playing) return;
            event.preventDefault();
            if (!Number.isFinite(event.deltaY) || event.deltaY === 0 || !startTrackpadPinch(event, 'wheel')) return;
            const unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? canvas.getBoundingClientRect().height : 1;
            moveTrackpadPinch(pointer.scale * Math.exp(Math.max(-2, Math.min(2, -event.deltaY * unit * 0.01))));
        }, { passive: false });
        canvas.addEventListener('gesturestart', event => {
            if (!enabled.checked || !playing) return;
            event.preventDefault();
            if (startTrackpadPinch(event, 'gesture')) moveTrackpadPinch(1);
        }, { passive: false });
        canvas.addEventListener('gesturechange', event => {
            if (!enabled.checked || !playing) return;
            event.preventDefault();
            if (Number.isFinite(event.scale) && event.scale > 0 && pointer?.trackpad === 'gesture') moveTrackpadPinch(event.scale);
        }, { passive: false });
        canvas.addEventListener('gestureend', event => {
            if (pointer?.trackpad !== 'gesture') return;
            event.preventDefault();
            endTrackpadPinch();
        }, { passive: false });

        // Capture keys only while this video owns browser focus. The chat
        // composer, settings, and other local controls retain normal typing.
        function keyboardReady() {
            if (document.activeElement !== canvas || !enabled.checked || !playing || viewOnly || document.hidden || !focused || !ready?.keyboard) return false;
            if (!currentFrame()) { closeControl('Keyboard paused: wait for a current video frame.'); return false; }
            if (pointer) { status.textContent = 'Release the pointer before typing.'; return false; }
            return true;
        }
        function keyboardEvent(type, payload) {
            return { type, frame_seq: displayed.sequence, mapping: displayed.mapping, ...payload };
        }
        function sendText(text) {
            if (!ready?.keyboard_text) { status.textContent = 'Text input is unavailable for this provider.'; return; }
            text = text.replace(/\r\n?/g, '\n');
            if (!text || text.length > 128 || /[^\x20-\x7e\n\t]/.test(text)) {
                status.textContent = 'Type or paste up to 128 ASCII characters. Use the phone input method for Chinese or other non-ASCII text.';
                return;
            }
            const parts = text.match(/[\s\S]{1,16}/g);
            if (queue.length + parts.length > 16) { status.textContent = 'Keyboard queue is busy. Wait for acknowledgements before pasting.'; return; }
            for (const part of parts) if (!send(keyboardEvent('keyboard_text', { text: part }))) break;
        }
        const keyboardKeys = { Enter: 'enter', Tab: 'tab', Backspace: 'backspace', Delete: 'delete', Insert: 'insert',
            ArrowUp: 'up', ArrowDown: 'down', ArrowLeft: 'left', ArrowRight: 'right', Home: 'home', End: 'end', PageUp: 'pageup', PageDown: 'pagedown', ' ': 'space' };
        const punctuationCodes = { Minus: 'minus', Equal: 'equal', BracketLeft: 'leftbrace', BracketRight: 'rightbrace', Backslash: 'backslash',
            Semicolon: 'semicolon', Quote: 'apostrophe', Backquote: 'grave', Comma: 'comma', Period: 'dot', Slash: 'slash' };
        canvas.addEventListener('keydown', event => {
            if (event.key === 'Escape') { canvas.blur(); return; }
            if (!keyboardReady()) return;
            if (event.isComposing || event.keyCode === 229 || ['Dead', 'Process', 'Unidentified'].includes(event.key)) {
                status.textContent = 'Use an English keyboard here and the phone input method for non-ASCII text.';
                return;
            }
            // Paste comes from the explicit clipboard event, never from a
            // remote paste shortcut that would use the phone's unrelated clipboard.
            const pasteChord = (event.ctrlKey || event.metaKey) && !event.altKey && event.key.toLowerCase() === 'v';
            const shiftInsert = event.shiftKey && !event.ctrlKey && !event.metaKey && !event.altKey && event.key === 'Insert';
            if (pasteChord || shiftInsert) return;
            const altGraph = event.getModifierState?.('AltGraph');
            if ((!event.ctrlKey && !event.metaKey && !event.altKey || altGraph) && event.key.length === 1) {
                event.preventDefault();
                sendText(event.key);
                return;
            }
            const key = keyboardKeys[event.key] || (/^F([1-9]|1[0-2])$/.test(event.key) ? event.key.toLowerCase() :
                /^[a-z0-9]$/i.test(event.key) ? event.key.toLowerCase() : punctuationCodes[event.code]);
            if (!key) return; // Modifier-only events never leave a held key.
            event.preventDefault();
            const keys = [];
            if (event.ctrlKey) keys.push('ctrl');
            if (event.metaKey) keys.push('meta');
            if (event.altKey) keys.push('alt');
            if (event.shiftKey) keys.push('shift');
            keys.push(key);
            send(keyboardEvent('keyboard_tap', { keys }));
        }, { signal });
        canvas.addEventListener('paste', event => {
            if (!keyboardReady()) return;
            event.preventDefault();
            sendText(event.clipboardData?.getData('text/plain') || '');
        }, { signal });
        // Phone navigation shares the ordered input queue. Moving within these
        // controls must not discard the navigation click before it is dispatched.
        const keyboardControls = [canvas, ...Object.values(buttons)];
        for (const control of keyboardControls) control.addEventListener('blur', event => {
            const staysInControls = event?.relatedTarget && keyboardControls.includes(event.relatedTarget);
            const pendingTyping = [inFlight, ...queue].some(event => ['keyboard_text', 'keyboard_tap'].includes(event?.type));
            if (!staysInControls && pendingTyping) {
                closeControl('Keyboard paused: remote controls lost focus; pending input canceled.');
            } else if (ready?.keyboard && (control === canvas || !staysInControls)) {
                send({ type: 'keyboard_release' });
            }
        }, { signal });

        // Browser click/dblclick are intentionally not dispatched: pointer events
        // already contain exactly one pair for a click and two for a double-click.
        canvas.addEventListener('contextmenu', event => { if (enabled.checked) event.preventDefault(); });
        for (const name of ['pointercancel', 'lostpointercapture']) canvas.addEventListener(name, event => {
            if (pointer && pointer.id === event.pointerId) closeControl('Pointer canceled; release requested.');
        });
        window.addEventListener('blur', () => { focused = false; closeControl('Control paused while the window is unfocused.'); }, { signal });
        window.addEventListener('focus', () => { focused = true; }, { signal });
        window.addEventListener('pagehide', () => closeControl(), { signal });
        window.addEventListener('keydown', event => {
            if (event.key === 'Escape') closeControl('Pointer canceled; release requested.');
            if (event.key === 'Alt') {
                if (!optionHeld && !pointer) optionCenter = hover ? [...hover] : null;
                optionHeld = true;
                if (!pointer) showPinch(hover);
            }
        }, { signal });
        window.addEventListener('keyup', event => {
            if (event.key !== 'Alt' || event.getModifierState?.('Alt')) return;
            optionHeld = false;
            optionCenter = null;
            if (pointer?.pinch && !pointer.trackpad) {
                const current = pointer;
                releaseCapture();
                send(pointerEvent('pointer_up', current, current.last));
            }
            showPinch(null);
        }, { signal });
        document.addEventListener('visibilitychange', () => {
            if (document.hidden) closeControl('Control paused while the page is hidden.');
        }, { signal });
        for (const [action, button] of Object.entries(buttons)) button.addEventListener('click', () => {
            if (button.disabled || !ready?.actions.includes(action) || !currentFrame()) return;
            send({ type: 'navigation', action, frame_seq: displayed.sequence, mapping: displayed.mapping });
        });
        enabled.addEventListener('change', () => {
            setViewOnly(false);
            disconnected();
            status.textContent = enabled.checked ? 'Start or restart playback to enable control mapping.' : 'Control is off.';
        });
        updateButtons();
        return { enabled: () => enabled.checked, frame, disconnected, playing(value) {
            playing = value;
            if (!value) { setViewOnly(false); disconnected(); }
        } };
    };
})();
