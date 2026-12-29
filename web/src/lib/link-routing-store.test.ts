import { beforeEach, describe, expect, it, vi } from "vitest";

const apiMock = vi.hoisted(() => vi.fn());
const onHubEventMock = vi.hoisted(() => vi.fn());
const toastMock = vi.hoisted(() => vi.fn());
const notifyConflictMock = vi.hoisted(() => vi.fn());
const notifySaveFailedMock = vi.hoisted(() => vi.fn());

vi.mock("./api", () => ({
  api: apiMock,
  onCredentialChange: () => () => undefined,
  ApiError: class ApiError extends Error {
    status: number;
    code: string | undefined;
    body: Record<string, unknown>;
    constructor(status: number, message: string, body: Record<string, unknown> = {}) {
      super(message);
      this.status = status;
      this.body = body;
      this.code = typeof body.code === "string" ? body.code : undefined;
    }
  },
}));
vi.mock("./store", () => ({ onHubEvent: onHubEventMock }));
vi.mock("../ui/atoms", () => ({ toast: toastMock }));
vi.mock("./link-routing-execution", () => ({
  notifyRoutingConfigConflict: notifyConflictMock,
  notifyRoutingConfigSaveFailed: notifySaveFailedMock,
}));

import {
  getLinkRoutingConfig,
  loadLinkRoutingConfig,
  rememberLinkRoutingRule,
  resetLinkRoutingStoreForTest,
  saveLinkRoutingConfig,
} from "./link-routing-store";
import type { LinkRoutingConfig } from "./link-routing-wire";

const initial: LinkRoutingConfig = {
  version: 1,
  revision: 3,
  default_action: "open_local",
  rules: [],
};

function configResponse(input: { revision: number; default_action: string; rules: LinkRoutingConfig["rules"] }): LinkRoutingConfig {
  return { version: 1, revision: input.revision + 1, default_action: input.default_action as LinkRoutingConfig["default_action"], rules: input.rules };
}

describe("link routing config store", () => {
  beforeEach(() => {
    resetLinkRoutingStoreForTest();
    apiMock.mockReset();
    onHubEventMock.mockReset();
    toastMock.mockReset();
    notifyConflictMock.mockReset();
    notifySaveFailedMock.mockReset();
    apiMock.mockImplementation(async (path: string, init?: { method?: string; json?: unknown }) => {
      if (path === "/link-routing/config" && (!init || init.method === "GET")) return initial;
      if (path === "/link-routing/config" && init?.method === "PUT") {
        return configResponse(init.json as Parameters<typeof configResponse>[0]);
      }
      throw new Error(`unexpected ${path} ${init?.method ?? "GET"}`);
    });
  });

  it("loads and caches config and subscribes to change events", async () => {
    const first = await loadLinkRoutingConfig();
    const second = await loadLinkRoutingConfig();
    expect(first).toBe(initial);
    expect(second).toBe(initial);
    expect(apiMock).toHaveBeenCalledTimes(1);
    expect(onHubEventMock).toHaveBeenCalledWith("link_routing.changed", expect.any(Function));

    const listener = onHubEventMock.mock.calls.find(([name]) => name === "link_routing.changed")?.[1] as () => void;
    listener();
    await vi.waitFor(() => expect(apiMock).toHaveBeenCalledTimes(2));
  });

  it("appends a generated rule and persists it with the current revision", async () => {
    const result = await rememberLinkRoutingRule({
      action: "open_machine",
      targetMachineId: "m2",
      hostPattern: "^example\\.com$",
    });
    expect(result.saved).toBe(true);
    expect(result.id).toMatch(/^rule_[A-Za-z0-9]+$/);
    const putCall = apiMock.mock.calls.find(([, init]) => init?.method === "PUT");
    expect(putCall?.[1].json).toMatchObject({
      revision: 3,
      default_action: "open_local",
      rules: [{ id: result.id, action: "open_machine", target_machine_id: "m2", host_pattern: "^example\\.com$" }],
    });
    expect(getLinkRoutingConfig()?.revision).toBe(4);
  });

  it("refetches and surfaces a toast on a stale revision 409", async () => {
    const { ApiError } = await import("./api");
    apiMock.mockImplementation(async (path: string, init?: { method?: string }) => {
      if (init?.method === "PUT") throw new ApiError(409, "stale", { code: "revision_conflict" });
      if (path === "/link-routing/config") return { ...initial, revision: 9 };
      throw new Error(path);
    });
    await expect(saveLinkRoutingConfig({
      revision: 3,
      default_action: "ask",
      rules: [],
    })).rejects.toBeInstanceOf(ApiError);
    await vi.waitFor(() => expect(notifyConflictMock).toHaveBeenCalledTimes(1));
    await vi.waitFor(() => expect(getLinkRoutingConfig()?.revision).toBe(9));
  });
});
