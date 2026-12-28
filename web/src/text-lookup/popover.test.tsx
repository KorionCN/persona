// @vitest-environment jsdom
// The word card (#10977): what it asks the hub, Save / Saved, a failed save, Escape and focus return.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const calls = vi.hoisted(() => ({
  list: [] as { path: string; method?: string; json?: unknown }[],
  failSave: false,
  word: "deploy",
  custom: null as null | ((path: string, init: { method?: string; json?: unknown }) => Promise<unknown>),
}));
vi.mock("../lib/api", async (load) => {
  const real = await load<typeof import("../lib/api")>();
  return {
    ...real,
    api: vi.fn(async (path: string, init: { method?: string; json?: unknown } = {}) => {
      calls.list.push({ path, method: init.method, json: init.json });
      if (calls.custom) return calls.custom(path, init);
      if (path === "/text-lookup/lookup") {
        return { found: true, word: calls.word, lemma: "deploy", phonetic: "/dɪˈplɔɪ/", senses: [{ pos: "v.", text: "to put into use" }], saved: false };
      }
      if (calls.failSave && path.startsWith("/text-lookup/words")) throw new real.ApiError(502, "no answer", { code: "extension_unavailable" });
      return { saved: init.method !== "DELETE" };
    }),
  };
});

import { setPairedToken } from "../lib/api";
import { replaceLookupSnapshot, lookupSnapshot, bindLookupBridge } from "./client";
import LookupPopover from "./popover";

let root: Root;
let host: HTMLDivElement;
let opener: HTMLButtonElement;
const hit = { word: "deploy", context: "We deploy on Friday.", rect: { left: 10, right: 60, top: 10, bottom: 30 } };

beforeEach(() => {
  calls.list = [];
  calls.failSave = false;
  calls.word = "deploy";
  calls.custom = null;
  setPairedToken("owner-a");
  replaceLookupSnapshot({ available: true, name: "Relingo", underline_saved: true, words: [] });
  bindLookupBridge({
    setWordSaved(word, saved) {
      const s = lookupSnapshot()!;
      replaceLookupSnapshot({ ...s, words: saved ? [...s.words, word] : s.words.filter((w) => w !== word) });
    },
    refresh() {},
  });
  opener = document.createElement("button");
  document.body.append(opener);
  opener.focus();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  document.body.replaceChildren();
  bindLookupBridge(null);
  replaceLookupSnapshot(null);
});

async function open(onClose = vi.fn()) {
  await act(async () => root.render(<LookupPopover hit={hit} onClose={onClose} />));
  await act(async () => {});
  return { card: document.querySelector<HTMLElement>("[data-testid=text-lookup]")!, onClose };
}

const saveButton = (card: HTMLElement) => card.querySelector<HTMLButtonElement>("button[aria-pressed]")!;

describe("the word card", () => {
  it("asks for the word with its sentence and shows it as a labelled, focused dialog", async () => {
    const { card } = await open();
    expect(calls.list[0]).toEqual({ path: "/text-lookup/lookup", method: "POST", json: { word: "deploy", context: "We deploy on Friday." } });
    expect(card.getAttribute("role")).toBe("dialog");
    expect(document.getElementById(card.getAttribute("aria-labelledby")!)?.textContent).toBe("deploy");
    expect(card.textContent).toContain("/dɪˈplɔɪ/");
    expect(card.textContent).toContain("to put into use");
    expect(card.textContent).toContain("Relingo");
    expect(card.hasAttribute("data-no-lookup")).toBe(true);
    expect(document.activeElement).toBe(card);
  });

  it("saves, then removes, the word and keeps the shared list in step", async () => {
    const { card } = await open();
    expect(saveButton(card).getAttribute("aria-pressed")).toBe("false");
    await act(async () => saveButton(card).click());
    expect(calls.list.at(-1)).toEqual({ path: "/text-lookup/words", method: "POST", json: { word: "deploy", context: "We deploy on Friday.", source: "web" } });
    expect(saveButton(card).getAttribute("aria-pressed")).toBe("true");
    expect(lookupSnapshot()?.words).toEqual(["deploy"]);
    await act(async () => saveButton(card).click());
    expect(calls.list.at(-1)).toEqual({ path: "/text-lookup/words/deploy", method: "DELETE", json: undefined });
    expect(saveButton(card).getAttribute("aria-pressed")).toBe("false");
    expect(lookupSnapshot()?.words).toEqual([]);
  });

  it("saves and removes an inflected word by its lemma, as iOS does", async () => {
    calls.word = "deployed";
    const { card } = await open();
    await act(async () => saveButton(card).click());
    expect(calls.list.at(-1)).toEqual({ path: "/text-lookup/words", method: "POST", json: { word: "deploy", context: "We deploy on Friday.", source: "web" } });
    expect(lookupSnapshot()?.words).toEqual(["deploy"]);
    await act(async () => saveButton(card).click());
    expect(calls.list.at(-1)).toEqual({ path: "/text-lookup/words/deploy", method: "DELETE", json: undefined });
    expect(lookupSnapshot()?.words).toEqual([]);
  });

  it("shows an inflected word as saved when its lemma is in the list", async () => {
    calls.word = "deployed";
    replaceLookupSnapshot({ available: true, name: "Relingo", underline_saved: true, words: ["Deploy"] });
    const { card } = await open();
    expect(saveButton(card).getAttribute("aria-pressed")).toBe("true");
  });

  it("puts the button back and says so when a save fails", async () => {
    calls.failSave = true;
    const { card } = await open();
    await act(async () => saveButton(card).click());
    expect(saveButton(card).getAttribute("aria-pressed")).toBe("false");
    expect(card.querySelector("[role=alert]")?.textContent).toBeTruthy();
    expect(lookupSnapshot()?.words).toEqual([]);
  });

  it("closes on Escape and gives focus back to where it was", async () => {
    const onClose = vi.fn();
    await open(onClose);
    await act(async () => document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true })));
    expect(onClose).toHaveBeenCalled();
    act(() => root.render(<></>));
    expect(document.activeElement).toBe(opener);
  });

  it("closes when the dictionary goes away", async () => {
    const { onClose } = await open();
    act(() => replaceLookupSnapshot({ available: false, underline_saved: false, words: [] }));
    expect(onClose).toHaveBeenCalled();
  });

  it("deduplicates rapid double-clicks on save and fences hit switches and credential changes", async () => {
    let resolveSaveA!: (v: unknown) => void;
    let rejectSaveA!: (e: unknown) => void;
    let mode = "save-a";
    calls.custom = async (path, init) => {
      if (path === "/text-lookup/lookup") {
        const w = (init.json as { word: string }).word;
        return { found: true, word: w, lemma: w, senses: [{ pos: "v.", text: `meaning of ${w}` }], saved: false };
      }
      if (mode === "save-a") {
        return new Promise((res, rej) => {
          resolveSaveA = res;
          rejectSaveA = rej;
        });
      }
      return { saved: init.method !== "DELETE" };
    };

    const { card } = await open();
    const btn = saveButton(card);

    // Two synchronous clicks before React re-renders must issue only one POST.
    await act(async () => {
      btn.click();
      btn.click();
    });
    const wordPosts = calls.list.filter((c) => c.path.startsWith("/text-lookup/words"));
    expect(wordPosts).toHaveLength(1);

    // Switch to Word B while Word A's save is still in flight.
    const hitB = { word: "rollback", context: "Rollback safely.", rect: hit.rect };
    await act(async () => root.render(<LookupPopover hit={hitB} onClose={vi.fn()} />));
    await act(async () => {});

    // Word B's save button must NOT be stuck busy from Word A, and its saved state starts false.
    expect(saveButton(card).disabled).toBe(false);
    expect(saveButton(card).getAttribute("aria-pressed")).toBe("false");

    // Word A's in-flight save now rejects: must NOT flip Word B's aria-pressed to true or show an error alert on Word B.
    await act(async () => rejectSaveA(new Error("network")));
    await act(async () => {});
    expect(saveButton(card).getAttribute("aria-pressed")).toBe("false");
    expect(card.querySelector("[role=alert]")).toBeNull();

    // Start a save on Word B under owner-a, then switch credentials to owner-b before it resolves.
    mode = "save-a";
    await act(async () => saveButton(card).click());
    await act(async () => { setPairedToken("owner-b"); });
    await act(async () => resolveSaveA({ saved: true }));
    await act(async () => {});
    expect(lookupSnapshot()?.words).toEqual([]);
  });

  it("maintains per-word and per-owner isolation across 24 seeded interleavings", async () => {
    const owners = ["owner-a", "owner-b"];
    const words = ["alpha", "beta", "gamma"];
    const lcg = (seed: number) => {
      let s = seed >>> 0;
      return () => {
        s = (Math.imul(1664525, s) + 1013904223) >>> 0;
        return s;
      };
    };

    for (let seed = 1; seed <= 24; seed++) {
      const nextInt = lcg(seed);
      let currentOwner = owners[0];
      let currentWord = words[0];
      setPairedToken(currentOwner);
      replaceLookupSnapshot({ available: true, name: "Relingo", underline_saved: true, words: [] });

      type PendingLookup = { owner: string; word: string; resolve: (v: unknown) => void };
      type PendingMut = { owner: string; word: string; resolve: (v: unknown) => void; reject: (e: unknown) => void };
      const lookups: PendingLookup[] = [];
      const muts: PendingMut[] = [];

      calls.custom = (path, init) => {
        if (path === "/text-lookup/lookup") {
          const w = (init.json as { word: string }).word;
          return new Promise((resolve) => lookups.push({ owner: currentOwner, word: w, resolve }));
        }
        return new Promise((resolve, reject) => muts.push({ owner: currentOwner, word: currentWord, resolve, reject }));
      };

      const renderWord = async (w: string) => {
        await act(async () => root.render(<LookupPopover hit={{ word: w, context: `ctx ${w}`, rect: hit.rect }} onClose={vi.fn()} />));
        await act(async () => {});
      };
      await renderWord(currentWord);

      for (let step = 0; step < 22; step++) {
        const op = nextInt() % 5;
        if (op === 0) {
          currentWord = words[nextInt() % words.length];
          await renderWord(currentWord);
        } else if (op === 1) {
          currentOwner = owners[(owners.indexOf(currentOwner) + 1) % owners.length];
          replaceLookupSnapshot({ available: true, name: "Relingo", underline_saved: true, words: [] });
          await act(async () => { setPairedToken(currentOwner); });
          await act(async () => {});
        } else if (op === 2 && lookups.length > 0) {
          const req = lookups.splice(nextInt() % lookups.length, 1)[0];
          await act(async () => req.resolve({
            found: true,
            word: req.word,
            lemma: req.word,
            senses: [{ pos: "n.", text: `${req.owner}:${req.word}` }],
            saved: false,
          }));
          await act(async () => {});
        } else if (op === 3) {
          const btn = document.querySelector<HTMLButtonElement>("[data-testid=text-lookup] button[aria-pressed]");
          if (btn && !btn.disabled) {
            await act(async () => { btn.click(); });
          }
        } else if (muts.length > 0) {
          const m = muts.splice(nextInt() % muts.length, 1)[0];
          if ((nextInt() % 2) === 0) await act(async () => m.resolve({ saved: true }));
          else await act(async () => m.reject(new Error("fail")));
          await act(async () => {});
        }

        // Invariant: if a sense is rendered, it MUST belong to (currentOwner, currentWord).
        const card = document.querySelector<HTMLElement>("[data-testid=text-lookup]");
        const senseText = card?.querySelector("li")?.textContent ?? "";
        if (senseText) {
          expect(senseText).toContain(`${currentOwner}:${currentWord}`);
        }
      }

      await act(async () => root.render(<></>));
    }
  });
});
