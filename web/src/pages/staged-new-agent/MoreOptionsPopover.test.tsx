// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import { runMbt, type MbtModel } from "../../test/mbt-engine";
import {
  AGENTS_LAUNCH_COMPARE_RUNS,
  AGENTS_LAUNCH_EMPTY_START,
  AGENTS_LAUNCH_ENGINE_HOST,
  AGENTS_LAUNCH_WORKTREE,
  type AgentsLaunchBarControlID,
} from "./launch-bar-layout";
import { MoreOptionsSelector, type MoreOptionsProps } from "./MoreOptionsPopover";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;
let anchorEl: HTMLButtonElement;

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
  anchorEl = document.createElement("button");
  document.body.append(host, anchorEl);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  anchorEl.remove();
  vi.unstubAllGlobals();
});

function makeProps(over: Partial<MoreOptionsProps> = {}): MoreOptionsProps {
  return {
    open: false,
    anchor: anchorEl,
    triggerRef: { current: anchorEl },
    onToggle: vi.fn(),
    onClose: vi.fn(),
    moreOrder: [AGENTS_LAUNCH_WORKTREE, AGENTS_LAUNCH_COMPARE_RUNS, AGENTS_LAUNCH_ENGINE_HOST],
    pinnedSet: new Set<AgentsLaunchBarControlID>(),
    picked: { id: "m1", name: "Mac", online: true },
    machineLabel: "Mac",
    folderLabel: "app",
    onOpenMachine: vi.fn(),
    onOpenFolder: vi.fn(),
    showQuickEmptyStart: false,
    wtBusy: false,
    onQuickEmptyStart: vi.fn(),
    prompt: "",
    cwd: "/repo",
    desktopStart: false,
    desktopScratch: false,
    workspace: null,
    worktreeOffered: true,
    inWorktree: false,
    setInWorktree: vi.fn(),
    wtBranch: "",
    setWtBranch: vi.fn(),
    wtError: "",
    clearWtError: vi.fn(),
    worktreeHighlighted: false,
    worktreeBranchRef: { current: null },
    repo: { path: "/repo", dirty: 0, unmerged: 0 },
    runsOffered: false,
    runTimes: 1,
    setRunTimes: vi.fn(),
    runCount: 1,
    hosts: ["herdr"],
    host: "",
    hostDefault: "herdr",
    setHost: vi.fn(),
    extensionSlot: null,
    ...over,
  };
}

describe("MoreOptionsSelector", () => {
  it("calls onClose and unmounts the popover when popover content disappears while open", () => {
    const onClose = vi.fn();
    act(() => root.render(<MoreOptionsSelector {...makeProps({ open: true, onClose, worktreeOffered: true })} />));
    expect(document.body.querySelector('[data-testid="new-agent-more-popover"]')).not.toBeNull();
    expect(onClose).not.toHaveBeenCalled();

    // Folder changes away from a git repo so no more-options controls remain renderable.
    act(() => root.render(<MoreOptionsSelector {...makeProps({ open: true, onClose, worktreeOffered: false })} />));
    expect(document.body.querySelector('[data-testid="new-agent-more-popover"]')).toBeNull();
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("clears stale wtError when disabling the worktree switch", () => {
    const setInWorktree = vi.fn();
    const clearWtError = vi.fn();
    act(() => {
      root.render(
        <MoreOptionsSelector
          {...makeProps({
            open: true,
            worktreeOffered: true,
            inWorktree: true,
            wtError: "branch already exists",
            setInWorktree,
            clearWtError,
          })}
        />,
      );
    });

    const sw = document.body.querySelector<HTMLButtonElement>('[data-testid="new-agent-worktree"] button[role="switch"]')!;
    expect(sw).not.toBeNull();
    act(() => sw.click());
    expect(setInWorktree).toHaveBeenCalledWith(false);
    expect(clearWtError).toHaveBeenCalledTimes(1);
  });

  it("preserves open/close and wtError clearing invariants across bounded seeded MBT interleavings", () => {
    type Action =
      | { kind: "toggle_open" }
      | { kind: "set_worktree_offered"; offered: boolean }
      | { kind: "set_quick_empty"; show: boolean }
      | { kind: "set_wt_error"; err: string }
      | { kind: "toggle_worktree_switch" };

    interface State {
      open: boolean;
      worktreeOffered: boolean;
      showQuickEmpty: boolean;
      inWorktree: boolean;
      wtError: string;
      closeCalls: number;
    }

    let open = false;
    let inWorktree = false;
    let wtError = "";
    let closeCalls = 0;

    const renderView = (s: State) => {
      const renderOnce = () => {
        act(() => {
          root.render(
            <MoreOptionsSelector
              {...makeProps({
                open,
                moreOrder: [AGENTS_LAUNCH_EMPTY_START, AGENTS_LAUNCH_WORKTREE],
                worktreeOffered: s.worktreeOffered,
                showQuickEmptyStart: s.showQuickEmpty,
                inWorktree,
                setInWorktree: (v) => { inWorktree = v; },
                wtError,
                clearWtError: () => { wtError = ""; },
                onToggle: () => { open = !open; },
                onClose: () => { closeCalls++; open = false; },
              })}
            />,
          );
        });
      };
      renderOnce();
      renderOnce();
    };

    const hasContent = (s: { worktreeOffered: boolean; showQuickEmpty: boolean; wtError: string }) =>
      s.worktreeOffered || s.showQuickEmpty || Boolean(s.wtError);

    const model: MbtModel<State, Action, { open: boolean; popoverShown: boolean; wtError: string; closeCalls: number }> = {
      name: "more-options-popover-lifecycle",
      initial: () => {
        open = false;
        inWorktree = false;
        wtError = "";
        closeCalls = 0;
        const init: State = { open: false, worktreeOffered: true, showQuickEmpty: false, inWorktree: false, wtError: "", closeCalls: 0 };
        renderView(init);
        return init;
      },
      actions: (state) => {
        const list: Action[] = [
          { kind: "toggle_open" },
          { kind: "set_worktree_offered", offered: !state.worktreeOffered },
          { kind: "set_quick_empty", show: !state.showQuickEmpty },
          { kind: "set_wt_error", err: state.wtError ? "" : "worktree failed" },
        ];
        if (state.open && state.worktreeOffered) list.push({ kind: "toggle_worktree_switch" });
        return list;
      },
      step: (state, action) => {
        const next = { ...state };
        if (action.kind === "toggle_open") {
          if (hasContent(state)) {
            open = !state.open;
            next.open = open;
          }
          renderView(next);
        } else if (action.kind === "set_worktree_offered") {
          next.worktreeOffered = action.offered;
          if (state.open && !hasContent(next)) {
            next.open = false;
            next.closeCalls++;
          }
          renderView(next);
        } else if (action.kind === "set_quick_empty") {
          next.showQuickEmpty = action.show;
          if (state.open && !hasContent(next)) {
            next.open = false;
            next.closeCalls++;
          }
          renderView(next);
        } else if (action.kind === "set_wt_error") {
          wtError = action.err;
          next.wtError = action.err;
          if (state.open && !hasContent(next)) {
            next.open = false;
            next.closeCalls++;
          }
          renderView(next);
        } else if (action.kind === "toggle_worktree_switch") {
          const sw = document.body.querySelector<HTMLButtonElement>('[data-testid="new-agent-worktree"] button[role="switch"]');
          if (sw) {
            act(() => sw.click());
            next.inWorktree = !state.inWorktree;
            if (!next.inWorktree) next.wtError = "";
          }
          renderView(next);
        }
        return {
          state: next,
          observed: {
            open,
            popoverShown: Boolean(document.body.querySelector('[data-testid="new-agent-more-popover"]')),
            wtError,
            closeCalls,
          },
        };
      },
      invariants: ({ stateAfter, observed }) => {
        const errors: string[] = [];
        if (observed.open !== stateAfter.open) {
          errors.push(`open mismatch: observed=${observed.open} expected=${stateAfter.open}`);
        }
        const expectedPop = stateAfter.open && hasContent(stateAfter);
        if (observed.popoverShown !== expectedPop) {
          errors.push(`popoverShown mismatch: observed=${observed.popoverShown} expected=${expectedPop}`);
        }
        if (observed.wtError !== stateAfter.wtError) {
          errors.push(`wtError mismatch: observed="${observed.wtError}" expected="${stateAfter.wtError}"`);
        }
        if (observed.closeCalls !== stateAfter.closeCalls) {
          errors.push(`closeCalls mismatch: observed=${observed.closeCalls} expected=${stateAfter.closeCalls}`);
        }
        return errors;
      },
    };

    for (const seed of [31, 43, 59, 73, 97, 113]) {
      const result = runMbt(model, seed, { steps: 24 });
      expect(result.ok, result.violation?.invariant).toBe(true);
    }
  });
});
