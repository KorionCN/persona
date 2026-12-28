import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { BrowserVoiceAudio } from "./audio";
import { VoiceAudioError, type VoiceAudioEvent } from "./conversation";
import type { CaptureFrame } from "./capture.worklet";
import { runMbtAsync, type AsyncMbtModel, type Prng } from "../../test/mbt-engine";

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (err: unknown) => void;
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

class FakeNode {
  outs: FakeNode[] = [];
  throwOnDisconnect = false;
  constructor(readonly kind: string) {}
  connect<T>(x: T): T {
    this.outs.push(x as unknown as FakeNode);
    return x;
  }
  disconnect() {
    if (this.throwOnDisconnect) throw new Error(`${this.kind} disconnect failed`);
    this.outs = [];
  }
}

class FakeGain extends FakeNode {
  gain = { value: 1 };
  constructor() {
    super("gain");
  }
}

class FakeConstant extends FakeNode {
  offset = { value: 1 };
  started = false;
  stopped = false;
  constructor() {
    super("constant");
  }
  start() {
    this.started = true;
  }
  stop() {
    this.stopped = true;
  }
}

class FakeBuffer {
  readonly duration: number;
  data: Float32Array;
  constructor(
    readonly numberOfChannels: number,
    readonly length: number,
    readonly sampleRate: number,
  ) {
    this.duration = length / sampleRate;
    this.data = new Float32Array(length);
  }
  copyToChannel(src: Float32Array) {
    this.data = new Float32Array(src);
  }
}

class FakeBufferSource extends FakeNode {
  buffer: FakeBuffer | null = null;
  startedAt: number | null = null;
  stopped = false;
  onended: (() => void) | null = null;
  constructor() {
    super("bufferSource");
  }
  start(when = 0) {
    this.startedAt = when;
  }
  stop() {
    this.stopped = true;
  }
}

class FakePort {
  sent: unknown[] = [];
  onmessage: ((e: { data: CaptureFrame }) => void) | null = null;
  closed = false;
  postMessage(m: unknown) {
    this.sent.push(m);
  }
  close() {
    this.closed = true;
  }
}

interface FakeTrack {
  id: number;
  stopped: boolean;
  onended: null | (() => void);
  stop: () => void;
  getSettings: () => { echoCancellation: boolean };
}

let trackSeq = 0;
let allTracks: FakeTrack[] = [];
let allNodes: FakeWorkletNode[] = [];
let allContexts: FakeContext[] = [];
let failNextWorkletCtor = false;

class FakeWorkletNode extends FakeNode {
  port = new FakePort();
  constructor(
    readonly ctx: unknown,
    readonly name: string,
    readonly options: { processorOptions: { rate: number; muted: boolean } },
  ) {
    super("worklet");
    if (failNextWorkletCtor) {
      failNextWorkletCtor = false;
      throw new Error("worklet constructor failed");
    }
    allNodes.push(this);
  }
}

class FakeContext {
  state = "running";
  closed = false;
  sampleRate: number;
  currentTime = 0;
  outputLatency = 0;
  destination = new FakeNode("destination");
  keepAwakeNode: FakeConstant | null = null;
  onstatechange: (() => void) | null = null;
  addModuleImpl: () => Promise<void> = async () => {};
  audioWorklet = {
    addModule: () => this.addModuleImpl(),
  };
  constructor(o?: { sampleRate?: number }) {
    this.sampleRate = o?.sampleRate ?? 48000;
    allContexts.push(this);
  }
  resume() {
    return Promise.resolve();
  }
  close() {
    this.closed = true;
    return Promise.resolve();
  }
  createMediaStreamSource() {
    return new FakeNode("microphone");
  }
  createGain() {
    return new FakeGain();
  }
  createConstantSource() {
    const c = new FakeConstant();
    this.keepAwakeNode = c;
    return c;
  }
  createBuffer(channels: number, length: number, sampleRate: number) {
    return new FakeBuffer(channels, length, sampleRate);
  }
  createBufferSource() {
    return new FakeBufferSource();
  }
}

function makeFakeStream(withAudioTrack = true) {
  const track: FakeTrack = {
    id: ++trackSeq,
    stopped: false,
    onended: null,
    stop() {
      this.stopped = true;
    },
    getSettings: () => ({ echoCancellation: true }),
  };
  allTracks.push(track);
  const stream = {
    getTracks: () => [track],
    getAudioTracks: () => (withAudioTrack ? [track] : []),
  };
  return { track, stream };
}

const ownedAudios: BrowserVoiceAudio[] = [];
const trackOwned = (a: BrowserVoiceAudio) => (ownedAudios.push(a), a);

beforeEach(() => {
  trackSeq = 0;
  allTracks = [];
  allNodes = [];
  allContexts = [];
  failNextWorkletCtor = false;
  vi.stubGlobal("AudioContext", FakeContext);
  vi.stubGlobal("AudioWorkletNode", FakeWorkletNode);
});

afterEach(() => {
  ownedAudios.splice(0).forEach((a) => a.stop());
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("BrowserVoiceAudio lifecycle and leak fencing", () => {
  it("does not invoke getUserMedia when start() is called after stop()", async () => {
    const getUserMedia = vi.fn(() => Promise.resolve(makeFakeStream().stream));
    vi.stubGlobal("navigator", { mediaDevices: { getUserMedia } });

    const audio = trackOwned(new BrowserVoiceAudio(24000));
    audio.stop();
    await audio.start({ inputRate: 16000, muted: false, onFrame: () => {}, onEvent: () => {} });

    expect(getUserMedia).not.toHaveBeenCalled();
    expect(allTracks).toHaveLength(0);
  });

  it("deduplicates concurrent and repeated start() calls without leaking streams or worklets", async () => {
    const gum = deferred<unknown>();
    const getUserMedia = vi.fn(() => gum.promise);
    vi.stubGlobal("navigator", { mediaDevices: { getUserMedia } });

    const audio = trackOwned(new BrowserVoiceAudio(24000));
    const p1 = audio.start({ inputRate: 16000, muted: false, onFrame: () => {}, onEvent: () => {} });
    const p2 = audio.start({ inputRate: 16000, muted: false, onFrame: () => {}, onEvent: () => {} });

    const { track, stream } = makeFakeStream();
    gum.resolve(stream);
    await Promise.all([p1, p2]);

    // A third start() after startup completed must also be a no-op.
    await audio.start({ inputRate: 16000, muted: false, onFrame: () => {}, onEvent: () => {} });

    expect(getUserMedia).toHaveBeenCalledTimes(1);
    expect(allNodes).toHaveLength(1);
    expect(track.stopped).toBe(false);

    audio.stop();
    expect(track.stopped).toBe(true);
  });

  it("stops acquired microphone tracks when addModule or AudioWorkletNode construction fails", async () => {
    const first = makeFakeStream();
    const second = makeFakeStream();
    const getUserMedia = vi.fn()
      .mockResolvedValueOnce(first.stream)
      .mockResolvedValueOnce(second.stream);
    vi.stubGlobal("navigator", { mediaDevices: { getUserMedia } });

    const audio = trackOwned(new BrowserVoiceAudio(24000));
    const capture = allContexts[0]!;
    capture.addModuleImpl = async () => {
      throw new Error("worklet fetch 404");
    };

    await expect(
      audio.start({ inputRate: 16000, muted: false, onFrame: () => {}, onEvent: () => {} }),
    ).rejects.toBeInstanceOf(VoiceAudioError);
    expect(first.track.stopped).toBe(true);

    // Retry after transient addModule failure succeeds up to AudioWorkletNode constructor, which fails and must stop track 2.
    capture.addModuleImpl = async () => {};
    failNextWorkletCtor = true;
    await expect(
      audio.start({ inputRate: 16000, muted: false, onFrame: () => {}, onEvent: () => {} }),
    ).rejects.toBeInstanceOf(VoiceAudioError);
    expect(second.track.stopped).toBe(true);
  });

  it("detaches track and context listeners and still stops mic tracks and closes contexts if keepAwake.disconnect throws", async () => {
    const { track, stream } = makeFakeStream();
    const getUserMedia = vi.fn(() => Promise.resolve(stream));
    vi.stubGlobal("navigator", { mediaDevices: { getUserMedia } });

    const events: VoiceAudioEvent[] = [];
    const audio = trackOwned(new BrowserVoiceAudio(24000));
    const capture = allContexts[0]!;
    const player = allContexts[1]!;

    await audio.start({ inputRate: 16000, muted: false, onFrame: () => {}, onEvent: (e) => events.push(e) });
    expect(track.onended).not.toBeNull();
    expect(capture.onstatechange).not.toBeNull();
    expect(player.onstatechange).not.toBeNull();
    expect(allNodes[0]!.port.onmessage).not.toBeNull();

    // Force keepAwake.disconnect() to throw during stop(); cleanup must still complete completely.
    capture.keepAwakeNode!.throwOnDisconnect = true;
    expect(() => audio.stop()).not.toThrow();

    expect(track.stopped).toBe(true);
    expect(track.onended).toBeNull();
    expect(capture.onstatechange).toBeNull();
    expect(player.onstatechange).toBeNull();
    expect(allNodes[0]!.port.onmessage).toBeNull();
    expect(allNodes[0]!.port.closed).toBe(true);
    expect(capture.closed).toBe(true);
    expect(player.closed).toBe(true);
  });

  it("enforces zero track leaks and zero post-stop callbacks across seeded MBT lifecycle interleavings", async () => {
    interface State {
      audio: BrowserVoiceAudio;
      capture: FakeContext;
      player: FakeContext;
      stopped: boolean;
      gumPending: { d: Deferred<unknown>; done: Promise<void>; settled: boolean } | null;
      modPending: { d: Deferred<void>; settled: boolean } | null;
      startCalls: number;
      gumCalls: number;
      failures: number;
      postStopCallbacks: number;
      tracks: FakeTrack[];
      events: VoiceAudioEvent[];
    }
    type Action =
      | { kind: "start" }
      | { kind: "resolveGum"; withAudioTrack: boolean }
      | { kind: "rejectGum" }
      | { kind: "resolveMod" }
      | { kind: "rejectMod" }
      | { kind: "toggleMute" }
      | { kind: "play" }
      | { kind: "stop" };

    const seeds = [7, 19, 41, 73, 101, 137];
    let totalStarts = 0;
    let totalFailures = 0;
    let totalStopsDuringAsync = 0;
    let totalPreStartStops = 0;

    for (const seed of seeds) {
      let activeGum: Deferred<unknown> | null = null;
      let activeMod: Deferred<void> | null = null;
      let localGumCalls = 0;
      let localFailures = 0;
      let localTracks: FakeTrack[] = [];

      const model: AsyncMbtModel<State, Action, { stopped: boolean }> = {
        name: "browser-voice-audio-lifecycle",
        initial() {
          allNodes = [];
          allContexts = [];
          localTracks = [];
          localGumCalls = 0;
          localFailures = 0;
          activeGum = null;
          activeMod = null;
          vi.stubGlobal("navigator", {
            mediaDevices: {
              getUserMedia: () => {
                localGumCalls += 1;
                activeGum = deferred<unknown>();
                return activeGum.promise;
              },
            },
          });
          const audio = trackOwned(new BrowserVoiceAudio(24000));
          const capture = allContexts[0]!;
          const player = allContexts[1]!;
          capture.addModuleImpl = () => {
            activeMod = deferred<void>();
            return activeMod.promise;
          };
          return {
            audio,
            capture,
            player,
            stopped: false,
            gumPending: null,
            modPending: null,
            startCalls: 0,
            gumCalls: 0,
            failures: 0,
            postStopCallbacks: 0,
            tracks: localTracks,
            events: [],
          };
        },
        actions(s: State, rng: Prng) {
          const out: Action[] = [{ kind: "start" }, { kind: "toggleMute" }, { kind: "play" }];
          if (!s.stopped && (s.startCalls > 0 || rng.bool(0.3))) out.push({ kind: "stop" });
          if (activeGum && s.gumPending && !s.gumPending.settled) {
            out.push({ kind: "resolveGum", withAudioTrack: rng.bool(0.85) }, { kind: "rejectGum" });
          }
          if (activeMod && s.modPending && !s.modPending.settled) {
            out.push({ kind: "resolveMod" }, { kind: "rejectMod" });
          }
          return out;
        },
        async step(s: State, action: Action) {
          const next = { ...s };
          if (action.kind === "start") {
            next.startCalls += 1;
            const beforeGum = localGumCalls;
            const p = next.audio.start({
              inputRate: 16000,
              muted: false,
              onFrame: () => {
                if (next.stopped) next.postStopCallbacks += 1;
              },
              onEvent: (e) => {
                next.events.push(e);
              },
            }).catch(() => {
              localFailures += 1;
            });
            if (localGumCalls > beforeGum && activeGum) {
              next.gumCalls = localGumCalls;
              next.gumPending = { d: activeGum, done: p, settled: false };
            } else {
              await p;
            }
          } else if (action.kind === "resolveGum" && next.gumPending && !next.gumPending.settled) {
            const { track, stream } = makeFakeStream(action.withAudioTrack);
            localTracks.push(track);
            next.gumPending.settled = true;
            const done = next.gumPending.done;
            next.gumPending.d.resolve(stream);
            await Promise.resolve();
            await Promise.resolve();
            if (activeMod) {
              next.modPending = { d: activeMod, settled: false };
            } else {
              await done;
            }
          } else if (action.kind === "rejectGum" && next.gumPending && !next.gumPending.settled) {
            next.gumPending.settled = true;
            next.gumPending.d.reject(Object.assign(new Error("denied"), { name: "NotAllowedError" }));
            await next.gumPending.done;
          } else if (action.kind === "resolveMod" && next.modPending && !next.modPending.settled) {
            next.modPending.settled = true;
            next.modPending.d.resolve();
            if (next.gumPending) await next.gumPending.done;
          } else if (action.kind === "rejectMod" && next.modPending && !next.modPending.settled) {
            next.modPending.settled = true;
            next.modPending.d.reject(new Error("addModule fail"));
            if (next.gumPending) await next.gumPending.done;
          } else if (action.kind === "toggleMute") {
            next.audio.setMuted(true);
          } else if (action.kind === "play") {
            next.audio.play(new Int16Array(160).buffer, 24000);
          } else if (action.kind === "stop") {
            if (next.startCalls === 0) totalPreStartStops += 1;
            if ((next.gumPending && !next.gumPending.settled) || (next.modPending && !next.modPending.settled)) {
              totalStopsDuringAsync += 1;
            }
            next.stopped = true;
            next.audio.stop();
          }
          next.tracks = localTracks;
          next.gumCalls = localGumCalls;
          next.failures = localFailures;
          return { state: next, observed: { stopped: next.stopped } };
        },
        invariants({ stateBefore, stateAfter }) {
          const errors: string[] = [];
          // No getUserMedia may ever start after stop().
          if (stateBefore.stopped && stateAfter.gumCalls > stateBefore.gumCalls) {
            errors.push(`getUserMedia called after stop() (${stateBefore.gumCalls} -> ${stateAfter.gumCalls})`);
          }
          // Once stopped and settled, every acquired track MUST be stopped and both contexts closed.
          const pendingAsync = Boolean(
            (stateAfter.gumPending && !stateAfter.gumPending.settled) ||
            (stateAfter.modPending && !stateAfter.modPending.settled),
          );
          if (stateAfter.stopped && !pendingAsync) {
            for (const t of stateAfter.tracks) {
              if (!t.stopped) errors.push(`track ${t.id} leaked live after stop()`);
              if (t.onended !== null) errors.push(`track ${t.id} retained onended listener after stop()`);
            }
            if (!stateAfter.capture.closed || !stateAfter.player.closed) {
              errors.push("AudioContext not closed after stop()");
            }
          }
          // At most one live track may ever exist concurrently.
          const liveTracks = stateAfter.tracks.filter((t) => !t.stopped);
          if (liveTracks.length > 1) {
            errors.push(`${liveTracks.length} concurrent live mic tracks`);
          }
          if (stateAfter.postStopCallbacks > 0) {
            errors.push(`post-stop onFrame callback fired ${stateAfter.postStopCallbacks} times`);
          }
          return errors;
        },
      };

      const res = await runMbtAsync(model, seed, { steps: 25 });
      expect(res.ok, res.violation?.message).toBe(true);
      const last = res.steps.at(-1)!.stateAfter;
      // Settle any pending promises so no dangling tracks remain.
      if (last.gumPending && !last.gumPending.settled) {
        last.gumPending.d.reject(new Error("cleanup"));
        await last.gumPending.done;
      }
      if (last.modPending && !last.modPending.settled) {
        last.modPending.d.reject(new Error("cleanup"));
        if (last.gumPending) await last.gumPending.done;
      }
      last.audio.stop();
      for (const t of last.tracks) expect(t.stopped).toBe(true);
      totalStarts += last.startCalls;
      totalFailures += localFailures;
    }

    expect(totalStarts).toBeGreaterThan(0);
    expect(totalFailures).toBeGreaterThan(0);
    expect(totalStopsDuringAsync).toBeGreaterThan(0);
    expect(totalPreStartStops).toBeGreaterThan(0);
  });
});
