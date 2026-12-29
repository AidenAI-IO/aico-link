package agent

// videoPreviewHTML serves the standalone live HDMI preview at /video-preview.
const videoPreviewHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Video Preview · Aico</title>
<link rel="stylesheet" href="/web-ui/assets/workspace.css">
<script src="/web-ui/scripts/theme.js"></script>
<style>
.video-page { max-width: 1600px; margin: 0 auto; padding: 20px 24px; }
.video-card { padding: 16px; border: 1px solid var(--line); border-radius: var(--radius-md); background: var(--panel); }
.video-controls { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; }
.video-field { display: inline-flex; align-items: center; gap: 8px; }
.video-field label { color: var(--muted-strong); font-size: 12px; white-space: nowrap; }
.video-field select { min-height: 36px; padding: 7px 28px 7px 10px; border: 1px solid var(--line); border-radius: var(--radius-md); background: var(--panel-strong); color: var(--text); }
.video-button { min-height: 40px; padding: 9px 18px; border: 1px solid var(--accent); border-radius: var(--radius-md); background: var(--accent); color: var(--bg); cursor: pointer; font: 600 12px ui-monospace, SFMono-Regular, Menlo, monospace; }
.video-button:disabled { opacity: .5; cursor: default; }
.video-navigation { display: flex; flex-wrap: wrap; gap: 8px; }
.video-navigation .video-button { background: var(--panel-strong); border-color: var(--line); color: var(--text); min-height: 34px; padding: 7px 12px; }
.video-navigation[hidden] { display: none; }
.video-button:hover { background: var(--accent-strong); border-color: var(--accent-strong); }
.video-field input:focus-visible, .video-field select:focus-visible, .video-button:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
.video-field input:disabled, .video-field select:disabled { opacity: .5; }
.video-status { margin: 0; min-height: 18px; color: var(--muted); font-size: 12px; overflow-wrap: anywhere; }
.video-state-row { display: grid; grid-template-columns: 1fr 1fr; gap: 8px 20px; margin-top: 12px; min-height: 36px; align-items: start; }
.video-state-row .video-status:last-child { text-align: right; }
.video-panel { margin-top: 12px; }
.video-panel-header { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 12px; min-height: 34px; }
.video-panel h2 { margin: 0; }
.video-panel h2 { color: var(--muted-strong); font: 600 12px ui-monospace, SFMono-Regular, Menlo, monospace; letter-spacing: .08em; text-transform: uppercase; }
.video-stats { margin: 10px 0 0; min-height: 18px; color: var(--muted-strong); font: 12px ui-monospace, SFMono-Regular, Menlo, monospace; font-variant-numeric: tabular-nums; overflow-wrap: anywhere; }
.video-stage { display: flex; justify-content: center; align-items: center; margin-top: 12px; min-height: 180px; overflow: hidden; border-radius: var(--radius-md); background: #080a0c; }
.video-control-toggle { display: inline-flex; gap: 8px; align-items: center; color: var(--text); font-size: 13px; }
.video-stage video.controllable { cursor: crosshair; touch-action: none; user-select: none; }
.video-stage video { display: block; max-width: 100%; max-height: max(240px, calc(100dvh - 280px)); width: auto; height: auto; object-fit: contain; }
.video-stage video:focus-visible { outline: 2px solid var(--accent); outline-offset: -2px; }
.video-surface { position: relative; display: inline-flex; max-width: 100%; }
.video-pinch-overlay { position: absolute; inset: 0; pointer-events: none; }
.video-pinch-dot { position: absolute; width: 24px; height: 24px; border: 2px solid #fff; border-radius: 50%; background: #4389ec99; box-shadow: 0 0 0 2px #162c52aa; transform: translate(-50%, -50%); }
.video-pinch-center { position: absolute; width: 12px; height: 12px; border: 2px solid #ffd36a; border-radius: 2px; box-shadow: 0 0 0 1px #162c52; transform: translate(-50%, -50%) rotate(45deg); }
.video-heading { display: flex; align-items: center; gap: 12px; }
.video-help { position: relative; }
.video-help summary { display: grid; place-items: center; width: 34px; height: 34px; list-style: none; cursor: pointer; border: 1px solid var(--line); border-radius: 50%; color: var(--muted-strong); }
.video-help summary::-webkit-details-marker { display: none; }
.video-help summary:hover, .video-help[open] summary { color: var(--text); background: var(--panel-strong); }
.video-help summary:focus-visible { outline: 2px solid var(--accent); outline-offset: 3px; }
.video-help-content { position: absolute; z-index: 20; left: 0; top: calc(100% + 12px); width: min(420px, calc(100vw - 48px)); max-height: 65vh; overflow-y: auto; padding: 18px; border: 1px solid var(--line); border-radius: var(--radius-md); background: var(--panel); color: var(--muted-strong); box-shadow: 0 12px 40px #0005; font: 13px/1.6 system-ui, sans-serif; }
.video-help-content h2 { margin: 0 0 12px; color: var(--text); font-size: 14px; }
.video-help-content p { margin: 0 0 12px; }
.video-help-content p:last-child { margin-bottom: 0; }
.video-help-content strong { color: var(--text); }
@media (max-width: 600px) { .video-page { padding: 12px; } .video-card { padding: 12px; } .video-field { flex: 1; justify-content: space-between; } .video-field select { flex: 1; } .video-controls > .video-button { margin-left: auto; } .video-state-row { grid-template-columns: 1fr; min-height: 48px; } .video-state-row .video-status:last-child { text-align: left; } .video-stage video { max-height: 65dvh; } .video-help-content { position: fixed; top: 76px; left: 12px; width: calc(100vw - 24px); } }
</style>
</head>
<body>
<header class="topbar">
<div class="video-heading"><div class="topbar-title"><span class="brand-dot" aria-hidden="true"></span><div><h1>Video Preview</h1><span class="topbar-subtitle">LIVE HDMI</span></div></div>
<details class="video-help"><summary aria-label="Preview help" title="Controls and shortcuts"><svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" aria-hidden="true"><circle cx="12" cy="12" r="9"/><path d="M12 11v6m0-10v1"/></svg></summary>
<div class="video-help-content"><h2>Controls and shortcuts</h2>
<p><strong>Playback.</strong> Choose a frame rate and bitrate, then start. H.265 is preferred when supported, with H.264 as fallback. Enable remote control before starting to interact with the phone.</p>
<p><strong>Mouse.</strong> Click, double-click, hold or drag on the phone image. Right-click opens the context action (a long press on touch devices). Black bars are excluded. Calibrate a landscape iPhone's direction in coordinate debug first.</p>
<p><strong>Zoom.</strong> Pinch on a trackpad, or place the cursor at the center, hold Option/Alt and left-drag. The yellow marker locks the center. Release Option or the mouse to lift both fingers.</p>
<p><strong>Keyboard.</strong> Click the phone image to focus it, then type ASCII text or use arrow/editing keys and Ctrl/Command shortcuts. Paste up to 128 characters. Use an English keyboard here and the phone's input method for Chinese and other languages. Some browser/system shortcuts stay on your computer.</p>
<p><strong>Release control.</strong> Escape cancels input. Leaving the video, hiding the page, or losing the connection cancels pending keys.</p>
</div></details></div>
<a class="new-chat-btn" href="/debug#coordinate" style="text-decoration:none;">Back to coordinate debug</a>
</header>
<main class="video-page">
<section class="video-card" aria-label="Video controls">
<div class="video-controls">
<div class="video-field"><label for="videoFPS">Frame rate</label><select id="videoFPS"><option value="15">15 FPS</option><option value="30" selected>30 FPS</option></select></div>
<div class="video-field"><label for="videoBitrate">Bitrate</label><select id="videoBitrate"><option value="1000000">1 Mbps</option><option value="2000000">2 Mbps</option><option value="4000000" selected>4 Mbps</option><option value="6000000">6 Mbps</option><option value="8000000">8 Mbps</option></select></div>
<label class="video-control-toggle"><input type="checkbox" id="videoControlEnabled"> Enable remote control</label>
<button class="video-button" id="videoToggle">Start video preview</button>
</div>
<div class="video-state-row"><div class="video-status" id="videoStatus" role="status">Stopped</div><p class="video-status" id="videoControlStatus" role="status">Control is off.</p></div>
</section>
<section class="video-card video-panel" id="videoPanel" aria-label="Live video preview" hidden>
<div class="video-panel-header"><h2>Live video</h2>
<div class="video-navigation" id="videoNavigation" aria-label="Phone navigation" hidden>
<button class="video-button" id="videoBack" type="button" disabled>Back</button>
<button class="video-button" id="videoHome" type="button" disabled>Home</button>
<button class="video-button" id="videoAppSwitch" type="button" disabled>App switcher</button>
</div>
</div>
<div class="video-stage"><div class="video-surface"><video id="videoCanvas" aria-label="Live HDMI video" tabindex="0" title="Click to type on the device; Escape releases control" autoplay muted playsinline disablepictureinpicture></video><div id="videoPinchOverlay" class="video-pinch-overlay" aria-hidden="true" hidden><span id="videoPinchFirst" class="video-pinch-dot"></span><span id="videoPinchSecond" class="video-pinch-dot"></span><span id="videoPinchCenter" class="video-pinch-center"></span></div>
<span id="videoViewOnly" role="status" hidden>Agent in control · View only</span></div></div>
<p class="video-stats" id="videoStats" aria-live="off">Waiting for frames…</p>
</section>
</main>
<script src="/web-ui/scripts/coordinate-control.js"></script>
<script src="/web-ui/scripts/coordinate-video.js"></script>
</body>
</html>
`
