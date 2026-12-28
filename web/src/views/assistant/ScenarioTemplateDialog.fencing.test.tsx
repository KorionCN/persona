// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createPrng } from "../../test/mbt-engine";

interface Deferred<T = unknown> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (err: unknown) => void;
}

function deferred<T = unknown>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const mocks = vi.hoisted(() => ({
  api: vi.fn(),
}));

vi.mock("../../lib/api", async (orig) => {
  const real = await orig<typeof import("../../lib/api")>();
  return {
    ...real,
    api: (...args: unknown[]) => mocks.api(...args),
  };
});

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.IS_REACT_ACT_ENVIRONMENT = true;
  g.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} };
  g.matchMedia ??= (q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {} });
});

import { initI18n, t } from "../../i18n";
import { credentialOwner, setToken } from "../../lib/api";
import { MANAGER_HEADER } from "../../lib/manager-choice";
import { SCENARIO_TEMPLATES, type ScenarioCatalog } from "../../lib/scenario-routines";
import { ScenarioTemplateDialog } from "./ScenarioTemplateDialog";

const PR_TEMPLATE = SCENARIO_TEMPLATES.find((x) => x.key === "pr-review")!;

const GITHUB_CATALOG: ScenarioCatalog[] = [
  {
    connector: "github",
    status: "ok",
    sources: [
      {
        id: "prs",
        name: "Pull requests",
        tools: [
          { name: "search", subscribable: true },
          { name: "read", subscribable: true },
          { name: "diff", subscribable: true },
          { name: "checks", subscribable: true },
        ],
      },
    ],
  },
];

const flush = async (ticks = 4) => {
  for (let i = 0; i < ticks; i++) {
    await act(async () => {
      await Promise.resolve();
    });
  }
};

let host: HTMLDivElement;
let root: Root;

const sourceSelect = () => document.body.querySelector<HTMLSelectElement>("select")!;

beforeEach(async () => {
  await initI18n("en");
  localStorage.clear();
  setToken("tok-a", "id-a");
  mocks.api.mockReset();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  document.body.innerHTML = "";
});

describe("ScenarioTemplateDialog credential-owner and readOptions fencing", () => {
  it("clears stale capability_check_failed alerts and aborts stale catalog reads across manager and owner switches", async () => {
    const reqA = deferred<{ catalogs: ScenarioCatalog[] }>();
    const reqB = deferred<{ catalogs: ScenarioCatalog[] }>();
    const reqC = deferred<{ catalogs: ScenarioCatalog[] }>();
    const signals: (AbortSignal | undefined)[] = [];

    mocks.api
      .mockImplementationOnce((_path: string, init?: { signal?: AbortSignal }) => {
        signals.push(init?.signal);
        return reqA.promise;
      })
      .mockImplementationOnce((_path: string, init?: { signal?: AbortSignal }) => {
        signals.push(init?.signal);
        return reqB.promise;
      })
      .mockImplementationOnce((_path: string, init?: { signal?: AbortSignal }) => {
        signals.push(init?.signal);
        return reqC.promise;
      });

    const optsM1 = { tokenOwner: credentialOwner(), headers: { [MANAGER_HEADER]: "mgr-1" } };
    act(() => {
      root.render(
        <ScenarioTemplateDialog template={PR_TEMPLATE} readOptions={optsM1} onClose={() => {}} onReview={() => {}} />,
      );
    });
    await flush();
    expect(mocks.api).toHaveBeenCalledTimes(1);

    // Manager 1 catalog check fails -> shows capability_check_failed alert.
    await act(async () => {
      reqA.reject(new Error("mgr-1 down"));
    });
    await flush();
    expect(document.body.textContent).toContain(t("assistant-scenario-templates.capability_check_failed"));

    // Switch to Manager 2 -> stale failure alert MUST clear immediately, and succeed cleanly.
    const optsM2 = { tokenOwner: credentialOwner(), headers: { [MANAGER_HEADER]: "mgr-2" } };
    act(() => {
      root.render(
        <ScenarioTemplateDialog template={PR_TEMPLATE} readOptions={optsM2} onClose={() => {}} onReview={() => {}} />,
      );
    });
    expect(document.body.textContent).not.toContain(t("assistant-scenario-templates.capability_check_failed"));
    await flush();
    expect(mocks.api).toHaveBeenCalledTimes(2);

    // Switch credential owner while Manager 2's fetch is still in flight -> aborts Manager 2's fetch and starts a new one.
    await act(async () => {
      setToken("tok-b", "id-b");
    });
    await flush();
    expect(signals[1]?.aborted).toBe(true);
    expect(mocks.api).toHaveBeenCalledTimes(3);

    // Late resolution of Hub A / Manager 2 with GitHub catalog must NOT flip Hub B's untouched draft to github!
    await act(async () => {
      reqB.resolve({ catalogs: GITHUB_CATALOG });
    });
    await flush();
    expect(sourceSelect().value).toBe("conversation");

    // Hub B resolves with empty catalog -> stays on conversation without failure alert.
    await act(async () => {
      reqC.resolve({ catalogs: [] });
    });
    await flush();
    expect(sourceSelect().value).toBe("conversation");
    expect(document.body.textContent).not.toContain(t("assistant-scenario-templates.capability_check_failed"));
  });

  it("resets untouched pr-review source back to safe fallback when switching to a hub without GitHub tools", async () => {
    const reqA = deferred<{ catalogs: ScenarioCatalog[] }>();
    const reqB = deferred<{ catalogs: ScenarioCatalog[] }>();
    mocks.api
      .mockImplementationOnce(() => reqA.promise)
      .mockImplementationOnce(() => reqB.promise);

    act(() => {
      root.render(<ScenarioTemplateDialog template={PR_TEMPLATE} onClose={() => {}} onReview={() => {}} />);
    });
    await flush();

    // Hub A advertises GitHub -> untouched draft moves to github.
    await act(async () => {
      reqA.resolve({ catalogs: GITHUB_CATALOG });
    });
    await flush();
    expect(sourceSelect().value).toBe("github");

    // Switch to Hub B (no GitHub) -> untouched draft must fall back to conversation, NOT stay stuck on unavailable github!
    await act(async () => {
      setToken("tok-no-gh", "id-no-gh");
    });
    await flush();
    expect(sourceSelect().value).toBe("conversation");

    await act(async () => {
      reqB.resolve({ catalogs: [] });
    });
    await flush();
    expect(sourceSelect().value).toBe("conversation");
  });

  it("holds catalog capability and failure isolation across seeded random interleavings (MBT)", async () => {
    const seeds = [11, 23, 43, 67, 89, 113];
    let ownerSwitches = 0;
    let managerSwitches = 0;
    let currentSettled = 0;
    let staleSettled = 0;
    let githubSelected = 0;

    interface Flight {
      owner: string;
      manager: string;
      signal?: AbortSignal;
      gate: Deferred<{ catalogs: ScenarioCatalog[] }>;
      settled: boolean;
    }

    for (const seed of seeds) {
      const prng = createPrng(seed);
      const flights: Flight[] = [];
      let tokSeq = 0;
      let manager = "mgr-1";
      // Ground truth per (owner, manager): whether GitHub is supported on that scope.
      const githubCapable = (owner: string, mgr: string) =>
        (Number(owner.replace(/\D/g, "")) + (mgr === "mgr-1" ? 0 : 1)) % 2 === 0;

      mocks.api.mockImplementation((_path: string, init?: { signal?: AbortSignal; headers?: Record<string, string> }) => {
        const gate = deferred<{ catalogs: ScenarioCatalog[] }>();
        flights.push({
          owner: credentialOwner(),
          manager: init?.headers?.[MANAGER_HEADER] ?? manager,
          signal: init?.signal,
          gate,
          settled: false,
        });
        return gate.promise;
      });

      const renderActive = () => {
        const opts = { tokenOwner: credentialOwner(), headers: { [MANAGER_HEADER]: manager } };
        act(() => {
          root.render(<ScenarioTemplateDialog template={PR_TEMPLATE} readOptions={opts} onClose={() => {}} onReview={() => {}} />);
        });
      };

      await act(async () => {
        setToken(`tok-std-${seed}-${++tokSeq}`, `id-std-${seed}-${tokSeq}`);
      });
      renderActive();
      await flush(3);

      for (let step = 0; step < 45; step++) {
        const pending = flights.filter((f) => !f.settled);
        const roll = prng.next();

        if (pending.length > 0 && roll < 0.52) {
          const f = prng.pick(pending);
          f.settled = true;
          const isCurrent = f.owner === credentialOwner() && f.manager === manager && !f.signal?.aborted;
          await act(async () => {
            if (prng.bool(0.3)) {
              f.gate.reject(new Error("catalog unavailable"));
            } else {
              f.gate.resolve({ catalogs: githubCapable(f.owner, f.manager) ? GITHUB_CATALOG : [] });
            }
          });
          await flush(3);
          if (isCurrent) currentSettled += 1;
          else staleSettled += 1;
        } else if (roll < 0.76) {
          manager = manager === "mgr-1" ? "mgr-2" : "mgr-1";
          managerSwitches += 1;
          renderActive();
          await flush(2);
        } else {
          ownerSwitches += 1;
          await act(async () => {
            setToken(`tok-std-${seed}-${++tokSeq}`, `id-std-${seed}-${tokSeq}`);
          });
          renderActive();
          await flush(2);
        }

        // Invariant: if the active (owner, manager) is NOT GitHub-capable, untouched draft must NEVER select "github"!
        const activeCapable = githubCapable(credentialOwner(), manager);
        if (!activeCapable) {
          expect(sourceSelect().value).toBe("conversation");
        } else if (sourceSelect().value === "github") {
          githubSelected += 1;
        }
      }

      act(() => root.unmount());
      for (const f of flights) {
        if (!f.settled) {
          f.settled = true;
          f.gate.reject(new Error("cleanup"));
        }
      }
      await flush(2);
      root = createRoot(host);
    }

    expect(ownerSwitches).toBeGreaterThanOrEqual(15);
    expect(managerSwitches).toBeGreaterThanOrEqual(15);
    expect(currentSettled).toBeGreaterThanOrEqual(20);
    expect(staleSettled).toBeGreaterThanOrEqual(15);
    expect(githubSelected).toBeGreaterThanOrEqual(10);
  });
});
