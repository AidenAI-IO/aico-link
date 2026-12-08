(() => {
    'use strict';
    const toggle = document.getElementById('videoToggle');
    const fps = document.getElementById('videoFPS');
    const quality = document.getElementById('videoQuality');
    const status = document.getElementById('videoStatus');
    const stats = document.getElementById('videoStats');
    const panel = document.getElementById('videoPanel');
    const canvas = document.getElementById('videoCanvas');
    const context = canvas.getContext('2d', { alpha: false });
    const remote = window.AicoVideoControl?.(canvas);
    let active = null;

    class RetryableVideoError extends Error {}

    function reconnectDelay(session, milliseconds) {
        return new Promise(resolve => {
            const finish = () => {
                clearTimeout(timer);
                session.signal.removeEventListener('abort', finish);
                resolve();
            };
            const timer = setTimeout(finish, milliseconds);
            session.signal.addEventListener('abort', finish, { once: true });
            if (session.signal.aborted) finish();
        });
    }

    // Consume each multipart frame before reading the next. Neither decoded
    // images nor network chunks accumulate when rendering is slower than input.
    function multipartReader(reader) {
        let chunk = new Uint8Array(0);
        let offset = 0;
        const decoder = new TextDecoder();
        async function refill() {
            if (offset < chunk.length) return;
            let result;
            try {
                result = await reader.read();
            } catch (error) {
                throw new RetryableVideoError(error.message);
            }
            if (result.done) throw new RetryableVideoError('Video stream ended.');
            chunk = result.value;
            offset = 0;
        }
        async function line() {
            let text = '';
            while (true) {
                await refill();
                const end = chunk.indexOf(10, offset);
                const next = end < 0 ? chunk.length : end + 1;
                text += decoder.decode(chunk.subarray(offset, next));
                offset = next;
                if (text.length > 8192) throw new Error('Invalid video header');
                if (end >= 0) return text.replace(/\r?\n$/, '');
            }
        }
        async function exact(length) {
            const bytes = new Uint8Array(length);
            let position = 0;
            while (position < length) {
                await refill();
                const count = Math.min(length - position, chunk.length - offset);
                bytes.set(chunk.subarray(offset, offset + count), position);
                offset += count;
                position += count;
            }
            return bytes;
        }
        return async () => {
            let boundary = await line();
            if (boundary === '') boundary = await line();
            if (boundary !== '--aico-frame') throw new Error('Invalid video boundary');
            const headers = {};
            for (let count = 0; ; count++) {
                if (count > 32) throw new Error('Too many video headers');
                const header = await line();
                if (!header) break;
                const separator = header.indexOf(':');
                if (separator < 0) throw new Error('Invalid video header');
                headers[header.slice(0, separator).toLowerCase()] = header.slice(separator + 1).trim();
            }
            const length = Number(headers['content-length']);
            if (headers['content-type'] !== 'image/jpeg' || !Number.isSafeInteger(length) || length < 4 || length > 64 * 1024 * 1024) {
                throw new Error('Invalid video frame');
            }
            return { bytes: await exact(length), sequence: headers['x-frame-seq'], headers };
        };
    }

    function setControls(playing) {
        toggle.textContent = playing ? 'Stop preview' : 'Start video preview';
        fps.disabled = quality.disabled = playing;
        remote?.playing(playing);
    }

    function stop(message = 'Stopped') {
        if (!active) return;
        const session = active;
        active = null;
        session.abort();
        setControls(false);
        status.textContent = message;
    }

    async function start() {
        const requestedFPS = Number(fps.value);
        const requestedQuality = Number(quality.value);
        if (!Number.isInteger(requestedQuality) || requestedQuality < 1 || requestedQuality > 100) {
            status.textContent = 'Enter JPEG quality from 1 to 100.';
            return;
        }
        const session = new AbortController();
        active = session;
        setControls(true);
        panel.hidden = false;
        status.textContent = 'Connecting…';
        stats.textContent = 'Waiting for frames…';
        let retryDelay = 500, total = 0;
        try {
            while (active === session) {
                let reader;
                let retry = false;
                try {
                    const response = await fetch('/api/coordinate-debug/video?fps=' + requestedFPS + '&quality=' + requestedQuality + (remote?.enabled() ? '&control=1' : ''), {
                        signal: session.signal, cache: 'no-store'
                    }).catch(error => { throw new RetryableVideoError(error.message); });
                    if (!response.ok) {
                        const message = (await response.text()).trim() || response.statusText;
                        if (response.status === 408 || response.status === 429 || response.status >= 500) {
                            throw new RetryableVideoError(message);
                        }
                        throw new Error(message);
                    }
                    if (!response.body || !response.headers.get('content-type')?.startsWith('multipart/x-mixed-replace')) {
                        throw new Error('Video streaming is unavailable in this browser.');
                    }
                    reader = response.body.getReader();
                    const next = multipartReader(reader);
                    let windowStart = performance.now();
                    let frames = 0, bytes = 0;
                    while (active === session) {
                        const frame = await next();
                        if (active !== session) break;
                        const bitmap = await createImageBitmap(new Blob([frame.bytes], { type: 'image/jpeg' }));
                        try {
                            if (active !== session) break;
                            if (canvas.width !== bitmap.width || canvas.height !== bitmap.height) {
                                canvas.width = bitmap.width;
                                canvas.height = bitmap.height;
                            }
                            context.drawImage(bitmap, 0, 0);
                            remote?.frame({ headers: frame.headers, width: bitmap.width, height: bitmap.height });
                        } finally {
                            bitmap.close();
                        }
                        frames++;
                        total++;
                        retryDelay = 500;
                        bytes += frame.bytes.length;
                        status.textContent = 'Playing · requested ' + requestedFPS + ' FPS';
                        const elapsed = (performance.now() - windowStart) / 1000;
                        if (elapsed >= 1 || total === 1) {
                            stats.textContent = canvas.width + ' × ' + canvas.height + ' · ' +
                                (elapsed >= 1 ? (frames / elapsed).toFixed(1) + ' FPS · ' + (bytes * 8 / elapsed / 1e6).toFixed(1) + ' Mbps · ' : '') +
                                total + ' frames · sequence ' + frame.sequence;
                            if (elapsed >= 1) { windowStart = performance.now(); frames = bytes = 0; }
                        }
                    }
                } catch (error) {
                    if (active !== session) break;
                    remote?.disconnected();
                    retry = error instanceof RetryableVideoError;
                    status.textContent = retry
                        ? 'Reconnecting in ' + (retryDelay / 1000) + 's · ' + error.message
                        : 'Preview stopped: ' + error.message;
                } finally {
                    if (reader) await reader.cancel().catch(() => {});
                }
                if (!retry || active !== session) break;
                await reconnectDelay(session, retryDelay);
                retryDelay = Math.min(retryDelay * 2, 5000);
            }
        } finally {
            session.abort();
            if (active === session) { active = null; setControls(false); }
        }
    }

    toggle.addEventListener('click', () => active ? stop() : start());
    window.addEventListener('pagehide', () => stop());
})();
