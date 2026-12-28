import { afterEach, describe, expect, it, vi } from "vitest";
import {
  relayTransport,
  ScreenVideoStream,
  type Decoder,
  type DecoderMaker,
  type Picture,
  type StreamEvent,
  type VideoTransport,
} from "./video-stream";
import { concat, fakeDecoders, framed, prefix, scripted, tick } from "./video-test-helpers";
import { ScreenVideoTiers } from "./video-tiers";
import { decode, encode, VideoParser, type Hello } from "./video-wire";
import { runMbtAsync, type AsyncMbtModel, type Prng } from "../../test/mbt-engine";

const start = { type: "start" as const, max_size: 1920, fps: 60, max_kbps: 12_000, codecs: ["hevc", "h264"] };

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("ScreenVideoStream and relayTransport fencing", () => {
  it("does not leak the watchdog interval when transport.send(start) synchronously closes or throws", () => {
    vi.useFakeTimers();
    const setIntervalSpy = vi.spyOn(globalThis, "setInterval");
    let now = 0;

    // Case 1: transport.send(start) synchronously triggers onClosed.
    const events1: StreamEvent[] = [];
    const syncCloseTransport: VideoTransport = {
      send() {
        syncCloseTransport.onClosed();
      },
      close: vi.fn(),
      onBytes: () => {},
      onClosed: () => {},
    };
    const callsBefore1 = setIntervalSpy.mock.calls.length;
    new ScreenVideoStream(syncCloseTransport, start, (e) => events1.push(e), {
      makeDecoder: fakeDecoders().make,
      now: () => now,
    });
    expect(events1).toEqual([{ type: "ended", why: "closed" }]);
    expect(setIntervalSpy.mock.calls.length).toBe(callsBefore1);

    // Case 2: transport.send(start) throws synchronously -> stream finishes closed with no leaked timer.
    const events2: StreamEvent[] = [];
    const throwingTransport: VideoTransport = {
      send() {
        throw new Error("socket already closed");
      },
      close: vi.fn(),
      onBytes: () => {},
      onClosed: () => {},
    };
    const callsBefore2 = setIntervalSpy.mock.calls.length;
    new ScreenVideoStream(throwingTransport, start, (e) => events2.push(e), {
      makeDecoder: fakeDecoders().make,
      now: () => now,
    });
    expect(events2).toEqual([{ type: "ended", why: "closed" }]);
    expect(setIntervalSpy.mock.calls.length).toBe(callsBefore2);
    expect(throwingTransport.close).toHaveBeenCalledTimes(1);

    now = 30_000;
    vi.advanceTimersByTime(1000);
    expect(events1).toHaveLength(1);
    expect(events2).toHaveLength(1);
  });

  it("finishes undecodable cleanly instead of throwing when makeDecoder throws", () => {
    const t = scripted();
    const events: StreamEvent[] = [];
    let attempt = 0;
    const throwingMaker: DecoderMaker = (output, error) => {
      attempt += 1;
      if (attempt === 2) throw new Error("VideoDecoder resource limit");
      return fakeDecoders().make(output, error);
    };

    new ScreenVideoStream(t, start, (e) => events.push(e), { makeDecoder: throwingMaker });
    const raws = new VideoParser().push(prefix(3)); // hello, format, frame
    const hello = encode(decode(raws[0]!.type, raws[0]!.body));
    const format = encode(decode(raws[1]!.type, raws[1]!.body));

    // First hello succeeds; second hello fails inside makeDecoder and must end cleanly as undecodable.
    t.feed(concat([hello, format]));
    expect(events).toHaveLength(1);
    expect(() => t.feed(hello)).not.toThrow();
    expect(events.at(-1)).toEqual({ type: "ended", why: "undecodable" });
    expect(t.closedHere()).toBe(true);
  });

  it("does not send a report ACK or release a held tier update for a frame arriving before format", () => {
    const t = scripted();
    const events: StreamEvent[] = [];
    const tiers = new ScreenVideoTiers({
      bias: "auto",
      budget: { maxKbps: 12_000, fps: 60 },
      maxSize: 1920,
      link: null,
      remembered: null,
    });
    const tiersFrame = vi.spyOn(tiers, "frame");
    new ScreenVideoStream(t, start, (e) => events.push(e), {
      makeDecoder: fakeDecoders().make,
      nowMicros: () => 1_000_000,
      tiers,
    });

    const raws = new VideoParser().push(prefix(3)); // hello, format, frame
    const h = decode(raws[0]!.type, raws[0]!.body) as Hello;
    const frameMsg = encode(decode(raws[2]!.type, raws[2]!.body));
    // Feed hello (with tiers) then frame WITHOUT format.
    t.feed(framed({ ...h, features: ["tiers"], points: [960, 600], pixels: [1920, 1200] }));
    t.feed(frameMsg);

    expect(events.at(-1)).toEqual({ type: "ended", why: "undecodable" });
    expect(t.sent.filter((m) => m.type === "report")).toEqual([]);
    expect(t.sent.filter((m) => m.type === "update")).toEqual([]);
    expect(tiersFrame).not.toHaveBeenCalled();
  });

  it("bounds internal decode timing state when frames are dropped without decoder output", () => {
    const t = scripted();
    const dropDecoder: DecoderMaker = () => ({
      configure: () => {},
      decode: () => {
        // Simulates a decoder that silently drops frames without emitting output.
      },
      close: () => {},
      decodeQueueSize: 0,
    });
    const s = new ScreenVideoStream(t, start, () => {}, { makeDecoder: dropDecoder });
    const raws = new VideoParser().push(prefix(2)); // hello, format
    t.feed(concat([encode(decode(raws[0]!.type, raws[0]!.body)), encode(decode(raws[1]!.type, raws[1]!.body))]));

    for (let n = 1; n <= 600; n++) {
      t.feed(framed({ type: "frame", number: n, capture_micros: n * 16_000, flags: n === 1 ? 1 : 0, sample: Uint8Array.of(0, 0, 0, 1, 1) }));
    }

    const began = (s as unknown as { began: Map<number, number> }).began;
    expect(began.size).toBeLessThanOrEqual(256);
    s.close();
  });

  it("relayTransport catches synchronous WebSocket.send errors and notifies onClosed asynchronously", async () => {
    let sockRef: { readyState: number; onopen: (() => void) | null; send: ReturnType<typeof vi.fn>; close: ReturnType<typeof vi.fn> } | null = null;
    vi.stubGlobal(
      "WebSocket",
      class {
        static CONNECTING = 0;
        static OPEN = 1;
        static CLOSING = 2;
        static CLOSED = 3;
        readyState = 0;
        binaryType = "";
        onopen: (() => void) | null = null;
        onmessage: ((e: { data: unknown }) => void) | null = null;
        onclose: ((e: { code: number; reason: string }) => void) | null = null;
        send = vi.fn(() => {
          throw new Error("InvalidStateError");
        });
        close = vi.fn(() => {
          this.readyState = 3;
        });
        constructor() {
          sockRef = this;
        }
      },
    );

    const transport = relayTransport("wss://hub.example/video");
    const onClosed = vi.fn();
    transport.onClosed = onClosed;
    transport.send(Uint8Array.of(1, 2, 3));

    // Flushing queued bytes onopen throws; relayTransport must catch it and notify onClosed.
    sockRef!.readyState = 1;
    expect(() => sockRef!.onopen?.()).not.toThrow();
    await tick();
    expect(onClosed).toHaveBeenCalledTimes(1);
    expect(sockRef!.close).toHaveBeenCalledTimes(1);
  });

  it("maintains zero VideoFrame leaks, bounded timing map, and no post-end events across seeded MBT interleavings", async () => {
    const raws = new VideoParser().push(prefix(3)); // hello, format, frame
    const helloMsg = encode(decode(raws[0]!.type, raws[0]!.body));
    const formatMsg = encode(decode(raws[1]!.type, raws[1]!.body));

    interface TrackedPic extends Picture {
      closed: boolean;
    }
    interface State {
      stream: ScreenVideoStream;
      transport: ReturnType<typeof scripted>;
      ended: boolean;
      closedByCaller: boolean;
      frameSeq: number;
      events: StreamEvent[];
      pendingDecodes: { decoderIdx: number; emit: () => void; error: () => void }[];
      allPics: TrackedPic[];
      emittedPics: TrackedPic[];
      postEndEvents: number;
      hellos: number;
      framesFed: number;
      droppedFrames: number;
      decoderErrors: number;
      unconfiguredFrames: number;
    }
    type Action =
      | { kind: "hello"; failCtor: boolean }
      | { kind: "format" }
      | { kind: "frame" }
      | { kind: "paused" }
      | { kind: "resumed" }
      | { kind: "emitDecode"; idx: number }
      | { kind: "dropDecode"; idx: number }
      | { kind: "errorDecode"; idx: number }
      | { kind: "close" }
      | { kind: "transportClose" };

    const seeds = [5, 17, 37, 61, 89];
    let totalFrames = 0;
    let totalDropped = 0;
    let totalHellos = 0;
    let totalUnconfiguredFrames = 0;

    for (const seed of seeds) {
      let failNextCtor = false;
      let decoderCounter = 0;
      let localPending: State["pendingDecodes"] = [];
      let localPics: TrackedPic[] = [];
      let localEmitted: TrackedPic[] = [];
      let localEvents: StreamEvent[] = [];
      let localEnded = false;
      let localPostEnd = 0;

      const model: AsyncMbtModel<State, Action, { ended: boolean }> = {
        name: "screen-video-stream-fencing",
        initial() {
          failNextCtor = false;
          decoderCounter = 0;
          localPending = [];
          localPics = [];
          localEmitted = [];
          localEvents = [];
          localEnded = false;
          localPostEnd = 0;

          const transport = scripted();
          const make: DecoderMaker = (output, onError) => {
            if (failNextCtor) {
              failNextCtor = false;
              throw new Error("decoder ctor fail");
            }
            const idx = ++decoderCounter;
            let queueSize = 0;
            const d: Decoder = {
              configure: () => {},
              decode: (chunk) => {
                queueSize += 1;
                localPending.push({
                  decoderIdx: idx,
                  emit: () => {
                    queueSize = Math.max(0, queueSize - 1);
                    const pic: TrackedPic = {
                      timestamp: chunk.timestamp,
                      closed: false,
                      close() {
                        this.closed = true;
                      },
                    };
                    localPics.push(pic);
                    output(pic);
                  },
                  error: () => {
                    queueSize = Math.max(0, queueSize - 1);
                    onError(new Error("decode err"));
                  },
                });
              },
              close: () => {
                queueSize = 0;
              },
              get decodeQueueSize() {
                return queueSize;
              },
            };
            return d;
          };

          const stream = new ScreenVideoStream(
            transport,
            start,
            (e) => {
              if (localEnded) localPostEnd += 1;
              localEvents.push(e);
              if (e.type === "picture") {
                const pic = e.picture as TrackedPic;
                localEmitted.push(pic);
                pic.close();
              }
              if (e.type === "ended") localEnded = true;
            },
            { makeDecoder: make },
          );
          return {
            stream,
            transport,
            ended: false,
            closedByCaller: false,
            frameSeq: 0,
            events: localEvents,
            pendingDecodes: localPending,
            allPics: localPics,
            emittedPics: localEmitted,
            postEndEvents: 0,
            hellos: 0,
            framesFed: 0,
            droppedFrames: 0,
            decoderErrors: 0,
            unconfiguredFrames: 0,
          };
        },
        actions(s: State, rng: Prng) {
          if (localEnded) return [];
          // Progress through hello -> format early most of the time so decoded/dropped/re-hello interleavings are rich,
          // while still exercising unconfigured frames and ctor failures across seeds.
          if (s.hellos === 0) {
            return rng.bool(0.85) ? [{ kind: "hello", failCtor: false }] : [{ kind: "frame" }];
          }
          const out: Action[] = [
            { kind: "format" },
            { kind: "frame" },
            { kind: "frame" },
            { kind: "paused" },
            { kind: "resumed" },
          ];
          if (rng.bool(0.2)) out.push({ kind: "hello", failCtor: rng.bool(0.15) });
          if (localPending.length > 0) {
            const idx = rng.int(localPending.length);
            out.push({ kind: "emitDecode", idx }, { kind: "dropDecode", idx }, { kind: "errorDecode", idx });
          }
          if (rng.bool(0.1)) {
            out.push({ kind: "close" }, { kind: "transportClose" });
          }
          return out;
        },
        async step(s: State, action: Action) {
          const next = { ...s };
          if (action.kind === "hello") {
            next.hellos += 1;
            failNextCtor = action.failCtor;
            s.transport.feed(helloMsg);
          } else if (action.kind === "format") {
            s.transport.feed(formatMsg);
          } else if (action.kind === "frame") {
            next.frameSeq += 1;
            next.framesFed += 1;
            const hadEvents = localEvents.length;
            s.transport.feed(
              framed({
                type: "frame",
                number: next.frameSeq,
                capture_micros: next.frameSeq * 16_000,
                flags: 1,
                sample: Uint8Array.of(0, 0, 0, 1, 2),
              }),
            );
            if (!localEnded && localEvents.length > hadEvents && localEvents.at(-1)?.type === "ended") {
              next.unconfiguredFrames += 1;
            } else if (localEnded && localEvents.length > hadEvents && localEvents.at(-1)?.type === "ended" && !s.ended) {
              next.unconfiguredFrames += 1;
            }
          } else if (action.kind === "paused") {
            s.transport.feed(framed({ type: "paused", reason: "locked" }));
          } else if (action.kind === "resumed") {
            s.transport.feed(framed({ type: "resumed" }));
          } else if (action.kind === "emitDecode" && localPending[action.idx]) {
            const [item] = localPending.splice(action.idx, 1);
            item!.emit();
          } else if (action.kind === "dropDecode" && localPending[action.idx]) {
            localPending.splice(action.idx, 1);
            next.droppedFrames += 1;
          } else if (action.kind === "errorDecode" && localPending[action.idx]) {
            const [item] = localPending.splice(action.idx, 1);
            next.decoderErrors += 1;
            item!.error();
          } else if (action.kind === "close") {
            next.closedByCaller = true;
            localEnded = true;
            s.stream.close();
          } else if (action.kind === "transportClose") {
            s.transport.end();
          }
          await tick();
          next.ended = localEnded;
          next.postEndEvents = localPostEnd;
          next.allPics = localPics;
          next.emittedPics = localEmitted;
          return { state: next, observed: { ended: next.ended } };
        },
        invariants({ stateAfter }) {
          const errors: string[] = [];
          if (stateAfter.postEndEvents > 0) {
            errors.push(`emitted ${stateAfter.postEndEvents} events after close/ended`);
          }
          const began = (stateAfter.stream as unknown as { began: Map<number, number> }).began;
          if (began.size > 256) {
            errors.push(`began map grew unbounded: ${began.size}`);
          }
          // After end, every decoded picture MUST be closed (zero leaked VideoFrames).
          if (stateAfter.ended) {
            const leaked = stateAfter.allPics.filter((p) => !p.closed).length;
            if (leaked > 0) errors.push(`${leaked} VideoFrame(s) leaked unclosed after end`);
          }
          return errors;
        },
      };

      const res = await runMbtAsync(model, seed, { steps: 35 });
      expect(res.ok, res.violation?.message).toBe(true);
      const last = res.steps.at(-1)!.stateAfter;
      last.stream.close();
      await tick();
      for (const pic of last.allPics) expect(pic.closed).toBe(true);
      totalFrames += last.framesFed;
      totalDropped += last.droppedFrames;
      totalHellos += last.hellos;
      totalUnconfiguredFrames += last.unconfiguredFrames;
    }

    expect(totalFrames).toBeGreaterThan(0);
    expect(totalDropped).toBeGreaterThan(0);
    expect(totalHellos).toBeGreaterThan(0);
    expect(totalUnconfiguredFrames).toBeGreaterThan(0);
  });
});
