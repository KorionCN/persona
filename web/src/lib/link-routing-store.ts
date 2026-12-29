// Owner-wide link routing configuration cache and writes. The hub is the shared truth; the cache only lets a click
// decide synchronously after the first background read.
import { useSyncExternalStore } from "react";
import { ApiError, api, onCredentialChange } from "./api";
import { onHubEvent } from "./store";
import {
  linkRoutingRuleID,
  type LinkRoutingConfig,
  type LinkRoutingConfigInput,
  type LinkRoutingRule,
  type LinkRoutingRuleKind,
} from "./link-routing-wire";
import type { MachineID, SessionID } from "./ids-wire";

const CONFIG_PATH = "/link-routing/config";

export interface RememberRuleInput {
  action?: LinkRoutingRuleKind;
  targetMachineId?: MachineID | string;
  browserId?: string;
  profileId?: string;
  hostPattern?: string;
  port?: number;
  sourceMachineId?: MachineID | string;
  sessionId?: SessionID | string;
  allowPrivateNetwork?: boolean;
  priority?: number;
}

interface ConfigState {
  config: LinkRoutingConfig | null;
  loading: boolean;
  loadedRevision: number | null;
  error: unknown;
}

let state: ConfigState = { config: null, loading: false, loadedRevision: null, error: undefined };
let inflight: Promise<LinkRoutingConfig | null> | null = null;
let started = false;
const listeners = new Set<() => void>();

function publish(next: Partial<ConfigState>) {
  state = { ...state, ...next };
  listeners.forEach((listener) => listener());
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  ensureStarted();
  return () => listeners.delete(listener);
}

function getSnapshot(): LinkRoutingConfig | null {
  return state.config;
}

export function getLinkRoutingConfig(): LinkRoutingConfig | null {
  return state.config;
}

function isConflict(e: unknown): boolean {
  return e instanceof ApiError && e.status === 409 && e.code === "revision_conflict";
}

export function loadLinkRoutingConfig(force = false): Promise<LinkRoutingConfig | null> {
  ensureStarted();
  if (inflight) return inflight;
  if (!force && state.config) return Promise.resolve(state.config);
  publish({ loading: true, error: undefined });
  inflight = api<LinkRoutingConfig>(CONFIG_PATH)
    .then((config) => {
      publish({ config, loading: false, loadedRevision: config.revision, error: undefined });
      return config;
    })
    .catch((error) => {
      publish({ loading: false, error });
      return null;
    })
    .finally(() => {
      inflight = null;
    });
  return inflight;
}

/** Optimistic PUT. A stale revision is authoritative on the server: refetch and tell the user. */
export async function saveLinkRoutingConfig(input: LinkRoutingConfigInput): Promise<LinkRoutingConfig> {
  const previous = state.config;
  // PUT rules may omit ids; give the optimistic snapshot local ids until the server's config replaces it.
  const optimisticRules: LinkRoutingRule[] = input.rules.map((rule) => ({
    ...rule,
    id: rule.id ?? makeRuleId(),
  }));
  const optimistic: LinkRoutingConfig = {
    version: previous?.version ?? 1,
    revision: input.revision + 1,
    default_action: input.default_action,
    rules: optimisticRules,
  };
  publish({ config: optimistic, error: undefined });
  try {
    const saved = await api<LinkRoutingConfig>(CONFIG_PATH, { method: "PUT", json: input });
    publish({ config: saved, loadedRevision: saved.revision, error: undefined });
    return saved;
  } catch (error) {
    if (isConflict(error)) {
      void import("./link-routing-execution").then((m) => m.notifyRoutingConfigConflict());
      void loadLinkRoutingConfig(true);
    } else {
      publish({ config: previous, error });
      void import("./link-routing-execution").then((m) => m.notifyRoutingConfigSaveFailed());
    }
    throw error;
  }
}

function makeRuleId(): LinkRoutingRule["id"] {
  const random = typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
    ? crypto.randomUUID().replaceAll("-", "")
    : Math.random().toString(36).slice(2) + Date.now().toString(36);
  return linkRoutingRuleID(`rule_${random}`);
}

function currentInput(config: LinkRoutingConfig): LinkRoutingConfigInput {
  return {
    revision: config.revision,
    default_action: config.default_action,
    rules: config.rules,
  };
}

/** Append one owner rule and persist it with the current revision. The returned id identifies the persisted rule. */
export async function rememberLinkRoutingRule(fields: RememberRuleInput): Promise<{ id: string; saved: boolean }> {
  const config = state.config ?? (await loadLinkRoutingConfig(true));
  if (!config) throw new Error("link routing config unavailable");
  const id = makeRuleId();
  const rule: LinkRoutingRule = {
    id,
    priority: fields.priority ?? 0,
    action: fields.action ?? "open_machine",
    ...(fields.targetMachineId ? { target_machine_id: fields.targetMachineId as MachineID } : {}),
    ...(fields.browserId ? { browser_id: fields.browserId } : {}),
    ...(fields.profileId ? { profile_id: fields.profileId } : {}),
    ...(fields.hostPattern ? { host_pattern: fields.hostPattern } : {}),
    ...(fields.port !== undefined ? { port: fields.port } : {}),
    ...(fields.sourceMachineId ? { source_machine_id: fields.sourceMachineId as MachineID } : {}),
    ...(fields.sessionId ? { session_id: fields.sessionId as SessionID } : {}),
    ...(fields.allowPrivateNetwork !== undefined ? { allow_private_network: fields.allowPrivateNetwork } : {}),
  };
  const next: LinkRoutingConfig = { ...config, rules: [...config.rules, rule] };
  try {
    const saved = await saveLinkRoutingConfig(currentInput(next));
    const savedRule = saved.rules.find((candidate) => candidate.id === id);
    return { id: savedRule?.id ?? id, saved: true };
  } catch {
    return { id, saved: false };
  }
}

export function useLinkRoutingConfig(): LinkRoutingConfig | null {
  return useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
}

function ensureStarted() {
  if (started) return;
  started = true;
  onHubEvent("link_routing.changed", () => {
    void loadLinkRoutingConfig(true);
  });
  onCredentialChange(() => {
    state = { config: null, loading: false, loadedRevision: null, error: undefined };
    listeners.forEach((listener) => listener());
    void loadLinkRoutingConfig(true);
  });
  // Background read keeps click decisions synchronous. Failures stay silent until an explicit settings/picker read.
  void loadLinkRoutingConfig(false);
}

/** Test-only reset. */
export function resetLinkRoutingStoreForTest(): void {
  state = { config: null, loading: false, loadedRevision: null, error: undefined };
  inflight = null;
  started = false;
  listeners.clear();
}
