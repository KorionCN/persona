// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n, t } from "../../i18n";
import { credentialOwner, setToken } from "../../lib/api";
import type { ModelPurposeBody } from "../../lib/model-config";
import { createPrng } from "../../test/mbt-engine";

interface DeferredPurpose {
  id: number;
  owner: string;
  settled: boolean;
  resolve: (body: ModelPurposeBody) => void;
  reject: (err: Error) => void;
}

interface DeferredSwitch {
  id: number;
  owner: string;
  disabled: boolean;
  settled: boolean;
  resolve: (body: ModelPurposeBody) => void;
  reject: (err: Error) => void;
}

const mocks = vi.hoisted(() => ({
  purposeReads: [] as DeferredPurpose[],
  switches: [] as DeferredSwitch[],
  notedOff: [] as Array<{ manager: string; off: boolean }>,
  toasts: [] as Array<{ message: string; tone?: string }>,
}));

vi.mock("../../ui/atoms", async (orig) => {
  const actual = await orig<typeof import("../../ui/atoms")>();
  return {
    ...actual,
    toast: vi.fn((message: string, tone?: string) => {
      mocks.toasts.push({ message, tone });
    }),
  };
});

vi.mock("../../lib/model-config", async (orig) => {
  const actual = await orig<typeof import("../../lib/model-config")>();
  return {
    ...actual,
    modelPurpose: vi.fn(() =>
      new Promise<ModelPurposeBody>((resolve, reject) => {
        const entry: DeferredPurpose = {
          id: mocks.purposeReads.length + 1,
          owner: credentialOwner(),
          settled: false,
          resolve: (body) => {
            entry.settled = true;
            resolve(body);
          },
          reject: (err) => {
            entry.settled = true;
            reject(err);
          },
        };
        mocks.purposeReads.push(entry);
      }),
    ),
    switchModelPurpose: vi.fn((_purpose: unknown, disabled: boolean) =>
      new Promise<ModelPurposeBody>((resolve, reject) => {
        const entry: DeferredSwitch = {
          id: mocks.switches.length + 1,
          owner: credentialOwner(),
          disabled,
          settled: false,
          resolve: (body) => {
            entry.settled = true;
            resolve(body);
          },
          reject: (err) => {
            entry.settled = true;
            reject(err);
          },
        };
        mocks.switches.push(entry);
      }),
    ),
  };
});

vi.mock("../../lib/translation-switch", async (orig) => {
  const actual = await orig<typeof import("../../lib/translation-switch")>();
  return {
    ...actual,
    noteTranslationOff: vi.fn((manager: string, off: boolean) => {
      mocks.notedOff.push({ manager, off });
    }),
  };
});

vi.mock("../settings/AccountLanguageRow", () => ({ AccountLanguageRow: () => null }));
vi.mock("../settings/LanguageRow", () => ({ LanguageRow: () => null }));
vi.mock("../settings/Templates", () => ({ TemplatesGroup: () => null }));
vi.mock("../settings/DevModeSettings", () => ({ DevModeRows: () => null }));
vi.mock("./PlacementUsageRows", () => ({ PlacementUsageRows: () => null }));
vi.mock("../SidebarParts", () => ({ useNavPages: () => ({ all: [], starredKnown: true }) }));

import { GeneralPage } from "./GeneralPage";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function makePurposeBody(owner: string, disabled: boolean): ModelPurposeBody {
  return {
    purpose: {
      id: "translate",
      name: "Translation",
      group: "general",
      kind: "api",
      override: {},
      effective: {
        provider: `prov-${owner}`,
        model: `model-${owner}`,
      },
      revision: 1,
      can_disable: true,
      disabled,
    },
    providers: [{ id: `prov-${owner}`, name: `Provider ${owner}`, kind: "api", models: [{ id: `model-${owner}`, name: `model-${owner}` }] }],
  };
}

describe("GeneralPage TranslationCard fencing", () => {
  let host: HTMLDivElement;
  let root: Root;

  const flush = async () => {
    for (let i = 0; i < 8; i++) {
      await act(async () => {
        await Promise.resolve();
      });
    }
  };

  const expandTranslationGroup = async () => {
    const group = host.querySelector<HTMLElement>('[data-settings-group="settings-translation"]');
    const btn = group?.querySelector<HTMLButtonElement>("button[aria-expanded]");
    if (btn && btn.getAttribute("aria-expanded") === "false") {
      await act(async () => btn.click());
      await flush();
    }
  };

  beforeEach(async () => {
    await initI18n("en");
    mocks.purposeReads.length = 0;
    mocks.switches.length = 0;
    mocks.notedOff.length = 0;
    mocks.toasts.length = 0;
    await act(async () => setToken("gen-init"));
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
  });

  afterEach(async () => {
    act(() => root.unmount());
    host.remove();
    document.body.innerHTML = "";
    await initI18n("zh-Hans");
  });

  it("blocks same-tick double allowTranslation toggles and fences stale switch/recovery across credential switches", async () => {
    await act(async () => setToken("gen-owner-a"));
    const ownerA = credentialOwner();
    await act(async () => root.render(<GeneralPage onModel={() => {}} />));
    await flush();

    expect(mocks.purposeReads).toHaveLength(1);
    await act(async () => mocks.purposeReads[0]!.resolve(makePurposeBody(ownerA, false)));
    await flush();
    await expandTranslationGroup();
    expect(host.textContent).toContain(`Provider ${ownerA}`);

    const allowSwitch = host.querySelector<HTMLButtonElement>(
      `button[role="switch"][aria-label="${t("settings-translationsettings.allow")}"]`,
    )!;
    expect(allowSwitch).not.toBeNull();

    // Same-tick double-click must dispatch only ONE switchModelPurpose call.
    await act(async () => {
      allowSwitch.click();
      allowSwitch.click();
    });
    expect(mocks.switches).toHaveLength(1);

    // Switch credential owner while owner A's switch is in flight:
    // owner A's model hint must clear synchronously and a fresh modelPurpose read must start for owner B.
    await act(async () => setToken("gen-owner-b"));
    const ownerB = credentialOwner();
    await flush();
    expect(host.textContent).not.toContain(`Provider ${ownerA}`);
    expect(mocks.purposeReads.some((r) => r.owner === ownerB)).toBe(true);

    // Stale switch from owner A resolving or rejecting must not call noteTranslationOff or toast on owner B!
    await act(async () => mocks.switches[0]!.resolve(makePurposeBody(ownerA, true)));
    await flush();
    expect(mocks.notedOff).toHaveLength(0);
    expect(host.textContent).not.toContain(`Provider ${ownerA}`);
  });

  it("fences stale modelPurpose reads and switch errors under bounded seeded MBT interleavings", async () => {
    const tokens = ["mbt-gen-1", "mbt-gen-2"] as const;
    const seeds = [31, 67, 127, 263];
    let ownerSwitches = 0;
    let duplicateClicksChecked = 0;
    let staleReadsSettled = 0;
    let staleSwitchesSettled = 0;
    let freshApplied = 0;

    for (const seed of seeds) {
      const rng = createPrng(seed);
      mocks.purposeReads.length = 0;
      mocks.switches.length = 0;
      mocks.notedOff.length = 0;
      mocks.toasts.length = 0;

      let activeToken: string = tokens[0];
      await act(async () => setToken(activeToken));
      await act(async () => root.render(<GeneralPage onModel={() => {}} />));
      await flush();
      await expandTranslationGroup();

      for (let step = 0; step < 65; step++) {
        const openReads = mocks.purposeReads.filter((r) => !r.settled);
        const openSwitches = mocks.switches.filter((s) => !s.settled);
        const choice = rng.int(5);
        if (choice === 0) {
          const next = rng.pick(tokens);
          if (next !== activeToken) ownerSwitches++;
          activeToken = next;
          await act(async () => setToken(activeToken));
          await flush();
        } else if (choice === 1) {
          const sw = host.querySelector<HTMLButtonElement>(
            `button[role="switch"][aria-label="${t("settings-translationsettings.allow")}"]`,
          );
          if (sw && !sw.disabled) {
            const before = mocks.switches.length;
            await act(async () => {
              sw.click();
              if (rng.bool(0.6)) sw.click();
            });
            const delta = mocks.switches.length - before;
            expect(delta).toBeLessThanOrEqual(1);
            if (delta === 1) duplicateClicksChecked++;
          }
        } else if (choice === 2 && openSwitches.length > 0) {
          const swReq = rng.pick(openSwitches);
          const curOwner = credentialOwner();
          const isStale = swReq.owner !== curOwner;
          const toastsBefore = mocks.toasts.length;
          const notedBefore = mocks.notedOff.length;
          if (rng.bool(0.6)) {
            await act(async () => swReq.resolve(makePurposeBody(swReq.owner, swReq.disabled)));
          } else {
            await act(async () => swReq.reject(new Error(`switch-err-${swReq.id}`)));
          }
          await flush();
          if (isStale) {
            staleSwitchesSettled++;
            expect(mocks.toasts.length).toBe(toastsBefore);
            expect(mocks.notedOff.length).toBe(notedBefore);
          }
        } else if (openReads.length > 0) {
          const req = rng.bool(0.45) ? openReads[openReads.length - 1]! : rng.pick(openReads);
          const curOwner = credentialOwner();
          const isStale = req.owner !== curOwner;
          await act(async () => req.resolve(makePurposeBody(req.owner, false)));
          await flush();
          if (isStale) staleReadsSettled++;
          else if (host.textContent?.includes(`Provider ${curOwner}`)) freshApplied++;
        }

        // Invariant: rendered translation provider hint must never belong to a stale credential owner.
        const curOwner = credentialOwner();
        const match = host.textContent?.match(/Provider (credential-\d+)/);
        if (match) {
          expect(match[1]).toBe(curOwner);
        }
      }
    }

    expect(ownerSwitches).toBeGreaterThan(10);
    expect(duplicateClicksChecked).toBeGreaterThan(5);
    expect(staleReadsSettled).toBeGreaterThan(5);
    expect(staleSwitchesSettled).toBeGreaterThan(2);
    expect(freshApplied).toBeGreaterThan(5);
  });
});
