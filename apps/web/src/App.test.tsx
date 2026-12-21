// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import App, { AppErrorBoundary } from "./App";
import { TooltipProvider } from "./components/semi";
import type { Job } from "./lib/api";

// jsdom 没有 EventSource / matchMedia，这里给最小桩。
class FakeEventSource {
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: ((message: { data: string }) => void) | null = null;
  readyState = 0;
  constructor(readonly url: string) {}
  close() {
    this.readyState = 2;
  }
}

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

const jobs: Job[] = [
  {
    id: 1, kind: "tweet_link", status: "completed", input: "https://x.com/u/status/1",
    title: "成功任务", progress: 1, message: "下载完成",
    createdAt: "2026-09-15T08:00:00Z", updatedAt: "2026-09-15T08:01:00Z",
  },
  {
    id: 2, kind: "user", status: "failed", input: "@failed_user",
    title: "失败任务", progress: 0, message: "任务失败", error: "用户不存在",
    createdAt: "2026-09-15T09:00:00Z", updatedAt: "2026-09-15T09:01:00Z",
  },
];

function renderApp() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <App />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

function goTo(path: string) {
  window.history.replaceState(null, "", path);
  window.dispatchEvent(new PopStateEvent("popstate"));
}

beforeEach(() => {
  if (!window.matchMedia) {
    window.matchMedia = ((query: string) => ({
      matches: false,
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
      addListener: () => {},
      removeListener: () => {},
      onchange: null,
      dispatchEvent: () => false,
    })) as unknown as typeof window.matchMedia;
  }
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input), "http://localhost");
      if (url.pathname === "/api/auth/session") return json({ configured: true, authenticated: true, username: "owner" });
      if (url.pathname === "/api/jobs") {
        const status = url.searchParams.get("status");
        const kind = url.searchParams.get("kind");
        const search = url.searchParams.get("q")?.toLowerCase() ?? "";
        const matching = jobs.filter(job => (!kind || job.kind === kind) && (!search || `${job.title} ${job.input} ${job.error ?? ""} ${job.id}`.toLowerCase().includes(search)));
        const filtered = matching.filter(job => status === "failed" ? job.status === "failed" : status === "completed" ? job.status === "completed" : status === "active" ? job.status === "pending" : true);
        return json({ items: filtered, page: 1, pageSize: Number(url.searchParams.get("pageSize")), total: filtered.length, counts: { all: matching.length, active: 0, completed: matching.filter(job => job.status === "completed").length, failed: matching.filter(job => job.status === "failed").length } });
      }
      if (url.pathname === "/api/dashboard/meta") {
        return json({
          stats: { total: jobs.length, active: 0, completed: 1, failed: 1 },
          failedTweetCount: 0,
        });
      }
      if (url.pathname === "/api/archive-schedules") return json([]);
      if (url.pathname === "/api/library/downloads") {
        return json({
          items: [],
          pagination: { page: 1, pageSize: 60, total: 0, totalPages: 1 },
          counts: { all: 0, images: 0, videos: 0, gifs: 0 },
          users: [],
          truncated: false,
        });
      }
      return json({});
    }),
  );
  window.history.replaceState(null, "", "/tasks");
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("App 的 URL 状态", () => {
  it("紧凑布局可以从底部导航直接切换页面并同步当前项", async () => {
    const user = userEvent.setup();
    renderApp();
    await screen.findByText("成功任务");

    const navigation = await screen.findByRole("navigation", { name: "主导航" });
    for (const label of ["任务中心", "归档计划", "媒体归档", "推文归档", "系统配置"]) {
      expect(within(navigation).getByRole("button", { name: label })).toBeTruthy();
    }
    expect(within(navigation).getByRole("button", { name: "任务中心" }).getAttribute("aria-current")).toBe("page");

    await user.click(within(navigation).getByRole("button", { name: "媒体归档" }));
    await screen.findByText("媒体完整性", undefined, { timeout: 15_000 });
    expect(window.location.pathname).toBe("/gallery");
    expect(within(navigation).getByRole("button", { name: "媒体归档" }).getAttribute("aria-current")).toBe("page");
    expect(within(navigation).getByRole("button", { name: "任务中心" }).hasAttribute("aria-current")).toBe(false);

    await user.click(within(navigation).getByRole("button", { name: "归档计划" }));
    await screen.findByPlaceholderText("搜索计划名称或目标...", undefined, { timeout: 15_000 });
    expect(window.location.pathname).toBe("/schedules");
  });

  it("默认请求最近 10 条任务", async () => {
    renderApp();
    await screen.findByText("成功任务");

    const requests = vi.mocked(fetch).mock.calls.map(([input]) => new URL(String(input), "http://localhost"));
    const request = requests.find((url) => url.pathname === "/api/jobs");
    expect(request?.searchParams.get("page")).toBe("1");
    expect(request?.searchParams.get("pageSize")).toBe("10");
  });

  it("启动时按 URL 还原任务中心的状态筛选", async () => {
    window.history.replaceState(null, "", "/tasks?status=failed");
    renderApp();

    await waitFor(() => expect(screen.getByText("失败任务")).toBeTruthy());
    expect(screen.queryByText("成功任务")).toBeNull();
  });

  it("切换状态筛选会把 URL 上的 status 去掉", async () => {
    window.history.replaceState(null, "", "/tasks?status=failed");
    renderApp();
    await waitFor(() => expect(screen.getByText("失败任务")).toBeTruthy());

    await userEvent.click(screen.getByRole("radio", { name: /已完成/ }));

    await waitFor(() => expect(window.location.search).not.toContain("status=failed"));
    await waitFor(() => expect(screen.getByText("成功任务")).toBeTruthy());
  });

  it("把状态、类型和关键词交给服务端并展示全量计数", async () => {
    window.history.replaceState(null, "", "/tasks?status=failed&kind=user&q=failed_user");
    renderApp();
    await waitFor(() => expect(screen.getByText("失败任务")).toBeTruthy());
    const requests = vi.mocked(fetch).mock.calls.map(([input]) => new URL(String(input), "http://localhost"));
    expect(requests.some(url => url.pathname === "/api/jobs" && url.searchParams.get("status") === "failed" && url.searchParams.get("kind") === "user" && url.searchParams.get("q") === "failed_user")).toBe(true);
    expect(screen.queryByText("成功任务")).toBeNull();
  });

  it("已筛选任务变更状态后从结果中移除", async () => {
    window.history.replaceState(null, "", "/tasks?status=failed");
    renderApp();
    await screen.findByText("失败任务");
    jobs[1].status = "completed";
    jobs[1].error = undefined;
    await userEvent.click(screen.getByRole("button", { name: "刷新数据" }));
    await waitFor(() => expect(screen.queryByText("失败任务")).toBeNull());
    expect(screen.getByText("匹配 0 条任务")).toBeTruthy();
    jobs[1].status = "failed";
    jobs[1].error = "用户不存在";
  });

  it("媒体库页面的分类筛选会写进 URL，并可刷新还原", async () => {
    renderApp();
    goTo("/gallery");

    await waitFor(() => expect(screen.getByText("媒体完整性")).toBeTruthy());
    await userEvent.click(screen.getByText(/^视频 \(/));

    await waitFor(() => expect(window.location.search).toContain("kind=videos"));
    expect(window.location.pathname).toBe("/gallery");
  });

  it("keeps manualRefreshPending active across rapid double-clicks until every refresh settles", async () => {
    const configPayload = {
      downloadDir: "/downloads",
      maxConcurrency: 1,
      proxyUrl: "",
      autoRetryFailed: true,
      autoFollowProtected: false,
      includeNestedTweetMedia: false,
      incrementalArchive: false,
      fileNamingMode: "tweet_text",
      maxFilenameLength: 120,
      storageType: "local",
    };
    const baseFetch = vi.mocked(fetch).getMockImplementation()!;
    vi.mocked(fetch).mockImplementation(async (input, init) => {
      const url = new URL(String(input), "http://localhost");
      if (url.pathname === "/api/config") {
        return json(configPayload);
      }
      return baseFetch(input, init);
    });

    window.history.replaceState(null, "", "/settings");
    renderApp();
    await screen.findByRole("heading", { name: "下载与归档" });

    const resolvers: Array<() => void> = [];
    const origInvalidate = QueryClient.prototype.invalidateQueries;
    const invalidateSpy = vi.spyOn(QueryClient.prototype, "invalidateQueries").mockImplementation(function (this: QueryClient, filters, options) {
      if (Array.isArray(filters?.queryKey) && filters.queryKey[0] === "config") {
        return new Promise<void>((resolve) => {
          resolvers.push(resolve);
        });
      }
      return origInvalidate.call(this, filters, options);
    });

    try {
      const getRefreshBtn = () => screen.getByRole("button", { name: "刷新数据" }) as HTMLButtonElement;
      act(() => {
        getRefreshBtn().click();
        getRefreshBtn().click();
      });

      await waitFor(() => expect(resolvers).toHaveLength(2));
      expect(getRefreshBtn().getAttribute("aria-busy")).toBe("true");

      await act(async () => {
        resolvers[0]();
      });
      expect(getRefreshBtn().getAttribute("aria-busy")).toBe("true");

      await act(async () => {
        resolvers[1]();
      });
      await waitFor(() => expect(getRefreshBtn().getAttribute("aria-busy")).toBe("false"));
    } finally {
      invalidateSpy.mockRestore();
    }
  });

  it("does not resurrect the deleted newest job on Page 1 when refetch returns empty", async () => {
    let deleted = false;
    const baseFetch = vi.mocked(fetch).getMockImplementation()!;
    vi.mocked(fetch).mockImplementation(async (input, init) => {
      const url = new URL(String(input), "http://localhost");
      if (url.pathname === "/api/jobs/2" && init?.method === "DELETE") {
        deleted = true;
        return json({ ok: true });
      }
      if (url.pathname === "/api/jobs") {
        const items = deleted ? [] : [jobs[1]];
        return json({
          items,
          page: 1,
          pageSize: 10,
          total: items.length,
          counts: { all: items.length, active: 0, completed: 0, failed: items.length },
        });
      }
      if (url.pathname === "/api/dashboard/meta") {
        return json({
          stats: { total: deleted ? 0 : 1, active: 0, completed: 0, failed: deleted ? 0 : 1 },
          failedTweetCount: 0,
        });
      }
      return baseFetch(input, init);
    });

    const user = userEvent.setup();
    renderApp();
    await screen.findByText("失败任务");

    await user.click(screen.getByRole("button", { name: "删除任务" }));
    const confirmBtn = await screen.findByRole("button", { name: "删除" });
    await user.click(confirmBtn);

    await waitFor(() => expect(screen.queryByText("失败任务")).toBeNull());
    await user.click(screen.getByRole("button", { name: "刷新数据" }));
    await waitFor(() => expect(screen.getByText("暂无任务")).toBeTruthy());
    expect(screen.queryByText("失败任务")).toBeNull();
  });

  it("does not reset deep-linked /tasks?page=3 to page 1 before dashboard meta finishes loading", async () => {
    let resolveMeta!: (res: Response) => void;
    const baseFetch = vi.mocked(fetch).getMockImplementation()!;
    vi.mocked(fetch).mockImplementation(async (input, init) => {
      const url = new URL(String(input), "http://localhost");
      if (url.pathname === "/api/jobs") {
        const page = Number(url.searchParams.get("page") ?? "1");
        const pageSize = Number(url.searchParams.get("pageSize") ?? "10");
        return json({ items: [jobs[0]], page, pageSize });
      }
      if (url.pathname === "/api/dashboard/meta") {
        return await new Promise<Response>((resolve) => {
          resolveMeta = resolve;
        });
      }
      return baseFetch(input, init);
    });

    window.history.replaceState(null, "", "/tasks?page=3");
    renderApp();
    await screen.findByText("成功任务");
    await waitFor(() => expect(resolveMeta).toBeTypeOf("function"));

    expect(window.location.search).toContain("page=3");

    await act(async () => {
      resolveMeta(json({
        stats: { total: 35, active: 0, completed: 35, failed: 0 },
        failedTweetCount: 0,
      }));
    });
    expect(window.location.search).toContain("page=3");
  });

  it("AppErrorBoundary catches render errors without white-screening and recovers on retry", async () => {
    const errorSpy = vi.spyOn(console, "error").mockImplementation(() => {});
    let shouldThrow = true;
    function FlakyChild() {
      if (shouldThrow) throw new Error("boom render failure");
      return <div>recovered view</div>;
    }
    try {
      const user = userEvent.setup();
      render(
        <AppErrorBoundary fullScreen>
          <FlakyChild />
        </AppErrorBoundary>,
      );
      expect(screen.getAllByRole("alert").length).toBeGreaterThan(0);
      expect(screen.getByText("页面渲染出现异常")).toBeTruthy();
      expect(screen.getByText("boom render failure")).toBeTruthy();

      shouldThrow = false;
      await user.click(screen.getByRole("button", { name: "重试" }));
      expect(screen.getByText("recovered view")).toBeTruthy();
    } finally {
      errorSpy.mockRestore();
    }
  });

  it("gates jobs and schedules queries by active section", async () => {
    window.history.replaceState(null, "", "/gallery");
    renderApp();
    await screen.findByText("媒体完整性");

    const galleryPaths = vi.mocked(fetch).mock.calls.map(([input]) => new URL(String(input), "http://localhost").pathname);
    expect(galleryPaths).not.toContain("/api/jobs");
    expect(galleryPaths).not.toContain("/api/archive-schedules");
    expect(galleryPaths).toContain("/api/dashboard/meta");

    goTo("/schedules");
    await screen.findByPlaceholderText("搜索计划名称或目标...");
    await waitFor(() => {
      const paths = vi.mocked(fetch).mock.calls.map(([input]) => new URL(String(input), "http://localhost").pathname);
      expect(paths).toContain("/api/archive-schedules");
    });
  });
});
