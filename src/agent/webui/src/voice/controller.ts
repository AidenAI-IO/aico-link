import type { Store } from "jotai/vanilla/store";
import { startPolling, readJSON } from "../api/polling";
import { composerHintAtom } from "../composer/attachments";
import {
  idleVoice,
  voiceLevelAtom,
  voiceStateAtom,
  voiceViewAtom,
  type VoiceStatus,
} from "../runtime/state";
import { createResampler, floatToPCM16, pcmChannels } from "./audio";
import captureWorkletURL from "./capture-worklet.ts?worker&url";

interface AudioFormat {
  sample_rate: number;
  channels: number;
}
interface LocalSession {
  context: AudioContext;
  socket: WebSocket | null;
  stream: MediaStream | null;
  capture: AudioWorkletNode | null;
  input: AnalyserNode | null;
  output: AnalyserNode | null;
  gain: GainNode | null;
  capturing: boolean;
  muted: boolean;
  speakerMuted: boolean;
  ended: boolean;
  endReason: string;
  captureRate: number;
  resample: ((samples: Float32Array) => number[]) | null;
  format: AudioFormat | null;
  pending: number[][];
  pendingSamples: number;
  sources: Set<AudioBufferSourceNode>;
  nextPlay: number;
  meterFrame: number;
  startTimer?: ReturnType<typeof setTimeout>;
  endTimer?: ReturnType<typeof setTimeout>;
  playingTimer?: ReturnType<typeof setTimeout>;
}
export function createVoiceRuntime(store: Store) {
  let local: LocalSession | null = null;
  let disposed = false;
  let epoch = 0;
  let mutations = 0;
  let muteRequest: Promise<void> | null = null;
  let queuedMute: { muted?: boolean; speaker_muted?: boolean } | null = null;
  let muteFailure = "";
  let failures = 0;
  let stopPolling: ReturnType<typeof startPolling> | null = null;
  const hint = (text: string, error = true, sticky = false) =>
    store.set(composerHintAtom, { text, error, sticky });
  const patch = (value: Partial<VoiceStatus>) => {
    epoch++;
    store.set(voiceStateAtom, (state) => ({
      ...state,
      status: { ...state.status, ...value },
    }));
  };
  function publish() {
    if (disposed) return;
    const current = local?.endTimer == null ? local : null;
    store.set(voiceStateAtom, (state) => ({
      ...state,
      local: current
        ? {
            capturing: current.capturing,
            muted: current.muted,
            speakerMuted: current.speakerMuted,
            playing: current.nextPlay > current.context.currentTime,
          }
        : null,
    }));
  }
  function refresh() {
    stopPolling?.refresh();
  }
  function startPollingStatus() {
    if (stopPolling || disposed) return;
    stopPolling = startPolling({
      interval: 1500,
      read: async (signal) => {
        const started = epoch;
        const status = await readJSON<VoiceStatus>(
          "/api/realtime/voice",
          signal,
        );
        return { status, started };
      },
      sample: ({ status, started }) => {
        if (
          started !== epoch ||
          mutations ||
          store.get(voiceStateAtom).stopping
        )
          return;
        failures = 0;
        store.set(voiceStateAtom, (state) => ({
          ...state,
          status: { ...idleVoice, ...status },
          activity:
            state.status.state === "idle" || status.state === "idle"
              ? "idle"
              : state.activity,
        }));
      },
      failed: () => {
        if (++failures >= 3 && !mutations)
          store.set(voiceStateAtom, (state) => ({
            ...state,
            status: idleVoice,
            activity: "idle",
          }));
      },
    });
    const url = new URL(location.href);
    if (url.searchParams.has("voice")) {
      url.searchParams.delete("voice");
      history.replaceState(null, "", url.pathname + url.search + url.hash);
      hint("Press the voice button to start talking.", false, true);
    }
  }
  function applyMute(session: LocalSession) {
    session.stream?.getAudioTracks().forEach((track) => {
      track.enabled = !session.muted;
    });
    if (session.gain) session.gain.gain.value = session.speakerMuted ? 0 : 1;
    if (session.muted) {
      session.pending = [];
      session.pendingSamples = 0;
    }
  }
  function stopPlayback(session: LocalSession) {
    for (const source of session.sources) {
      try {
        source.stop();
      } catch {
        /* Already stopped. */
      }
    }
    session.sources.clear();
    session.nextPlay = 0;
    clearTimeout(session.playingTimer);
  }
  function releaseCapture(session: LocalSession) {
    clearTimeout(session.startTimer);
    cancelAnimationFrame(session.meterFrame);
    if (session.capture) {
      session.capture.port.onmessage = null;
      session.capture.disconnect();
      session.capture = null;
    }
    session.stream?.getTracks().forEach((track) => track.stop());
    session.stream = null;
    store.set(voiceLevelAtom, 0);
  }
  function teardown(session: LocalSession, reason = "") {
    if (session.ended) return;
    session.ended = true;
    clearTimeout(session.endTimer);
    releaseCapture(session);
    if (session.socket && session.socket.readyState <= WebSocket.OPEN)
      session.socket.close();
    stopPlayback(session);
    void session.context.close().catch(() => {});
    if (local === session) local = null;
    if (store.get(voiceStateAtom).status.route === "web")
      patch({ state: "idle" });
    store.set(voiceStateAtom, (state) => ({ ...state, activity: "idle" }));
    if (!disposed) {
      if (reason) hint(reason);
      publish();
      refresh();
    }
  }
  async function postMute(
    body: { muted?: boolean; speaker_muted?: boolean },
    failure: string,
  ) {
    queuedMute = { ...queuedMute, ...body };
    muteFailure = failure;
    if (muteRequest) return muteRequest;
    mutations++;
    muteRequest = (async () => {
      while (queuedMute && !disposed) {
        const next = queuedMute;
        const failure = muteFailure;
        queuedMute = null;
        try {
          const response = await fetch("/api/realtime/voice/mute", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(next),
            signal: AbortSignal.timeout(10000),
          });
          if (!response.ok && response.status !== 409)
            throw new Error(await response.text());
        } catch {
          if (!disposed) hint(failure);
        }
      }
    })().finally(() => {
      muteRequest = null;
      mutations--;
      epoch++;
      if (!disposed) refresh();
    });
    return muteRequest;
  }
  async function beginCapture(session: LocalSession) {
    if (session.context.state === "suspended") {
      let timeout: ReturnType<typeof setTimeout> | undefined;
      try {
        await Promise.race([
          session.context.resume(),
          new Promise<void>((resolve) => {
            timeout = setTimeout(resolve, 2000);
          }),
        ]);
      } catch {
        /* Verify the resulting context state below. */
      } finally {
        clearTimeout(timeout);
      }
    }
    if (session.ended || !session.capture) return;
    if (session.context.state !== "running") {
      teardown(
        session,
        "The browser blocked audio. Press the voice button to start again.",
      );
      return;
    }
    session.capturing = true;
    clearTimeout(session.startTimer);
    if (session.muted || session.speakerMuted)
      void postMute(
        { muted: session.muted, speaker_muted: session.speakerMuted },
        "Could not restore the mute state",
      );
    else refresh();
    publish();
  }
  function captureFrame(session: LocalSession, input: Float32Array) {
    if (
      session.ended ||
      !session.capturing ||
      session.socket?.readyState !== WebSocket.OPEN ||
      !session.resample
    )
      return;
    const samples = session.resample(input);
    if (!samples.length) return;
    session.pending.push(samples);
    session.pendingSamples += samples.length;
    if (session.pendingSamples < session.captureRate * 0.02) return;
    const frame = new Float32Array(session.pendingSamples);
    let offset = 0;
    for (const chunk of session.pending) {
      if (!session.muted) frame.set(chunk, offset);
      offset += chunk.length;
    }
    session.pending = [];
    session.pendingSamples = 0;
    if (session.socket.bufferedAmount > 32000) return;
    session.socket.send(floatToPCM16(frame).buffer);
  }
  function playPCM(session: LocalSession, buffer: ArrayBuffer) {
    const format = session.format;
    if (
      session.ended ||
      !format ||
      buffer.byteLength < 2 * format.channels ||
      !session.gain
    )
      return;
    const channels = pcmChannels(buffer, format.channels);
    const audio = session.context.createBuffer(
      channels.length,
      channels[0].length,
      format.sample_rate,
    );
    channels.forEach((data, index) => audio.copyToChannel(data, index));
    const source = session.context.createBufferSource();
    source.buffer = audio;
    source.connect(session.gain);
    const now = session.context.currentTime;
    session.nextPlay = Math.max(session.nextPlay, now + 0.04);
    source.start(session.nextPlay);
    session.nextPlay += audio.duration;
    session.sources.add(source);
    source.onended = () => session.sources.delete(source);
    clearTimeout(session.playingTimer);
    session.playingTimer = setTimeout(
      publish,
      (session.nextPlay - now) * 1000 + 50,
    );
    publish();
  }
  function control(session: LocalSession, text: string) {
    if (session.ended) return;
    let message: { type: string; format?: AudioFormat; reason?: string };
    try {
      message = JSON.parse(text);
    } catch {
      return;
    }
    try {
      switch (message.type) {
        case "capture_start": {
          if (!session.capture) return;
          if (!message.format || message.format.channels !== 1)
            throw new Error("Unsupported capture format.");
          session.captureRate = message.format.sample_rate;
          session.resample = createResampler(
            session.context.sampleRate,
            session.captureRate,
          );
          session.pending = [];
          session.pendingSamples = 0;
          void beginCapture(session);
          break;
        }
        case "capture_stop":
          session.capturing = false;
          break;
        case "playback_start": {
          // On End, ignore replies in flight until the daemon stops capture.
          if (session.endTimer != null && session.capturing) return;
          if (
            !message.format ||
            !Number.isFinite(message.format.sample_rate) ||
            message.format.sample_rate <= 0 ||
            !Number.isInteger(message.format.channels) ||
            message.format.channels < 1 ||
            message.format.channels > 8
          )
            throw new Error("Unsupported playback format.");
          session.format = message.format;
          break;
        }
        case "playback_stop":
          stopPlayback(session);
          break;
        case "ended":
          session.endReason = message.reason || "";
          break;
      }
    } catch (error) {
      teardown(
        session,
        error instanceof Error ? error.message : "Voice format is unavailable.",
      );
    }
    publish();
  }
  function meter(session: LocalSession) {
    const samples = new Float32Array(512);
    let smoothed = 0;
    function level(analyser: AnalyserNode | null) {
      if (!analyser) return 0;
      analyser.getFloatTimeDomainData(samples);
      return Math.sqrt(
        samples.reduce((sum, value) => sum + value * value, 0) / samples.length,
      );
    }
    const tick = () => {
      if (local !== session || session.ended) return;
      smoothed =
        smoothed * 0.8 +
        Math.min(
          1,
          Math.max(
            session.muted ? 0 : level(session.input),
            level(session.output),
          ) * 4,
        ) *
          0.2;
      store.set(voiceLevelAtom, Number(smoothed.toFixed(3)));
      session.meterFrame = requestAnimationFrame(tick);
    };
    session.meterFrame = requestAnimationFrame(tick);
  }
  async function startVoice() {
    const view = store.get(voiceViewAtom);
    if (view.active || view.stopping || disposed) return;
    if (local?.endTimer != null) teardown(local);
    if (!window.isSecureContext || !navigator.mediaDevices?.getUserMedia) {
      const port = Number(store.get(voiceStateAtom).status.https_port) || 0;
      if (port && location.protocol !== "https:") {
        const url = new URL(location.href);
        url.protocol = "https:";
        url.port = String(port);
        url.searchParams.set("voice", "1");
        location.assign(url.toString());
      } else
        hint(
          "Browser voice needs a secure page (HTTPS or localhost) for microphone access",
        );
      return;
    }
    let session: LocalSession | null = null;
    try {
      const Context =
        window.AudioContext ||
        (window as Window & { webkitAudioContext?: typeof AudioContext })
          .webkitAudioContext;
      if (!Context) throw new Error("Audio is unavailable.");
      session = {
        context: new Context({ latencyHint: "interactive" }),
        socket: null,
        stream: null,
        capture: null,
        input: null,
        output: null,
        gain: null,
        capturing: false,
        muted: false,
        speakerMuted: false,
        ended: false,
        endReason: "",
        captureRate: 0,
        resample: null,
        format: null,
        pending: [],
        pendingSamples: 0,
        sources: new Set(),
        nextPlay: 0,
        meterFrame: 0,
      };
      local = session;
      store.set(voiceStateAtom, (state) => ({ ...state, activity: "idle" }));
      publish();
      const stream = await navigator.mediaDevices.getUserMedia({
        audio: {
          channelCount: 1,
          echoCancellation: true,
          noiseSuppression: true,
          autoGainControl: true,
        },
      });
      if (session.ended) {
        stream.getTracks().forEach((track) => track.stop());
        return;
      }
      session.stream = stream;
      applyMute(session);
      await session.context.audioWorklet.addModule(captureWorkletURL);
      if (session.ended) return;
      const source = session.context.createMediaStreamSource(stream);
      session.input = session.context.createAnalyser();
      session.input.fftSize = 512;
      session.capture = new AudioWorkletNode(
        session.context,
        "aico-voice-capture",
        { numberOfOutputs: 1, outputChannelCount: [1] },
      );
      const current = session;
      session.capture.port.onmessage = (event: MessageEvent<Float32Array>) =>
        captureFrame(current, event.data);
      source.connect(session.input);
      source.connect(session.capture);
      session.capture.connect(session.context.destination);
      session.gain = session.context.createGain();
      session.output = session.context.createAnalyser();
      session.output.fftSize = 512;
      session.gain.connect(session.output);
      session.output.connect(session.context.destination);
      applyMute(session);
      const socket = new WebSocket(
        `${location.protocol === "https:" ? "wss:" : "ws:"}//${location.host}/api/realtime/voice/ws`,
      );
      session.socket = socket;
      socket.binaryType = "arraybuffer";
      session.startTimer = setTimeout(() => {
        if (!current.capturing)
          teardown(current, "The voice session did not start in time");
      }, 30000);
      socket.onmessage = (event: MessageEvent<string | ArrayBuffer>) => {
        if (typeof event.data === "string") control(current, event.data);
        else playPCM(current, event.data);
      };
      socket.onclose = (event) =>
        teardown(
          current,
          current.endReason ||
            (event.wasClean ? "" : "The voice connection was lost"),
        );
      meter(session);
    } catch (error) {
      const reason =
        error instanceof Error &&
        ["NotAllowedError", "SecurityError"].includes(error.name)
          ? "Microphone access was denied"
          : error instanceof Error && error.name === "NotFoundError"
            ? "No microphone was found"
            : `Could not start voice${error instanceof Error ? ": " + error.message : ""}`;
      if (session) teardown(session, reason);
      else hint(reason);
    }
  }
  async function endVoice() {
    if (store.get(voiceStateAtom).stopping || disposed) return;
    store.set(voiceStateAtom, (state) => ({ ...state, stopping: true }));
    const session = local;
    if (session?.capturing && !session.speakerMuted) {
      // Release the mic and stop the reply immediately. Keep the socket and
      // speaker until the daemon drains the closing PCM and closes the socket.
      releaseCapture(session);
      stopPlayback(session);
      session.format = null;
      session.endTimer = setTimeout(() => teardown(session), 5000);
      publish();
    } else if (session) teardown(session);
    patch({ state: "idle" });
    store.set(voiceStateAtom, (state) => ({ ...state, activity: "idle" }));
    try {
      await muteRequest;
      if (disposed) return;
      const response = await fetch("/api/realtime/voice/stop", {
        method: "POST",
        signal: AbortSignal.timeout(10000),
      });
      if (!response.ok) throw new Error("Stop failed");
    } catch {
      if (session) teardown(session);
      if (!disposed) hint("Could not end the voice session");
    } finally {
      epoch++;
      if (!disposed) {
        store.set(voiceStateAtom, (state) => ({ ...state, stopping: false }));
        refresh();
      }
    }
  }
  async function toggleMute() {
    if (disposed || store.get(voiceStateAtom).stopping) return;
    const muted = !store.get(voiceViewAtom).muted;
    if (local) {
      local.muted = muted;
      applyMute(local);
    }
    patch({ muted });
    publish();
    await postMute({ muted }, "Could not change the microphone state");
  }
  async function toggleSpeaker() {
    if (disposed || store.get(voiceStateAtom).stopping) return;
    const muted = !store.get(voiceViewAtom).speakerMuted;
    if (local) {
      local.speakerMuted = muted;
      applyMute(local);
    }
    patch({ speaker_muted: muted });
    publish();
    await postMute(
      { speaker_muted: muted },
      "Could not change the speaker state",
    );
  }
  return {
    start: startPollingStatus,
    refresh,
    startVoice,
    endVoice,
    toggleMute,
    toggleSpeaker,
    event(event: { kind?: string }) {
      if (["session.ready", "session.closed"].includes(event.kind || "")) {
        store.set(voiceStateAtom, (state) => ({ ...state, activity: "idle" }));
        refresh();
        return;
      }
      const activity = (
        {
          "input.speech_started": "listening",
          "input.speech_stopped": "thinking",
          "turn.committed": "thinking",
          "response.started": "speaking",
          "text.delta": "speaking",
          "response.terminal": "idle",
          "stream.discontinuity": "idle",
        } as Record<string, string>
      )[event.kind || ""];
      if (activity && store.get(voiceViewAtom).active)
        store.set(voiceStateAtom, (state) => ({ ...state, activity }));
    },
    dispose() {
      disposed = true;
      queuedMute = null;
      stopPolling?.();
      stopPolling = null;
      if (local) teardown(local);
      store.set(voiceStateAtom, {
        status: idleVoice,
        local: null,
        activity: "idle",
        stopping: false,
      });
    },
  };
}
