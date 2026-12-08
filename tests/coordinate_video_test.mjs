import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../src/agent/internal/agent/web_ui/scripts/coordinate-video.js', import.meta.url), 'utf8');

function preview(chunks, following = [], byteArray = Uint8Array) {
    const nodes = new Map();
    let draws = 0, releases = 0, canceled = false, requests = 0, bytesRead = 0;
    const connections = [chunks, ...following];
    const timers = new Map();
    let timerID = 0;
    const context = { drawImage() { draws++; } };
    for (const id of ['videoToggle', 'videoFPS', 'videoQuality', 'videoStatus', 'videoStats', 'videoPanel', 'videoCanvas']) {
        nodes.set(id, { value: id === 'videoFPS' ? '30' : '80', listeners: {},
            addEventListener(event, callback) { this.listeners[event] = callback; },
            getContext() { return context; } });
    }
    const document = { hidden: false, listeners: {}, getElementById: id => nodes.get(id),
        addEventListener(event, callback) { this.listeners[event] = callback; } };
    const window = { listeners: {}, addEventListener(event, callback) { this.listeners[event] = callback; } };
    let now = 0;
    vm.runInNewContext(source, {
        document, window, AbortController, TextDecoder, Uint8Array: byteArray, Blob, TypeError,
        setTimeout(callback, delay) { timers.set(++timerID, { callback, delay }); return timerID; },
        clearTimeout(id) { timers.delete(id); },
        performance: { now: () => now += 1000 },
        async createImageBitmap() { return { width: 1920, height: 1080, close() { releases++; } }; },
        async fetch(url, options) {
            requests++;
            assert.equal(url, '/api/coordinate-debug/video?fps=30&quality=80');
            const connection = connections.shift() ?? { status: 503 };
            if (connection instanceof Error) throw connection;
            if (!Array.isArray(connection)) {
                return { ok: false, status: connection.status, text: async () => 'Service unavailable' };
            }
            return { ok: true, headers: new Map([['content-type', 'multipart/x-mixed-replace; boundary=aico-frame']]),
                body: { getReader() { return {
                    async read() {
                        if (connection.length) {
                            const value = connection.shift();
                            bytesRead += value.byteLength;
                            return { value, done: false };
                        }
                        if (options.signal.aborted) throw new Error('aborted');
                        return { done: true };
                    },
                    async cancel() { canceled = true; }
                }; } } };
        }
    });
    return { nodes, document, window, timers,
        get draws() { return draws; }, get releases() { return releases; },
        get canceled() { return canceled; }, get requests() { return requests; },
        get bytesRead() { return bytesRead; },
        retry() {
            assert.equal(timers.size, 1);
            const [id, timer] = timers.entries().next().value;
            timers.delete(id);
            timer.callback();
        } };
}

const settle = () => new Promise(resolve => setImmediate(resolve));

function part(seq, size = 4) {
    return Buffer.concat([Buffer.from(`--aico-frame\r\nContent-Type: image/jpeg\r\nContent-Length: ${size}\r\nX-Frame-Seq: ${seq}\r\n\r\n`),
        Buffer.from([0xff, 0xd8, 0xff, 0xd9]), Buffer.from('\r\n')]);
}

test('video preview handles fragmented multipart data and releases decoded frames', async () => {
    const bytes = Buffer.concat([part(1), part(2)]);
    const app = preview(Array.from(bytes, byte => new Uint8Array([byte])));
    const playback = app.nodes.get('videoToggle').listeners.click();
    await settle();
    assert.equal(app.draws, 2);
    assert.equal(app.releases, 2);
    assert.equal(app.nodes.get('videoCanvas').width, 1920);
    assert.match(app.nodes.get('videoStats').textContent, /1920 × 1080.*FPS.*Mbps.*2 frames.*sequence 2/);
    assert.match(app.nodes.get('videoStatus').textContent, /Reconnecting.*Video stream ended/);
    assert.equal(app.nodes.get('videoToggle').textContent, 'Stop preview');
    app.nodes.get('videoToggle').listeners.click();
    await playback;
    assert.equal(app.nodes.get('videoToggle').textContent, 'Start video preview');
    assert.equal(app.nodes.get('videoFPS').disabled, false);
    assert.equal(app.canceled, true);
});

test('video preview rejects oversized frames before allocating or decoding them', async () => {
    const size = 100 * 1024 * 1024;
    const bytes = part(1, size);
    const headerEnd = bytes.indexOf('\r\n\r\n') + 4;
    const allocations = [];
    const byteArray = new Proxy(Uint8Array, {
        construct(target, args) {
            allocations.push(args[0]);
            // Record a forbidden allocation without actually consuming 100 MiB.
            return new target(args[0] === size ? 0 : args[0]);
        }
    });
    const app = preview([bytes.subarray(0, headerEnd), bytes.subarray(headerEnd)], [], byteArray);
    await app.nodes.get('videoToggle').listeners.click();
    assert.equal(app.bytesRead, headerEnd);
    assert.equal(allocations.includes(size), false);
    assert.equal(app.draws, 0);
    assert.match(app.nodes.get('videoStatus').textContent, /Invalid video frame/);
    assert.equal(app.canceled, true);
});

test('video preview continues decoding frames when the tab is hidden', async () => {
    const app = preview([part(1), part(2)]);
    const playback = app.nodes.get('videoToggle').listeners.click();
    app.document.hidden = true;
    app.document.listeners.visibilitychange?.();
    await settle();
    assert.equal(app.draws, 2);
    assert.equal(app.releases, 2);
    assert.equal(app.canceled, true);
    assert.match(app.nodes.get('videoStatus').textContent, /Reconnecting/);
    app.nodes.get('videoToggle').listeners.click();
    await playback;
    assert.equal(app.nodes.get('videoToggle').textContent, 'Start video preview');
});

test('video preview reconnects after truncated frames and recovery responses with backoff', async () => {
    const app = preview([Buffer.concat([part(1), part(2).subarray(0, 12)])],
        [{ status: 503 }, new TypeError('Network connection lost'),
            { status: 503 }, { status: 503 }, { status: 503 }, [part(3)]]);
    const playback = app.nodes.get('videoToggle').listeners.click();
    await settle();
    assert.equal(app.draws, 1);
    for (const delay of [500, 1000, 2000, 4000, 5000, 5000]) {
        assert.equal(app.timers.values().next().value.delay, delay);
        app.retry();
        await settle();
    }
    assert.equal(app.requests, 7);
    assert.equal(app.draws, 2);
    assert.equal(app.releases, 2);
    assert.match(app.nodes.get('videoStats').textContent, /2 frames.*sequence 3/);
    assert.equal(app.timers.values().next().value.delay, 500);
    app.nodes.get('videoToggle').listeners.click();
    await playback;
});

test('stopping or leaving the page cancels pending reconnects', async () => {
    for (const action of ['stop', 'pagehide']) {
        const app = preview([], [{ status: 503 }]);
        const playback = app.nodes.get('videoToggle').listeners.click();
        await settle();
        if (action === 'stop') app.nodes.get('videoToggle').listeners.click();
        else app.window.listeners.pagehide();
        await playback;
        assert.equal(app.timers.size, 0);
        assert.equal(app.requests, 1);
        assert.equal(app.nodes.get('videoStatus').textContent, 'Stopped');
    }
});

test('video preview does not retry authorization failures', async () => {
    const app = preview({ status: 403 });
    await app.nodes.get('videoToggle').listeners.click();
    assert.equal(app.requests, 1);
    assert.equal(app.timers.size, 0);
    assert.match(app.nodes.get('videoStatus').textContent, /Preview stopped/);
    assert.equal(app.nodes.get('videoToggle').textContent, 'Start video preview');
});
