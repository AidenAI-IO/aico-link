import { createStore } from "jotai/vanilla";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createVoiceRuntime } from "./controller";
import { createResampler, floatToPCM16, pcmChannels } from "./audio";
import { voiceStateAtom, voiceViewAtom } from "../runtime/state";

const runtimes: Array<ReturnType<typeof createVoiceRuntime>> = [];
const contexts: FakeContext[] = [];
const sockets: FakeSocket[] = [];
const worklets: FakeWorklet[] = [];
class FakeContext {
  state = "running";
  sampleRate = 48000;
  currentTime = 0;
  destination = {};
  audioWorklet = { addModule: vi.fn().mockResolvedValue(undefined) };
  close = vi.fn(async () => {
    this.state = "closed";
  });
  resume = vi.fn(async () => {
    this.state = "running";
  });
  gain = { gain: { value: 1 }, connect: vi.fn() };
  constructor() {
    contexts.push(this);
  }
  createMediaStreamSource() {
    return { connect: vi.fn() };
  }
  createAnalyser() {
    return {
      fftSize: 512,
      connect: vi.fn(),
      getFloatTimeDomainData: (samples: Float32Array) => samples.fill(0.2),
    };
  }
  createGain() {
    return this.gain;
  }
  createBuffer(channels: number, frames: number, rate: number) {
    return {
      duration: frames / rate,
      numberOfChannels: channels,
      copyToChannel: vi.fn(),
    };
  }
  createBufferSource() {
    return {
      buffer: null,
      connect: vi.fn(),
      start: vi.fn(),
      stop: vi.fn(),
      onended: null,
    };
  }
}
class FakeSocket {
  static OPEN = 1;
  readyState = 1;
  bufferedAmount = 0;
  binaryType = "";
  onmessage: ((event: { data: string | ArrayBuffer }) => void) | null = null;
  onclose: ((event: { wasClean: boolean }) => void) | null = null;
  send = vi.fn<(buffer: ArrayBuffer) => void>();
  close = vi.fn(() => {
    this.readyState = 3;
    this.onclose?.({ wasClean: true });
  });
  constructor() {
    sockets.push(this);
  }
  control(value: unknown) {
    this.onmessage?.({ data: JSON.stringify(value) });
  }
}
class FakeWorklet {
  port = {
    onmessage: null as ((event: { data: Float32Array }) => void) | null,
  };
  connect = vi.fn();
  disconnect = vi.fn();
  constructor() {
    worklets.push(this);
  }
}
const media = () => {
  const track = { enabled: true, stop: vi.fn() };
  return {
    track,
    stream: {
      getTracks: () => [track],
      getAudioTracks: () => [track],
    } as unknown as MediaStream,
  };
};
beforeEach(() => {
  vi.useFakeTimers();
  contexts.length = 0;
  sockets.length = 0;
  worklets.length = 0;
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  vi.stubGlobal("isSecureContext", true);
  vi.stubGlobal("AudioContext", FakeContext);
  vi.stubGlobal("AudioWorkletNode", FakeWorklet);
  vi.stubGlobal("WebSocket", FakeSocket);
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => ({
      ok: true,
      status: 200,
      json: async () => ({ state: "idle", available: true }),
    })),
  );
});
afterEach(() => {
  for (const runtime of runtimes.splice(0)) runtime.dispose();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("voice resource ownership", () => {
  it("releases a microphone granted after the user has already ended voice", async () => {
    let grant!: (stream: MediaStream) => void;
    vi.stubGlobal("navigator", {
      mediaDevices: {
        getUserMedia: () =>
          new Promise<MediaStream>((resolve) => {
            grant = resolve;
          }),
      },
    });
    const store = createStore();
    const voice = createVoiceRuntime(store);
    runtimes.push(voice);
    const starting = voice.startVoice();
    expect(store.get(voiceViewAtom).connecting).toBe(true);
    await voice.endVoice();
    const granted = media();
    grant(granted.stream);
    await starting;
    expect(granted.track.stop).toHaveBeenCalledOnce();
    expect(contexts[0].close).toHaveBeenCalledOnce();
    expect(sockets).toHaveLength(0);
    expect(store.get(voiceViewAtom).active).toBe(false);
  });

  it("releases the mic on End but plays the daemon's final PCM before close", async () => {
    const granted = media();
    vi.stubGlobal("navigator", {
      mediaDevices: { getUserMedia: async () => granted.stream },
    });
    const store = createStore();
    const voice = createVoiceRuntime(store);
    runtimes.push(voice);
    await voice.startVoice();
    const socket = sockets[0];
    const format = { sample_rate: 16000, channels: 1 };
    const pcm = () => socket.onmessage?.({ data: new Int16Array(320).buffer });
    const sources = vi.spyOn(contexts[0], "createBufferSource");
    socket.control({ type: "capture_start", format });
    socket.control({ type: "playback_start", format });
    pcm();
    await voice.endVoice();
    expect(granted.track.stop).toHaveBeenCalledOnce();
    expect(worklets[0].port.onmessage).toBeNull();
    expect(sources.mock.results[0].value.stop).toHaveBeenCalledOnce();
    expect(store.get(voiceViewAtom).active).toBe(false);
    expect(socket.close).not.toHaveBeenCalled();
    expect(contexts[0].close).not.toHaveBeenCalled();
    // An in-flight reply must not resume after End.
    socket.control({ type: "playback_start", format });
    pcm();
    expect(sources).toHaveBeenCalledOnce();
    socket.control({ type: "capture_stop" });
    socket.control({ type: "playback_start", format });
    pcm();
    expect(sources.mock.results[1].value.start).toHaveBeenCalledOnce();
    expect(store.get(voiceViewAtom).active).toBe(false);
    socket.control({ type: "ended" });
    socket.close();
    expect(contexts[0].close).toHaveBeenCalledOnce();
    expect(granted.track.stop).toHaveBeenCalledOnce();
  });

  it("releases the speaker if the daemon never closes after End", async () => {
    vi.stubGlobal("navigator", {
      mediaDevices: { getUserMedia: async () => media().stream },
    });
    const voice = createVoiceRuntime(createStore());
    runtimes.push(voice);
    await voice.startVoice();
    sockets[0].control({
      type: "capture_start",
      format: { sample_rate: 16000, channels: 1 },
    });
    await voice.endVoice();
    await vi.advanceTimersByTimeAsync(6000);
    expect(sockets[0].close).toHaveBeenCalledOnce();
    expect(contexts[0].close).toHaveBeenCalledOnce();
  });

  it("applies mute before capture, sends silence, and closes every media resource on End", async () => {
    let grant!: (stream: MediaStream) => void;
    vi.stubGlobal("navigator", {
      mediaDevices: {
        getUserMedia: () =>
          new Promise<MediaStream>((resolve) => {
            grant = resolve;
          }),
      },
    });
    const store = createStore();
    const voice = createVoiceRuntime(store);
    runtimes.push(voice);
    const starting = voice.startVoice();
    await voice.toggleMute();
    const granted = media();
    grant(granted.stream);
    await starting;
    expect(granted.track.enabled).toBe(false);
    sockets[0].control({
      type: "capture_start",
      format: { sample_rate: 16000, channels: 1 },
    });
    worklets[0].port.onmessage?.({ data: new Float32Array(960).fill(0.5) });
    expect(sockets[0].send).toHaveBeenCalledOnce();
    expect(
      new Int16Array(sockets[0].send.mock.calls[0][0]).every(
        (sample) => sample === 0,
      ),
    ).toBe(true);
    await voice.toggleSpeaker();
    expect(contexts[0].gain.gain.value).toBe(0);
    expect(store.get(voiceViewAtom)).toMatchObject({
      active: true,
      muted: true,
      speakerMuted: true,
    });
    await voice.endVoice();
    expect(granted.track.stop).toHaveBeenCalledOnce();
    expect(contexts[0].close).toHaveBeenCalledOnce();
    expect(worklets[0].disconnect).toHaveBeenCalledOnce();
    expect(worklets[0].port.onmessage).toBeNull();
    expect(sockets[0].close).toHaveBeenCalledOnce();
    expect(store.get(voiceViewAtom).active).toBe(false);
  });

  it("serializes and coalesces rapid mute changes so the last intent reaches the server last", async () => {
    const requests: Array<{ body: string; resolve(value: unknown): void }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (_url: string, options: RequestInit) =>
          new Promise((resolve) =>
            requests.push({ body: String(options.body), resolve }),
          ),
      ),
    );
    const store = createStore();
    const voice = createVoiceRuntime(store);
    runtimes.push(voice);
    store.set(voiceStateAtom, (state) => ({
      ...state,
      status: { ...state.status, available: true, state: "running" },
    }));
    const first = voice.toggleMute();
    const second = voice.toggleMute();
    const speaker = voice.toggleSpeaker();
    expect(requests).toHaveLength(1);
    requests[0].resolve({ ok: true, status: 200 });
    await vi.advanceTimersByTimeAsync(0);
    expect(requests).toHaveLength(2);
    expect(JSON.parse(requests[1].body)).toEqual({
      muted: false,
      speaker_muted: true,
    });
    requests[1].resolve({ ok: true, status: 200 });
    await Promise.all([first, second, speaker]);
    expect(store.get(voiceViewAtom)).toMatchObject({
      muted: false,
      speakerMuted: true,
    });
  });

  it("preserves resampling continuity and deinterleaves complete PCM frames", () => {
    const frames = Float32Array.from({ length: 100 }, (_, at) =>
      Math.sin(at / 4),
    );
    const complete = createResampler(48000, 16000)(frames);
    const split = createResampler(48000, 16000);
    expect([...split(frames.slice(0, 37)), ...split(frames.slice(37))]).toEqual(
      complete,
    );
    expect(Array.from(floatToPCM16([-2, -1, 0, 1, 2]))).toEqual([
      -32768, -32768, 0, 32767, 32767,
    ]);
    const pcm = new Int16Array([16384, -16384, 8192, -8192, 1]);
    expect(
      pcmChannels(pcm.buffer, 2).map((channel) => Array.from(channel)),
    ).toEqual([
      [0.5, 0.25],
      [-0.5, -0.25],
    ]);
  });
});
