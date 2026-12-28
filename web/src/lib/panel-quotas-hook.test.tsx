// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { QuotaLauncher, QuotaProviderHint } from "./panel-quotas";
import type { LauncherQuotaAnswer } from "./quota";

const apiCalls = vi.hoisted(() => ({
  list: [] as { path: string; signal?: AbortSignal }[],
  handler: (_path: string, _signal?: AbortSignal): Promise<LauncherQuotaAnswer> => Promise.resolve({ checked_at: "", quota: undefined }),
}));

vi.mock("./api", async (orig) => {
  const real = await orig<typeof import("./api")>();
  return {
    ...real,
    api: <T,>(path: string, init?: { signal?: AbortSignal }) => {
      apiCalls.list.push({ path, signal: init?.signal });
      return apiCalls.handler(path, init?.signal) as Promise<T>;
    },
  };
});

vi.mock("./usage-windows", async (orig) => {
  const real = await orig<typeof import("./usage-windows")>();
  return { ...real, useUsageWindows: () => [] };
});

const storeFake = vi.hoisted(() => ({
  machines: [{ id: "m1", name: "Mac 1" }, { id: "m2", name: "Mac 2" }],
}));
vi.mock("./store", () => ({
  useStore: <T,>(select: (s: typeof storeFake) => T): T => select(storeFake),
}));

const { setPairedToken } = await import("./api");
const { usePanelQuotas } = await import("./panel-quotas");

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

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

function lcg(seed: number) {
  let s = seed >>> 0;
  return () => {
    s = (Math.imul(1664525, s) + 1013904223) >>> 0;
    return s;
  };
}

const PROVIDERS: readonly QuotaProviderHint[] = [{ id: "gw-a" }];
const LAUNCHERS: readonly QuotaLauncher[] = [{ name: "gw-a", base_url: "https://gw.example" }];

const answerFor = (gatewayName: string): LauncherQuotaAnswer => ({
  checked_at: "2026-12-28T00:00:00Z",
  quota: { gateway: "gw", gateway_name: gatewayName, budget: [{ label: "7d", used_ratio: 0.25 }] },
});

let host: HTMLDivElement;
let root: Root;
const flush = async () => {
  for (let i = 0; i < 6; i++) await act(async () => { await Promise.resolve(); });
};

function Probe({ mid, out }: { mid: string; out: { latest?: Readonly<Record<string, LauncherQuotaAnswer>> } }) {
  out.latest = usePanelQuotas(mid, PROVIDERS, LAUNCHERS);
  return null;
}

describe("usePanelQuotas credential, empty-machine, and abort fencing", () => {
  beforeEach(() => {
    apiCalls.list = [];
    apiCalls.handler = () => Promise.resolve(answerFor("default"));
    setPairedToken("owner-a");
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
  });

  afterEach(async () => {
    await act(async () => root.unmount());
    host.remove();
  });

  it("aborts in-flight fetches, drops prior-owner quota, and refetches on credential switch", async () => {
    const reqA = deferred<LauncherQuotaAnswer>();
    const reqB = deferred<LauncherQuotaAnswer>();
    let n = 0;
    apiCalls.handler = () => (++n === 1 ? reqA.promise : reqB.promise);

    const out: { latest?: Readonly<Record<string, LauncherQuotaAnswer>> } = {};
    await act(async () => root.render(<Probe mid="m1" out={out} />));
    await flush();
    expect(apiCalls.list).toHaveLength(1);
    const signalA = apiCalls.list[0].signal;
    expect(signalA).toBeDefined();
    expect(signalA?.aborted).toBe(false);

    // Owner A receives quota.
    reqA.resolve(answerFor("Owner A Gateway"));
    await flush();
    expect(out.latest?.["gw-a"]?.quota?.gateway_name).toBe("Owner A Gateway");

    // Start a second render? No, switch credentials directly while mounted on m1.
    await act(async () => { setPairedToken("owner-b"); });
    await flush();

    // Owner A's quota must be cleared immediately and Owner B must trigger a fresh fetch.
    expect(out.latest?.["gw-a"]).toBeUndefined();
    expect(apiCalls.list).toHaveLength(2);

    reqB.resolve(answerFor("Owner B Gateway"));
    await flush();
    expect(out.latest?.["gw-a"]?.quota?.gateway_name).toBe("Owner B Gateway");

    // Switching credentials while a third request is in flight aborts its signal and ignores late resolution.
    const reqC = deferred<LauncherQuotaAnswer>();
    const reqD = deferred<LauncherQuotaAnswer>();
    let m = 0;
    apiCalls.handler = () => (++m === 1 ? reqC.promise : reqD.promise);
    await act(async () => { setPairedToken("owner-c"); });
    await flush();
    const signalC = apiCalls.list.at(-1)?.signal;
    expect(signalC?.aborted).toBe(false);

    await act(async () => { setPairedToken("owner-d"); });
    await flush();
    expect(signalC?.aborted).toBe(true);
    reqC.resolve(answerFor("Stale Owner C"));
    await flush();
    expect(out.latest?.["gw-a"]).toBeUndefined();

    reqD.resolve(answerFor("Owner D Gateway"));
    await flush();
    expect(out.latest?.["gw-a"]?.quota?.gateway_name).toBe("Owner D Gateway");
  });

  it("clears stale fetched quota when mid transitions to empty string", async () => {
    apiCalls.handler = () => Promise.resolve(answerFor("Mac 1 Gateway"));
    const out: { latest?: Readonly<Record<string, LauncherQuotaAnswer>> } = {};
    await act(async () => root.render(<Probe mid="m1" out={out} />));
    await flush();
    expect(out.latest?.["gw-a"]?.quota?.gateway_name).toBe("Mac 1 Gateway");

    await act(async () => root.render(<Probe mid="" out={out} />));
    await flush();
    expect(out.latest?.["gw-a"]).toBeUndefined();
  });

  it("maintains owner and machine scope isolation across 24 seeded interleavings", async () => {
    const owners = ["owner-a", "owner-b", "owner-c"];
    const mids = ["m1", "m2", ""];

    for (let seed = 1; seed <= 24; seed++) {
      const nextInt = lcg(seed);
      let currentOwner = owners[0];
      let currentMid = "m1";
      setPairedToken(currentOwner);

      type Flight = { owner: string; mid: string; signal?: AbortSignal; d: Deferred<LauncherQuotaAnswer> };
      const flights: Flight[] = [];
      apiCalls.handler = (path: string, signal?: AbortSignal) => {
        const m = /[?&]machine=([^&]+)/.exec(path)?.[1] ?? "";
        const d = deferred<LauncherQuotaAnswer>();
        flights.push({ owner: currentOwner, mid: decodeURIComponent(m), signal, d });
        return d.promise;
      };

      const out: { latest?: Readonly<Record<string, LauncherQuotaAnswer>> } = {};
      await act(async () => root.render(<Probe mid={currentMid} out={out} />));
      await flush();

      for (let step = 0; step < 24; step++) {
        const op = nextInt() % 4;
        if (op === 0) {
          currentOwner = owners[(owners.indexOf(currentOwner) + 1 + (nextInt() % 2)) % owners.length];
          await act(async () => { setPairedToken(currentOwner); });
          await flush();
        } else if (op === 1) {
          currentMid = mids[nextInt() % mids.length];
          await act(async () => root.render(<Probe mid={currentMid} out={out} />));
          await flush();
        } else if (flights.length > 0) {
          const flight = flights.splice(nextInt() % flights.length, 1)[0];
          flight.d.resolve(answerFor(`${flight.owner}|${flight.mid}`));
          await flush();
        }

        // Invariant: any rendered gateway quota MUST match the active (currentOwner, currentMid) pair, or be empty when mid === "".
        const shown = out.latest?.["gw-a"]?.quota?.gateway_name;
        if (!currentMid) {
          expect(shown).toBeUndefined();
        } else if (shown !== undefined) {
          expect(shown).toBe(`${currentOwner}|${currentMid}`);
        }
      }

      while (flights.length > 0) {
        const flight = flights.shift()!;
        flight.d.resolve(answerFor(`${flight.owner}|${flight.mid}`));
        await flush();
      }
      const shown = out.latest?.["gw-a"]?.quota?.gateway_name;
      if (!currentMid) expect(shown).toBeUndefined();
      else if (shown !== undefined) expect(shown).toBe(`${currentOwner}|${currentMid}`);

      await act(async () => root.render(<></>));
    }
  });
});
