// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TooltipProvider } from "../components/semi";
import { archivedMediaQueryRoot, configQueryRoot, type DownloadRecord } from "../lib/api";
import { tweetAuthorsQueryKey, tweetsFeedQueryRoot } from "../lib/archive";
import { invalidateWorkbenchQueries } from "../lib/useDashboardEvents";
import { defaultGalleryFilter, type GalleryRouteState } from "../lib/useRouteState";
import { GalleryPage } from "./GalleryPage";

const records: DownloadRecord[] = [
  {
    id: 1, jobId: 1, tweetId: "original", mediaUrl: "https://pbs.twimg.com/media/shared.jpg",
    filePath: "/downloads/shared.jpg", bytes: 100, createdAt: "2026-09-01T00:00:00Z",
    userScreenName: "alice", userName: "Alice",
  },
  {
    id: 2, jobId: 2, tweetId: "retweet", mediaUrl: "https://pbs.twimg.com/media/shared?format=jpg",
    filePath: "/downloads/shared.jpg", bytes: 100, createdAt: "2026-09-02T00:00:00Z",
    userScreenName: "bob", userName: "Bob",
  },
  {
    id: 3, jobId: 3, tweetId: "other", mediaUrl: "https://pbs.twimg.com/media/other.jpg",
    filePath: "/downloads/other.jpg", bytes: 90, createdAt: "2026-09-03T00:00:00Z",
  },
];

const mediaRecords: DownloadRecord[] = [
  {
    id: 11, jobId: 1, tweetId: "v1", mediaUrl: "https://video.twimg.com/a.mp4",
    filePath: "/downloads/clip-a.mp4", bytes: 100, createdAt: "2026-09-01T00:00:00Z",
  },
  {
    id: 12, jobId: 1, tweetId: "v2", mediaUrl: "https://video.twimg.com/b.mp4",
    filePath: "/downloads/clip-b.mp4", bytes: 100, createdAt: "2026-09-02T00:00:00Z",
  },
];

type PageMeta = {
  page?: number;
  total?: number;
  totalPages?: number;
  counts?: { all: number; images: number; videos: number; gifs: number };
  users?: { value: string; label: string }[];
  truncated?: boolean;
  partial?: boolean;
};

function pagedResponse(items: DownloadRecord[], meta: PageMeta = {}) {
  const page = meta.page ?? 1;
  const total = meta.total ?? items.length;
  const counts = meta.counts ?? {
    all: total,
    images: items.filter((item) => !item.filePath.endsWith(".mp4")).length,
    videos: items.filter((item) => item.filePath.endsWith(".mp4")).length,
    gifs: 0,
  };
  return new Response(
    JSON.stringify({
      items,
      pagination: {
        page,
        pageSize: 60,
        total,
        totalPages: meta.totalPages ?? Math.max(1, Math.ceil(total / 60)),
      },
      counts,
      users: meta.users ?? [],
      truncated: meta.truncated ?? false,
      partial: meta.partial,
    }),
    { headers: { "Content-Type": "application/json" } },
  );
}

function requestParams(input: RequestInfo | URL) {
  return new URL(String(input), "http://localhost").searchParams;
}

function renderGallery(props: { filter?: GalleryRouteState; onFilterChange?: (patch: Partial<GalleryRouteState>, options?: { replace?: boolean }) => void } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <GalleryPage {...props} />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

/** 模拟 App 里的受控用法：onFilterChange 写回 filter（真实实现写的是 URL）。 */
function ControlledGallery({
  initial,
  onFilterChange,
}: {
  initial?: Partial<GalleryRouteState>;
  onFilterChange?: (patch: Partial<GalleryRouteState>, options?: { replace?: boolean }) => void;
}) {
  const [filter, setFilter] = useState<GalleryRouteState>({ ...defaultGalleryFilter, ...initial });
  return (
    <GalleryPage
      filter={filter}
      onFilterChange={(patch, options) => {
        onFilterChange?.(patch, options);
        setFilter((current) => ({ ...current, ...patch }));
      }}
    />
  );
}

function renderControlled(initial?: Partial<GalleryRouteState>) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const onFilterChange = vi.fn();
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <ControlledGallery initial={initial} onFilterChange={onFilterChange} />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  return { client, onFilterChange };
}

afterEach(() => {
  vi.unstubAllGlobals();
});

it("shows recorded media while the full library is still loading", async () => {
  let finishLibrary!: (response: Response) => void;
  const fullLibrary = new Promise<Response>(resolve => { finishLibrary = resolve; });
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    if (requestParams(input).get("initial") === "1") {
      return pagedResponse([records[0]], { partial: true, total: 0 });
    }
    return fullLibrary;
  });
  vi.stubGlobal("fetch", fetchMock);
  renderGallery();

  await screen.findByText("shared.jpg");
  expect(screen.queryByText("other.jpg")).toBeNull();
  expect((screen.getByRole("checkbox", { name: "选择本页" }) as HTMLInputElement).disabled).toBe(true);
  expect(fetchMock.mock.calls.filter(([input]) => String(input).includes("/api/library/downloads?"))).toHaveLength(2);

  finishLibrary(pagedResponse([records[0], records[2]], { total: 200 }));
  await screen.findByText("other.jpg");
  expect(screen.getByText("筛选结果 200 项")).toBeTruthy();
});

it("从账号卡片返回指定用户并按发布时间显示媒体时间线", async () => {
  const publishedAt = "2025-03-04T00:00:00Z";
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    if (String(input).includes("/api/library/users")) return pagedResponse([]);
    return pagedResponse([{ ...records[0], publishedAt }], { users: [{ value: "alice", label: "Alice (@alice)" }] });
  });
  vi.stubGlobal("fetch", fetchMock);
  const { onFilterChange } = renderControlled();
  const user = userEvent.setup();
  await screen.findByText("shared.jpg");
  expect(screen.queryByRole("combobox", { name: "按用户筛选..." })).toBeNull();
  expect(screen.queryByRole("button", { name: "标签与合集" })).toBeNull();
  expect(screen.queryByRole("group", { name: "按标签浏览" })).toBeNull();
  expect(fetchMock.mock.calls.some(([input]) => /\/(api\/tags|api\/collections)/.test(String(input)))).toBe(false);
  const nav = within(screen.getByRole("complementary", { name: "媒体库用户导航" }));
  await user.click(nav.getByRole("button", { name: "查看账号卡片" }));
  await user.click(nav.getByRole("button", { name: "Alice" }));
  expect(onFilterChange.mock.calls.at(-1)?.[0]).toMatchObject({ user: "alice", page: 1 });
  await user.click(screen.getByRole("radio", { name: "瀑布流视图" }));
  expect(document.querySelector(".gallery-masonry .gallery-entry")).toBeTruthy();
  await user.click(screen.getByRole("radio", { name: "时间线视图" }));
  expect(document.querySelector(".gallery-timeline-date")?.getAttribute("datetime")).toBe(publishedAt);
  await user.click(screen.getByRole("radio", { name: "网格视图" }));
});

it("按视图请求列表，切回复用新鲜缓存并刷新失效缓存", async () => {
  let mediaFileName = "shared.jpg";
  const mediaRequests = vi.fn((params: URLSearchParams) => {
    const fileName = params.get("user") === "alice" ? "alice-shared.jpg" : mediaFileName;
    return pagedResponse([{ ...records[0], filePath: `/downloads/${fileName}` }], {
      page: Number(params.get("page")), total: 121,
    });
  });
  const accountRequests = vi.fn(() => Response.json({
    items: [{ screenName: "alice", displayName: "Alice", mediaCount: 1, totalBytes: 100, latestAt: records[0].createdAt }],
  }));
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/library/downloads") return mediaRequests(url.searchParams);
    if (url.pathname === "/api/library/users") return accountRequests();
    return Response.json([]);
  }));
  const { client, onFilterChange } = renderControlled({ page: 2, kind: "images", search: "shared" });
  const user = userEvent.setup();

  await screen.findByText("shared.jpg");
  expect(mediaRequests).toHaveBeenCalledTimes(1);
  expect(accountRequests).toHaveBeenCalledTimes(0);

  await user.click(screen.getByRole("radio", { name: "按账号" }));
  await screen.findByRole("button", { name: "查看 @alice 的媒体" });
  expect(mediaRequests).toHaveBeenCalledTimes(1);
  expect(accountRequests).toHaveBeenCalledTimes(1);

  await user.click(screen.getByRole("radio", { name: "媒体" }));
  expect(screen.getByText("shared.jpg")).toBeTruthy();
  expect(screen.getByRole("button", { name: "第 2 页", current: "page" })).toBeTruthy();
  expect((screen.getByRole("textbox", { name: "搜索文件名、推文 ID..." }) as HTMLInputElement).value).toBe("shared");
  expect(mediaRequests).toHaveBeenCalledTimes(1);

  await user.click(screen.getByRole("radio", { name: "按账号" }));
  expect(screen.getByRole("button", { name: "查看 @alice 的媒体" })).toBeTruthy();
  expect(accountRequests).toHaveBeenCalledTimes(1);

  mediaFileName = "shared-updated.jpg";
  await act(async () => { await invalidateWorkbenchQueries(client); });
  expect(mediaRequests).toHaveBeenCalledTimes(1);
  expect(accountRequests).toHaveBeenCalledTimes(2);

  await user.click(screen.getByRole("radio", { name: "媒体" }));
  await screen.findByText("shared-updated.jpg");
  expect(mediaRequests).toHaveBeenCalledTimes(2);
  expect(Object.fromEntries(mediaRequests.mock.lastCall![0])).toMatchObject({ page: "2", kind: "images", search: "shared" });
  expect(onFilterChange).not.toHaveBeenCalled();

  await act(async () => { await invalidateWorkbenchQueries(client); });
  expect(mediaRequests).toHaveBeenCalledTimes(3);
  expect(accountRequests).toHaveBeenCalledTimes(2);

  await user.click(screen.getByRole("radio", { name: "按账号" }));
  expect(accountRequests).toHaveBeenCalledTimes(3);
  expect(mediaRequests).toHaveBeenCalledTimes(3);
  await user.click(screen.getByRole("button", { name: "查看 @alice 的媒体" }));
  await screen.findByText("alice-shared.jpg");
  expect(onFilterChange).toHaveBeenCalledExactlyOnceWith({ user: "alice", page: 1 }, undefined);
  expect(mediaRequests).toHaveBeenCalledTimes(4);
  expect(Object.fromEntries(mediaRequests.mock.lastCall![0])).toMatchObject({ user: "alice", page: "1", kind: "images", search: "shared" });
});

it("dedupes one card per saved file (server 已按 filePath 去重，前端再兜一层)", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(records)));
  renderGallery();

  await waitFor(() => expect(screen.getAllByText("shared.jpg")).toHaveLength(1));
  expect(screen.getByText("other.jpg")).toBeTruthy();
});

it("selects deduplicated files on this page and preserves selection when changing views", async () => {
  const user = userEvent.setup();
  const copy = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue();
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(records)));
  renderGallery();
  await screen.findByText("shared.jpg");
  await user.click(screen.getByRole("checkbox", { name: "选择本页" }));
  expect(screen.getAllByRole("checkbox", { name: /选择文件/ })).toHaveLength(2);
  await user.click(screen.getByRole("radio", { name: "列表视图" }));
  expect(document.querySelector(".gallery-list")).toBeTruthy();
  expect((screen.getByRole("checkbox", { name: "选择文件 shared.jpg" }) as HTMLInputElement).checked).toBe(true);
  await user.click(screen.getByRole("button", { name: "复制路径" }));
  expect(copy).toHaveBeenCalledWith("/downloads/shared.jpg\n/downloads/other.jpg");
});

it.each([
  { fromPreview: false, choice: "同时删除关联推文的本地归档（如有）", deleteTweet: true },
  { fromPreview: true, choice: "保留关联推文的本地归档", deleteTweet: false },
])("单条媒体删除确认可选择 $choice 并刷新列表", async ({ fromPreview, choice, deleteTweet }) => {
  const item = records[2];
  let items = [item, records[0]];
  const deleteRequest = vi.fn((query: URLSearchParams) => {
    items = [records[0]];
    return Response.json({ deletedRecords: 1, deletedFiles: 1, skippedFiles: 0, deletedTweetId: query.has("deleteTweet") ? item.tweetId : undefined });
  });
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === `/api/library/downloads/${item.id}` && init?.method === "DELETE") return deleteRequest(url.searchParams);
    return pagedResponse(items);
  }));
  const user = userEvent.setup();
  const { client } = renderControlled();
  const feedKey = [...tweetsFeedQueryRoot, "test"];
  client.setQueryData(feedKey, []);
  client.setQueryData(tweetAuthorsQueryKey, []);
  const fileName = await screen.findByText("other.jpg");
  let target = fileName.closest<HTMLElement>(".gallery-card-heading")!;
  if (fromPreview) {
    await user.click(screen.getByRole("button", { name: "查看图片 other.jpg" }));
    target = screen.getByRole("dialog");
  }
  await user.click(within(target).getByRole("button", { name: "删除媒体" }));
  const dialog = within(await screen.findByRole("dialog", { name: "删除媒体" }));
  const confirm = dialog.getByRole<HTMLButtonElement>("button", { name: "确认删除" });
  expect(dialog.getByText("确定删除媒体记录 other.jpg？")).toBeTruthy();
  expect(confirm.disabled).toBe(true);
  expect(deleteRequest).not.toHaveBeenCalled();
  await user.click(dialog.getByRole("radio", { name: choice }));
  expect(confirm.disabled).toBe(false);
  await user.click(dialog.getByRole("checkbox", { name: "同时删除本地磁盘上的对应文件（仅当无其他记录引用时）" }));
  await user.click(confirm);
  await waitFor(() => expect(screen.queryByText("other.jpg")).toBeNull());
  expect(deleteRequest).toHaveBeenCalledExactlyOnceWith(new URLSearchParams(deleteTweet ? "deleteFiles=1&deleteTweet=1" : "deleteFiles=1"));
  expect(screen.getByText("shared.jpg")).toBeTruthy();
  expect(client.getQueryData(feedKey)).toEqual(deleteTweet ? undefined : []);
  expect(client.getQueryState(feedKey)?.isInvalidated).toBe(!deleteTweet);
  expect(client.getQueryState(tweetAuthorsQueryKey)?.isInvalidated).toBe(deleteTweet);
});

it("只有用户名时卡片和预览仍显示已识别的用户", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse([{ ...records[0], userName: "" }])));
  renderGallery();

  await screen.findByText("@alice");
  expect(screen.queryByText("未识别用户")).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "查看图片 shared.jpg" }));
  expect(screen.getByRole("dialog", { name: "@alice" })).toBeTruthy();
  expect(screen.queryByText("未识别用户")).toBeNull();
});

it("把搜索词交给服务端分页接口，而不是本地过滤", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, _init?: RequestInit) => {
    const search = requestParams(input).get("search") ?? "";
    const items = search ? records.filter((item) => item.tweetId.includes(search)) : records;
    return pagedResponse(items);
  });
  vi.stubGlobal("fetch", fetchMock);
  renderGallery();

  await waitFor(() => expect(screen.getByText("other.jpg")).toBeTruthy());
  await userEvent.type(screen.getByPlaceholderText("搜索文件名、推文 ID..."), "retweet");

  await waitFor(() => {
    const searched = fetchMock.mock.calls.some(
      ([input]) => requestParams(input).get("search") === "retweet" && requestParams(input).get("sort") === "published_desc",
    );
    expect(searched).toBe(true);
  });
  await waitFor(() => expect(screen.queryByText("other.jpg")).toBeNull());
});

it("搜索输入有 300ms 防抖（避免每敲一个字符打一次请求）", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const search = requestParams(input).get("search") ?? "";
    return pagedResponse(search ? records.filter((item) => item.filePath.includes(search)) : records);
  });
  vi.stubGlobal("fetch", fetchMock);
  renderGallery();

  await waitFor(() => expect(screen.getByText("shared.jpg")).toBeTruthy());
  const callsBefore = fetchMock.mock.calls.length;
  const input = screen.getByPlaceholderText("搜索文件名、推文 ID...");
  await userEvent.type(input, "shared");

  // 防抖窗口内不应产生新的搜索请求（首个字符立即触发一次计时，但不会立刻发请求）
  const intermediateCalls = fetchMock.mock.calls
    .slice(callsBefore)
    .filter(([request]) => (requestParams(request).get("search") ?? "") !== "");
  expect(intermediateCalls.length).toBeLessThanOrEqual(1);

  await waitFor(
    () => {
      const searched = fetchMock.mock.calls.some(
        ([request]) => requestParams(request).get("search") === "shared",
      );
      expect(searched).toBe(true);
    },
    { timeout: 15_000 },
  );
});

it("翻页时保留上一页内容（placeholderData），不闪骨架屏", async () => {
  const gate: { release?: () => void } = {};
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const page = Number(requestParams(input).get("page") ?? "1");
    if (page === 2) {
      await new Promise<void>((resolve) => {
        gate.release = resolve;
      });
      return pagedResponse(
        [{ ...records[2], id: 30, filePath: "/downloads/page-2.jpg" }],
        { page: 2, total: 121 },
      );
    }
    return pagedResponse(records, { total: 121 });
  });
  vi.stubGlobal("fetch", fetchMock);
  renderControlled();

  await waitFor(() => expect(screen.getByText("shared.jpg")).toBeTruthy());
  await userEvent.click(screen.getByRole("checkbox", { name: "选择本页" }));
  await userEvent.click(screen.getByRole("button", { name: "第 2 页" }));

  // 第 2 页还在飞：上一页内容仍在，骨架屏不出现
  expect(screen.getByText("shared.jpg")).toBeTruthy();
  expect(document.querySelectorAll(".animate-pulse").length).toBe(0);
  expect((screen.getByRole("checkbox", { name: "选择本页" }) as HTMLInputElement).disabled).toBe(true);
  expect(screen.queryByRole("button", { name: "复制路径" })).toBeNull();
  gate.release?.();
  await waitFor(() => expect(screen.getByText("page-2.jpg")).toBeTruthy());
});

it("切换分类/用户时同步把页码重置为 1（一次更新，不发两次请求）", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const params = requestParams(input);
    return pagedResponse(records, { total: 121, page: Number(params.get("page") ?? "1") });
  });
  vi.stubGlobal("fetch", fetchMock);
  const { onFilterChange } = renderControlled({ page: 3 });

  await waitFor(() => expect(fetchMock).toHaveBeenCalled());
  await userEvent.click(screen.getByText(/^视频 \(/));

  const kinds = onFilterChange.mock.calls.map(([patch]) => patch);
  expect(kinds).toContainEqual({ kind: "videos", page: 1 });
});

it("切换缩略图完整/填充模式，并导出当前页所选清单", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(records)));
  const createURL = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:manifest");
  const revokeURL = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  renderControlled();
  await screen.findByText("shared.jpg");
  await userEvent.click(screen.getByRole("radio", { name: "网格视图" }));
  await userEvent.click(screen.getByRole("combobox", { name: "缩略图显示方式" }));
  await userEvent.click(screen.getByRole("option", { name: /填充裁剪/ }));
  expect(screen.getByRole("img", { name: "shared.jpg" }).className).toContain("object-cover");
  await userEvent.click(screen.getByRole("checkbox", { name: "选择本页" }));
  await userEvent.click(screen.getByRole("button", { name: "导出清单" }));
  expect(createURL).toHaveBeenCalledTimes(1);
  expect(click).toHaveBeenCalledTimes(1);
  click.mockRestore(); createURL.mockRestore(); revokeURL.mockRestore();
});

it("还原排序和区间筛选并发送到服务端", async () => {
  const fetchMock = vi.fn(async (_input: RequestInfo | URL) => pagedResponse(records));
  vi.stubGlobal("fetch", fetchMock);
  renderControlled({ sort: "size_desc", from: "2020-06-01", to: "2020-06-30", minBytes: "104858", maxBytes: "2097152" });
  await waitFor(() => expect(fetchMock).toHaveBeenCalled());
  const params = requestParams(fetchMock.mock.calls[0][0]!);
  expect(Object.fromEntries(params)).toMatchObject({ sort: "size_desc", from: "2020-06-01", to: "2020-06-30", minBytes: "104858", maxBytes: "2097152" });
  await userEvent.click(screen.getByRole("button", { name: "文件体积（MiB）" }));
  expect((screen.getByRole("spinbutton", { name: "最小体积" }) as HTMLInputElement).value).toBe("0.1");
});

it("输入日期、体积时转换 MiB 为字节并在区间无效时停止查询", async () => {
  const fetchMock = vi.fn(async (_input: RequestInfo | URL) => pagedResponse(records, { total: 121 }));
  vi.stubGlobal("fetch", fetchMock);
  renderControlled({ page: 2 });
  await waitFor(() => expect(fetchMock).toHaveBeenCalled());
  await userEvent.click(screen.getByRole("button", { name: "归档日期（UTC）" }));
  fireEvent.change(screen.getByLabelText("开始日期"), { target: { value: "2020-06-15" } });
  await waitFor(() => expect(requestParams(fetchMock.mock.calls.at(-1)![0]).get("from")).toBe("2020-06-15"));
  expect(requestParams(fetchMock.mock.calls.at(-1)![0]).get("page")).toBe("1");
  await userEvent.click(screen.getByRole("button", { name: "文件体积（MiB）" }));
  fireEvent.change(screen.getByRole("spinbutton", { name: "最大体积" }), { target: { value: "2" } });
  await waitFor(() => expect(requestParams(fetchMock.mock.calls.at(-1)![0]).get("maxBytes")).toBe("2097152"));
  const calls = fetchMock.mock.calls.length;
  fireEvent.change(screen.getByRole("spinbutton", { name: "最小体积" }), { target: { value: "3" } });
  expect(screen.getByText("最小体积不能大于最大体积")).toBeTruthy();
  expect(fetchMock.mock.calls).toHaveLength(calls);
  await userEvent.click(screen.getByRole("button", { name: "清除筛选" }));
  await waitFor(() => expect(screen.queryByText("最小体积不能大于最大体积")).toBeNull());
});

it("切换排序时重置页码，清除筛选保留排序", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(records, { total: 121 })));
  const { onFilterChange } = renderControlled({ page: 2, from: "2020-06-01", minBytes: "1048576" });
  await userEvent.click(screen.getByRole("combobox", { name: "排序顺序" }));
  await userEvent.click(await screen.findByText("体积从大到小"));
  expect(onFilterChange).toHaveBeenCalledWith({ sort: "size_desc", page: 1 }, undefined);
  await userEvent.click(screen.getByRole("button", { name: "清除筛选" }));
  expect(onFilterChange).toHaveBeenLastCalledWith({ kind: "all", user: "all", search: "", from: "", to: "", minBytes: "", maxBytes: "", page: 1 }, undefined);
});

it("页码超出总页数时收敛到最后一页", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(records, { total: 61, totalPages: 2 })));
  const { onFilterChange } = renderControlled({ page: 5 });

  await waitFor(() => expect(onFilterChange).toHaveBeenCalled());
  expect(onFilterChange.mock.calls.some(([patch, options]) => patch.page === 2 && options?.replace === true)).toBe(true);
});

it.each(["category", "search"])("does not clamp restored pagination using stale %s data", async (mode) => {
  let release!: () => void;
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const params = requestParams(input);
    const page = Number(params.get("page"));
    const oldFilter = mode === "category" ? params.get("kind") === "images" : params.get("search") === "needle";
    if (oldFilter) return pagedResponse(records, { page, total: 1, totalPages: 1 });
    await new Promise<void>((resolve) => { release = resolve; });
    return pagedResponse([{ ...records[0], filePath: "/downloads/restored.jpg" }], { page, total: 121, totalPages: 3 });
  });
  vi.stubGlobal("fetch", fetchMock);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const onFilterChange = vi.fn();
  const view = (filter: GalleryRouteState) => <QueryClientProvider client={client}><TooltipProvider>
    <GalleryPage filter={filter} onFilterChange={onFilterChange} />
  </TooltipProvider></QueryClientProvider>;
  const initial = { ...defaultGalleryFilter, ...(mode === "category" ? { kind: "images" as const } : { search: "needle" }) };
  const rendered = render(view(initial));
  await waitFor(() => expect(screen.getByText("shared.jpg")).toBeTruthy());
  rendered.rerender(view({ ...defaultGalleryFilter, page: mode === "category" ? 3 : 2 }));
  await waitFor(() => expect(release).toBeTypeOf("function"));
  expect(onFilterChange).not.toHaveBeenCalled();
  release();
  await waitFor(() => expect(screen.getByText("restored.jpg")).toBeTruthy());
  expect(onFilterChange).not.toHaveBeenCalled();
});

it("加载失败展示错误并可重试", async () => {
  let attempt = 0;
  const fetchMock = vi.fn(async () => {
    attempt += 1;
    if (attempt === 1) throw new Error("网络错误");
    return pagedResponse(records);
  });
  vi.stubGlobal("fetch", fetchMock);
  renderGallery();

  await waitFor(() => expect(screen.getByText("媒体库加载失败")).toBeTruthy());
  await userEvent.click(screen.getByRole("button", { name: "重试" }));
  await waitFor(() => expect(screen.getByText("shared.jpg")).toBeTruthy());
});

it("never falls back to a remote video poster in offline mode", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(configQueryRoot, { offlineThumbnails: true });
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse([{ ...mediaRecords[0], previewUrl: "https://pbs.twimg.com/poster.jpg" }])));
  render(<QueryClientProvider client={client}><TooltipProvider><GalleryPage /></TooltipProvider></QueryClientProvider>);
  const poster = await screen.findByAltText("clip-a.mp4");
  expect(poster.getAttribute("src")).toContain("/preview");
  fireEvent.error(poster);
  expect(screen.queryByAltText("clip-a.mp4")).toBeNull();
});

it("retries video posters when their source changes after a failed load", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(configQueryRoot, { offlineThumbnails: false });
  let previewUrl = "https://pbs.twimg.com/old.jpg";
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => pagedResponse([{ ...mediaRecords[0], previewUrl }])),
  );
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <GalleryPage />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  await waitFor(() => expect(screen.getByAltText("clip-a.mp4")).toBeTruthy());
  // 两个候选源都失败后不再渲染 <img>
  fireEvent.error(screen.getByAltText("clip-a.mp4"));
  fireEvent.error(screen.getByAltText("clip-a.mp4"));
  expect(screen.queryByAltText("clip-a.mp4")).toBeNull();

  // 服务端返回了新的 previewUrl → 重新拉取后 VideoPoster 以新 key 重挂载，源索引归零
  previewUrl = "https://pbs.twimg.com/new.jpg";
  await client.invalidateQueries({ queryKey: ["library-downloads"] });

  await waitFor(() =>
    expect(screen.getByAltText("clip-a.mp4").getAttribute("src")).toBe(
      "/api/library/downloads/11/preview",
    ),
  );
});

it("loads the selected server page without resetting it to page one", async () => {
  const fetch = vi.fn(async (input: RequestInfo | URL) => {
    const page = Number(requestParams(input).get("page"));
    return pagedResponse(
      [{ ...records[0], id: page, filePath: `/downloads/server-page-${page}.jpg` }],
      { page, total: 121, totalPages: 3 },
    );
  });
  vi.stubGlobal("fetch", fetch);
  const { onFilterChange } = renderControlled();

  await waitFor(() => expect(screen.getByText("server-page-1.jpg")).toBeTruthy());
  await userEvent.click(screen.getByRole("button", { name: "第 2 页" }));

  expect(onFilterChange.mock.calls.map(([patch]) => patch)).toContainEqual({ page: 2 });
  await waitFor(() => expect(screen.getByText("server-page-2.jpg")).toBeTruthy());
  expect(screen.queryByText("server-page-1.jpg")).toBeNull();
  expect(screen.getByText("全部 (121)")).toBeTruthy();
});

function previewedFile() {
  return document.querySelector("[role=dialog] video, [role=dialog] img")?.getAttribute("src");
}

it("卡片可下载归档原文件，包括视频和未登记文件", async () => {
  const items = [
    { ...records[0], assetUrls: { thumbnail: "/thumbnail.webp" } },
    mediaRecords[0],
    { ...records[2], id: 0, filePath: "/downloads/未登记.gif", fileUrl: "/api/library/file?path=%2Fdownloads%2F%E6%9C%AA%E7%99%BB%E8%AE%B0.gif" },
  ];
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(items)));
  renderGallery();

  const links = await screen.findAllByRole("link", { name: "下载原文件" });
  expect(links.map(link => link.getAttribute("href"))).toEqual([
    "/api/library/downloads/1/file",
    "/api/library/downloads/11/file",
    items[2].fileUrl,
  ]);
  expect(links.map(link => link.getAttribute("download"))).toEqual([
    "shared.jpg", "clip-a.mp4", "未登记.gif",
  ]);
});

it.each([false, true])("批量删除提交未登记媒体并刷新列表（同时删除磁盘文件=%s）", async (deleteFiles) => {
  const orphan = { ...records[2], id: 0, filePath: "/downloads/legacy.jpg" };
  let items = deleteFiles ? [records[0], orphan] : [orphan];
  const fetchMock = vi.fn(async (input: RequestInfo | URL, _init?: RequestInit) => {
    if (String(input) === "/api/library/downloads/batch-delete") {
      items = [];
      return Response.json({ deletedRecords: deleteFiles ? 1 : 0, deletedFiles: deleteFiles ? 2 : 0, skippedFiles: 0 });
    }
    return pagedResponse(items);
  });
  vi.stubGlobal("fetch", fetchMock);
  renderGallery();

  await screen.findByText("legacy.jpg");
  const user = userEvent.setup();
  await user.click(screen.getByRole("checkbox", { name: "选择本页" }));
  await user.click(screen.getByRole("button", { name: "批量删除" }));
  const dialog = within(screen.getByRole("dialog", { name: "删除媒体" }));
  if (deleteFiles) await user.click(dialog.getByRole("checkbox", { name: /同时删除本地磁盘/ }));
  await user.click(dialog.getByRole("button", { name: "确认删除" }));

  expect(fetchMock).toHaveBeenCalledWith("/api/library/downloads/batch-delete", expect.objectContaining({
    method: "POST",
    body: JSON.stringify({ ids: deleteFiles ? [1] : [], deleteFiles, byPath: true, orphanPaths: [orphan.filePath] }),
  }));
  await waitFor(() => expect(screen.queryByText("legacy.jpg")).toBeNull());
});

it("单独删除未登记媒体时使用文件路径", async () => {
  const orphan = { ...records[2], id: 0, filePath: "/downloads/legacy.jpg" };
  let items = [orphan];
  const fetchMock = vi.fn(async (input: RequestInfo | URL, _init?: RequestInit) => {
    if (String(input) === "/api/library/downloads/batch-delete") {
      items = [];
      return Response.json({ deletedRecords: 0, deletedFiles: 0, skippedFiles: 0 });
    }
    return pagedResponse(items);
  });
  vi.stubGlobal("fetch", fetchMock);
  renderGallery();

  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: "删除媒体" }));
  const dialog = within(screen.getByRole("dialog", { name: "删除媒体" }));
  expect(dialog.queryByRole("radio")).toBeNull();
  await user.click(dialog.getByRole("button", { name: "确认删除" }));

  expect(fetchMock).toHaveBeenCalledWith("/api/library/downloads/batch-delete", expect.objectContaining({
    method: "POST",
    body: JSON.stringify({ ids: [], deleteFiles: false, byPath: true, orphanPaths: [orphan.filePath] }),
  }));
  await waitFor(() => expect(screen.queryByText("legacy.jpg")).toBeNull());
});

it("预览切换图片和视频时同步下载链接与文件名", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse([records[0], mediaRecords[0]])));
  renderGallery();
  await userEvent.click(await screen.findByRole("button", { name: "查看图片 shared.jpg" }));

  const dialog = within(screen.getByRole("dialog"));
  expect(dialog.getByRole("link", { name: "下载原文件" }).getAttribute("href")).toBe("/api/library/downloads/1/file");
  expect(dialog.getByRole("link", { name: "下载原文件" }).getAttribute("download")).toBe("shared.jpg");

  await userEvent.click(dialog.getByRole("button", { name: "下一个媒体文件" }));
  expect(previewedFile()).toBe("/api/library/downloads/11/file");
  expect(dialog.getByRole("link", { name: "下载原文件" }).getAttribute("href")).toBe("/api/library/downloads/11/file");
  expect(dialog.getByRole("link", { name: "下载原文件" }).getAttribute("download")).toBe("clip-a.mp4");
});

function pressArrow(target: EventTarget) {
  const event = new KeyboardEvent("keydown", { key: "ArrowRight", bubbles: true, cancelable: true });
  target.dispatchEvent(event);
  return event;
}

it("灯箱走到当前页末尾会翻页并续开下一页首个媒体", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const page = Number(requestParams(input).get("page") ?? "1");
    const items =
      page === 1
        ? [mediaRecords[0]]
        : [{ ...mediaRecords[1], id: 22, filePath: "/downloads/clip-c.mp4" }];
    return pagedResponse(items, { page, total: 61, totalPages: 5 });
  });
  vi.stubGlobal("fetch", fetchMock);
  renderControlled();

  await waitFor(() => expect(screen.getByLabelText("预览视频 clip-a.mp4")).toBeTruthy());
  await userEvent.click(screen.getByLabelText("预览视频 clip-a.mp4"));
  expect(previewedFile()).toBe("/api/library/downloads/11/file");

  await userEvent.click(screen.getByRole("button", { name: "下一个媒体文件" }));

  await waitFor(() => expect(previewedFile()).toBe("/api/library/downloads/22/file"));
  expect(fetchMock.mock.calls.some(([input]) => requestParams(input).get("page") === "2")).toBe(true);
});

describe("lightbox arrow keys", () => {
  it("steps to the next item when nothing interactive is focused", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(mediaRecords)));
    renderGallery();
    await waitFor(() => expect(screen.getByLabelText("预览视频 clip-a.mp4")).toBeTruthy());
    await userEvent.click(screen.getByLabelText("预览视频 clip-a.mp4"));
    expect(previewedFile()).toBe("/api/library/downloads/11/file");

    const event = pressArrow(document.body);

    expect(event.defaultPrevented).toBe(true);
    await waitFor(() => expect(previewedFile()).toBe("/api/library/downloads/12/file"));
  });

  it("leaves arrow keys to a focused video so it can seek", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(mediaRecords)));
    renderGallery();
    await waitFor(() => expect(screen.getByLabelText("预览视频 clip-a.mp4")).toBeTruthy());
    await userEvent.click(screen.getByLabelText("预览视频 clip-a.mp4"));
    const video = document.querySelector("[role=dialog] video");
    expect(video).not.toBeNull();

    const event = pressArrow(video!);

    expect(event.defaultPrevented).toBe(false);
    expect(previewedFile()).toBe("/api/library/downloads/11/file");
  });

  it("ignores arrow keys typed into text fields", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(mediaRecords)));
    renderGallery();
    await waitFor(() => expect(screen.getByLabelText("预览视频 clip-a.mp4")).toBeTruthy());
    await userEvent.click(screen.getByLabelText("预览视频 clip-a.mp4"));
    const input = document.createElement("input");
    document.body.appendChild(input);

    const event = pressArrow(input);

    expect(event.defaultPrevented).toBe(false);
    expect(previewedFile()).toBe("/api/library/downloads/11/file");
    input.remove();
  });
});

it("ignores arrow keys inside contenteditable regions", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(mediaRecords)));
  renderGallery();
  await waitFor(() => expect(screen.getByLabelText("预览视频 clip-a.mp4")).toBeTruthy());
  await userEvent.click(screen.getByLabelText("预览视频 clip-a.mp4"));
  const editor = document.createElement("div");
  editor.setAttribute("contenteditable", "true");
  const inner = document.createElement("span");
  editor.appendChild(inner);
  document.body.appendChild(editor);

  const event = pressArrow(inner);

  expect(event.defaultPrevented).toBe(false);
  expect(previewedFile()).toBe("/api/library/downloads/11/file");
  editor.remove();
});

it("does not get stuck on Applying filters when rangeError occurs after data loaded", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(records)));
  renderControlled();
  await screen.findByText("shared.jpg");

  await userEvent.click(screen.getByRole("button", { name: "文件体积（MiB）" }));
  fireEvent.change(screen.getByRole("spinbutton", { name: "最大体积" }), { target: { value: "1" } });
  fireEvent.change(screen.getByRole("spinbutton", { name: "最小体积" }), { target: { value: "2" } });

  expect(screen.getByText("最小体积不能大于最大体积")).toBeTruthy();
  expect(screen.queryByText("正在应用筛选...")).toBeNull();
});

it("recovers cross-page lightbox state when next page request fails", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const page = Number(requestParams(input).get("page") ?? "1");
    if (page === 2) throw new Error("网络故障");
    return pagedResponse([mediaRecords[0]], { page: 1, total: 61, totalPages: 2 });
  });
  vi.stubGlobal("fetch", fetchMock);
  renderControlled();

  await waitFor(() => expect(screen.getByLabelText("预览视频 clip-a.mp4")).toBeTruthy());
  await userEvent.click(screen.getByLabelText("预览视频 clip-a.mp4"));
  await userEvent.click(screen.getByRole("button", { name: "下一个媒体文件" }));

  await waitFor(() => expect(screen.queryByText("加载中...")).toBeNull());
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(screen.getByText("媒体库加载失败")).toBeTruthy();
});

it("sets no-referrer on remote twimg card thumbnails, encodes tweetId links, and forwards AbortSignal to users query", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/library/users") {
      return new Response(JSON.stringify({ items: [] }), { headers: { "Content-Type": "application/json" } });
    }
    return pagedResponse([{
      ...records[0],
      tweetId: "123&evil=1",
      previewUrl: "https://pbs.twimg.com/media/ABC.jpg",
    }]);
  });
  vi.stubGlobal("fetch", fetchMock);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(configQueryRoot, { offlineThumbnails: false });
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <GalleryPage />
      </TooltipProvider>
    </QueryClientProvider>,
  );

  const img = await screen.findByRole("img", { name: "shared.jpg" });
  expect(img.getAttribute("referrerpolicy")).toBe("no-referrer");
  fireEvent.error(img);
  expect(img.getAttribute("src")).toBe("/api/library/downloads/1/thumbnail");
  expect(img.hasAttribute("referrerpolicy")).toBe(false);
  fireEvent.error(img);
  expect(img.getAttribute("src")).toBe("/api/library/downloads/1/file");
  expect(img.hasAttribute("referrerpolicy")).toBe(false);

  const cardTweetLink = screen.getByRole("link", { name: "推文归档" });
  expect(cardTweetLink.getAttribute("href")).toBe("/tweets?id=123%26evil%3D1");

  await userEvent.click(screen.getByRole("button", { name: "查看图片 shared.jpg" }));
  const modalTweetLink = within(screen.getByRole("dialog")).getByRole("link", { name: "推文归档" });
  expect(modalTweetLink.getAttribute("href")).toBe("/tweets?id=123%26evil%3D1");
  await userEvent.keyboard("{Escape}");

  await userEvent.click(screen.getByRole("radio", { name: "按账号" }));
  await waitFor(() => {
    const usersCall = fetchMock.mock.calls.find(([req]) => String(req).includes("/api/library/users"));
    expect(usersCall).toBeTruthy();
    const [, init] = usersCall as [RequestInfo | URL, RequestInit?];
    expect(init?.signal).toBeInstanceOf(AbortSignal);
  });
});

it("staggers batch downloads and delays URL.revokeObjectURL by 60s instead of 0ms", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(mediaRecords)));
  const createURL = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:manifest");
  const revokeURL = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  const setTimeoutSpy = vi.spyOn(window, "setTimeout");
  try {
    renderControlled();
    await screen.findByText("clip-a.mp4");
    await userEvent.click(screen.getByRole("checkbox", { name: "选择本页" }));

    click.mockClear();
    await userEvent.click(screen.getByRole("button", { name: "批量下载" }));
    // First download fires immediately, second is staggered (150ms)
    expect(click).toHaveBeenCalledTimes(1);
    expect(setTimeoutSpy.mock.calls.some(([, delay]) => delay === 150)).toBe(true);

    setTimeoutSpy.mockClear();
    await userEvent.click(screen.getByRole("button", { name: "导出清单" }));
    expect(createURL).toHaveBeenCalledTimes(1);
    expect(revokeURL).not.toHaveBeenCalled();
    expect(setTimeoutSpy.mock.calls.some(([, delay]) => delay === 60_000)).toBe(true);
  } finally {
    setTimeoutSpy.mockRestore();
    click.mockRestore();
    createURL.mockRestore();
    revokeURL.mockRestore();
  }
});

it("supports Shift+Click range selection and click-to-zoom inside the lightbox", async () => {
  const threeRecords = [
    { ...records[0], id: 11, filePath: "/downloads/p1.jpg", fileUrl: "/api/library/downloads/11/file" },
    { ...records[0], id: 12, filePath: "/downloads/p2.jpg", fileUrl: "/api/library/downloads/12/file" },
    { ...records[0], id: 13, filePath: "/downloads/p3.jpg", fileUrl: "/api/library/downloads/13/file" },
  ];
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(threeRecords)));
  renderGallery();

  await screen.findByText("p1.jpg");
  const cb1 = screen.getByRole("checkbox", { name: "选择文件 p1.jpg" }) as HTMLInputElement;
  const cb2 = screen.getByRole("checkbox", { name: "选择文件 p2.jpg" }) as HTMLInputElement;
  const cb3 = screen.getByRole("checkbox", { name: "选择文件 p3.jpg" }) as HTMLInputElement;

  fireEvent.click(cb1);
  expect(cb1.checked).toBe(true);

  fireEvent.click(cb3, { shiftKey: true });
  expect(cb1.checked).toBe(true);
  expect(cb2.checked).toBe(true);
  expect(cb3.checked).toBe(true);

  await userEvent.click(screen.getByRole("button", { name: "查看图片 p1.jpg" }));
  const dialog = screen.getByRole("dialog");
  const previewImg = within(dialog).getByRole("img", { name: "p1.jpg" });
  const frame = previewImg.closest(".gallery-preview-frame")!;
  expect(frame.className).not.toContain("gallery-preview-frame-zoomed");

  await userEvent.click(previewImg);
  expect(frame.className).toContain("gallery-preview-frame-zoomed");

  await userEvent.click(previewImg);
  expect(frame.className).not.toContain("gallery-preview-frame-zoomed");
});

it("paginates and searches the By Account view and omits users list on subsequent media page flips", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/library/users") {
      const page = Number(url.searchParams.get("page") ?? "1");
      const search = (url.searchParams.get("search") ?? "").toLowerCase();
      const allUsers = [
        { screenName: "alice", displayName: "Alice", avatarUrl: "", mediaCount: 5, totalBytes: 500, latestAt: "2026-06-02T00:00:00Z" },
        { screenName: "bob", displayName: "Bob", avatarUrl: "", mediaCount: 2, totalBytes: 200, latestAt: "2026-06-01T00:00:00Z" },
      ].filter((u) => !search || u.screenName.includes(search) || u.displayName.toLowerCase().includes(search));
      const paged = search ? allUsers : page === 1 ? [allUsers[0]] : [allUsers[1]];
      return new Response(
        JSON.stringify({
          items: paged,
          pagination: { page, pageSize: 48, total: search ? allUsers.length : 96, totalPages: search ? 1 : 2 },
        }),
        { headers: { "Content-Type": "application/json" } },
      );
    }
    const page = Number(url.searchParams.get("page") ?? "1");
    const omitUsers = url.searchParams.get("omitUsers") === "1";
    return new Response(
      JSON.stringify({
        items: [records[0]],
        pagination: { page, pageSize: 60, total: 120, totalPages: 2 },
        counts: { all: 120, images: 120, videos: 0, gifs: 0 },
        users: omitUsers ? [] : [{ value: "alice", label: "Alice (@alice)" }],
        truncated: false,
      }),
      { headers: { "Content-Type": "application/json" } },
    );
  });
  vi.stubGlobal("fetch", fetchMock);
  renderControlled();

  await screen.findByText("shared.jpg");
  expect(requestParams(fetchMock.mock.calls[0][0]).get("omitUsers")).toBeNull();

  // Flip to page 2 -> should send omitUsers=1 once initial users are cached.
  await userEvent.click(screen.getByRole("button", { name: "第 2 页" }));
  await waitFor(() => {
    const page2Call = fetchMock.mock.calls.find(([req]) => {
      const p = requestParams(req);
      return p.get("page") === "2";
    });
    expect(page2Call).toBeTruthy();
    expect(requestParams(page2Call![0]).get("omitUsers")).toBe("1");
  });

  // Switch to By Account view -> requests paginated /api/library/users and supports pagination + search.
  await userEvent.click(screen.getByRole("radio", { name: "按账号" }));
  await screen.findByText("@alice");
  expect(screen.getAllByText("共 96 个账号").length).toBeGreaterThan(0);

  await userEvent.click(screen.getByRole("button", { name: "第 2 页" }));
  await screen.findByText("@bob");

  const searchInput = screen.getByRole("textbox", { name: "搜索账号或昵称..." });
  await userEvent.type(searchInput, "alice");
  await screen.findByText("@alice");
  await waitFor(() => {
    const searchCall = fetchMock.mock.calls.find(([req]) => String(req).includes("search=alice"));
    expect(searchCall).toBeTruthy();
  });
});

it("searches users from the Browse by user card without switching away from media", async () => {
  const allUsers = [
    { screenName: "alice", displayName: "Alice", avatarUrl: "", mediaCount: 5, totalBytes: 500, latestAt: "2026-06-02T00:00:00Z" },
    { screenName: "bob", displayName: "Bob", avatarUrl: "", mediaCount: 2, totalBytes: 200, latestAt: "2026-06-01T00:00:00Z" },
  ];
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/library/users") {
      const search = (url.searchParams.get("search") ?? "").toLowerCase();
      const items = allUsers.filter(item => !search || item.screenName.includes(search) || item.displayName.toLowerCase().includes(search));
      return new Response(
        JSON.stringify({ items, pagination: { page: 1, pageSize: 100, total: items.length, totalPages: 1 } }),
        { headers: { "Content-Type": "application/json" } },
      );
    }
    return pagedResponse([records[0]], {
      users: [{ value: "alice", label: "Alice (@alice)" }],
      total: 1,
    });
  });
  vi.stubGlobal("fetch", fetchMock);
  const { onFilterChange } = renderControlled();
  const user = userEvent.setup();
  const nav = within(screen.getByRole("complementary", { name: "媒体库用户导航" }));
  await nav.findByRole("button", { name: "Alice" });
  const searchInput = nav.getByRole("textbox", { name: "搜索用户..." });

  await user.type(searchInput, "@bob");
  const bobButton = await nav.findByRole("button", { name: "Bob" });
  await waitFor(() => {
    expect(fetchMock.mock.calls.some(([request]) => requestParams(request).get("search") === "bob")).toBe(true);
  });
  expect(onFilterChange).not.toHaveBeenCalled();
  await user.click(bobButton);
  expect(onFilterChange.mock.calls.at(-1)?.[0]).toMatchObject({ user: "bob", page: 1 });

  await user.clear(searchInput);
  await user.type(searchInput, "nobody");
  await nav.findByText("没有匹配的用户");
});

it("buffers gallery search input locally and updates thumbnails reactively when offlineThumbnails changes", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse([{ ...records[0], previewUrl: "https://pbs.twimg.com/media/ABC.jpg" }])));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(configQueryRoot, { offlineThumbnails: false });
  const onFilterChange = vi.fn();
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <GalleryPage filter={defaultGalleryFilter} onFilterChange={onFilterChange} />
      </TooltipProvider>
    </QueryClientProvider>,
  );

  const img = await screen.findByRole("img", { name: "shared.jpg" });
  expect(img.getAttribute("src")).toContain("pbs.twimg.com");

  // Reactive offlineThumbnails subscription switches img src immediately on cache update
  act(() => {
    client.setQueryData(configQueryRoot, { offlineThumbnails: true });
  });
  await waitFor(() => expect(img.getAttribute("src")).toBe("/api/library/downloads/1/thumbnail"));

  // Typing rapidly into search buffers locally without firing onFilterChange per keystroke
  const input = screen.getByRole("textbox", { name: "搜索文件名、推文 ID..." });
  fireEvent.change(input, { target: { value: "a" } });
  fireEvent.change(input, { target: { value: "ab" } });
  fireEvent.change(input, { target: { value: "abc" } });
  expect(onFilterChange).not.toHaveBeenCalled();

  await waitFor(() => {
    expect(onFilterChange).toHaveBeenCalledTimes(1);
    expect(onFilterChange).toHaveBeenCalledWith({ search: "abc", page: 1 }, { replace: true });
  });
});

it("supports customizing media cover size with the slider, persists it, and resets to default", async () => {
  localStorage.removeItem("gallery-cover-size");
  localStorage.removeItem("gallery-density");
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(records)));
  try {
    renderGallery();
    await screen.findByText("shared.jpg");

    const slider = screen.getByRole("slider", { name: "封面大小" });
    expect(slider.getAttribute("aria-valuemin")).toBe("120");
    expect(slider.getAttribute("aria-valuemax")).toBe("480");
    expect(slider.getAttribute("aria-valuenow")).toBe("224");
    const stream = document.querySelector<HTMLElement>(".gallery-media-stream")!;
    expect(stream.style.getPropertyValue("--gallery-cover-size")).toBe("224px");
    expect(stream.className).not.toContain("gallery-size-compact");

    // Step up with keyboard and verify CSS custom property + localStorage persistence
    fireEvent.keyDown(slider, { key: "ArrowRight" });
    expect(slider.getAttribute("aria-valuenow")).toBe("232");
    expect(stream.style.getPropertyValue("--gallery-cover-size")).toBe("232px");
    expect(localStorage.getItem("gallery-cover-size")).toBe("232");

    // Jump to minimum (compact threshold) and verify compact class + cross-view preservation
    fireEvent.keyDown(slider, { key: "Home" });
    expect(slider.getAttribute("aria-valuenow")).toBe("120");
    expect(stream.style.getPropertyValue("--gallery-cover-size")).toBe("120px");
    expect(stream.className).toContain("gallery-size-compact");

    const user = userEvent.setup();
    await user.click(screen.getByRole("radio", { name: "列表视图" }));
    expect(document.querySelector<HTMLElement>(".gallery-media-stream.gallery-list")?.style.getPropertyValue("--gallery-cover-size")).toBe("120px");
    await user.click(screen.getByRole("radio", { name: "网格视图" }));

    // Reset back to default 224px
    await user.click(screen.getByRole("button", { name: "恢复默认封面大小" }));
    expect(slider.getAttribute("aria-valuenow")).toBe("224");
    expect(document.querySelector<HTMLElement>(".gallery-media-stream")?.style.getPropertyValue("--gallery-cover-size")).toBe("224px");
    expect(localStorage.getItem("gallery-cover-size")).toBe("224");
  } finally {
    localStorage.removeItem("gallery-cover-size");
    localStorage.removeItem("gallery-density");
  }
});

it("restores saved cover size with clamping and migrates legacy compact density", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => pagedResponse(records)));
  try {
    // Legacy compact density migrates to 176px when gallery-cover-size is absent
    localStorage.removeItem("gallery-cover-size");
    localStorage.setItem("gallery-density", "compact");
    const first = renderGallery();
    await screen.findByText("shared.jpg");
    expect(screen.getByRole("slider", { name: "封面大小" }).getAttribute("aria-valuenow")).toBe("176");
    expect(document.querySelector<HTMLElement>(".gallery-media-stream")?.style.getPropertyValue("--gallery-cover-size")).toBe("176px");
    expect(document.querySelector<HTMLElement>(".gallery-media-stream")?.className).toContain("gallery-size-compact");
    first.unmount();

    // Out-of-range stored cover size is clamped to max 480px
    localStorage.setItem("gallery-cover-size", "999");
    renderGallery();
    await screen.findByText("shared.jpg");
    expect(screen.getByRole("slider", { name: "封面大小" }).getAttribute("aria-valuenow")).toBe("480");
    expect(document.querySelector<HTMLElement>(".gallery-media-stream")?.style.getPropertyValue("--gallery-cover-size")).toBe("480px");
  } finally {
    localStorage.removeItem("gallery-cover-size");
    localStorage.removeItem("gallery-density");
  }
});

it("debounces archive search requests in the media integrity view", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/archive/media") {
      return new Response(
        JSON.stringify({
          items: [],
          counts: { total: 0, downloaded: 0, missing: 0 },
          pagination: { page: 1, pageSize: 50, total: 0, totalPages: 1 },
        }),
        { headers: { "Content-Type": "application/json" } },
      );
    }
    return pagedResponse(records);
  });
  vi.stubGlobal("fetch", fetchMock);
  renderGallery();

  await screen.findByText("shared.jpg");
  const user = userEvent.setup();
  await user.click(screen.getByRole("radio", { name: "媒体完整性" }));
  await waitFor(() => {
    expect(fetchMock.mock.calls.some(([input]) => new URL(String(input), "http://localhost").pathname === "/api/archive/media")).toBe(true);
  });

  const archiveSearchInput = screen.getByRole("textbox", { name: "搜索推文 ID、作者或媒体地址" });
  fetchMock.mockClear();
  fireEvent.change(archiveSearchInput, { target: { value: "a" } });
  fireEvent.change(archiveSearchInput, { target: { value: "al" } });
  fireEvent.change(archiveSearchInput, { target: { value: "alice" } });

  expect(fetchMock.mock.calls.filter(([input]) => new URL(String(input), "http://localhost").pathname === "/api/archive/media")).toHaveLength(0);

  await waitFor(
    () => {
      const archiveCalls = fetchMock.mock.calls.filter(([input]) => new URL(String(input), "http://localhost").pathname === "/api/archive/media");
      expect(archiveCalls).toHaveLength(1);
      expect(requestParams(archiveCalls[0][0]).get("search")).toBe("alice");
    },
    { timeout: 15_000 },
  );
});

it("aborts in-flight media zip export on unmount", async () => {
  let exportSignal: AbortSignal | undefined;
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/export/media-zip") {
      exportSignal = init?.signal ?? undefined;
      return new Promise<Response>((_resolve, reject) => {
        exportSignal?.addEventListener("abort", () => {
          reject(new DOMException("The operation was aborted.", "AbortError"));
        });
      });
    }
    return pagedResponse(records);
  });
  vi.stubGlobal("fetch", fetchMock);
  const view = renderGallery();

  await screen.findByText("shared.jpg");
  const user = userEvent.setup();
  await user.click(screen.getByRole("checkbox", { name: "选择本页" }));
  await user.click(screen.getByRole("button", { name: "打包 ZIP" }));

  await waitFor(() => expect(exportSignal).toBeDefined());
  expect(exportSignal?.aborted).toBe(false);

  view.unmount();
  expect(exportSignal?.aborted).toBe(true);
});

it("sanitizes unsafe fileUrl/previewUrl/avatarUrl across cards, lightbox, downloadSelected, and UserCard", async () => {
  const unsafeItems: DownloadRecord[] = [
    {
      ...records[0],
      id: 51,
      filePath: "/downloads/registered.jpg",
      fileUrl: "javascript:alert(1)",
      previewUrl: "data:text/html,<script>alert(1)</script>",
    },
    {
      ...records[2],
      id: 0,
      filePath: "/downloads/orphan-unsafe.jpg",
      fileUrl: "//evil.example/payload.jpg",
      previewUrl: "javascript:alert(2)",
    },
    {
      ...mediaRecords[0],
      id: 52,
      filePath: "/downloads/clip-unsafe.mp4",
      fileUrl: "data:video/mp4,bad",
      previewUrl: "javascript:alert(3)",
    },
  ];
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/library/users") {
      return Response.json({
        items: [{
          screenName: "mallory",
          displayName: "Mallory",
          avatarUrl: "javascript:alert(9)",
          mediaCount: 1,
          totalBytes: 100,
          latestAt: "2026-09-01T00:00:00Z",
        }],
        pagination: { page: 1, pageSize: 48, total: 1, totalPages: 1 },
      });
    }
    return pagedResponse(unsafeItems);
  }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(configQueryRoot, { offlineThumbnails: false });
  const clickedHrefs: string[] = [];
  const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
    clickedHrefs.push(this.getAttribute("href") ?? "");
  });
  try {
    render(
      <QueryClientProvider client={client}>
        <TooltipProvider>
          <GalleryPage />
        </TooltipProvider>
      </QueryClientProvider>,
    );
    await screen.findByText("registered.jpg");

    // No rendered img may ever have an unsafe src
    for (const img of Array.from(document.querySelectorAll("img"))) {
      expect(img.getAttribute("src") ?? "").not.toMatch(/^(javascript:|data:|\/\/)/i);
    }

    // Registered items fall back to /api/library/downloads/:id/file; unsafe orphan omits download link
    const downloadLinks = screen.getAllByRole("link", { name: "下载原文件" });
    expect(downloadLinks.map((a) => a.getAttribute("href"))).toEqual([
      "/api/library/downloads/51/file",
      "/api/library/downloads/52/file",
    ]);

    // Lightbox uses sanitized fallback for registered item
    await userEvent.click(screen.getByRole("button", { name: "查看图片 registered.jpg" }));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.getByRole("img", { name: "registered.jpg" }).getAttribute("src")).toBe("/api/library/downloads/51/file");
    expect(dialog.getByRole("link", { name: "下载原文件" }).getAttribute("href")).toBe("/api/library/downloads/51/file");
    await userEvent.keyboard("{Escape}");

    // downloadSelected skips unsafe orphan (id === 0) and uses safe fallback for registered items
    await userEvent.click(screen.getByRole("checkbox", { name: "选择本页" }));
    await userEvent.click(screen.getByRole("button", { name: "批量下载" }));
    expect(clickedHrefs).toEqual(["/api/library/downloads/51/file"]);

    // UserCard blocks unsafe javascript: avatarUrl and falls back to initial
    await userEvent.click(screen.getByRole("radio", { name: "按账号" }));
    await screen.findByText("@mallory");
    expect(document.querySelector(".gallery-user-card img")).toBeNull();
  } finally {
    clickSpy.mockRestore();
  }
});

it("fails closed for offlineThumbnails while config is pending and omits remote UserCard avatars", async () => {
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/library/users") {
      return Response.json({
        items: [{
          screenName: "alice",
          displayName: "Alice",
          avatarUrl: "https://pbs.twimg.com/profile_images/alice.jpg",
          mediaCount: 1,
          totalBytes: 100,
          latestAt: "2026-09-01T00:00:00Z",
        }],
        pagination: { page: 1, pageSize: 48, total: 1, totalPages: 1 },
      });
    }
    return pagedResponse([{ ...records[0], previewUrl: "https://pbs.twimg.com/media/ABC.jpg" }]);
  }));
  // Config is NOT seeded (pending state) -> must fail closed (offlineThumbnails = true)
  renderGallery();

  const img = await screen.findByRole("img", { name: "shared.jpg" });
  expect(img.getAttribute("src")).toBe("/api/library/downloads/1/thumbnail");

  await userEvent.click(screen.getByRole("radio", { name: "按账号" }));
  await screen.findByText("@alice");
  const avatar = document.querySelector<HTMLImageElement>(".gallery-user-card-avatar");
  expect(avatar?.getAttribute("src")).toBe("/api/avatars/alice");
  fireEvent.error(avatar!);
  // Must NOT fall back to https://pbs.twimg.com/profile_images/alice.jpg
  expect(document.querySelector(".gallery-user-card img")).toBeNull();
});

it("drives libraryQuery directly from filter.search without spurious page=2 or stale-search requests", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const params = requestParams(input);
    return pagedResponse(records, { page: Number(params.get("page") ?? "1"), total: 121, totalPages: 3 });
  });
  vi.stubGlobal("fetch", fetchMock);
  renderControlled({ page: 2 });
  await screen.findByText("shared.jpg");
  fetchMock.mockClear();

  const searchInput = screen.getByRole("textbox", { name: "搜索文件名、推文 ID..." });
  fireEvent.change(searchInput, { target: { value: "shared" } });

  await waitFor(() => {
    expect(fetchMock.mock.calls.some(([req]) => requestParams(req).get("search") === "shared")).toBe(true);
  });
  const searchCalls = fetchMock.mock.calls.map(([req]) => ({
    page: requestParams(req).get("page"),
    search: requestParams(req).get("search") ?? "",
  }));
  expect(searchCalls.some((call) => call.page === "2" && call.search === "shared")).toBe(false);
  expect(searchCalls).toEqual([{ page: "1", search: "shared" }]);
});

it("scopes Shift+Click capture to checkbox wrapper, warns on mixed ZIP export, clears stale cachedUserOptions, and invalidates archivedMediaQueryRoot on delete", async () => {
  const threeRecords: DownloadRecord[] = [
    { ...records[0], id: 11, filePath: "/downloads/p1.jpg", fileUrl: "/api/library/downloads/11/file" },
    { ...records[0], id: 12, filePath: "/downloads/p2.jpg", fileUrl: "/api/library/downloads/12/file" },
    { ...records[0], id: 0, filePath: "/downloads/p3-orphan.jpg", fileUrl: "/api/library/file?path=%2Fdownloads%2Fp3-orphan.jpg" },
  ];
  let currentUsers = [{ value: "alice", label: "Alice (@alice)" }];
  let currentItems = threeRecords;
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/export/media-zip") {
      return new Response(new Blob(["zip"]), { status: 200 });
    }
    if (url.pathname === "/api/library/downloads/11" && init?.method === "DELETE") {
      currentItems = currentItems.filter((item) => item.id !== 11);
      currentUsers = [];
      return Response.json({ deletedRecords: 1, deletedFiles: 0, skippedFiles: 0 });
    }
    return pagedResponse(currentItems, { users: url.searchParams.get("omitUsers") === "1" ? [] : currentUsers });
  }));
  const createURL = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:zip");
  const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  try {
    const { client } = renderControlled();
    client.setQueryData(archivedMediaQueryRoot, { items: [] });

    await screen.findByText("p1.jpg");
    const nav = within(screen.getByRole("complementary", { name: "媒体库用户导航" }));
    expect(nav.getByRole("button", { name: "Alice" })).toBeTruthy();

    // Shift-clicking the card body (outside checkbox wrapper) must NOT leak shift state into next plain click
    const cb1 = screen.getByRole("checkbox", { name: "选择文件 p1.jpg" }) as HTMLInputElement;
    const cb2 = screen.getByRole("checkbox", { name: "选择文件 p2.jpg" }) as HTMLInputElement;
    const cb3 = screen.getByRole("checkbox", { name: "选择文件 p3-orphan.jpg" }) as HTMLInputElement;
    fireEvent.click(cb1);
    expect(cb1.checked).toBe(true);
    fireEvent.click(screen.getByText("p3-orphan.jpg"), { shiftKey: true });
    fireEvent.click(cb3);
    expect(cb2.checked).toBe(false);
    expect(cb3.checked).toBe(true);

    // Mixed ZIP export (id=11 + id=0) succeeds and warns about 1 omitted unregistered file
    await userEvent.click(screen.getByRole("button", { name: "打包 ZIP" }));
    await screen.findByText("已忽略 1 个未登记文件，其余文件已开始打包下载");

    // SPA link in card uses pushState without full navigation
    const tweetLink = screen.getAllByRole("link", { name: "推文归档" })[0];
    const clickEvent = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
    tweetLink.dispatchEvent(clickEvent);
    expect(clickEvent.defaultPrevented).toBe(true);

    // Deleting a media item invalidates archivedMediaQueryRoot and non-omitUsers response with users: [] clears cachedUserOptions
    const cardHeading = screen.getByText("p1.jpg").closest<HTMLElement>(".gallery-card-heading")!;
    await userEvent.click(within(cardHeading).getByRole("button", { name: "删除媒体" }));
    const dialog = within(await screen.findByRole("dialog", { name: "删除媒体" }));
    await userEvent.click(dialog.getByRole("radio", { name: "保留关联推文的本地归档" }));
    await userEvent.click(dialog.getByRole("button", { name: "确认删除" }));
    await waitFor(() => expect(screen.queryByText("p1.jpg")).toBeNull());
    expect(client.getQueryState(archivedMediaQueryRoot)?.isInvalidated).toBe(true);
    await waitFor(() => expect(nav.queryByRole("button", { name: "Alice" })).toBeNull());
  } finally {
    clickSpy.mockRestore();
    createURL.mockRestore();
  }
});
