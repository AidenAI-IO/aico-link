import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../src/agent/internal/agent/web_ui/scripts/coordinate-video.js', import.meta.url), 'utf8');
const settle = () => new Promise(resolve => setImmediate(resolve));

function preview({ supported = true, control = true, hevc = false, capabilities = true, httpStatus = [204], hevcFmtp = 'profile-id=1;tier-flag=0;level-id=153;tx-mode=SRST' } = {}) {
    const nodes = new Map(), sockets = [], peers = [], timers = new Map(), frames = [];
    let timerID = 0, callbackID = 0, callback, disconnected = 0, now = 123;
    for (const id of ['videoToggle', 'videoFPS', 'videoBitrate', 'videoStatus', 'videoStats', 'videoPanel', 'videoCanvas']) {
        nodes.set(id, { value: id === 'videoFPS' ? '30' : '4000000', listeners: {},
            addEventListener(name, handler) { this.listeners[name] = handler; },
            removeEventListener(name) { delete this.listeners[name]; } });
    }
    const video = nodes.get('videoCanvas');
    Object.assign(video, { videoWidth: 1920, videoHeight: 1080, srcObject: null,
        play: async () => {},
        requestVideoFrameCallback(handler) { callback = handler; return ++callbackID; },
        cancelVideoFrameCallback() { callback = undefined; } });
    class Socket extends EventTarget {
        constructor(url) { super(); this.url = url; sockets.push(this); queueMicrotask(() => this.dispatchEvent(new Event('open'))); }
        send(body) { this.sent = JSON.parse(body); }
        close() { if (this.closed) return; this.closed = true; this.dispatchEvent(new Event('close')); this.onclose?.(); }
        message(value) { this.onmessage?.({ data: JSON.stringify(value) }); }
    }
    class Peer {
        constructor() { this.connectionState = 'new'; this.iceGatheringState = 'complete'; peers.push(this); }
        createDataChannel() { return this.data = {}; }
        addTransceiver() { return { setCodecPreferences: codecs => { this.codecs = codecs; } }; }
        async createOffer() { return { type: 'offer', sdp: 'offer' }; }
        async setLocalDescription(offer) { this.localDescription = offer; }
        async setRemoteDescription(answer) { this.answer = answer; this.connectionState = 'connected'; this.onconnectionstatechange?.(); }
        async getStats() { return new Map(); }
        close() { this.closed = true; this.connectionState = 'closed'; this.onconnectionstatechange?.(); }
    }
    const document = { hidden: false, getElementById: id => nodes.get(id) };
    const window = { listeners: {}, addEventListener(name, handler) { this.listeners[name] = handler; },
        AicoVideoControl: () => ({ enabled: () => control, playing() {}, disconnected() { disconnected++; }, frame: value => frames.push(value) }) };
    vm.runInNewContext(source, {
        document, window, location: { protocol: 'http:', host: 'board:8080' }, AbortController, DOMException,
        fetch: async () => { const status = httpStatus.length > 1 ? httpStatus.shift() : httpStatus[0]; return { ok: status >= 200 && status < 300, status }; },
        RTCPeerConnection: Peer, WebSocket: Socket, performance: { now: () => now },
        RTCRtpReceiver: capabilities ? { getCapabilities: () => ({ codecs: [{ mimeType: 'video/VP8' }, ...(supported ? [{ mimeType: 'video/H264' }] : []), ...(hevc ? [{ mimeType: 'video/H265', sdpFmtpLine: hevcFmtp }] : [])] }) } : {},
        setTimeout(fn, delay) { timers.set(++timerID, { fn, delay }); return timerID; }, clearTimeout(id) { timers.delete(id); },
        setInterval(fn, delay) { timers.set(++timerID, { fn, delay }); return timerID; }, clearInterval(id) { timers.delete(id); }
    });
    return { nodes, sockets, peers, timers, frames, document, window,
        advance(milliseconds) { now += milliseconds; },
        get disconnected() { return disconnected; },
        start() { nodes.get('videoToggle').listeners.click(); },
        stop() { nodes.get('videoToggle').listeners.click(); },
        metadata(timestamp, sequence) { peers[0].data.onmessage({ data: JSON.stringify({ rtp_timestamp: timestamp, headers: { 'x-frame-seq': String(sequence), 'x-frame-width':'1920', 'x-frame-height':'1080' } }) }); },
        display(timestamp) { assert.ok(callback); callback(0, { rtpTimestamp: timestamp }); }
    };
}

test('Inspector closes the peer, signaling and pending reconnects with the card', async () => {
    for (const retry of [false, true]) {
        const app = preview();
        app.nodes.delete('videoToggle');
        app.nodes.delete('videoFPS');
        app.nodes.delete('videoBitrate');
        const lifetime = new AbortController();
        app.window.AicoVideoPreview(lifetime.signal);
        await settle();
        assert.equal(app.sockets.length, 1);
        assert.match(app.sockets[0].url, /control=1/);
        if (retry) { app.sockets[0].close(); await settle(); }
        lifetime.abort();
        await settle();
        assert.ok(app.peers[0].closed && app.sockets[0].closed);
        assert.equal(app.timers.size, 0);
    }
});

test('H.264 negotiates the native video receiver and binds coordinates to the displayed RTP frame', async () => {
    const app = preview(); app.start(); await settle();
    assert.equal(app.sockets.length, 1);
    assert.equal(app.sockets[0].url, 'ws://board:8080/api/coordinate-debug/video?fps=30&bitrate=4000000&codec=h264&control=1');
    assert.equal(app.peers[0].codecs.length, 1);
    assert.equal(app.peers[0].codecs[0].mimeType, 'video/H264');
    assert.equal(app.sockets[0].sent.type, 'offer');
    app.sockets[0].message({ type: 'answer', sdp: 'answer' }); await settle();
    app.metadata(100, 1); app.metadata(200, 2); app.display(100);
    assert.equal(app.frames.at(-1).headers['x-frame-seq'], '1');
    const before = app.disconnected;
    app.display(300);
    assert.equal(app.disconnected, before, 'short metadata jitter must not disconnect a held pointer');
    assert.equal(app.frames.length, 1, 'must not use a future frame mapping');
    app.metadata(300, 3);
    assert.equal(app.frames.at(-1).headers['x-frame-seq'], '3', 'late metadata may bind only to its displayed frame');
    assert.equal(app.frames.at(-1).presentedAt, 123, 'metadata must retain the original presentation time');
    app.stop(); await settle();
    assert.equal(app.timers.size, 0);
    assert.ok(app.peers[0].closed && app.sockets[0].closed);
    assert.equal(app.nodes.get('videoCanvas').srcObject, null);
});

test('missing capability APIs and invalid first HEVC frames stop cleanly', async () => {
    const unsupported = preview({ capabilities: false }); unsupported.start(); await settle();
    assert.match(unsupported.nodes.get('videoStatus').textContent, /cannot query/);
    assert.equal(unsupported.nodes.get('videoFPS').disabled, false);
    assert.equal(unsupported.sockets.length, 0);
    const invalid = preview({ hevc: true }); invalid.start(); await settle();
    invalid.sockets[0].message({ type: 'error', error: 'invalid video frame', invalid_frame: true, codec_unavailable: true });
    await settle();
    assert.equal(invalid.sockets.length, 1, 'invalid frames must not trigger codec fallback');
    assert.equal(invalid.timers.size, 0);
    assert.match(invalid.nodes.get('videoStatus').textContent, /invalid video frame/);
});

test('access denial is terminal on startup and after a transient WebSocket failure', async () => {
    for (const status of [401, 403]) {
        const app = preview({ httpStatus: [204, status] }); app.start(); await settle();
        app.sockets[0].close(); await settle();
        [...app.timers.values()].find(timer => timer.delay === 500).fn(); await settle();
        assert.equal(app.sockets.length, 1);
        assert.match(app.nodes.get('videoStatus').textContent, /access denied/);
        assert.equal(app.timers.size, 0);
    }
});

test('statistics use playback sample times and ignore stale reports and disposed attempts', async () => {
    const app = preview({ hevc: true }); app.start(); await settle();
    const video = app.nodes.get('videoCanvas');
    let rendered = 10;
    video.getVideoPlaybackQuality = () => ({ totalVideoFrames: rendered + 5, droppedVideoFrames: 5 });
    const poll = [...app.timers.values()].find(timer => timer.delay === 1000).fn;
    const report = timestamp => new Map([['video', { type: 'inbound-rtp', kind: 'video', timestamp, bytesReceived: timestamp * 1000, framesDecoded: timestamp * 30 / 1000 }]]);
    app.peers[0].getStats = async () => report(1000);
    app.advance(1777); // Stats collected at 1000 ms arrive at playback time 1900 ms.
    await poll();
    const pending = [];
    app.peers[0].getStats = () => new Promise(resolve => pending.push(resolve));
    const old = poll(), newer = poll();
    app.advance(100);
    rendered = 13; pending[1](report(2000)); await newer;
    assert.match(app.nodes.get('videoStats').textContent, /30\.0 FPS/);
    assert.match(app.nodes.get('videoStats').textContent, /8\.00 Mbps/, 'bandwidth still uses the statistics collection interval');
    const current = app.nodes.get('videoStats').textContent;
    pending[0](report(1500)); await old;
    assert.equal(app.nodes.get('videoStats').textContent, current);
    const abandoned = poll();
    app.sockets[0].message({ type: 'error', error: 'HEVC unavailable', codec_unavailable: true }); await settle();
    const fallback = app.nodes.get('videoStats').textContent;
    pending[2](report(3000)); await abandoned;
    assert.equal(app.nodes.get('videoStats').textContent, fallback);
    app.stop(); await settle();
});

test('unsupported H.264 and terminal errors stop playback without an MJPEG fallback', async () => {
    const unsupported = preview({ supported: false }); unsupported.start(); await settle();
    assert.equal(unsupported.sockets.length, 0);
    assert.match(unsupported.nodes.get('videoStatus').textContent, /does not support H.264/);
    const failed = preview(); failed.start(); await settle();
    failed.sockets[0].message({ type: 'error', error: 'hardware encoder unavailable' }); await settle();
    assert.match(failed.nodes.get('videoStatus').textContent, /hardware encoder unavailable/);
    assert.equal(failed.sockets.length, 1);
    assert.equal(failed.timers.size, 0);
    assert.equal(failed.nodes.get('videoFPS').disabled, false);
});

test('HEVC Main is preferred over H.264; incompatible profiles and levels use H.264', async () => {
    for (const [hevcFmtp, expected] of [
        ['profile-id=1;tier-flag=0;level-id=153;tx-mode=SRST', 'h265'],
        ['', 'h265'],
        ['profile-id=2;level-id=153', 'h264'],
        ['profile-id=1;tier-flag=1;level-id=153', 'h264'],
        ['profile-id=1;level-id=93', 'h264'],
        ['profile-id=1;level-id=153;tx-mode=MRST', 'h264']
    ]) {
        const app = preview({ hevc: true, hevcFmtp }); app.start(); await settle();
        assert.equal(new URL(app.sockets[0].url).searchParams.get('codec'), expected);
        assert.equal(app.peers[0].codecs[0].mimeType.toLowerCase(), 'video/' + expected);
        app.stop(); await settle();
        assert.equal(app.timers.size, 0);
    }
});

test('H.265 negotiation, encoder or decoder failure releases its session before H.264 fallback', async () => {
    for (const scenario of ['negotiation', 'encoder', 'no decoded frames', 'decoder error']) {
        const app = preview({ hevc: true }); app.start(); await settle();
        if (scenario === 'negotiation') {
            app.peers[0].setRemoteDescription = async () => { throw new Error('unsupported profile'); };
            app.sockets[0].message({ type: 'answer', sdp: 'answer' });
        } else if (scenario === 'encoder') {
            app.sockets[0].message({ type: 'error', error: 'HEVC encoder unavailable', codec_unavailable: true });
        } else {
            app.sockets[0].message({ type: 'answer', sdp: 'answer' }); await settle();
            if (scenario === 'no decoded frames') [...app.timers.values()].find(timer => timer.delay === 20000).fn();
            else app.nodes.get('videoCanvas').listeners.error();
        }
        await settle();
        assert.ok(app.peers[0].closed && app.sockets[0].closed, scenario);
        assert.equal(app.sockets.length, 2, scenario);
        assert.equal(new URL(app.sockets[1].url).searchParams.get('codec'), 'h264');
        app.sockets[1].message({ type: 'answer', sdp: 'answer' }); await settle();
        assert.match(app.nodes.get('videoStatus').textContent, /Playing.*H.264/);
        app.stop(); await settle();
        assert.equal(app.timers.size, 0, scenario);
        assert.ok(app.peers[1].closed && app.sockets[1].closed);
    }
});

test('a transient H.265 transport failure reconnects H.265 without downgrading', async () => {
    const app = preview({ hevc: true }); app.start(); await settle();
    app.sockets[0].close(); await settle();
    assert.match(app.nodes.get('videoStatus').textContent, /Reconnecting.*H.265/);
    [...app.timers.values()].find(timer => timer.delay === 500).fn(); await settle();
    assert.equal(new URL(app.sockets[1].url).searchParams.get('codec'), 'h265');
    app.stop(); await settle();
    assert.equal(app.timers.size, 0);
});

test('H.264 still retries a recovering source before its first frame', async () => {
    const app = preview(); app.start(); await settle();
    app.sockets[0].message({ type: 'error', error: 'source recovering', retryable: true, codec_unavailable: true }); await settle();
    assert.match(app.nodes.get('videoStatus').textContent, /Reconnecting.*H.264/);
    app.stop(); await settle();
    assert.equal(app.timers.size, 0);
});

test('backgrounding keeps the H.264 session, while navigation closes it', async () => {
    const app = preview(); app.start(); await settle();
    app.document.hidden = true;
    app.metadata(100, 1); app.display(100);
    assert.equal(app.frames.length, 1);
    assert.equal(app.peers[0].closed, undefined);
    app.window.listeners.pagehide(); await settle();
    assert.equal(app.timers.size, 0);
    assert.ok(app.peers[0].closed);
});

test('malformed metadata and connection timeouts release both transports', async () => {
    for (const scenario of ['metadata', 'timeout', 'close']) {
        const app = preview(); app.start(); await settle();
        if (scenario === 'metadata') app.peers[0].data.onmessage({ data: '{' });
        if (scenario === 'timeout') [...app.timers.values()].find(timer => timer.delay === 20000).fn();
        if (scenario === 'close') app.sockets[0].close();
        await settle();
        if (scenario !== 'metadata') {
            assert.match(app.nodes.get('videoStatus').textContent, /Reconnecting.*H.264/);
            app.stop(); await settle();
        }
        assert.equal(app.timers.size, 0, scenario);
        assert.ok(app.peers[0].closed, scenario);
        assert.ok(app.sockets[0].closed, scenario);
        assert.equal(app.sockets.length, 1, scenario);
    }
});


test('missing frame metadata cancels control after a bounded grace period', async () => {
    const app = preview(); app.start(); await settle();
    app.metadata(100, 1); app.display(100);
    const before = app.disconnected;
    app.display(200);
    [...app.timers.values()].find(timer => timer.delay === 150).fn();
    assert.equal(app.disconnected, before + 1);
    app.stop(); await settle();
});
