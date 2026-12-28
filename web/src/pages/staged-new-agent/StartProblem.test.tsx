// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import { runMbt, type MbtModel } from "../../test/mbt-engine";
import { StartProblem } from "./StartProblem";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

beforeAll(async () => {
  await initI18n("en");
});

beforeEach(() => {
  vi.stubGlobal("matchMedia", () => ({
    matches: false,
    media: "",
    addEventListener() {},
    removeEventListener() {},
  }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
});

describe("StartProblem", () => {
  it("closes the Other ways popover immediately when the blocker code or alternatives change", () => {
    const onWay = vi.fn();
    act(() => {
      root.render(
        <StartProblem
          code="execution_blocked"
          reason="Tower lacks Antigravity"
          moveTo="Mini"
          onMove={vi.fn()}
          ways={["Cursor", "Claude"]}
          onWay={onWay}
        />,
      );
    });

    act(() => host.querySelector<HTMLButtonElement>('[data-testid="new-agent-other-ways"]')!.click());
    expect(document.body.querySelector('[data-testid="new-agent-ways"]')).not.toBeNull();

    // Alternatives change (e.g. after switching model/launcher): popover must close rather than stay open with changed rows.
    act(() => {
      root.render(
        <StartProblem
          code="execution_blocked"
          reason="Tower lacks Antigravity"
          moveTo="Mini"
          onMove={vi.fn()}
          ways={["Codex"]}
          onWay={onWay}
        />,
      );
    });
    expect(document.body.querySelector('[data-testid="new-agent-ways"]')).toBeNull();

    // Reopen, then change blocker code while keeping the same way strings: popover must also close.
    act(() => host.querySelector<HTMLButtonElement>('[data-testid="new-agent-other-ways"]')!.click());
    expect(document.body.querySelector('[data-testid="new-agent-ways"]')).not.toBeNull();
    act(() => {
      root.render(
        <StartProblem
          code="machine_offline"
          reason="Tower is offline"
          moveTo="Mini"
          onMove={vi.fn()}
          ways={["Codex"]}
          onWay={onWay}
        />,
      );
    });
    expect(document.body.querySelector('[data-testid="new-agent-ways"]')).toBeNull();
  });

  it("maintains popover scoping and selection invariants across bounded seeded MBT blocker/alternatives updates", () => {
    type Action =
      | { kind: "toggle" }
      | { kind: "set_code"; code: "execution_blocked" | "machine_offline" }
      | { kind: "set_ways"; ways: string[] }
      | { kind: "pick_way"; index: number };

    interface State {
      code: "execution_blocked" | "machine_offline";
      ways: string[];
      open: boolean;
      picks: Array<{ code: string; way: string }>;
    }

    const picked: Array<{ code: string; way: string }> = [];
    let currentCode: "execution_blocked" | "machine_offline" = "execution_blocked";
    let currentWays: string[] = ["Cursor", "Claude"];

    const render = (code: "execution_blocked" | "machine_offline", ways: string[]) => {
      currentCode = code;
      currentWays = ways;
      act(() => {
        root.render(
          <StartProblem
            code={code}
            reason="Blocked"
            moveTo=""
            onMove={vi.fn()}
            ways={ways}
            onWay={(i) => {
              picked.push({ code: currentCode, way: currentWays[i] ?? "" });
            }}
          />,
        );
      });
    };

    const WAY_SETS = [[], ["Cursor"], ["Cursor", "Claude"], ["Codex", "Claude"]];

    const model: MbtModel<State, Action, { popoverOpen: boolean; pickedLen: number; lastPick?: { code: string; way: string } }> = {
      name: "start-problem-popover-scope",
      initial: () => {
        picked.length = 0;
        render("execution_blocked", ["Cursor", "Claude"]);
        return { code: "execution_blocked", ways: ["Cursor", "Claude"], open: false, picks: [] };
      },
      actions: (state, rng) => {
        const list: Action[] = [
          { kind: "set_code", code: rng.pick(["execution_blocked", "machine_offline"] as const) },
          { kind: "set_ways", ways: rng.pick(WAY_SETS) },
        ];
        if (state.ways.length > 0) list.push({ kind: "toggle" });
        if (state.open && state.ways.length > 0) {
          list.push({ kind: "pick_way", index: rng.int(state.ways.length) });
        }
        return list;
      },
      step: (state, action) => {
        const next: State = { ...state, picks: [...state.picks] };
        if (action.kind === "toggle") {
          const btn = host.querySelector<HTMLButtonElement>('[data-testid="new-agent-other-ways"]');
          if (btn) {
            act(() => btn.click());
            next.open = !state.open;
          }
        } else if (action.kind === "set_code") {
          const changed = action.code !== state.code;
          next.code = action.code;
          if (changed) next.open = false;
          render(next.code, next.ways);
        } else if (action.kind === "set_ways") {
          const changed = action.ways.join("\0") !== state.ways.join("\0");
          next.ways = action.ways;
          if (changed || next.ways.length === 0) next.open = false;
          render(next.code, next.ways);
        } else if (action.kind === "pick_way") {
          const row = document.body.querySelector<HTMLButtonElement>(`[data-testid="new-agent-way-${action.index}"]`);
          if (row) {
            act(() => row.click());
            next.open = false;
            next.picks.push({ code: state.code, way: state.ways[action.index]! });
          }
        }
        return {
          state: next,
          observed: {
            popoverOpen: Boolean(document.body.querySelector('[data-testid="new-agent-ways"]')),
            pickedLen: picked.length,
            lastPick: picked.at(-1),
          },
        };
      },
      invariants: ({ stateAfter, observed }) => {
        const errors: string[] = [];
        const expectedOpen = stateAfter.open && stateAfter.ways.length > 0;
        if (observed.popoverOpen !== expectedOpen) {
          errors.push(`popoverOpen mismatch: observed=${observed.popoverOpen} expected=${expectedOpen}`);
        }
        if (observed.pickedLen !== stateAfter.picks.length) {
          errors.push(`pickedLen mismatch: observed=${observed.pickedLen} expected=${stateAfter.picks.length}`);
        }
        if (stateAfter.picks.length > 0) {
          const exp = stateAfter.picks.at(-1)!;
          if (observed.lastPick?.code !== exp.code || observed.lastPick?.way !== exp.way) {
            errors.push(`lastPick mismatch: observed=${JSON.stringify(observed.lastPick)} expected=${JSON.stringify(exp)}`);
          }
        }
        return errors;
      },
    };

    for (const seed of [37, 53, 67, 83, 101, 127]) {
      const result = runMbt(model, seed, { steps: 24 });
      expect(result.ok, result.violation?.invariant).toBe(true);
    }
  });
});
