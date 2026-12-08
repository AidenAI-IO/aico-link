import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../src/agent/internal/agent/web_ui/scripts/coordinate-control.js', import.meta.url), 'utf8');

function setup(fetchResult = async () => ({ ok: true, json: async () => ({ success: true }) })) {
    let now = 0, captured = null;
    const nodes = new Map();
    const target = () => ({ listeners: {}, addEventListener(name, fn) { this.listeners[name] = fn; } });
    for (const id of ['videoControlEnabled', 'videoGesture', 'videoControlStatus']) nodes.set(id, target());
    nodes.get('videoControlEnabled').checked = true;
    nodes.get('videoGesture').value = 'auto';
    const canvas = { ...target(), classList: { add() {}, remove() {} },
        getBoundingClientRect: () => ({ left: 10, top: 20, width: 960, height: 540 }),
        setPointerCapture(id) { captured = id; }, hasPointerCapture: id => captured === id,
        releasePointerCapture() { captured = null; } };
    const window = target();
    const document = { ...target(), getElementById: id => nodes.get(id), hidden: false };
    const requests = [];
    vm.runInNewContext(source, { window, document, AbortController, performance: { now: () => now }, setTimeout, clearTimeout,
        fetch: async (url, options) => { requests.push({ url, ...JSON.parse(options.body) }); return fetchResult(options); } });
    const remote = window.AicoVideoControl(canvas);
    remote.playing(true);
    const frame = (overrides = {}) => remote.frame({ width: 1920, height: 1080, headers: {
        'x-frame-width': '1920', 'x-frame-height': '1080', 'x-frame-seq': '42',
        'x-frame-source-width': '1920', 'x-frame-source-height': '1080',
        'x-frame-crop-x': '0', 'x-frame-crop-y': '0', 'x-frame-crop-width': '1920', 'x-frame-crop-height': '1080',
        'x-frame-active-x': '656', 'x-frame-active-y': '0', 'x-frame-active-width': '608', 'x-frame-active-height': '1080', ...overrides } });
    const pointer = (name, x = 490, y = 290, extra = {}) => canvas.listeners[name]({ pointerId: 1, isPrimary: true,
        button: 0, clientX: x, clientY: y, preventDefault() {}, ...extra });
    frame();
    return { remote, nodes, canvas, document, window, requests, frame, pointer,
        advance(ms) { now += ms; }, get status() { return nodes.get('videoControlStatus').textContent; } };
}

test('remote tap maps a CSS-scaled full HDMI frame through its active area', async () => {
    const app = setup();
    app.pointer('pointerdown');
    app.advance(100);
    await app.pointer('pointerup');
    assert.equal(app.requests.length, 1);
    const request = app.requests[0];
    assert.equal(request.url, '/api/coordinate-debug/control');
    assert.deepEqual(request.gesture.click, { x: 500, y: 500, button: 'left', hold_ms: 0 });
    assert.equal(request.mapping.active_area.x, 656);
    assert.equal(request.frame_seq, '42');
    assert.match(app.status, /Tap completed/);
});

test('remote control excludes black bars and rejects stale or malformed frame mappings', async () => {
    const app = setup();
    app.pointer('pointerdown', 50, 290);
    await app.pointer('pointerup', 50, 290);
    assert.equal(app.requests.length, 0);
    app.advance(2001);
    app.pointer('pointerdown');
    await app.pointer('pointerup');
    assert.match(app.status, /current video frame/);
    app.frame({ 'x-frame-active-width': 'NaN' });
    app.pointer('pointerdown');
    await app.pointer('pointerup');
    assert.equal(app.requests.length, 0);
});

test('remote gestures map cropped video back to source coordinates', async () => {
    const app = setup();
    app.frame({ 'x-frame-crop-x': '656', 'x-frame-crop-width': '608' });
    app.pointer('pointerdown', 10, 20);
    await app.pointer('pointerup', 10, 20);
    assert.deepEqual(app.requests[0].gesture.click, { x: 0, y: 0, button: 'left', hold_ms: 0 });
});

test('remote double tap and long press use complete provider operations', async () => {
    for (const [mode, operation] of [['double', 'double_click'], ['long', 'click'], ['auto', 'click']]) {
        const app = setup();
        app.nodes.get('videoGesture').value = mode;
        app.pointer('pointerdown');
        app.advance(650);
        await app.pointer('pointerup');
        assert.equal(app.requests[0].gesture.operation, operation);
        if (operation === 'click') assert.equal(app.requests[0].gesture.click.hold_ms, 650);
    }
});

test('remote drag buffers a bounded path, submits once, and blocks concurrent gestures', async () => {
    let finish;
    const app = setup(() => new Promise(resolve => { finish = resolve; }));
    app.nodes.get('videoGesture').value = 'drag';
    app.pointer('pointerdown', 400, 200);
    for (let i = 1; i < 150; i++) {
        app.advance(5);
        app.pointer('pointermove', 400 + i, 200 + i);
    }
    const sent = app.pointer('pointerup', 550, 350);
    assert.equal(app.requests.length, 1);
    const swipe = app.requests[0].gesture.swipe;
    assert.ok(swipe.path.length <= 64 && swipe.path.length >= 2);
    assert.equal(swipe.hold_before_ms, 600);
    assert.equal(swipe.hold_after_ms, 200);
    app.pointer('pointerdown');
    await app.pointer('pointerup');
    assert.equal(app.requests.length, 1);
    finish({ ok: true, json: async () => ({ success: true }) });
    await sent;
});

test('remote recording cancels on geometry changes, lost capture, hidden page, Escape and reconnect', async () => {
    for (const cancel of [
        app => app.frame({ 'x-frame-active-x': '650' }),
        app => app.frame({ 'x-frame-touchpad-turn': '1' }),
        app => app.pointer('lostpointercapture'),
        app => { app.document.hidden = true; app.document.listeners.visibilitychange(); },
        app => app.window.listeners.keydown({ key: 'Escape' }),
        app => app.remote.disconnected(),
        app => app.remote.playing(false)
    ]) {
        const app = setup();
        app.pointer('pointerdown');
        cancel(app);
        await app.pointer('pointerup');
        assert.equal(app.requests.length, 0);
    }
});

test('remote failures are reported without replaying the gesture', async () => {
    const app = setup(async () => { throw new Error('Connection lost'); });
    app.pointer('pointerdown');
    await app.pointer('pointerup');
    assert.equal(app.requests.length, 1);
    assert.match(app.status, /Check the video before trying again/);
});

test('explicit long press cancels movement instead of sending a swipe', async () => {
    const app = setup();
    app.nodes.get('videoGesture').value = 'long';
    app.pointer('pointerdown');
    app.advance(100);
    app.pointer('pointermove', 510, 310);
    app.advance(100);
    await app.pointer('pointerup', 510, 310);
    assert.equal(app.requests.length, 0);
    assert.match(app.status, /Long press canceled/);
});
