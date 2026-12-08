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
.video-button:hover { background: var(--accent-strong); border-color: var(--accent-strong); }
.video-field input:focus-visible, .video-field select:focus-visible, .video-button:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
.video-field input:disabled, .video-field select:disabled { opacity: .5; }
.video-status { margin-top: 16px; min-height: 18px; color: var(--muted); font-size: 12px; overflow-wrap: anywhere; }
.video-panel { margin-top: 20px; }
.video-panel h2 { color: var(--muted-strong); font: 600 12px ui-monospace, SFMono-Regular, Menlo, monospace; letter-spacing: .08em; text-transform: uppercase; }
.video-stats { margin-top: 10px; color: var(--muted-strong); font: 12px ui-monospace, SFMono-Regular, Menlo, monospace; overflow-wrap: anywhere; }
.video-stage { display: flex; justify-content: center; margin-top: 16px; overflow: hidden; border-radius: var(--radius-md); background: #080a0c; }
.video-control-toggle { display: inline-flex; gap: 8px; align-items: center; color: var(--text); font-size: 13px; }
.video-stage canvas.controllable { cursor: crosshair; touch-action: none; user-select: none; }
.video-stage canvas { display: block; max-width: 100%; max-height: 75vh; width: auto; height: auto; object-fit: contain; }
@media (max-width: 600px) { .video-page { padding: 16px; } .video-card { padding: 16px; } .video-field { flex: 1 1 140px; } .video-button { width: 100%; } }
</style>
</head>
<body>
<header class="topbar">
<div class="topbar-title"><span class="brand-dot" aria-hidden="true"></span><div><h1>Video Preview</h1><span class="topbar-subtitle">LIVE HDMI</span></div></div>
<a class="new-chat-btn" href="/debug#coordinate" style="text-decoration:none;">Back to coordinate debug</a>
</header>
<main class="video-page">
<section class="video-card" aria-label="Video controls">
<p class="video-intro">Preview the live HDMI input. Choose a frame rate and JPEG quality, then start playback. Enable remote control before starting to interact with the phone.</p>
<div class="video-controls">
<div class="video-field"><label for="videoFPS">Requested frame rate</label><select id="videoFPS"><option value="15">15 FPS</option><option value="30" selected>30 FPS</option><option value="60">60 FPS</option></select></div>
<div class="video-field"><label for="videoQuality">JPEG quality · 1–100</label><input id="videoQuality" type="number" min="1" max="100" value="80"></div>
<label class="video-control-toggle"><input type="checkbox" id="videoControlEnabled"> Enable remote control</label>
<button class="video-button" id="videoToggle">Start video preview</button>
</div>
<div class="video-status" id="videoStatus" role="status">Stopped</div>
</section>
<section class="video-card video-panel" id="videoPanel" aria-label="Live video preview" hidden>
<h2>Live video</h2>
<div class="video-controls">
<div class="video-field"><label for="videoGesture">Gesture</label><select id="videoGesture" disabled><option value="auto">Tap / swipe / hold</option><option value="double">Double tap</option><option value="long">Long press</option><option value="drag">Long press and drag</option></select></div>
</div>
<p class="video-intro">Press and release on the phone image. Hold still for a long press, or move to swipe. Gestures run after release, one at a time. Escape cancels a recording. Black bars are excluded. For an iPhone in landscape, use the existing coordinate-debug direction calibration first.</p>
<p class="video-status" id="videoControlStatus" role="status">Control is off.</p>
<p class="video-stats" id="videoStats" role="status">Waiting for frames…</p>
<div class="video-stage"><canvas id="videoCanvas" aria-label="Live HDMI video"></canvas></div>
</section>
</main>
<script src="/web-ui/scripts/coordinate-control.js"></script>
<script src="/web-ui/scripts/coordinate-video.js"></script>
</body>
</html>
`
