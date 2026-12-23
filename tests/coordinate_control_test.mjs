import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../src/agent/internal/agent/web_ui/scripts/coordinate-control.js', import.meta.url), 'utf8');

function setup({ actions = ['back', 'home', 'app_switch'], right = 'native', pinch = true, keyboard = true, keyboardText = true } = {}) {
    let now = 0, captured = null, nextTimer = 0;
    const timers = new Map(), nodes = new Map(), sockets = [], requests = [];
    const target = () => ({ listeners: {}, addEventListener(name, fn) { this.listeners[name] = fn; } });
    for (const id of ['videoControlEnabled', 'videoControlStatus', 'videoNavigation', 'videoBack', 'videoHome', 'videoAppSwitch', 'videoPinchOverlay', 'videoPinchFirst', 'videoPinchSecond', 'videoPinchCenter']) nodes.set(id, {...target(), style:{}});
    nodes.get('videoControlEnabled').checked = true;
    nodes.set('videoViewOnly', { hidden: true });
    const canvas = { ...target(), classList: { add() {}, remove() {} },
        focus() { document.activeElement = this; },
        blur() {
            if (document.activeElement !== this) return;
            document.activeElement = null;
            this.listeners.blur?.();
        },
        getBoundingClientRect: () => ({ left: 10, top: 20, width: 960, height: 540 }),
        setPointerCapture(id) { captured = id; }, hasPointerCapture: id => captured === id,
        releasePointerCapture() { captured = null; this.listeners.lostpointercapture({ pointerId: 1 }); } };
    const window = target();
    const document = { ...target(), getElementById: id => nodes.get(id), hidden: false, activeElement: null };
    class WebSocket {
        constructor(url) { this.url = url; sockets.push(this); }
        send(value) { requests.push(JSON.parse(value)); }
        close() { this.closed = true; }
        receive(value) { this.onmessage({ data: JSON.stringify(value) }); }
    }
    const setTimer = (fn, delay) => { const id = ++nextTimer; fn.delay = delay; timers.set(id, fn); return id; };
    vm.runInNewContext(source, { window, document, WebSocket, location: { protocol: 'http:', host: 'device:8080' },
        performance: { now: () => now }, setTimeout: setTimer, clearTimeout: id => timers.delete(id),
        setInterval: setTimer, clearInterval: id => timers.delete(id) });
    const remote = window.AicoVideoControl(canvas);
    remote.playing(true);
    const frame = (overrides = {}) => remote.frame({ width: 1920, height: 1080, headers: {
        'x-frame-width': '1920', 'x-frame-height': '1080', 'x-frame-seq': '42',
        'x-frame-source-width': '1920', 'x-frame-source-height': '1080',
        'x-frame-crop-x': '0', 'x-frame-crop-y': '0', 'x-frame-crop-width': '1920', 'x-frame-crop-height': '1080',
        'x-frame-active-x': '656', 'x-frame-active-y': '0', 'x-frame-active-width': '608', 'x-frame-active-height': '1080', ...overrides } });
    const pointer = (name, x = 490, y = 290, extra = {}) => canvas.listeners[name]?.({ pointerId: 1, isPrimary: true,
        button: 0, clientX: x, clientY: y, preventDefault() {}, ...extra });
    frame();
    const ready = () => sockets.at(-1).receive({ type: 'ready', live: true, actions, right_click: right, pinch, keyboard, keyboard_text: keyboardText });
    ready();
    const ack = (success = true) => sockets.at(-1).receive({ type: 'ack', id: requests.at(-1).id, success, error: 'Input failed' });
    const key = (key, extra = {}) => {
        const event = { key, preventDefault() { this.prevented = true; }, ...extra };
        canvas.listeners.keydown(event);
        return event;
    };
    const paste = text => canvas.listeners.paste({ clipboardData: { getData: () => text }, preventDefault() {} });
    return { remote, nodes, canvas, document, window, requests, sockets, timers, frame, pointer, ack, ready, key, paste,
        advance(ms) { now += ms; }, get status() { return nodes.get('videoControlStatus').textContent; } };
}

test('worker frames keep playback view-only until a new controllable frame arrives', () => {
    const app = setup();
    app.frame({ 'x-frame-view-only': '1' });
    assert.ok(app.sockets[0].closed);
    assert.equal(app.nodes.get('videoViewOnly').hidden, false);
    assert.equal(app.nodes.get('videoNavigation').hidden, true);
    app.advance(1500);
    app.frame({ 'x-frame-view-only': '1' });
    app.pointer('pointerdown');
    assert.equal(app.sockets.length, 1);
    assert.equal(app.requests.length, 0);
    app.frame({ 'x-frame-seq': '45' });
    assert.equal(app.nodes.get('videoViewOnly').hidden, true);
    assert.equal(app.sockets.length, 2);
    app.ready();
    app.pointer('pointerdown');
    assert.equal(app.requests[0].frame_seq, '45');
});

test('single click sends down immediately and exactly one up with pinned CSS mapping', () => {
    const app = setup();
    app.pointer('pointerdown');
    assert.equal(app.requests.length, 1);
    assert.equal(app.requests[0].type, 'pointer_down');
    assert.equal(app.requests[0].x, 500);
    assert.equal(app.requests[0].y, 500);
    assert.equal(app.requests[0].mapping.active_area.x, 656);
    assert.equal(app.requests[0].frame_seq, '42');
    app.pointer('pointerup');
    assert.equal(app.requests.length, 1, 'up waits for down acknowledgement');
    app.ack();
    assert.equal(app.requests[1].type, 'pointer_up');
    app.ack();
    app.pointer('click');
    assert.equal(app.requests.length, 2);
    assert.ok(!app.sockets[0].closed, 'normal lost capture must not cancel release');
});

test('Option drag sends two mirrored contacts, coalesces their moves and releases together', () => {
    const app = setup();
    app.pointer('pointermove', 490, 290);
    app.window.listeners.keydown({key:'Alt'});
    app.pointer('pointermove', 550, 200, {altKey:true});
    assert.equal(app.requests.length, 0, 'hover only previews contacts');
    assert.equal(app.nodes.get('videoPinchOverlay').hidden, false);
    app.pointer('pointerdown', 550, 200, {altKey:true});
    const down = app.requests[0];
    assert.equal(down.type, 'pinch_down');
    assert.equal(down.points.length, 2);
    assert.equal(down.points[0].x+down.points[1].x, 1000);
    assert.equal(down.points[0].y+down.points[1].y, 1000);
    assert.equal(down.x, undefined);
    assert.equal(down.mapping.active_area.x, 656);
    for (let i=0; i<20; i++) app.pointer('pointermove', 560+i, 190-i, {altKey:true,buttons:1});
    app.pointer('pointerup', 580, 170, {altKey:true,buttons:0});
    app.ack(); app.ack(); app.ack();
    assert.deepEqual(app.requests.map(r=>r.type), ['pinch_down','pinch_move','pinch_up']);
    assert.equal(app.nodes.get('videoPinchOverlay').hidden, true);
    assert.ok(!app.sockets[0].closed);
});

test('releasing Option ends both contacts and never turns a held mouse into a single-finger drag', () => {
    for (const release of [
        app => app.window.listeners.keyup({key:'Alt'}),
        app => app.pointer('pointermove', 570, 190, {altKey:false,buttons:1})
    ]) {
        const app=setup();
        app.pointer('pointerdown',550,200,{altKey:true});
        release(app);
        app.pointer('pointermove',600,220,{altKey:false,buttons:1});
        app.pointer('pointerup',600,220,{buttons:0});
        app.ack(); app.ack();
        assert.deepEqual(app.requests.map(r=>r.type),['pinch_down','pinch_up']);
        app.pointer('pointerdown'); app.pointer('pointerup'); app.ack(); app.ack();
        assert.deepEqual(app.requests.slice(2).map(r=>r.type),['pointer_down','pointer_up']);
    }
});

test('unsupported pinch and secondary buttons do not fall through to a single press', () => {
    for (const [pinch, x, y, button] of [[false,550,200,0],[true,550,200,2]]) {
        const app=setup({pinch});
        app.pointer('pointerdown',x,y,{altKey:true,button});
        assert.equal(app.requests.length,0);
    }
});

test('Option locks the center at the cursor when pressed, including off-center and cropped frames', () => {
    for (const cropped of [false,true]) {
        const app=setup();
        if(cropped) app.frame({'x-frame-crop-x':'656','x-frame-crop-width':'608'});
        // The same CSS point establishes the center before the modifier; it
        // must not drift to the later mouse-down or the video/screen center.
        app.pointer('pointermove',430,210);
        app.pointer('pointerdown',430,210); const center=[app.requests[0].x,app.requests[0].y];
        app.pointer('pointerup');app.ack();app.ack();
        app.pointer('pointermove',430,210);
        app.window.listeners.keydown({key:'Alt'});
        const marker={...app.nodes.get('videoPinchCenter').style};
        app.pointer('pointermove',460,230,{altKey:true});
        app.pointer('pointerdown',460,230,{altKey:true});app.ack();
        app.pointer('pointermove',500,250,{altKey:true,buttons:1});app.ack();
        for(const event of app.requests.filter(r=>r.type.startsWith('pinch_'))) {
            assert.equal(event.points[0].x+event.points[1].x,center[0]*2);
            assert.equal(event.points[0].y+event.points[1].y,center[1]*2);
        }
        assert.deepEqual({...app.nodes.get('videoPinchCenter').style},marker);
        assert.notEqual(center[0],500);
        app.window.listeners.keyup({key:'Alt'});app.ack();
    }
});

test('Option can start at the cursor without prior hover and keeps both points bounded near edges', () => {
    for(const [x,y] of [[490,290],[339,290],[640,290]]) {
        const app=setup();
        app.pointer('pointerdown',x,y,{altKey:true});app.ack();
        const down=app.requests[0];
        assert.equal(down.type,'pinch_down');
        const center=down.points[0].x+down.points[1].x;
        app.pointer('pointermove',1500,900,{altKey:true,buttons:1});app.ack();
        assert.ok(app.requests.at(-1).points.every(p=>p.x>=0&&p.x<=1000&&p.y>=0&&p.y<=1000));
        assert.equal(app.requests.at(-1).points[0].x+app.requests.at(-1).points[1].x,center);
        app.window.listeners.keyup({key:'Alt'});app.ack();
    }
});

test('trackpad pinch sends a real pair around the cursor and lifts it after inactivity; scroll stays native', () => {
    const app=setup();
    let prevented=0;
    const wheel=extra=>app.canvas.listeners.wheel({clientX:550,clientY:200,deltaY:-20,ctrlKey:true,preventDefault(){prevented++;},...extra});
    wheel({ctrlKey:false});
    assert.equal(app.requests.length,0);
    assert.equal(prevented,0,'ordinary two-finger scroll must not be intercepted');
    wheel();
    const down=app.requests[0];
    assert.equal(down.type,'pinch_down');
    const centerX=(down.points[0].x+down.points[1].x)/2;
    assert.ok(centerX>500,'pinch center follows the cursor');
    app.ack();
    const spread=app.requests[1];
    assert.equal(spread.type,'pinch_move');
    assert.ok(spread.points[0].x-spread.points[1].x>down.points[0].x-down.points[1].x,'spreading increases distance');
    assert.equal((spread.points[0].x+spread.points[1].x)/2,centerX);
    app.ack();
    wheel({deltaY:30}); app.ack();
    const pinch=app.requests[2];
    assert.ok(pinch.points[0].x-pinch.points[1].x<spread.points[0].x-spread.points[1].x);
    [...app.timers.values()].find(fn=>fn.delay===250)();
    assert.equal(app.requests.at(-1).type,'pinch_up');
    app.ack();
    assert.equal(app.nodes.get('videoPinchOverlay').hidden,true);
});

test('WebKit trackpad gestures clamp both contacts to the screen and end explicitly', () => {
    const app=setup();
    const gesture=(type,scale)=>app.canvas.listeners[type]({clientX:550,clientY:200,scale,preventDefault(){}});
    gesture('gesturestart',1); app.ack(); app.ack();
    gesture('gesturechange',100);
    assert.ok(app.requests.at(-1).points.every(p=>p.x>=0&&p.x<=1000&&p.y>=0&&p.y<=1000));
    app.ack();
    gesture('gesturechange',0.001); app.ack();
    const points=app.requests.at(-1).points;
    assert.ok(Math.abs(points[0].x-points[1].x)>=24,'contacts keep a nonzero separation');
    gesture('gestureend');
    assert.equal(app.requests.at(-1).type,'pinch_up');
    app.ack();
    app.remote.disconnected();
    assert.equal(app.timers.size,0);
});

test('trackpad, mouse and Option pinches never interleave; a disconnected gesture is never replayed', () => {
    const app=setup();
    const wheel=()=>app.canvas.listeners.wheel({clientX:550,clientY:200,deltaY:-5,ctrlKey:true,preventDefault(){}});
    app.pointer('pointerdown');
    wheel();
    assert.equal(app.requests.length,1);
    app.pointer('pointerup');app.ack();app.ack();
    wheel();
    app.pointer('pointerdown',550,200,{altKey:true});
    assert.equal(app.requests.at(-1).type,'pinch_down');
    app.window.listeners.blur();
    app.advance(1001);app.frame();
    assert.equal(app.requests.length,3,'no pinch move or release may be replayed on a new connection');
    assert.equal(app.timers.size,0);
});

test('a pinch loses both contacts on stale geometry, lost capture, blur or cancellation', () => {
    for (const cancel of [
        app=>app.frame({'x-frame-active-x':'650'}),
        app=>app.pointer('lostpointercapture'),
        app=>app.window.listeners.blur(),
        app=>app.window.listeners.keydown({key:'Escape'}),
        app=>{app.advance(2001);app.pointer('pointermove',550,200,{altKey:true});},
        app=>app.ack(false)
    ]) {
        const app=setup();
        app.pointer('pointerdown',550,200,{altKey:true});
        app.pointer('pointermove',570,180,{altKey:true});
        cancel(app);
        app.pointer('pointerup');
        assert.ok(app.sockets[0].closed);
        assert.equal(app.requests.length,1);
        assert.equal(app.nodes.get('videoPinchOverlay').hidden,true);
    }
});

test('natural double-click retains two down/up pairs while acknowledgements are slow', () => {
    const app = setup();
    for (let i = 0; i < 2; i++) { app.pointer('pointerdown'); app.pointer('pointerup'); app.pointer('click'); }
    app.pointer('dblclick');
    for (let i = 0; i < 4; i++) app.ack();
    assert.deepEqual(app.requests.map(r => r.type), ['pointer_down', 'pointer_up', 'pointer_down', 'pointer_up']);
});

test('drag coalesces only pending moves and preserves the final release outside the canvas', () => {
    const app = setup();
    app.pointer('pointerdown', 400, 200, { buttons: 1 });
    for (let i = 1; i < 150; i++) app.pointer('pointermove', 400 + i, 200 + i, { buttons: 1 });
    assert.equal(app.requests.length, 1);
    app.pointer('pointerup', 1500, 900, { buttons: 0 });
    app.ack();
    assert.equal(app.requests[1].type, 'pointer_move');
    app.ack();
    assert.equal(app.requests[2].type, 'pointer_up');
    assert.equal(app.requests[2].x, 1000);
    assert.equal(app.requests[2].y, 1000);
    app.ack();
    assert.equal(app.requests.length, 3);
});

test('right button identity survives the full pair and native context menu is suppressed', () => {
    const app = setup();
    app.pointer('pointerdown', 490, 290, { button: 2 });
    app.pointer('pointerup', 490, 290, { button: 2 });
    app.ack(); app.ack();
    assert.equal(app.requests[0].button, 'right');
    let prevented = false;
    app.canvas.listeners.contextmenu({ preventDefault() { prevented = true; } });
    assert.ok(prevented);
    const touch = setup({ right: 'long_press' });
    touch.pointer('pointerdown', 490, 290, { button: 1 });
    assert.equal(touch.requests.length, 0);
});

test('black bars, stale frames and malformed mappings cannot press the phone', () => {
    const app = setup();
    app.pointer('pointerdown', 50, 290);
    app.advance(2001);
    app.pointer('pointerdown');
    app.frame({ 'x-frame-active-width': 'NaN' });
    app.pointer('pointerdown');
    assert.equal(app.requests.length, 0);
});

test('cropped video maps its origin to the phone origin', () => {
    const app = setup();
    app.frame({ 'x-frame-crop-x': '656', 'x-frame-crop-width': '608' });
    app.pointer('pointerdown', 10, 20);
    assert.equal(app.requests[0].x, 0);
    assert.equal(app.requests[0].y, 0);
});

test('cancellation closes the owning connection and discards unsent input without replay', () => {
    for (const cancel of [
        app => app.frame({ 'x-frame-active-x': '650' }),
        app => app.frame({ 'x-frame-touchpad-turn': '1' }),
        app => app.pointer('lostpointercapture'),
        app => app.pointer('pointercancel'),
        app => { app.document.hidden = true; app.document.listeners.visibilitychange(); },
        app => app.window.listeners.blur(),
        app => app.window.listeners.keydown({ key: 'Escape' }),
        app => app.remote.disconnected(),
        app => app.remote.playing(false),
        app => app.sockets[0].onclose(),
        app => app.ack(false),
        app => { app.advance(2001); app.pointer('pointermove'); }
    ]) {
        const app = setup();
        app.pointer('pointerdown');
        app.pointer('pointermove', 500, 300);
        cancel(app);
        app.pointer('pointerup');
        assert.ok(app.sockets[0].closed);
        assert.equal(app.requests.length, 1);
        app.advance(1001); app.frame();
        assert.equal(app.requests.length, 1);
    }
});

test('platform navigation stays enabled for queued actions and keeps a stable status', () => {
    for (const actions of [['back', 'home', 'app_switch'], ['home', 'app_switch']]) {
        const app = setup({ actions });
        assert.equal(app.nodes.get('videoBack').hidden, !actions.includes('back'));
        assert.equal(app.nodes.get('videoHome').disabled, false);
        app.nodes.get('videoHome').listeners.click();
        assert.equal(app.requests[0].type, 'navigation');
        assert.equal(app.requests[0].action, 'home');
        const status = app.status;
        assert.equal(app.nodes.get('videoHome').disabled, false);
        app.nodes.get('videoAppSwitch').listeners.click();
        app.nodes.get('videoHome').listeners.click();
        assert.equal(app.requests.length, 1);
        app.ack();
        assert.equal(app.requests[1].action, 'app_switch');
        app.ack();
        assert.equal(app.requests[2].action, 'home');
        app.ack();
        assert.equal(app.nodes.get('videoHome').disabled, false);
        assert.equal(app.status, status, 'acknowledgements must not animate or rewrite status');
    }
});


test('chorded mouse buttons release the initiating contact on its intermediate move', () => {
    const app = setup();
    app.pointer('pointerdown', 490, 290, { buttons: 1 });
    app.pointer('pointermove', 490, 290, { button: 2, buttons: 3 });
    app.pointer('pointermove', 490, 290, { button: 0, buttons: 2 });
    app.pointer('pointerup', 490, 290, { button: 2, buttons: 0 });
    app.ack(); app.ack();
    assert.deepEqual(app.requests.map(r => r.type), ['pointer_down', 'pointer_up']);
    assert.ok(!app.sockets[0].closed);
});

test('slow acknowledgements cannot send queued input after its video becomes stale', () => {
    const app = setup();
    app.pointer('pointerdown');
    app.pointer('pointerup');
    app.advance(2001);
    app.ack();
    assert.equal(app.requests.length, 1);
    assert.ok(app.sockets[0].closed);
});


test('a delayed heartbeat acknowledgement never blocks a live press', () => {
    const app = setup();
    for (const fn of [...app.timers.values()]) fn();
    const ping = app.requests.find(r => r.type === 'ping');
    assert.ok(ping);
    app.pointer('pointerdown');
    assert.equal(app.requests.at(-1).type, 'pointer_down');
    app.advance(750);
    app.pointer('pointerup');
    app.ack();
    assert.equal(app.requests.at(-1).elapsed_ms, 750);
    app.sockets[0].receive({ type: 'ack', id: ping.id, success: true });
    app.ack();
    assert.ok(!app.sockets[0].closed);
});

test('queued double clicks retain each contact duration and pause while unfocused', () => {
    const app = setup();
    app.pointer('pointerdown'); app.advance(50); app.pointer('pointerup');
    app.pointer('pointerdown'); app.advance(750); app.pointer('pointerup');
    for (let i = 0; i < 4; i++) app.ack();
    assert.deepEqual(app.requests.filter(r => r.type === 'pointer_up').map(r => r.elapsed_ms), [50, 750]);
    app.window.listeners.blur();
    app.advance(1001); app.frame();
    assert.equal(app.sockets.length, 1);
    app.window.listeners.focus(); app.frame();
    assert.equal(app.sockets.length, 2);
});


test('late video metadata cannot make an old displayed image fresh again', () => {
    const app = setup();
    app.advance(3000);
    app.remote.frame({width:1920,height:1080,presentedAt:0,headers:{
        'x-frame-width':'1920','x-frame-height':'1080','x-frame-seq':'43',
        'x-frame-source-width':'1920','x-frame-source-height':'1080',
        'x-frame-crop-x':'0','x-frame-crop-y':'0','x-frame-crop-width':'1920','x-frame-crop-height':'1080',
        'x-frame-active-x':'656','x-frame-active-y':'0','x-frame-active-width':'608','x-frame-active-height':'1080'
    }});
    app.pointer('pointerdown');
    assert.equal(app.requests.length,0);
});

test('null control responses release an acknowledged contact', () => {
    const app = setup();
    app.pointer('pointerdown'); app.ack();
    app.sockets[0].onmessage({ data:'null' });
    assert.equal(app.sockets[0].closed,true);
    assert.match(app.status,/Invalid control response/);
});

test('a fresh frame cancels a contact that crossed the stale-frame limit', () => {
    const app = setup();
    app.pointer('pointerdown'); app.ack();
    app.advance(3100);
    app.frame();
    assert.ok(app.sockets[0].closed);
    assert.match(app.status, /stale/);
});

test('WebKit gesturechange cannot restart a pinch after cancellation or inactivity', () => {
    for (const cancel of [
        app => { app.frame({ 'x-frame-touchpad-turn': '1' }); app.advance(2000); app.frame({ 'x-frame-touchpad-turn': '1' }); app.ready(); },
        app => { [...app.timers.values()].find(timer => timer.delay === 1500)(); app.ack(); }
    ]) {
        const app = setup();
        app.pointer('gesturestart', 490, 290, { scale: 1 }); app.ack(); app.ack();
        cancel(app);
        const before = app.requests.length;
        app.pointer('gesturechange', 490, 290, { scale: 2 });
        assert.equal(app.requests.length, before);
        app.pointer('gesturestart', 490, 290, { scale: 1 });
        assert.equal(app.requests.at(-1).type, 'pinch_down');
    }
});

test('an unusable Option anchor can be retried without releasing Option', () => {
    const app = setup();
    app.pointer('pointerdown', 339, 20, { altKey: true });
    assert.equal(app.requests.length, 0);
    app.pointer('pointermove', 490, 290, { altKey: true });
    app.pointer('pointerdown', 490, 290, { altKey: true });
    assert.equal(app.requests[0].type, 'pinch_down');
});

test('keyboard focus follows a screen click and keeps local editors local', () => {
    const app = setup();
    app.key('a');
    assert.equal(app.requests.length, 0);
    app.pointer('pointerdown'); app.pointer('pointerup'); app.ack(); app.ack();
    assert.equal(app.document.activeElement, app.canvas);
    app.key('A', { shiftKey: true }); app.key('!', { shiftKey: true, code: 'Digit1' });
    assert.equal(app.requests[2].type, 'keyboard_text');
    assert.equal(app.requests[2].text, 'A');
    app.ack();
    assert.equal(app.requests[3].text, '!');
    app.ack();
    app.document.activeElement = { tagName: 'TEXTAREA' };
    assert.ok(!app.key('b').prevented);
    assert.equal(app.requests.length, 4);
});

test('keyboard shortcuts and editing keys preserve order while repeats remain complete taps', () => {
    const app = setup(); app.canvas.focus();
    const shortcuts = [['a', { ctrlKey: true }], ['a', { metaKey: true }], ['Tab', { shiftKey: true }], ['Backspace', {}],
        ['ArrowLeft', { repeat: true }], ['C', { ctrlKey: true, shiftKey: true }], ['Insert', { ctrlKey: true }], ['v', { ctrlKey: true, altKey: true }]];
    for (const [key, extra] of shortcuts) {
        assert.ok(app.key(key, extra).prevented);
    }
    for (let i = 0; i < shortcuts.length; i++) app.ack();
    assert.deepEqual(app.requests.map(e => e.keys), [['ctrl', 'a'], ['meta', 'a'], ['shift', 'tab'], ['backspace'], ['left'],
        ['ctrl', 'shift', 'c'], ['ctrl', 'insert'], ['ctrl', 'alt', 'v']]);
    assert.ok(app.requests.every(e => e.type === 'keyboard_tap' && e.frame_seq === '42'));
    app.key('Control', { ctrlKey: true }); app.key('Alt'); app.key('Shift');
    assert.equal(app.requests.length, shortcuts.length, 'modifier-only presses leave no held key');
});

test('paste shortcuts use local plain text with bounded batches and never send remote paste chords', () => {
    for (const [key, modifiers] of [['v', { ctrlKey: true }], ['v', { metaKey: true }], ['V', { ctrlKey: true, shiftKey: true }],
        ['V', { metaKey: true, shiftKey: true }], ['Insert', { shiftKey: true }]]) {
        const app = setup(); app.canvas.focus();
        assert.ok(!app.key(key, modifiers).prevented);
        assert.equal(app.requests.length, 0, 'the browser must handle the paste chord');
        const text = 'hello world!\r\nnext\tline with symbols <>!';
        app.paste(text);
        while (app.requests.length < 3) app.ack();
        assert.equal(app.requests.map(e => e.text).join(''), text.replace(/\r\n/g, '\n'));
        assert.ok(app.requests.every(e => e.type === 'keyboard_text' && e.text.length <= 16));
        app.ack();
        assert.ok(!app.sockets[0].closed);
    }
});

test('invalid text is rejected before any paste is sent', () => {
    for (const text of ['valid prefix 中文', 'x'.repeat(129), 'hello\x00world', 'hello\x7f']) {
        const app = setup(); app.canvas.focus(); app.paste(text);
        assert.equal(app.requests.length, 0);
        assert.match(app.status, /ASCII/);
        assert.ok(!app.sockets[0].closed);
    }
    const app = setup(); app.canvas.focus();
    app.key('Process', { isComposing: true }); app.key('Dead'); app.key('你');
    assert.equal(app.requests.length, 0, 'local IME preedit and Unicode are not partially replayed');
});

test('keyboard pauses for stale frames, active fingers, view-only and unavailable capabilities', () => {
    for (const pause of [
        app => app.advance(2001),
        app => app.pointer('pointerdown'),
        app => app.frame({ 'x-frame-view-only': '1' }),
        app => { app.document.hidden = true; },
        app => { app.nodes.get('videoControlEnabled').checked = false; }
    ]) {
        const app = setup(); app.canvas.focus(); pause(app);
        const before = app.requests.length;
        app.key('a'); app.paste('hello');
        assert.equal(app.requests.length, before);
    }
    for (const caps of [{ keyboard: false }, { keyboardText: false }]) {
        const app = setup(caps); app.canvas.focus(); app.key('a'); app.paste('hello');
        assert.equal(app.requests.length, 0);
    }
});

test('keyboard events wait for pointer release and queued text is discarded on disconnect', () => {
    const app = setup();
    app.pointer('pointerdown'); app.pointer('pointerup');
    app.key('x');
    assert.equal(app.requests.length, 1);
    app.ack(); app.ack();
    assert.equal(app.requests.at(-1).text, 'x');
    app.key('y');
    app.sockets[0].onclose();
    app.advance(1100); app.frame(); app.ready();
    assert.equal(app.requests.length, 3, 'old queued keys must never be replayed');
    app.key('z');
    assert.equal(app.requests.at(-1).text, 'z');
});

test('Escape releases keyboard focus and keeps keys local after reconnect until the video is refocused', () => {
    for (const pending of [false, true]) {
        const app = setup(); app.canvas.focus();
        if (pending) { app.key('a'); app.key('b'); }
        assert.ok(!app.key('Escape').prevented);
        app.window.listeners.keydown({ key: 'Escape' });
        assert.notEqual(app.document.activeElement, app.canvas);
        assert.ok(app.sockets[0].closed);
        assert.equal(app.requests.length, 1);
        assert.equal(app.requests[0].type, pending ? 'keyboard_text' : 'keyboard_release');

        app.advance(1100); app.frame(); app.ready();
        assert.equal(app.sockets.length, 2);
        for (const key of ['x', 'Tab', 'ArrowLeft']) assert.ok(!app.key(key).prevented);
        app.paste('local text');
        assert.equal(app.requests.length, 1, 'reconnect must not recapture or replay keyboard input');

        app.pointer('pointerdown'); app.pointer('pointerup'); app.ack(); app.ack();
        assert.equal(app.document.activeElement, app.canvas);
        assert.ok(app.key('z').prevented);
        assert.equal(app.requests.at(-1).text, 'z');
    }
});

test('moving focus to local controls cancels pending keys and preserves an idle pointer connection', () => {
    for (const throughNavigation of [false, true]) {
        const app = setup(); app.canvas.focus();
        app.key('a'); app.key('b');
        const home = app.nodes.get('videoHome');
        if (throughNavigation) {
            app.document.activeElement = home;
            app.canvas.listeners.blur({ relatedTarget: home });
            home.listeners.click();
        }
        const editor = app.document.activeElement = { tagName: 'TEXTAREA' };
        (throughNavigation ? home : app.canvas).listeners.blur({ relatedTarget: editor });
        assert.ok(app.sockets[0].closed);
        app.advance(1100); app.frame(); app.ready(); app.canvas.focus();
        app.key('c');
        assert.deepEqual(app.requests.map(e => e.text), ['a', 'c']);
        app.ack();
        const back = app.document.activeElement = app.nodes.get('videoBack');
        app.canvas.listeners.blur({ relatedTarget: back });
        assert.ok(!app.sockets[1].closed, 'an idle blur must keep phone navigation available');
        assert.equal(app.requests.at(-1).type, 'keyboard_release');
        app.ack();
        back.listeners.click();
        assert.equal(app.requests.at(-1).type, 'navigation');
    }
});

test('the first navigation click survives video blur while keyboard acknowledgements are pending', () => {
    for (const [id, action] of [['videoBack', 'back'], ['videoHome', 'home'], ['videoAppSwitch', 'app_switch']]) {
        const app = setup(); app.canvas.focus();
        app.key('a'); app.key('b'); app.key('Backspace');
        const button = app.document.activeElement = app.nodes.get(id);
        app.canvas.listeners.blur({ relatedTarget: button });
        assert.ok(!app.sockets[0].closed);
        assert.ok(!app.key('x').prevented, 'navigation focus must not capture keyboard input');
        button.listeners.click();
        assert.equal(app.requests.length, 1, 'navigation must wait behind the pending keyboard input');
        for (let i = 0; i < 4; i++) app.ack();
        assert.deepEqual(app.requests.map(e => e.type), ['keyboard_text', 'keyboard_text', 'keyboard_tap', 'keyboard_release', 'navigation']);
        assert.equal(app.requests.at(-1).action, action);
        assert.equal(app.requests.filter(e => e.text).map(e => e.text).join(''), 'ab');
        app.ack();
        assert.ok(!app.sockets[0].closed);
    }
});

test('release-only keyboard traffic keeps navigation queued when focus moves to a local editor', () => {
    for (const [id, action] of [['videoBack', 'back'], ['videoHome', 'home'], ['videoAppSwitch', 'app_switch']]) {
        const app = setup(); app.canvas.focus();
        const button = app.document.activeElement = app.nodes.get(id);
        app.canvas.listeners.blur({ relatedTarget: button });
        button.listeners.click();
        assert.equal(app.requests[0].type, 'keyboard_release');

        const editor = app.document.activeElement = { tagName: 'TEXTAREA' };
        button.listeners.blur({ relatedTarget: editor });
        assert.ok(!app.sockets[0].closed, 'release without pending typing must not cancel navigation');
        assert.ok(!app.key('x').prevented);
        app.ack();
        assert.equal(app.requests.at(-1).type, 'navigation');
        assert.equal(app.requests.at(-1).action, action);
        app.ack(); app.ack();
        assert.ok(!app.sockets[0].closed);
        assert.equal(app.requests.filter(event => event.type === 'navigation').length, 1);
    }
});

test('rapid typing coalesces unsent text without losing characters or disabling navigation', () => {
    const app = setup(); app.canvas.focus();
    const text = 'Continuous typing keeps every character, symbol and SPACE! '.repeat(2);
    const status = app.status;
    for (const key of text) app.key(key);
    assert.ok(!app.sockets[0].closed);
    assert.equal(app.nodes.get('videoHome').disabled, false);
    assert.equal(app.requests.length, 1);
    let received = '';
    for (let i = 0; received.length < text.length; i++) {
        assert.ok(i < 10, 'text should be batched behind the first immediate character');
        received += app.requests[i].text;
        assert.ok(app.requests[i].text.length <= 16);
        app.ack();
    }
    assert.equal(received, text);
    assert.equal(app.status, status);
});

test('text batches preserve editing and shortcut boundaries', () => {
    const app = setup(); app.canvas.focus();
    app.key('a'); app.key('b'); app.key('c'); app.key('Backspace'); app.key('d'); app.key('e');
    for (let i = 0; i < 4; i++) app.ack();
    assert.deepEqual(app.requests.map(e => e.type), ['keyboard_text', 'keyboard_text', 'keyboard_tap', 'keyboard_text']);
    assert.deepEqual(app.requests.filter(e => e.text).map(e => e.text), ['a', 'bc', 'de']);
    assert.deepEqual(app.requests[2].keys, ['backspace']);
});
