import { afterEach, describe, expect, it, vi } from "vitest";
import { PublicReadError, readPublic, retryAfter } from "./api";

const validPagePayload = {
  revision: 1,
  content_version: 1,
  publication_status: "live",
  poll_after_seconds: 5,
  messages: [
    {
      message_id: "m-1",
      role: "user",
      text: "hello",
    },
  ],
};

function streamResponse(body: string, contentType: string, onCancel?: () => void): Response {
  const encoded = new TextEncoder().encode(body);
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(encoded);
      controller.close();
    },
    cancel() {
      onCancel?.();
    },
  });
  return new Response(stream, {
    status: 200,
    headers: { "Content-Type": contentType },
  });
}

describe("public share API client", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("trims whitespace when parsing numeric Retry-After headers", () => {
    expect(retryAfter(" 30 ")).toBe(30_000);
    expect(retryAfter("0")).toBe(0);
    expect(retryAfter("   ")).toBe(0);
  });

  it("encodes the share token path segment and accepts case-insensitive JSON Content-Type", async () => {
    const seenUrls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        seenUrls.push(String(input));
        return streamResponse(JSON.stringify(validPagePayload), "Application/JSON; charset=utf-8");
      }),
    );

    const page = await readPublic("tok/1?x=2#frag", { mode: "initial" }, new AbortController().signal);
    expect(page.revision).toBe(1);
    expect(seenUrls).toHaveLength(1);
    expect(seenUrls[0]).toMatch(/^\/api\/public\/agent-shares\/tok%2F1%3Fx%3D2%23frag\?/);
  });

  it("cancels the unread response body when rejecting a non-JSON Content-Type", async () => {
    let cancelled = false;
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => streamResponse("<html>error</html>", "text/html; charset=utf-8", () => {
        cancelled = true;
      })),
    );

    await expect(readPublic("share-token", { mode: "initial" }, new AbortController().signal))
      .rejects.toMatchObject({ name: "Error", status: 0, code: "invalid_response" });
    expect(cancelled).toBe(true);
    await expect(readPublic("share-token", { mode: "initial" }, new AbortController().signal))
      .rejects.toBeInstanceOf(PublicReadError);
  });
});
