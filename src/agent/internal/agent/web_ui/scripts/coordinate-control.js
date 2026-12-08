(() => {
    'use strict';
    window.AicoVideoControl = canvas => {
        const enabled = document.getElementById('videoControlEnabled');
        const mode = document.getElementById('videoGesture');
        const status = document.getElementById('videoControlStatus');
        let playing = false, displayed = null, gesture = null, pending = null;
        const maxFrameAge = 2000;

        function cancelGesture(message) {
            const previous = gesture;
            gesture = null;
            if (previous && canvas.hasPointerCapture(previous.id)) canvas.releasePointerCapture(previous.id);
            if (previous && message) status.textContent = message;
        }

        function disconnected() {
            displayed = null;
            cancelGesture('Gesture canceled: video connection interrupted.');
            canvas.classList.remove('controllable');
            if (enabled.checked && !pending) status.textContent = 'Waiting for a current video frame…';
        }

        function readFrame({ headers, width, height }) {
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
            return { mapping, crop, width, height, sequence: headers['x-frame-seq'], at: performance.now(),
                key: JSON.stringify([mapping, crop, width, height]) };
        }

        function frame(data) {
            if (!playing || !enabled.checked) return;
            const next = readFrame(data);
            if (!next) {
                disconnected();
                if (!pending) status.textContent = 'Control unavailable: this frame has no valid coordinate mapping.';
                return;
            }
            const first = !displayed;
            if (gesture && gesture.frame.key !== next.key) cancelGesture('Gesture canceled: screen geometry or touchpad direction changed.');
            displayed = next;
            canvas.classList.add('controllable');
            if (first && !pending) status.textContent = 'Ready · gestures are sent when you release.';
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

        function addPoint(current, event) {
            const p = point(event, current.frame, true);
            if (!p) return;
            const last = current.path[current.path.length - 1];
            if (p[0] !== last[0] || p[1] !== last[1]) {
                // Keep both endpoints while bounding long pointer recordings.
                if (current.path.length >= 64) current.path = current.path.filter((_, i) => i % 2 === 0);
                current.path.push(p);
            }
            if (!current.moved && Math.hypot(event.clientX - current.x, event.clientY - current.y) >= 6) {
                current.moved = true;
                current.movedAt = performance.now();
            }
        }

        async function submit(current, input, label) {
            const request = new AbortController();
            pending = request;
            const started = performance.now();
            const frameAge = Math.round(started - displayed.at);
            const timeout = setTimeout(() => request.abort(), 10000);
            status.textContent = 'Sending ' + label + '…';
            try {
                const response = await fetch('/api/coordinate-debug/control', {
                    method: 'POST', headers: { 'Content-Type': 'application/json' }, signal: request.signal,
                    body: JSON.stringify({ frame_seq: current.frame.sequence, mapping: current.frame.mapping, gesture: input })
                });
                const result = await response.json();
                if (!response.ok || !result.success) throw new Error(result.error || 'Control request failed');
                if (pending === request) status.textContent = label + ' completed · ' + Math.round(performance.now() - started) +
                    ' ms request · displayed frame age ' + frameAge + ' ms · sequence ' + current.frame.sequence;
            } catch (error) {
                if (pending === request) status.textContent = 'Control result unknown or failed: ' +
                    (request.signal.aborted ? 'request canceled or timed out' : error.message) + '. Check the video before trying again.';
            } finally {
                clearTimeout(timeout);
                if (pending === request) pending = null;
            }
        }

        canvas.addEventListener('pointerdown', event => {
            if (!enabled.checked || !playing || event.isPrimary === false || event.button !== 0) return;
            event.preventDefault();
            if (pending || gesture) return;
            if (!displayed || performance.now() - displayed.at > maxFrameAge) {
                status.textContent = 'Control paused: wait for a current video frame.';
                return;
            }
            const p = point(event, displayed, false);
            if (!p) { status.textContent = 'Select a point inside the phone screen; black bars are excluded.'; return; }
            gesture = { id: event.pointerId, frame: displayed, path: [p], mode: mode.value,
                x: event.clientX, y: event.clientY, started: performance.now(), moved: false, movedAt: 0 };
            canvas.setPointerCapture(event.pointerId);
            status.textContent = 'Recording gesture · release to send, Escape to cancel.';
        });

        canvas.addEventListener('pointermove', event => {
            if (gesture && event.pointerId === gesture.id) { event.preventDefault(); addPoint(gesture, event); }
        });

        canvas.addEventListener('pointerup', event => {
            if (!gesture || event.pointerId !== gesture.id) return;
            event.preventDefault();
            const current = gesture;
            addPoint(current, event);
            cancelGesture();
            if (!displayed || displayed.key !== current.frame.key || performance.now() - displayed.at > maxFrameAge) {
                status.textContent = 'Gesture canceled: video frame is stale or screen geometry changed.';
                return;
            }
            const elapsed = Math.round(performance.now() - current.started);
            if (elapsed > 5000) { status.textContent = 'Gesture canceled: keep gestures under 5 seconds.'; return; }
            const [x, y] = current.path[0];
            let input, label;
            if (current.mode === 'long' && current.moved) {
                status.textContent = 'Long press canceled: keep the pointer still, or choose drag mode.';
                return;
            }
            if (current.mode === 'double') {
                if (current.moved) { status.textContent = 'Double tap canceled: keep the pointer still.'; return; }
                input = { operation: 'double_click', double_click: { x, y, button: 'left' } };
                label = 'Double tap';
            } else if (current.moved && current.path.length >= 2 && current.path.some(p => p[0] !== x || p[1] !== y)) {
                const drag = current.mode === 'drag' || current.movedAt - current.started >= 500;
                input = { operation: 'swipe', swipe: { path: current.path, button: 'left',
                    duration_ms: Math.max(50, Math.min(5000, Math.round(performance.now() - current.movedAt))),
                    hold_before_ms: drag ? 600 : 0, hold_after_ms: drag ? 200 : 0 } };
                label = drag ? 'Drag' : 'Swipe';
            } else {
                const hold = current.mode === 'long' || current.mode === 'drag' || elapsed >= 500;
                input = { operation: 'click', click: { x, y, button: 'left', hold_ms: hold ? Math.max(600, Math.min(2000, elapsed)) : 0 } };
                label = hold ? 'Long press' : 'Tap';
            }
            return submit(current, input, label);
        });

        for (const name of ['pointercancel', 'lostpointercapture']) canvas.addEventListener(name, event => {
            if (gesture && event.pointerId === gesture.id) cancelGesture('Gesture canceled.');
        });
        canvas.addEventListener('contextmenu', event => { if (enabled.checked && playing) event.preventDefault(); });
        mode.addEventListener('change', () => cancelGesture('Gesture canceled: mode changed.'));
        window.addEventListener('blur', () => cancelGesture('Gesture canceled: page lost focus.'));
        window.addEventListener('keydown', event => { if (event.key === 'Escape') cancelGesture('Gesture canceled.'); });
        document.addEventListener('visibilitychange', () => { if (document.hidden) cancelGesture('Gesture canceled: page hidden.'); });
        return {
            enabled: () => enabled.checked,
            frame, disconnected,
            playing(value) {
                playing = value;
                enabled.disabled = value;
                mode.disabled = !value || !enabled.checked;
                disconnected();
                if (!value) {
                    pending?.abort();
                    pending = null;
                    status.textContent = enabled.checked ? 'Start preview to control the phone.' : 'Control is off.';
                }
            }
        };
    };
})();
