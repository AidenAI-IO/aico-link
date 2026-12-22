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
.video-page { max-width: 1600px; margin: 0 auto; padding: 24px; }
.video-card { padding: 20px; border: 1px solid var(--line); border-radius: var(--radius-md); background: var(--panel); }
.video-intro { margin-bottom: 20px; color: var(--muted); font-size: 13px; }
.video-controls { display: flex; flex-wrap: wrap; align-items: flex-end; gap: 16px; }
.video-field { flex: 0 1 180px; }
.video-field label { display: block; margin-bottom: 6px; color: var(--muted-strong); font-size: 12px; }
.video-field input, .video-field select { width: 100%; min-height: 40px; padding: 8px 10px; border: 1px solid var(--line); border-radius: var(--radius-md); background: var(--panel-strong); color: var(--text); }
.video-button { min-height: 40px; padding: 9px 18px; border: 1px solid var(--accent); border-radius: var(--radius-md); background: var(--accent); color: var(--bg); cursor: pointer; font: 600 12px ui-monospace, SFMono-Regular, Menlo, monospace; }
.video-button:disabled { opacity: .5; cursor: default; }
.video-navigation { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 12px; }
.video-navigation[hidden] { display: none; }
.video-button:hover { background: var(--accent-strong); border-color: var(--accent-strong); }
.video-field input:focus-visible, .video-field select:focus-visible, .video-button:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
.video-field input:disabled, .video-field select:disabled { opacity: .5; }
.video-status { margin-top: 16px; min-height: 18px; color: var(--muted); font-size: 12px; overflow-wrap: anywhere; }
.video-panel { margin-top: 20px; }
.video-panel h2 { color: var(--muted-strong); font: 600 12px ui-monospace, SFMono-Regular, Menlo, monospace; letter-spacing: .08em; text-transform: uppercase; }
.video-stats { margin-top: 10px; color: var(--muted-strong); font: 12px ui-monospace, SFMono-Regular, Menlo, monospace; overflow-wrap: anywhere; }
.video-stage { display: flex; justify-content: center; margin-top: 16px; overflow: hidden; border-radius: var(--radius-md); background: #080a0c; }
.video-control-toggle { display: inline-flex; gap: 8px; align-items: center; color: var(--text); font-size: 13px; }
.video-stage video.controllable { cursor: crosshair; touch-action: none; user-select: none; }
.video-stage video { display: block; max-width: 100%; max-height: 75vh; width: auto; height: auto; object-fit: contain; }
.video-stage video:focus-visible { outline: 2px solid var(--accent); outline-offset: -2px; }
.video-surface { position: relative; display: inline-flex; max-width: 100%; }
.video-pinch-overlay { position: absolute; inset: 0; pointer-events: none; }
.video-pinch-dot { position: absolute; width: 24px; height: 24px; border: 2px solid #fff; border-radius: 50%; background: #4389ec99; box-shadow: 0 0 0 2px #162c52aa; transform: translate(-50%, -50%); }
.video-pinch-center { position: absolute; width: 12px; height: 12px; border: 2px solid #ffd36a; border-radius: 2px; box-shadow: 0 0 0 1px #162c52; transform: translate(-50%, -50%) rotate(45deg); }
@media (max-width: 600px) { .video-page { padding: 16px; } .video-card { padding: 16px; } .video-field { flex: 1 1 140px; } .video-button { width: 100%; } }
</style>
</head>
<body>
<header class="topbar">
<div class="topbar-title"><span class="brand-dot" aria-hidden="true"></span><div><h1>Video Preview</h1><span class="topbar-subtitle">LIVE HDMI · H.265 / H.264</span></div></div>
<a class="new-chat-btn" href="/debug#coordinate" style="text-decoration:none;">Back to coordinate debug</a>
</header>
<main class="video-page">
<section class="video-card" aria-label="Video controls">
<p class="video-intro">Preview the live HDMI input. H.265 is preferred when supported; otherwise H.264 is used. Choose a frame rate and bitrate, then start playback. Enable remote control before starting to interact with the phone.</p>
<div class="video-controls">
<div class="video-field"><label for="videoFPS">Requested frame rate</label><select id="videoFPS"><option value="15">15 FPS</option><option value="30" selected>30 FPS</option></select></div>
<div class="video-field"><label for="videoBitrate">Video bitrate</label><select id="videoBitrate"><option value="1000000">1 Mbps</option><option value="2000000">2 Mbps</option><option value="4000000" selected>4 Mbps</option><option value="6000000">6 Mbps</option><option value="8000000">8 Mbps</option></select></div>
<label class="video-control-toggle"><input type="checkbox" id="videoControlEnabled"> Enable remote control</label>
<button class="video-button" id="videoToggle">Start video preview</button>
</div>
<div class="video-status" id="videoStatus" role="status">Stopped</div>
</section>
<section class="video-card video-panel" id="videoPanel" aria-label="Live video preview" hidden>
<h2>Live video</h2>
<div class="video-navigation" id="videoNavigation" aria-label="Phone navigation" hidden>
<button class="video-button" id="videoBack" type="button" disabled>Back</button>
<button class="video-button" id="videoHome" type="button" disabled>Home</button>
<button class="video-button" id="videoAppSwitch" type="button" disabled>App switcher</button>
</div>
<p class="video-intro">Click, double-click, hold or drag directly on the phone image. Pinch with two fingers on your trackpad to zoom at the cursor. For mouse zoom, place the cursor at the desired center, hold Option (Alt) to lock it, then left-drag to move both fingers around the yellow center marker. Release Option or the mouse to lift both fingers. Right-click opens the context action (a long press on touch devices). Escape cancels held fingers. Black bars are excluded. For an iPhone in landscape, calibrate its direction in coordinate debug first.</p>
<p class="video-intro">Click the phone image to capture keyboard input: type ASCII text, use arrow/editing keys and Ctrl/Command shortcuts, or paste up to 128 characters. For Chinese and other languages, use an English keyboard here and the phone's input method. Escape releases control. Some browser/system shortcuts stay on your computer.</p>
<p class="video-status" id="videoControlStatus" role="status">Control is off.</p>
<p class="video-stats" id="videoStats" role="status">Waiting for frames…</p>
<div class="video-stage"><div class="video-surface"><video id="videoCanvas" aria-label="Live HDMI video" tabindex="0" title="Click to type on the device; Escape releases control" autoplay muted playsinline disablepictureinpicture></video><div id="videoPinchOverlay" class="video-pinch-overlay" aria-hidden="true" hidden><span id="videoPinchFirst" class="video-pinch-dot"></span><span id="videoPinchSecond" class="video-pinch-dot"></span><span id="videoPinchCenter" class="video-pinch-center"></span></div>
<span id="videoViewOnly" role="status" hidden>Agent in control · View only</span></div></div>
</section>
</main>
<script src="/web-ui/scripts/coordinate-control.js"></script>
<script src="/web-ui/scripts/coordinate-video.js"></script>
</body>
</html>
`
