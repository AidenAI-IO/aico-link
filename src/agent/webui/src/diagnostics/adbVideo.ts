import type { Frame } from "./iosGestures";

type Metadata = { rtp_timestamp: number; headers: Record<string, string> };

// Screen coordinates are normalized by the gesture handlers. Only enable
// them with the full-size snapshot identity corresponding to the video frame.
export function adbFrame(
  headers: Metadata["headers"] | undefined,
  videoWidth: number,
  videoHeight: number,
  now: number,
): Frame | null {
  if (
    !headers ||
    Number(headers["x-frame-width"]) !== videoWidth ||
    Number(headers["x-frame-height"]) !== videoHeight
  )
    return null;
  const width = Number(headers["x-frame-source-width"]);
  const height = Number(headers["x-frame-source-height"]);
  const seq = Number(headers["x-frame-snapshot"]);
  if (
    ![width, height, seq].every(
      (value) => Number.isSafeInteger(value) && value > 0,
    ) ||
    width < height !== videoWidth < videoHeight
  )
    return null;
  return { source: "adb", frame_seq: seq, width, height, rendered: now };
}

// RTP and the data channel can arrive out of order. Bridge a short gap
// only at unchanged geometry. Never renew an old frame's timestamp.
export function frameTracker() {
  let frame: Frame | null = null;
  let width = 0,
    height = 0;
  return (
    headers: Metadata["headers"] | undefined,
    w: number,
    h: number,
    now: number,
  ) => {
    if (
      !headers &&
      frame &&
      w === width &&
      h === height &&
      now - frame.rendered <= 150
    )
      return frame;
    width = w;
    height = h;
    frame = adbFrame(headers, w, h, now);
    return frame;
  };
}

export type ReceiverStats = {
  decoded?: number;
  dropped?: number;
  lost?: number;
  bufferMs?: number;
};

// Receiver counters are cumulative. Use deltas so that a short stall is
// visible even after a long session. Buffer delay excludes capture and BLE.
export function receiveStats(
  now: RTCInboundRtpStreamStats,
  before?: RTCInboundRtpStreamStats,
) {
  const stats: ReceiverStats = {
    decoded: now.framesDecoded,
    dropped: now.framesDropped,
    lost: now.packetsLost,
  };
  if (before && now.ssrc === before.ssrc) {
    const emitted =
      Number(now.jitterBufferEmittedCount) -
      Number(before.jitterBufferEmittedCount);
    const delay =
      Number(now.jitterBufferDelay) - Number(before.jitterBufferDelay);
    if (emitted > 0 && delay >= 0)
      stats.bufferMs = Math.round((1000 * delay) / emitted);
  }
  return stats;
}

// The existing player uses the same canvas and gesture handlers in both
// modes. Keep the stream off the network whenever its viewer is hidden.
export function startAdbVideo(
  display: (
    video: HTMLVideoElement,
    frame: Frame | null,
    fps: string,
    receiver: ReceiverStats,
  ) => void,
  fallback: () => void,
) {
  const peer = new RTCPeerConnection({ iceServers: [] });
  const video = document.createElement("video");
  video.muted = true;
  video.playsInline = true;
  const trackFrame = frameTracker();
  const metadata = new Map<number, Metadata["headers"]>();
  let ws: WebSocket | undefined;
  let callback: number | undefined;
  let timeout: ReturnType<typeof setTimeout>;
  let stopped = false;
  const close = () => {
    if (stopped) return;
    stopped = true;
    clearTimeout(timeout);
    if (callback !== undefined) video.cancelVideoFrameCallback(callback);
    video.srcObject = null;
    ws?.close();
    peer.close();
  };
  const fail = () => {
    if (stopped) return;
    close();
    fallback();
  };
  let start = 0,
    count = 0,
    rate = "";
  let previous: RTCInboundRtpStreamStats | undefined;
  let counters: ReceiverStats = {};
  let reading = false;
  async function measure() {
    if (reading) return;
    reading = true;
    try {
      const report = await peer.getStats();
      report.forEach((entry) => {
        if (entry.type === "inbound-rtp" && entry.kind === "video") {
          counters = receiveStats(entry, previous);
          previous = entry;
        }
      });
    } catch {
      // Statistics are optional and must never interrupt playback.
    } finally {
      reading = false;
    }
  }
  const draw: VideoFrameRequestCallback = (now, info) => {
    if (stopped) return;
    clearTimeout(timeout);
    timeout = setTimeout(fail, 4500);
    const headers =
      info.rtpTimestamp === undefined
        ? undefined
        : metadata.get(info.rtpTimestamp);
    count++;
    if (!start || now - start >= 1000) {
      if (start) rate = ((1000 * count) / (now - start)).toFixed(1);
      count = 0;
      start = now;
      void measure();
    }
    display(
      video,
      trackFrame(headers, video.videoWidth, video.videoHeight, now),
      rate,
      counters,
    );
    callback = video.requestVideoFrameCallback(draw);
  };
  const startStream = async () => {
    const channel = peer.createDataChannel("video-metadata");
    channel.onmessage = ({ data }) => {
      try {
        const entry = JSON.parse(data) as Metadata;
        metadata.set(entry.rtp_timestamp, entry.headers);
        if (metadata.size > 120) metadata.delete(metadata.keys().next().value!);
      } catch {
        fail();
      }
    };
    const codecs = RTCRtpReceiver.getCapabilities("video")?.codecs.filter(
      (c) => c.mimeType.toLowerCase() === "video/h264",
    );
    if (!codecs?.length || !video.requestVideoFrameCallback)
      throw new Error("H.264 unavailable");
    peer
      .addTransceiver("video", { direction: "recvonly" })
      .setCodecPreferences(codecs);
    peer.onconnectionstatechange = () => {
      if (["failed", "closed", "disconnected"].includes(peer.connectionState))
        fail();
    };
    peer.ontrack = ({ track, receiver }) => {
      if (stopped) return;
      if ("jitterBufferTarget" in receiver) {
        try {
          receiver.jitterBufferTarget = 0;
        } catch {
          // Keep browser defaults if the low-latency hint is unsupported.
        }
      }
      video.srcObject = new MediaStream([track]);
      track.onended = fail;
      video.play().catch(fail);
      callback = video.requestVideoFrameCallback(draw);
    };
    const url = new URL(
      "/api/coordinate-debug/adb-video?codec=h264&fps=60&bitrate=3000000",
      location.href,
    );
    url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
    const socket = new WebSocket(url);
    ws = socket;
    socket.onerror = socket.onclose = fail;
    socket.onmessage = ({ data }) => {
      try {
        const answer = JSON.parse(data);
        if (answer.type !== "answer") return fail();
        peer.setRemoteDescription(answer).catch(fail);
      } catch {
        fail();
      }
    };
    await peer.setLocalDescription(await peer.createOffer());
    const send = () => {
      if (
        !stopped &&
        peer.iceGatheringState === "complete" &&
        socket.readyState === WebSocket.OPEN
      ) {
        socket.onopen = null;
        peer.onicegatheringstatechange = null;
        socket.send(JSON.stringify(peer.localDescription));
      }
    };
    socket.onopen = send;
    peer.onicegatheringstatechange = send;
    send();
  };
  timeout = setTimeout(fail, 12000);
  startStream().catch(fail);
  return close;
}
