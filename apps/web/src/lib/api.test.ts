import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError, api, exportMediaZip, formatBytes, getLibraryUsers } from "./api";
import { noteSessionChange, sessionRevision } from "./session";

describe("formatBytes", () => {
  it("formats zero", () => {
    expect(formatBytes(0)).toBe("0 B");
  });

  it("formats bytes without decimals", () => {
    expect(formatBytes(512)).toBe("512 B");
  });

  it("formats KB/MB/GB", () => {
    expect(formatBytes(1024)).toBe("1.0 KB");
    expect(formatBytes(10 * 1024 * 1024)).toBe("10.0 MB");
    expect(formatBytes(2.5 * 1024 * 1024 * 1024)).toBe("2.5 GB");
  });

  it("handles undefined-ish falsy, negative, non-finite and TB values", () => {
    expect(formatBytes(undefined as unknown as number)).toBe("0 B");
    expect(formatBytes(-1024)).toBe("0 B");
    expect(formatBytes(Number.NaN)).toBe("0 B");
    expect(formatBytes(Number.POSITIVE_INFINITY)).toBe("0 B");
    expect(formatBytes(2 * 1024 ** 4)).toBe("2.0 TB");
  });
});

describe("api error handling", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  function stubResponse(body: string, init: ResponseInit) {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(body, init)));
  }

  it("keeps a newer login when an older request returns 401", async () => {
    let finish!: (response: Response) => void;
    vi.stubGlobal("fetch", vi.fn(() => new Promise<Response>(resolve => { finish = resolve; })));
    const pending = api("/api/jobs");
    const rejected = expect(pending).rejects.toBeInstanceOf(ApiError);
    noteSessionChange();
    const revision = sessionRevision();
    finish(new Response(JSON.stringify({ error: "expired" }), { status: 401 }));
    await rejected;
    expect(sessionRevision()).toBe(revision);
  });

  async function caught(promise: Promise<unknown>) {
    try {
      await promise;
    } catch (error) {
      return error;
    }
    throw new Error("expected the request to reject");
  }

  it("uses the server error message and keeps the status", async () => {
    stubResponse(JSON.stringify({ error: "任务不存在" }), { status: 404, statusText: "Not Found" });
    const error = await caught(api("/api/jobs/1"));
    expect(error).toBeInstanceOf(ApiError);
    expect(error).toBeInstanceOf(Error);
    expect((error as ApiError).message).toBe("任务不存在");
    expect((error as ApiError).status).toBe(404);
  });

  it.each([
    ["an empty error field", JSON.stringify({ error: "" })],
    ["an empty object", "{}"],
    ["a non-JSON body", "upstream timeout"],
  ])("falls back to the status for %s", async (_label, body) => {
    // HTTP/2 响应没有 reason phrase，statusText 为空串
    stubResponse(body, { status: 502, statusText: "" });
    const error = (await caught(api("/api/jobs"))) as ApiError;
    expect(error.message).toBe("请求失败 (502)");
    expect(error.status).toBe(502);
  });

  it("prefers statusText over the generic fallback when present", async () => {
    stubResponse("{}", { status: 503, statusText: "Service Unavailable" });
    const error = (await caught(api("/api/jobs"))) as ApiError;
    expect(error.message).toBe("Service Unavailable");
  });

  it("turns a successful non-JSON response into an ApiError", async () => {
    stubResponse("upstream returned HTML", { status: 200 });
    const error = (await caught(api("/api/jobs"))) as ApiError;
    expect(error).toBeInstanceOf(ApiError);
    expect(error.message).toBe("响应格式无效");
    expect(error.status).toBe(200);
  });

  it("treats an empty 200 body as an error instead of leaking undefined", async () => {
    stubResponse("", { status: 200 });
    const error = (await caught(api("/api/jobs"))) as ApiError;
    expect(error).toBeInstanceOf(ApiError);
    expect(error.message).toBe("空响应");
    expect(error.status).toBe(200);
  });

  it("accepts 204 without a body", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 204 })));
    await expect(api("/api/jobs")).resolves.toBeUndefined();
  });

  it("forwards a caller-provided timeoutMs to the request signal", async () => {
    stubResponse("{}", { status: 200 });
    await api("/api/jobs", { timeoutMs: 1_500 });
    const fetchMock = globalThis.fetch as unknown as ReturnType<typeof vi.fn>;
    const init = fetchMock.mock.calls[0][1] as RequestInit;
    expect(init.signal).toBeInstanceOf(AbortSignal);
  });

  it("falls back gracefully when AbortSignal.timeout/any are unavailable", async () => {
    stubResponse("{}", { status: 200 });
    const originalTimeout = Object.getOwnPropertyDescriptor(AbortSignal, "timeout");
    const originalAny = Object.getOwnPropertyDescriptor(AbortSignal, "any");
    Object.defineProperty(AbortSignal, "timeout", { value: undefined, configurable: true });
    Object.defineProperty(AbortSignal, "any", { value: undefined, configurable: true });
    try {
      await expect(api("/api/jobs")).resolves.toEqual({});
      // 仍然带着一个可用的 signal（由 AbortController + setTimeout 兜底）
      const fetchMock = globalThis.fetch as unknown as ReturnType<typeof vi.fn>;
      expect((fetchMock.mock.calls[0][1] as RequestInit).signal).toBeInstanceOf(AbortSignal);
    } finally {
      if (originalTimeout) Object.defineProperty(AbortSignal, "timeout", originalTimeout);
      if (originalAny) Object.defineProperty(AbortSignal, "any", originalAny);
    }
  });

  it("preserves an already aborted signal without AbortSignal.any", async () => {
    stubResponse("{}", { status: 200 });
    const originalAny = Object.getOwnPropertyDescriptor(AbortSignal, "any")!;
    Object.defineProperty(AbortSignal, "any", { value: undefined, configurable: true });
    const external = new AbortController();
    external.abort("cancelled");
    try {
      await api("/api/jobs", { signal: external.signal });
      const init = vi.mocked(fetch).mock.calls[0][1] as RequestInit;
      expect(init.signal?.aborted).toBe(true);
      expect(init.signal?.reason).toBe("cancelled");
    } finally {
      Object.defineProperty(AbortSignal, "any", originalAny);
    }
  });

  it("removes fallback abort listeners after a request completes", async () => {
    stubResponse("{}", { status: 200 });
    const originalAny = Object.getOwnPropertyDescriptor(AbortSignal, "any")!;
    Object.defineProperty(AbortSignal, "any", { value: undefined, configurable: true });
    const external = new AbortController();
    const remove = vi.spyOn(external.signal, "removeEventListener");
    try {
      await api("/api/jobs", { signal: external.signal });
      expect(remove).toHaveBeenCalledWith("abort", expect.any(Function));
    } finally {
      Object.defineProperty(AbortSignal, "any", originalAny);
    }
  });

  it("forwards AbortSignal in getLibraryUsers", async () => {
    stubResponse(JSON.stringify({ items: [] }), { status: 200 });
    const controller = new AbortController();
    await getLibraryUsers(controller.signal);
    const init = vi.mocked(fetch).mock.calls[0][1] as RequestInit;
    controller.abort("unmounted");
    expect(init.signal?.aborted).toBe(true);
  });

  it("merges Headers instances and tuple arrays cleanly without losing default headers", async () => {
    vi.stubGlobal("fetch", vi.fn().mockImplementation(async () => new Response("{}", { status: 200 })));
    await api("/api/jobs", { method: "POST", headers: new Headers({ "X-Custom": "1" }) });
    const headersA = vi.mocked(fetch).mock.calls[0][1]?.headers as Headers;
    expect(headersA.get("X-Custom")).toBe("1");
    expect(headersA.get("Content-Type")).toBe("application/json");
    expect(headersA.get("X-XDownload-Request")).toBe("1");

    await api("/api/jobs", { method: "POST", headers: [["X-Tuple", "2"]] });
    const headersB = vi.mocked(fetch).mock.calls[1][1]?.headers as Headers;
    expect(headersB.get("X-Tuple")).toBe("2");
    expect(headersB.get("Content-Type")).toBe("application/json");
  });

  it("invalidates session on 401 and forwards AbortSignal in exportMediaZip", async () => {
    stubResponse(JSON.stringify({ error: "expired" }), { status: 401 });
    const before = sessionRevision();
    const controller = new AbortController();
    await expect(exportMediaZip({ ids: [1] }, controller.signal)).rejects.toBeInstanceOf(ApiError);
    expect(sessionRevision()).toBe(before + 1);
    const init = vi.mocked(fetch).mock.calls[0][1] as RequestInit;
    controller.abort();
    expect(init.signal?.aborted).toBe(true);
  });

  it("aborts with TimeoutError DOMException when AbortSignal.timeout is unavailable", async () => {
    vi.useFakeTimers();
    const originalTimeout = Object.getOwnPropertyDescriptor(AbortSignal, "timeout");
    Object.defineProperty(AbortSignal, "timeout", { value: undefined, configurable: true });
    let observedSignal: AbortSignal | null | undefined;
    vi.stubGlobal(
      "fetch",
      vi.fn((_path: string, init?: RequestInit) => {
        observedSignal = init?.signal;
        return new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener("abort", () => reject(init.signal?.reason));
        });
      }),
    );
    try {
      const pending = api("/api/jobs", { timeoutMs: 500 });
      const assertion = expect(pending).rejects.toMatchObject({
        name: "TimeoutError",
        message: "The operation timed out.",
      });
      await vi.advanceTimersByTimeAsync(500);
      await assertion;
      expect(observedSignal?.aborted).toBe(true);
      expect(observedSignal?.reason).toBeInstanceOf(DOMException);
      expect((observedSignal?.reason as DOMException).name).toBe("TimeoutError");
    } finally {
      if (originalTimeout) Object.defineProperty(AbortSignal, "timeout", originalTimeout);
      vi.useRealTimers();
    }
  });

  it.each(["/api/auth/login", "/api/auth/session", "/api/auth/setup", "/api/auth/logout"])(
    "does not invalidate session on 401 from %s",
    async (authPath) => {
      stubResponse(JSON.stringify({ error: "unauthorized" }), { status: 401 });
      const before = sessionRevision();
      await expect(api(authPath, { method: "POST" })).rejects.toBeInstanceOf(ApiError);
      expect(sessionRevision()).toBe(before);
    },
  );
});
