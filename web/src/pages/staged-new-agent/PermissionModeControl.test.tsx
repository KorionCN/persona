// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n, t } from "../../i18n";
import { BYPASS_MODE, bypassWarning, listedModeOption, permissionModes } from "../../lib/session-actions";
import { runMbt, type MbtModel } from "../../test/mbt-engine";
import { PermissionModeControl, type PermissionModeControlProps } from "./PermissionModeControl";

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

function makeProps(over: Partial<PermissionModeControlProps> = {}): PermissionModeControlProps {
  return {
    open: false,
    onToggle: vi.fn(),
    onClose: vi.fn(),
    claudeModes: true,
    claudeModeOptions: permissionModes(),
    effectiveClaudeMode: "",
    resolvedClaudeDefault: "plan",
    resolvedClaudeMode: "plan",
    onChooseClaudeMode: vi.fn(),
    providerModes: undefined,
    providerMode: "",
    resolvedProviderDefault: "",
    resolvedProviderMode: "",
    onChooseProviderMode: vi.fn(),
    ...over,
  };
}

describe("PermissionModeControl", () => {
  it("calls onClose when mode support disappears while open and renders popover immediately when mounted open", () => {
    const onClose = vi.fn();
    act(() => root.render(<PermissionModeControl {...makeProps({ open: true, onClose })} />));
    // State-backed callback ref must supply a non-null anchor on the mount commit so the popover renders immediately.
    expect(document.body.querySelector('[data-testid="new-agent-permission-popover"]')).not.toBeNull();
    expect(onClose).not.toHaveBeenCalled();

    // Switching to a launcher with neither claudeModes nor providerModes must close the open popover in parent state.
    act(() => root.render(<PermissionModeControl {...makeProps({ open: true, claudeModes: false, providerModes: undefined, onClose })} />));
    expect(document.body.querySelector('[data-testid="new-agent-permission-trigger"]')).toBeNull();
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("displays resolvedProviderDefault in the Follow launcher row and footer even when providerMode is stale from another launcher", () => {
    const props = makeProps({
      open: true,
      claudeModes: false,
      providerModes: ["default", "plan", BYPASS_MODE],
      providerMode: "stale-other-launcher-mode",
      resolvedProviderDefault: "plan",
      resolvedProviderMode: "plan",
    });
    act(() => root.render(<PermissionModeControl {...props} />));

    const pop = document.body.querySelector<HTMLElement>('[data-testid="new-agent-permission-popover"]')!;
    expect(pop).not.toBeNull();
    const followRadio = pop.querySelector<HTMLButtonElement>('[role="radio"]')!;
    expect(followRadio.getAttribute("aria-checked")).toBe("true");
    expect(followRadio.textContent).toContain(t("newagent.follow_launcher_mode", { mode: listedModeOption("plan").title }));

    // Footer must show the resolved launcher default explanation rather than dropping it because providerMode is non-empty.
    const footer = pop.querySelector("p")!;
    expect(footer.textContent).toContain(listedModeOption("plan").title);

    // When resolvedProviderDefault is bypassPermissions, the resolved default footer must preserve bypassWarning().
    act(() => root.render(<PermissionModeControl {...makeProps({
      open: true,
      claudeModes: false,
      providerModes: ["default", BYPASS_MODE],
      providerMode: "stale-mode",
      resolvedProviderDefault: BYPASS_MODE,
      resolvedProviderMode: BYPASS_MODE,
    })} />));
    expect(document.body.querySelector('[data-testid="new-agent-permission-popover"] p')?.textContent).toContain(bypassWarning());
  });

  it("preserves open/close and mode-visibility invariants across bounded seeded MBT launcher switches", () => {
    type ModeKind = "claude" | "provider" | "none";
    type Action =
      | { kind: "toggle_open" }
      | { kind: "switch_kind"; modeKind: ModeKind }
      | { kind: "set_provider_mode"; mode: "" | "plan" | "stale" };

    interface State {
      open: boolean;
      modeKind: ModeKind;
      providerMode: "" | "plan" | "stale";
      closeCalls: number;
    }

    let open = false;
    let closeCalls = 0;

    function renderControl(modeKind: ModeKind, providerMode: "" | "plan" | "stale") {
      const isClaude = modeKind === "claude";
      const isProvider = modeKind === "provider";
      const providerModes = isProvider ? ["default", "plan"] : undefined;
      const resolvedProviderMode = isProvider ? (providerMode === "plan" ? "plan" : "plan") : "";
      act(() => {
        root.render(
          <PermissionModeControl
            {...makeProps({
              open,
              onToggle: () => { open = !open; },
              onClose: () => {
                closeCalls++;
                open = false;
              },
              claudeModes: isClaude,
              providerModes,
              providerMode,
              resolvedProviderDefault: isProvider ? "plan" : "",
              resolvedProviderMode,
            })}
          />,
        );
      });
      // Re-render parent if onClose closed open during the effect.
      act(() => {
        root.render(
          <PermissionModeControl
            {...makeProps({
              open,
              onToggle: () => { open = !open; },
              onClose: () => {
                closeCalls++;
                open = false;
              },
              claudeModes: isClaude,
              providerModes,
              providerMode,
              resolvedProviderDefault: isProvider ? "plan" : "",
              resolvedProviderMode,
            })}
          />,
        );
      });
    }

    const model: MbtModel<State, Action, { open: boolean; popoverRendered: boolean; closeCalls: number }> = {
      name: "permission-mode-control-lifecycle",
      initial: () => {
        open = false;
        closeCalls = 0;
        renderControl("claude", "");
        return { open: false, modeKind: "claude", providerMode: "", closeCalls: 0 };
      },
      actions: (_state, rng) => [
        { kind: "toggle_open" },
        { kind: "switch_kind", modeKind: rng.pick(["claude", "provider", "none"] as const) },
        { kind: "set_provider_mode", mode: rng.pick(["", "plan", "stale"] as const) },
      ],
      step: (state, action) => {
        const next = { ...state };
        if (action.kind === "toggle_open") {
          if (state.modeKind !== "none") {
            open = !state.open;
            next.open = open;
          }
          renderControl(next.modeKind, next.providerMode);
        } else if (action.kind === "switch_kind") {
          next.modeKind = action.modeKind;
          if (state.open && action.modeKind === "none") {
            next.open = false;
            next.closeCalls++;
          }
          renderControl(next.modeKind, next.providerMode);
        } else if (action.kind === "set_provider_mode") {
          next.providerMode = action.mode;
          renderControl(next.modeKind, next.providerMode);
        }
        return {
          state: next,
          observed: {
            open,
            popoverRendered: Boolean(document.body.querySelector('[data-testid="new-agent-permission-popover"]')),
            closeCalls,
          },
        };
      },
      invariants: ({ stateAfter, observed }) => {
        const errors: string[] = [];
        if (observed.open !== stateAfter.open) {
          errors.push(`open mismatch: observed=${observed.open} expected=${stateAfter.open}`);
        }
        const expectedPopover = stateAfter.open && stateAfter.modeKind !== "none";
        if (observed.popoverRendered !== expectedPopover) {
          errors.push(`popoverRendered mismatch: observed=${observed.popoverRendered} expected=${expectedPopover}`);
        }
        if (observed.closeCalls !== stateAfter.closeCalls) {
          errors.push(`closeCalls mismatch: observed=${observed.closeCalls} expected=${stateAfter.closeCalls}`);
        }
        return errors;
      },
    };

    for (const seed of [23, 37, 53, 71, 89, 107]) {
      const result = runMbt(model, seed, { steps: 24 });
      expect(result.ok, result.violation?.invariant).toBe(true);
    }
  });
});
