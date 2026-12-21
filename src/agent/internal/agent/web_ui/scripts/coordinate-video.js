// The inspector mounts the same player only after Play, and owns its lifetime.
window.AicoVideoPreview = function mountPreview(lifetime) {
    'use strict';
    const toggle = document.getElementById('videoToggle');
    const fps = document.getElementById('videoFPS');
    const bitrate = document.getElementById('videoBitrate');
    const status = document.getElementById('videoStatus');
    const stats = document.getElementById('videoStats');
    const panel = document.getElementById('videoPanel');
    const video = document.getElementById('videoCanvas');
    const remote = window.AicoVideoControl?.(video, lifetime);
    let active = null;
    class RetryableVideoError extends Error {}
    class CodecUnavailableError extends Error {}
    const codecName = codec => codec === 'h265' ? 'H.265' : 'H.264';
    function supportedCodecs(codec) {
        if (typeof RTCRtpReceiver === 'undefined' || typeof RTCRtpReceiver.getCapabilities !== 'function') {
            throw new Error('This browser cannot query video codec capabilities.');
        }
        return RTCRtpReceiver.getCapabilities('video')?.codecs?.filter(capability => {
            if (capability.mimeType.toLowerCase() !== 'video/' + codec) return false;
            if (codec !== 'h265') return true;
            const parameters = Object.fromEntries((capability.sdpFmtpLine || '').toLowerCase().split(';').map(pair => pair.trim().split('=')));
            return (parameters['profile-id'] || '1') === '1' && (parameters['tier-flag'] || '0') === '0' &&
                (parameters['tx-mode'] || 'srst') === 'srst' && (!parameters['level-id'] || Number(parameters['level-id']) >= 120);
        }) || [];
    }
    function reconnectDelay(session, milliseconds) {
        return new Promise(resolve => {
            const finish = () => { clearTimeout(timer); session.signal.removeEventListener('abort', finish); resolve(); };
            const timer = setTimeout(finish, milliseconds);
            session.signal.addEventListener('abort', finish, { once: true });
            if (session.signal.aborted) finish();
        });
    }

    function controls(playing) {
        if (toggle) toggle.textContent = playing ? 'Stop preview' : 'Start video preview';
        if (fps && bitrate) fps.disabled = bitrate.disabled = playing;
        remote?.playing(playing);
    }
    function stop(message = 'Stopped') {
        active?.abort();
        active = null;
        controls(false);
        status.textContent = message;
    }
    async function play(session, requestedFPS, requestedBitrate, codec) {
        const name = codecName(codec), codecs = supportedCodecs(codec);
        if (!codecs.length) throw new CodecUnavailableError('This browser does not support ' + name + ' video.');
        const path = '/api/coordinate-debug/video?fps=' + requestedFPS + '&bitrate=' + requestedBitrate + '&codec=' + codec + (remote?.enabled() ? '&control=1' : '');
        let response;
        const access = new AbortController();
        const cancelAccess = () => access.abort();
        session.signal.addEventListener('abort', cancelAccess, { once: true });
        const accessTimeout = setTimeout(cancelAccess, 10000);
        if (session.signal.aborted) cancelAccess();
        try { response = await fetch(path, { method: 'HEAD', credentials: 'same-origin', cache: 'no-store', signal: access.signal }); }
        catch (error) { throw new RetryableVideoError('Could not reach the video service: ' + error.message); }
        finally { clearTimeout(accessTimeout); session.signal.removeEventListener('abort', cancelAccess); }
        if (!response.ok) {
            const message = [401, 403].includes(response.status) ? 'Video access denied. Restore access and restart preview.' : 'Video service returned HTTP ' + response.status;
            throw response.status >= 500 || [408, 429].includes(response.status) ? new RetryableVideoError(message) : new Error(message);
        }
        if (session.signal.aborted) return;
        const peer = new RTCPeerConnection({ iceServers: [] });
        const data = peer.createDataChannel('video-metadata');
        const transceiver = peer.addTransceiver('video', { direction: 'recvonly' });
        try { transceiver.setCodecPreferences(codecs); }
        catch (error) { peer.close(); throw new CodecUnavailableError(error.message); }
        const scheme = location.protocol === 'https:' ? 'wss:' : 'ws:';
        const socket = new WebSocket(scheme + '//' + location.host + path);
        const metadata = new Map();
        let displayedTimestamp, displayedAt, lastHeaders, callback, previous, metadataTimeout;
        let failed, finish, disposed = false, presentedFrames = 0;
        const ended = new Promise((resolve, reject) => { finish = resolve; failed = reject; });
        ended.catch(() => {});
        const decodeError = () => failed(new CodecUnavailableError(name + ' decoder failed.'));
        video.addEventListener('error', decodeError);
        const bind = () => {
            const headers = metadata.get(displayedTimestamp);
            if (!headers || !video.videoWidth) {
                // RTP and SCTP are independent: keep the last verified mapping
                // briefly while metadata for the displayed frame catches up.
                // A size change never uses that grace period.
                if (lastHeaders && Number(lastHeaders['x-frame-width']) === video.videoWidth && Number(lastHeaders['x-frame-height']) === video.videoHeight) {
                    if (metadataTimeout === undefined) metadataTimeout = setTimeout(() => { metadataTimeout = undefined; lastHeaders = null; remote?.disconnected(); }, 150);
                } else remote?.disconnected();
                return;
            }
            clearTimeout(metadataTimeout);
            metadataTimeout = undefined;
            lastHeaders = headers;
            remote?.frame({ headers, width: video.videoWidth, height: video.videoHeight, presentedAt: displayedAt });
        };
        const draw = (_, frame) => {
            if (disposed) return;
            presentedFrames = frame.presentedFrames ?? presentedFrames + 1;
            displayedTimestamp = frame.rtpTimestamp;
            displayedAt = performance.now();
            bind();
            if (!session.signal.aborted) callback = video.requestVideoFrameCallback(draw);
        };
        data.onmessage = ({ data: message }) => {
            try {
                const frame = JSON.parse(message);
                if (!Number.isInteger(frame.rtp_timestamp) || frame.rtp_timestamp < 0 || frame.rtp_timestamp > 0xffffffff || !frame.headers) throw new Error('Invalid video metadata');
                metadata.set(frame.rtp_timestamp, frame.headers);
                while (metadata.size > 120) metadata.delete(metadata.keys().next().value);
                if (frame.rtp_timestamp === displayedTimestamp) bind();
            } catch (error) { failed(error); }
        };
        peer.ontrack = ({ track, streams }) => {
            video.srcObject = streams[0] || new MediaStream([track]);
            video.play().catch(failed);
        };
        peer.onconnectionstatechange = () => {
            if (['failed', 'disconnected', 'closed'].includes(peer.connectionState)) failed(new RetryableVideoError(name + ' connection lost.'));
            if (peer.connectionState === 'connected') status.textContent = 'Playing · ' + name + ' · requested ' + requestedFPS + ' FPS';
        };
        socket.onmessage = async ({ data: message }) => {
            try {
                const answer = JSON.parse(message);
                if (answer.type === 'error') {
                    if (answer.invalid_frame) throw new Error(answer.error);
                    throw (codec === 'h265' && answer.codec_unavailable ? new CodecUnavailableError(answer.error) : answer.retryable ? new RetryableVideoError(answer.error) : new Error(answer.error));
                }
                if (answer.type !== 'answer') throw new Error('Invalid video answer');
                try { await peer.setRemoteDescription(answer); }
                catch (error) { throw new CodecUnavailableError(error.message); }
            } catch (error) { failed(error); }
        };
        socket.onerror = () => failed(new RetryableVideoError('Could not connect to ' + name + ' preview.'));
        socket.onclose = () => { if (!session.signal.aborted) failed(new RetryableVideoError(name + ' preview ended.')); };
        const timeout = setTimeout(() => failed(codec === 'h265' && peer.connectionState === 'connected'
            ? new CodecUnavailableError('H.265 did not produce decoded frames.')
            : new RetryableVideoError(name + ' connection timed out.')), 20000);
        const abort = () => finish();
        session.signal.addEventListener('abort', abort, { once: true });
        const statisticsTimer = setInterval(async () => {
            try {
                const reports = await peer.getStats();
                if (disposed || session.signal.aborted) return;
                reports.forEach(report => {
                    if (report.type !== 'inbound-rtp' || report.kind !== 'video') return;
                    if (report.framesDecoded > 0) clearTimeout(timeout);
                    if (previous && report.timestamp <= previous.timestamp) return;
                    const quality = video.getVideoPlaybackQuality?.();
                    const rendered = quality ? quality.totalVideoFrames - quality.droppedVideoFrames : presentedFrames;
                    const playbackAt = performance.now();
                    const playbackSeconds = previous ? (playbackAt - previous.playbackAt) / 1000 : 0;
                    const seconds = previous ? (report.timestamp - previous.timestamp) / 1000 : 0;
                    const rate = seconds > 0 ? (report.bytesReceived - previous.bytesReceived) * 8 / seconds / 1e6 : 0;
                    const presented = playbackSeconds > 0 ? Math.max(0, rendered - previous.rendered) / playbackSeconds : 0;
                    stats.textContent = video.videoWidth + ' × ' + video.videoHeight + ' · ' + name + ' · ' + presented.toFixed(1) + ' FPS · ' + rate.toFixed(2) + ' Mbps' + (lastHeaders ? ' · sequence ' + lastHeaders['x-frame-seq'] : '');
                    previous = { timestamp: report.timestamp, bytesReceived: report.bytesReceived, rendered, playbackAt };
                });
            } catch (error) { if (!disposed && !session.signal.aborted) failed(error); }
        }, 1000);
        const negotiate = async () => {
            await new Promise((resolve, reject) => {
                socket.addEventListener('open', resolve, { once: true });
                socket.addEventListener('close', () => reject(new RetryableVideoError(name + ' signaling closed')), { once: true });
            });
            try { await peer.setLocalDescription(await peer.createOffer()); }
            catch (error) { throw new CodecUnavailableError(error.message); }
            if (peer.iceGatheringState !== 'complete') await new Promise(resolve => {
                peer.onicegatheringstatechange = () => { if (peer.iceGatheringState === 'complete') resolve(); };
            });
            if (!session.signal.aborted) socket.send(JSON.stringify(peer.localDescription));
            await ended;
        };
        try {
            if (video.requestVideoFrameCallback) callback = video.requestVideoFrameCallback(draw);
            else if (remote?.enabled()) throw new Error('This browser cannot synchronize video and pointer coordinates. Disable remote control to view video.');
            if (!session.signal.aborted) await Promise.race([negotiate(), ended]);
        } finally {
            disposed = true;
            clearTimeout(timeout);
            clearInterval(statisticsTimer);
            clearTimeout(metadataTimeout);
            video.removeEventListener('error', decodeError);
            session.signal.removeEventListener('abort', abort);
            if (callback !== undefined) video.cancelVideoFrameCallback(callback);
            remote?.disconnected();
            socket.close();
            peer.close();
            video.srcObject = null;
        }
    }
    async function start() {
        const requestedFPS = Number(fps?.value ?? 30), requestedBitrate = Number(bitrate?.value ?? 4000000);
        if (!Number.isInteger(requestedFPS) || requestedFPS < 1 || requestedFPS > 30 || !Number.isInteger(requestedBitrate) || requestedBitrate < 128000 || requestedBitrate > 20000000) {
            status.textContent = 'Choose 1–30 FPS and a valid video bitrate.';
            return;
        }
        const session = new AbortController();
        active = session;
        controls(true);
        panel.hidden = false;
        stats.textContent = 'Waiting for frames…';
        try {
            let codec = supportedCodecs('h265').length ? 'h265' : 'h264';
            status.textContent = 'Connecting · ' + codecName(codec) + '…';
            let delay = 500;
            while (!session.signal.aborted) {
                try { await play(session, requestedFPS, requestedBitrate, codec); break; }
                catch (error) {
                    if (session.signal.aborted) break;
                    if (codec === 'h265' && error instanceof CodecUnavailableError && supportedCodecs('h264').length) {
                        codec = 'h264';
                        delay = 500;
                        stats.textContent = 'Waiting for frames…';
                        status.textContent = 'H.265 unavailable · connecting H.264…';
                        continue;
                    }
                    if (error instanceof CodecUnavailableError) throw error;
                    if (!(error instanceof RetryableVideoError)) throw error;
                    status.textContent = 'Reconnecting · ' + codecName(codec) + ' · ' + error.message;
                    await reconnectDelay(session, delay);
                    delay = Math.min(5000, delay * 2);
                }
            }
        }
        catch (error) { if (!session.signal.aborted) status.textContent = 'Preview stopped: ' + error.message; }
        finally { if (active === session) { active = null; controls(false); } }
    }
    if (lifetime) {
        lifetime.addEventListener('abort', () => stop(), { once: true });
        void start();
    } else {
        toggle.addEventListener('click', () => active ? stop() : void start());
        window.addEventListener('pagehide', () => stop());
    }
};
if (document.getElementById('videoToggle')) window.AicoVideoPreview();
