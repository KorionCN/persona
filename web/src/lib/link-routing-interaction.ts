import { decideLinkRouting, type LinkRoutingContext } from "./link-routing-engine";
import { getLinkRoutingConfig } from "./link-routing-store";
import { getState } from "./store";
import { canShowLinkRoutingPicker, openLinkRoutingRequest } from "./link-routing-picker-state";

export interface LinkRoutingClickRequest {
  url: string;
  context: LinkRoutingContext;
  /** Opens the ordinary in-app/browser flow when routing is local or unavailable. */
  openLocal: () => void;
}

/** Synchronous decision from the cached config. Returns true when the click was claimed by routing. */
export function handleLinkRoutingClick(request: LinkRoutingClickRequest): boolean {
  if (getState().readOnlySession) return false;
  const sourceMachineId = request.context.sourceMachineId || request.context.originMachineId;
  const sourceMachine = sourceMachineId
    ? getState().machines.find((machine) => machine.id === sourceMachineId)
    : undefined;
  const context: LinkRoutingContext = {
    ...request.context,
    ...(sourceMachineId ? { sourceMachineId } : {}),
    sourceKnown: sourceMachineId ? Boolean(sourceMachine) : false,
    sourceOnline: sourceMachine?.online ?? false,
  };
  const decision = decideLinkRouting(request.url, getLinkRoutingConfig(), context);
  if (decision.kind === "machine" && decision.targetMachineId) {
    void import("./link-routing-execution").then((m) =>
      m.openRemoteLink({
        machineId: decision.targetMachineId!,
        url: request.url,
        browserId: decision.browserId,
        profileId: decision.profileId,
        allowPrivateNetwork: decision.allowPrivateNetwork,
      }),
    );
    return true;
  }
  if (decision.kind === "ask") {
    openLinkRoutingPicker({ url: request.url, context, openLocal: request.openLocal });
    return true;
  }
  return false;
}

export function openLinkRoutingPicker(request: {
  url: string;
  context: LinkRoutingContext;
  title?: string;
  manager?: string;
  openLocal?: () => void;
}): void {
  // Option-click is an explicit routing gesture: without a visible host, keep the ordinary local open.
  if (!canShowLinkRoutingPicker()) {
    request.openLocal?.();
    return;
  }
  openLinkRoutingRequest(request);
}

/**
 * Publish a context-menu request. The caller has already decided the host is visible and owns
 * preventDefault; when no host is visible this stays silent so the browser keeps its native menu.
 */
export function openLinkRoutingContextMenu(request: {
  url: string;
  context: LinkRoutingContext;
  title?: string;
  manager?: string;
}): void {
  if (!canShowLinkRoutingPicker()) return;
  openLinkRoutingRequest(request);
}
