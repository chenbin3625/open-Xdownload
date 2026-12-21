// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { renderWithProviders, screen } from "../test/render";
import { batchDeleteTweets, batchDeleteTweetsByFilter, deleteTweet, getTweetAuthors, getTweetMonths, getTweetProgress, getTweets, getTweetThread, retryTweetMedia, setTweetStar, tweetsFeedQueryRoot, tweetsQueryKey, type ArchivedTweet, type TweetPage } from "../lib/archive";
import { api, archivedMediaQueryRoot, libraryUsersQueryRoot, type Job } from "../lib/api";
import { TweetsPage } from "./TweetsPage";

vi.mock("../lib/archive", async original => ({ ...await original<typeof import("../lib/archive")>(), batchDeleteTweets: vi.fn(), batchDeleteTweetsByFilter: vi.fn(), deleteTweet: vi.fn(), getTweetAuthors: vi.fn(), getTweetMonths: vi.fn(), getTweets: vi.fn(), getTweetProgress: vi.fn(), getTweetThread: vi.fn(), retryTweetMedia: vi.fn(), setTweetStar: vi.fn() }));
vi.mock("../lib/api", async original => ({ ...await original<typeof import("../lib/api")>(), api: vi.fn() }));

const tweet: ArchivedTweet = {
  id: "123", url: "https://x.com/alice/status/123", text: "Long archived body ".repeat(90),
  author: { id: "42", name: "Alice", screenName: "alice" }, createdAt: "2026-11-10T12:00:00Z",
  media: [{ id: "photo", type: "photo", url: "https://pbs.twimg.com/photo.jpg", previewUrl: "", bestUrl: "", variants: [] }],
  downloads: [{ id: 7, jobId: 9, tweetId: "123", mediaUrl: "https://pbs.twimg.com/photo.jpg", filePath: "asset:photo/photo.jpg", fileUrl: "/api/assets/original", assetUrls: { thumbnail: "/api/assets/thumbnail" }, bytes: 20, createdAt: "2026-11-10T12:00:00Z" }],
  jobIds: [9], bodyStatus: "completed", mediaStatus: "partial", mediaError: "One video failed",
  archivedAt: "2026-11-11T00:00:00Z", quotedTweetId: "122",
  related: [{ id: "122", url: "https://x.com/bob/status/122", author: { id: "43", name: "Bob", screenName: "bob" }, text: "Quoted text available offline", createdAt: "2026-11-09T00:00:00Z", media: [] }],
};
const job: Job = { id: 9, kind: "tweet_link", status: "completed_with_errors", input: tweet.url, title: "Alice archive", archiveMode: "both", progress: 1, message: "One media failed", createdAt: "2026-11-11T00:00:00Z", updatedAt: "2026-11-11T00:00:00Z" };

// jsdom 没有布局：clientHeight/offsetHeight 恒为 0，虚拟列表会认为视口为空而一条都不渲染。
// 这里给文档滚动容器一个 800px 视口、每张卡片 200px 高，并让 scrollTo 真正改写 scrollTop、派发 scroll 事件。
const VIEWPORT_HEIGHT = 800;
const ROW_HEIGHT = 200;
const layoutSpies: Array<{ mockRestore: () => void }> = [];
function stubLayout() {
  const clientHeight = Object.getOwnPropertyDescriptor(Element.prototype, "clientHeight")!;
  const offsetHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight")!;
  layoutSpies.push(
    vi.spyOn(Element.prototype, "clientHeight", "get").mockImplementation(function (this: Element) {
      return this === document.documentElement ? VIEWPORT_HEIGHT : clientHeight.get!.call(this);
    }),
    vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockImplementation(function (this: HTMLElement) {
      return this.classList.contains("tweet-virtual-row") ? ROW_HEIGHT : offsetHeight.get!.call(this);
    }),
  );
  Element.prototype.scrollTo = function (this: Element, options?: ScrollToOptions | number) {
    const top = typeof options === "number" ? options : options?.top ?? this.scrollTop;
    this.scrollTop = top;
    // 与浏览器一致：文档滚动的 scroll 事件派发在 document 上并冒泡到 window。
    (this === document.documentElement ? document : this).dispatchEvent(new Event("scroll", { bubbles: this === document.documentElement }));
  } as Element["scrollTo"];
}
function scrollTimeline(top: number) {
  act(() => { document.documentElement.scrollTo({ top }); });
}

function renderArchive() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithProviders(<QueryClientProvider client={client}><TweetsPage /></QueryClientProvider>);
}

afterEach(() => {
  while (layoutSpies.length) layoutSpies.pop()!.mockRestore();
  document.documentElement.scrollTop = 0;
});

beforeEach(() => {
  vi.clearAllMocks(); window.history.replaceState(null, "", "/tweets");
  stubLayout();
  vi.mocked(getTweets).mockImplementation(async query => ({ items: [tweet], pagination: { page: Number(query.get("page") ?? 1), pageSize: 20, total: 40, totalPages: 2 } }));
  vi.mocked(getTweetMonths).mockResolvedValue([{ month: "2026-11", count: 40 }]);
  vi.mocked(getTweetAuthors).mockResolvedValue([{ value: "alice", label: "Alice" }, { value: "bob", label: "Bob" }]);
  vi.mocked(getTweetProgress).mockResolvedValue({ items: [{ userId: "42", lastId: "123", headId: "123", cursor: "resume", status: "interrupted", error: "", count: 12, updatedAt: "2026-11-11T00:00:00Z" }] });
  vi.mocked(retryTweetMedia).mockResolvedValue(job);
  vi.mocked(deleteTweet).mockResolvedValue({ deletedRecords: 1, deletedFiles: 0, skippedFiles: 0 });
  vi.mocked(batchDeleteTweets).mockResolvedValue({ deletedRecords: 2, deletedFiles: 1, skippedFiles: 0 });
  vi.mocked(batchDeleteTweetsByFilter).mockResolvedValue({ deletedRecords: 40, deletedFiles: 5, skippedFiles: 0 });
  vi.mocked(api).mockResolvedValue(job);
});

it("loads the first tweets before requesting months and authors", async () => {
  let finishFeed!: () => void;
  const feedReady = new Promise<void>(resolve => { finishFeed = resolve; });
  vi.mocked(getTweets).mockImplementation(async () => {
    await feedReady;
    return { items: [tweet], pagination: { page: 1, pageSize: 30, total: 1, totalPages: 1 } };
  });
  renderArchive();

  await waitFor(() => expect(getTweets).toHaveBeenCalledTimes(1));
  expect(getTweetMonths).not.toHaveBeenCalled();
  expect(getTweetAuthors).not.toHaveBeenCalled();

  finishFeed();
  await screen.findByText("Quoted text available offline");
  await waitFor(() => {
    expect(getTweetMonths).toHaveBeenCalledTimes(1);
    expect(getTweetAuthors).toHaveBeenCalledTimes(1);
  });
});

it("renders legacy records whose array fields are missing instead of crashing", async () => {
  vi.mocked(getTweets).mockResolvedValue({
    items: [{
      ...tweet,
      media: null as unknown as ArchivedTweet["media"],
      downloads: null as unknown as ArchivedTweet["downloads"],
      jobIds: null as unknown as ArchivedTweet["jobIds"],
    }],
    pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
  });
  renderArchive();
  const body = await screen.findByText(tweet.text, { collapseWhitespace: false, trim: false });
  expect(body.textContent).toBe(tweet.text);
});

it("keeps the full body and available relations when media fails, with local previews and independent retry", async () => {
  const user = userEvent.setup(); renderArchive();
  const body = await screen.findByText(tweet.text, { collapseWhitespace: false, trim: false });
  expect(body.textContent).toBe(tweet.text);
  expect(screen.getByText("Quoted text available offline")).toBeTruthy();
  expect(screen.getByText("One video failed")).toBeTruthy();
  expect(screen.queryByText("媒体部分归档")).toBeNull();
  expect(screen.queryByText("正文已归档")).toBeNull();
  expect(screen.queryByRole("button", { name: "#9" })).toBeNull();
  const image = screen.getByRole("img", { name: "alice · 123" });
  expect(image.getAttribute("src")).toBe("/api/assets/thumbnail");
  await user.click(screen.getByRole("button", { name: /查看图片.*alice.*123.*7/ }));
  expect(within(screen.getByRole("dialog")).getByRole("img", { name: "@alice · 123" }).getAttribute("src")).toBe("/api/assets/original");
  fireEvent.keyDown(document, { key: "Escape", keyCode: 27 });
  await user.click(screen.getByRole("button", { name: "重试媒体" }));
  await waitFor(() => expect(retryTweetMedia).toHaveBeenCalledWith("123", expect.anything()));
  expect(body.textContent).toBe(tweet.text);
});

it("does not render the removed media table, export/subscribe or tags/collections controls", async () => {
  vi.mocked(getTweets).mockResolvedValue({
    items: [tweet],
    pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
  });
  window.history.replaceState(null, "", "/tweets?tagId=7&collectionId=3&author=alice");
  renderArchive();
  await screen.findByText("Quoted text available offline");

  expect(screen.queryByRole("button", { name: "媒体状态表格" })).toBeNull();
  expect(screen.queryByRole("button", { name: "导出与订阅" })).toBeNull();
  expect(screen.queryByRole("button", { name: "标签与合集" })).toBeNull();
  expect(screen.queryByRole("button", { name: "标签/合集" })).toBeNull();
  expect(screen.queryByRole("button", { name: "设置标签与合集" })).toBeNull();

  const initial = vi.mocked(getTweets).mock.calls[0][0];
  expect(initial.get("tagId")).toBeNull();
  expect(initial.get("collectionId")).toBeNull();
  expect(initial.get("author")).toBe("alice");
});

it("defaults to all authors with newest first and supports reversing the timeline", async () => {
  const user = userEvent.setup(); renderArchive();
  await screen.findByText("Quoted text available offline");
  expect(vi.mocked(getTweets).mock.calls[0][0].get("author")).toBeNull();
  expect(vi.mocked(getTweets).mock.calls[0][0].get("sort")).toBe("desc");
  await user.click(screen.getByRole("combobox", { name: "排序顺序" }));
  await user.click(screen.getByRole("option", { name: "最早发布优先" }));
  await waitFor(() => expect(vi.mocked(getTweets).mock.calls.at(-1)?.[0].get("sort")).toBe("asc"));
  expect(screen.getByRole("button", { name: "发布时间" })).toBeTruthy();
  expect(screen.queryByText("同步进度")).toBeNull();
});

it("在作者导航中显示全部作者，搜索正文时高亮命中并切换预览媒体", async () => {
  const second = { ...tweet.downloads[0], id: 8, filePath: "asset:photo/second.jpg", fileUrl: "/api/assets/second" };
  vi.mocked(getTweets).mockResolvedValue({
    items: [{ ...tweet, text: "Offline note and offline update", downloads: [tweet.downloads[0], second] }],
    pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
  });
  const user = userEvent.setup(); renderArchive();
  await screen.findByText("Offline note and offline update");
  const nav = within(screen.getByRole("complementary", { name: "推文库用户导航" }));
  await nav.findByRole("button", { name: "Bob" });
  await user.type(screen.getByRole("textbox", { name: "搜索正文" }), "offline");
  await waitFor(() => expect(document.querySelectorAll(".tweet-body mark").length).toBe(3));
  await user.click(screen.getByRole("button", { name: /查看图片.*alice.*123.*7/ }));
  await user.click(screen.getByRole("button", { name: "下一个媒体" }));
  expect(within(screen.getByRole("dialog")).getByRole("img", { name: "@alice · 123" }).getAttribute("src")).toBe("/api/assets/second");
  expect(screen.getByRole("link", { name: "定位媒体库" }).getAttribute("href")).toContain("second.jpg");
});

it("persists search and author in the URL, drops legacy page params and restores browser navigation", async () => {
  window.history.replaceState(null, "", "/tweets?author=alice&from=2026-11-01&mediaType=text&page=2&pageSize=50");
  const user = userEvent.setup(); renderArchive();
  await screen.findByText("Quoted text available offline");
  const initial = vi.mocked(getTweets).mock.calls[0][0];
  expect(initial.get("author")).toBe("alice"); expect(initial.get("from")).toBe("2026-11-01"); expect(initial.get("mediaType")).toBe("text");
  // 游标模式：第一页发空 cursor，固定 30 条一页，不再带页码。
  expect(initial.get("cursor")).toBe(""); expect(initial.get("pageSize")).toBe("30"); expect(initial.get("page")).toBeNull();
  expect(screen.queryByRole("button", { name: "第 2 页" })).toBeNull();
  await user.type(screen.getByRole("textbox", { name: "搜索正文" }), "offline");
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("search")).toBe("offline"));
  expect(new URLSearchParams(window.location.search).get("page")).toBeNull();
  expect(new URLSearchParams(window.location.search).get("pageSize")).toBeNull();
  act(() => { window.history.replaceState(null, "", "/tweets?author=bob&search=restored"); window.dispatchEvent(new PopStateEvent("popstate")); });
  await waitFor(() => expect((screen.getByRole("textbox", { name: "搜索正文" }) as HTMLInputElement).value).toBe("restored"));
  expect(screen.queryByPlaceholderText("所有用户")).toBeNull();
  await waitFor(() => expect(vi.mocked(getTweets).mock.calls.at(-1)?.[0].get("author")).toBe("bob"));
});

it("filters a chosen date range using API-compatible calendar dates and clears it", async () => {
  window.history.replaceState(null, "", "/tweets?from=2026-11-01&to=2026-11-30&page=2");
  const user = userEvent.setup(); renderArchive();
  await screen.findByText("Quoted text available offline");
  await user.click(screen.getByRole("button", { name: "发布时间" }));
  await user.click(await screen.findByRole("gridcell", { name: "2026-11-02" }));
  await user.click(screen.getByRole("gridcell", { name: "2026-11-10" }));
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("from")).toBe("2026-11-02"));
  expect(new URLSearchParams(window.location.search).get("to")).toBe("2026-11-10");
  expect(new URLSearchParams(window.location.search).get("page")).toBeNull();
  await user.click(screen.getByRole("button", { name: "清除筛选" }));
  await waitFor(() => expect(vi.mocked(getTweets).mock.calls.at(-1)?.[0].get("from")).toBeNull());
});

it("keeps the selected date when navigating authors and resets the page", async () => {
  window.history.replaceState(null, "", "/tweets?from=2026-11-10&to=2026-11-10&page=2");
  const user = userEvent.setup();
  renderArchive();
  const nav = within(screen.getByRole("complementary", { name: "推文库用户导航" }));
  expect(screen.queryByPlaceholderText("所有用户")).toBeNull();
  await user.click(await nav.findByRole("button", { name: "Bob" }));
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("author")).toBe("bob"));
  expect(new URLSearchParams(window.location.search).get("from")).toBe("2026-11-10");
  expect(new URLSearchParams(window.location.search).get("page")).toBeNull();
  await user.click(nav.getByRole("button", { name: "全部用户" }));
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("author")).toBeNull());
});

it("jumps to a year/month from the time navigation without changing the filters", async () => {
  // 第一页：2026-03 的 30 条；向后翻页游标 "older"。跳到 2025-12 时后端从该月开始返回。
  const march = Array.from({ length: 30 }, (_, index) => ({ ...tweet, id: `m3-${index}`, text: `March tweet ${index}`, createdAt: `2026-03-${String(28 - (index % 28)).padStart(2, "0")}T12:00:00Z`, related: [], downloads: [], media: [] }));
  const december = Array.from({ length: 3 }, (_, index) => ({ ...tweet, id: `d12-${index}`, text: `December tweet ${index}`, createdAt: `2025-12-${String(20 - index).padStart(2, "0")}T12:00:00Z`, related: [], downloads: [], media: [] }));
  vi.mocked(getTweetMonths).mockResolvedValue([{ month: "2026-03", count: 30 }, { month: "2026-01", count: 4 }, { month: "2025-12", count: 3 }]);
  vi.mocked(getTweets).mockImplementation(async query => {
    if (query.get("at") === "2025-12") return { items: december, pagination: { page: 1, pageSize: 30, total: 0, totalPages: 0 }, hasMore: false };
    if (query.get("cursor") === "older") return new Promise(() => {});
    return { items: march, pagination: { page: 1, pageSize: 30, total: 37, totalPages: 2 }, nextCursor: "older", hasMore: true };
  });
  window.history.replaceState(null, "", "/tweets?author=alice");
  const user = userEvent.setup();
  renderArchive();
  const nav = await screen.findByRole("navigation", { name: "时间导航" });
  await screen.findByText("March tweet 0");
  // 导航按当前筛选条件请求（与排序无关），并高亮当前所在年月。
  expect(vi.mocked(getTweetMonths).mock.calls.at(-1)?.[0].get("author")).toBe("alice");
  expect(vi.mocked(getTweetMonths).mock.calls.at(-1)?.[0].get("sort")).toBeNull();
  await waitFor(() => expect(within(nav).getByRole("button", { current: true }).getAttribute("aria-label")).toContain("2026"));
  expect(within(nav).getByRole("button", { name: "2026" }).getAttribute("aria-expanded")).toBe("true");
  expect(within(nav).getByRole("button", { name: "2025" }).getAttribute("aria-expanded")).toBe("false");

  // 未加载的年份：从该年最新的月份开始加载，不写入 from/to 筛选。
  await user.click(within(nav).getByRole("button", { name: "2025" }));
  await screen.findByText("December tweet 0");
  const jumpQuery = vi.mocked(getTweets).mock.calls.find(([query]) => query.get("at") === "2025-12")![0];
  expect(jumpQuery.get("cursor")).toBe("");
  expect(jumpQuery.get("author")).toBe("alice");
  const params = new URLSearchParams(window.location.search);
  expect(params.get("from")).toBeNull();
  expect(params.get("to")).toBeNull();
  expect(params.get("author")).toBe("alice");
  expect(screen.queryByText("March tweet 0")).toBeNull();
  expect(screen.getByText(/正在查看 .*2025.* 及之前的推文/)).toBeTruthy();
  await waitFor(() => expect(within(nav).getByRole("button", { name: "2025" }).getAttribute("aria-expanded")).toBe("true"));

  // 回到最新：时间线回到第一页，提示条消失。
  await user.click(screen.getByRole("button", { name: "回到最新" }));
  await screen.findByText("March tweet 0");
  expect(screen.queryByText(/正在查看/)).toBeNull();
});

it("scrolls within the loaded timeline when the month is already loaded", async () => {
  const items = [
    ...Array.from({ length: 6 }, (_, index) => ({ ...tweet, id: `n-${index}`, text: `November tweet ${index}`, createdAt: "2026-11-10T12:00:00Z", related: [], downloads: [], media: [] })),
    ...Array.from({ length: 6 }, (_, index) => ({ ...tweet, id: `o-${index}`, text: `October tweet ${index}`, createdAt: "2026-10-10T12:00:00Z", related: [], downloads: [], media: [] })),
  ];
  vi.mocked(getTweetMonths).mockResolvedValue([{ month: "2026-11", count: 6 }, { month: "2026-10", count: 6 }]);
  vi.mocked(getTweets).mockResolvedValue({ items, pagination: { page: 1, pageSize: 30, total: 12, totalPages: 1 }, hasMore: false });
  // jsdom 的 scrollHeight 恒为 0，虚拟器会把滚动目标钳到 0；按 12 张卡片给文档一个可滚动高度。
  const scrollHeight = Object.getOwnPropertyDescriptor(Element.prototype, "scrollHeight")!;
  layoutSpies.push(vi.spyOn(Element.prototype, "scrollHeight", "get").mockImplementation(function (this: Element) {
    return this === document.documentElement ? 12 * ROW_HEIGHT + VIEWPORT_HEIGHT : scrollHeight.get!.call(this);
  }));
  const user = userEvent.setup();
  renderArchive();
  const nav = await screen.findByRole("navigation", { name: "时间导航" });
  await screen.findByText("November tweet 0");
  const callsBefore = vi.mocked(getTweets).mock.calls.length;
  await user.click(within(nav).getByRole("button", { name: /2026.*10.*6/ }));
  // 未渲染的行按估算高度计算偏移，jsdom 里不会像浏览器那样边滚边测量修正，只断言确实滚过了 11 月的卡片。
  await waitFor(() => expect(document.documentElement.scrollTop).toBeGreaterThan(5 * ROW_HEIGHT - 300));
  expect(vi.mocked(getTweets).mock.calls.length).toBe(callsBefore);
  await waitFor(() => expect(within(nav).getByRole("button", { current: true }).getAttribute("aria-label")).toMatch(/10/));
  expect(new URLSearchParams(window.location.search).get("from")).toBeNull();
});

it("disables month jumps when sorted by engagement", async () => {
  window.history.replaceState(null, "", "/tweets?sort=likes_desc");
  renderArchive();
  const nav = await screen.findByRole("navigation", { name: "时间导航" });
  expect(within(nav).getByText("按发布时间排序时可用")).toBeTruthy();
  expect(within(nav).queryAllByRole("button")).toHaveLength(0);
  expect(getTweetMonths).not.toHaveBeenCalled();
});

it("filters reposts and restores and clears the filter through the URL", async () => {
  window.history.replaceState(null, "", "/tweets?page=2");
  const user = userEvent.setup(); renderArchive();
  await screen.findByText("Quoted text available offline");
  await user.click(screen.getByRole("radio", { name: "隐藏转推" }));
  await waitFor(() => expect(vi.mocked(getTweets).mock.calls.at(-1)?.[0].get("retweets")).toBe("exclude"));
  expect(new URLSearchParams(window.location.search).get("page")).toBeNull();
  await user.click(screen.getByRole("radio", { name: "仅转推" }));
  await waitFor(() => expect(vi.mocked(getTweets).mock.calls.at(-1)?.[0].get("retweets")).toBe("only"));
  act(() => { window.history.replaceState(null, "", "/tweets?retweets=exclude"); window.dispatchEvent(new PopStateEvent("popstate")); });
  await waitFor(() => expect((screen.getByRole("radio", { name: "隐藏转推" }) as HTMLInputElement).checked).toBe(true));
  await user.click(screen.getByRole("button", { name: "清除筛选" }));
  // 回到首次加载过的"全部推文"：命中已缓存的时间线，不必再请求。
  await waitFor(() => expect((screen.getByRole("radio", { name: "全部推文" }) as HTMLInputElement).checked).toBe(true));
  expect(new URLSearchParams(window.location.search).get("retweets")).toBeNull();
  expect(screen.getByText("Quoted text available offline")).toBeTruthy();
});

it("shows reposted text once while preserving the source and other related tweets", async () => {
  const original = { ...tweet.related![0], text: "Original reposted text" };
  vi.mocked(getTweets).mockResolvedValue({ items: [{ ...tweet, text: "RT @bob: Original reposted text", retweetedTweetId: original.id, related: [original, { ...original, id: "121", text: "Additional quoted context" }] }], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } });
  renderArchive();
  expect(await screen.findByText("Original reposted text")).toBeTruthy();
  expect(screen.queryByText("RT @bob: Original reposted text")).toBeNull();
  expect(screen.getByText("Additional quoted context")).toBeTruthy();
  expect(screen.getByText("@alice 转推了").closest("a")?.getAttribute("href")).toBe("/tweets?id=122");
});

it("expands clipped text, keeps the chosen layout in the URL and drops the legacy page param", async () => {
  const scrollHeight = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(200);
  const clientHeight = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(80);
  try {
    window.history.replaceState(null, "", "/tweets?page=2");
    const user = userEvent.setup(); renderArchive();
    const expand = (await screen.findAllByRole("button", { name: "展开全文" }))[0];
    expect((screen.getByRole("radio", { name: "全部推文" }) as HTMLInputElement).checked).toBe(true);
    expect(expand.getAttribute("aria-expanded")).toBe("false");
    await user.click(expand);
    expect(screen.getByRole("button", { name: "收起全文" }).getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByText(tweet.text, { collapseWhitespace: false, trim: false }).textContent).toBe(tweet.text);
    await user.click(screen.getByRole("radio", { name: "舒适" }));
    expect(new URLSearchParams(window.location.search).get("view")).toBe("comfortable");
    expect(new URLSearchParams(window.location.search).get("page")).toBeNull();
    expect((screen.getByRole("radio", { name: "全部推文" }) as HTMLInputElement).checked).toBe(true);
    expect(screen.queryByRole("button", { name: "收起全文" })).toBeNull();
  } finally {
    scrollHeight.mockRestore(); clientHeight.mockRestore();
  }
});

it.each(["completed", "not_requested"])("does not offer media retry for %s", async mediaStatus => {
  vi.mocked(getTweets).mockResolvedValue({ items: [{ ...tweet, mediaStatus }], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } });
  renderArchive();
  await screen.findByText("Quoted text available offline");
  expect(screen.queryByRole("button", { name: "重试媒体" })).toBeNull();
});

it("keeps canceled pending media retryable and disables the command while queuing", async () => {
  vi.mocked(getTweets).mockResolvedValue({ items: [{ ...tweet, mediaStatus: "pending" }], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } });
  let finish!: (value: Job) => void;
  vi.mocked(retryTweetMedia).mockReturnValue(new Promise(resolve => { finish = resolve; }));
  const user = userEvent.setup(); renderArchive();
  const button = await screen.findByRole("button", { name: "重试媒体" });
  await user.click(button);
  await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(true));
  await user.click(button);
  expect(retryTweetMedia).toHaveBeenCalledTimes(1);
  await act(async () => { finish(job); });
});

it("does not label pure-text archives as missing media", async () => {
  vi.mocked(getTweets).mockResolvedValue({ items: [{ ...tweet, media: [], downloads: [], mediaStatus: "not_requested" }], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } });
  renderArchive();
  await screen.findByText("Quoted text available offline");
  expect(screen.queryByText("媒体尚未归档")).toBeNull();
  expect(screen.queryByRole("button", { name: "重试媒体" })).toBeNull();
});

it.each(["m4v", "ogv"])("plays archived .%s media as video with a remote poster fallback", async extension => {
  vi.mocked(getTweets).mockResolvedValue({ items: [{ ...tweet, downloads: [{ ...tweet.downloads[0], filePath: `asset:video/clip.${extension}`, fileUrl: "/api/assets/video", assetUrls: {} }] }], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } });
  renderArchive();
  await screen.findByText(tweet.text, { collapseWhitespace: false, trim: false });
  await userEvent.setup().click(screen.getByRole("button", { name: /播放视频/ }));
  const video = document.querySelector("video");
  expect(video?.getAttribute("src")).toBe("/api/assets/video");
  expect(video?.getAttribute("poster")).toBe("/api/library/downloads/7/preview");
  expect(screen.getByRole("img", { name: "alice · 123" }).getAttribute("src")).toBe("/api/library/downloads/7/preview");
});

it("renders X-style entities and an embedded quote card without changing the archived text", async () => {
  const text = "Hello @bob https://t.co/x #archive";
  vi.mocked(getTweets).mockResolvedValue({ items: [{ ...tweet, text }], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } });
  const { container } = renderArchive();
  await screen.findByText("Quoted text available offline");
  const body = container.querySelector(".tweet-body") as HTMLElement;
  expect(body.textContent).toBe(text);
  expect(within(body).getByRole("link", { name: "@bob" }).getAttribute("href")).toBe("https://x.com/bob");
  expect(within(body).getByRole("link", { name: "https://t.co/x" }).getAttribute("href")).toBe("https://t.co/x");
  expect(within(body).getByRole("link", { name: "#archive" }).getAttribute("href")).toBe("https://x.com/hashtag/archive");
  const quote = container.querySelector(".tweet-quote") as HTMLElement;
  expect(within(quote).getByText("Quoted text available offline")).toBeTruthy();
  expect(within(quote).getByRole("link", { name: /Bob.*@bob/ }).getAttribute("href")).toBe("/tweets?id=122");
});

it("lays out multiple archived media as an X-style grid with an overflow count", async () => {
  const downloads = Array.from({ length: 6 }, (_, index) => ({
    ...tweet.downloads[0],
    id: 30 + index,
    mediaUrl: `https://pbs.twimg.com/media/M${index}?format=jpg&name=small`,
    filePath: `asset:photo/${index}.jpg`,
    fileUrl: `/api/assets/${index}`,
  }));
  vi.mocked(getTweets).mockResolvedValue({ items: [{ ...tweet, downloads }], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } });
  window.history.replaceState(null, "", "/tweets?view=comfortable");
  const { container } = renderArchive();
  await screen.findByText(tweet.text, { collapseWhitespace: false, trim: false });
  const media = container.querySelector(".tweet-media") as HTMLElement;
  expect(media.className).toContain("tweet-media-count-4");
  expect(media.querySelectorAll(".tweet-media-item").length).toBe(4);
  expect(within(media).getByText("+2")).toBeTruthy();
  expect(container.querySelector(".tweet-entry footer")).toBeNull();
});

it("encodes related ids and rejects non-http original URLs in detail drawer", async () => {
  const user = userEvent.setup();
  vi.mocked(getTweets).mockResolvedValue({
    items: [{
      ...tweet,
      url: "javascript:alert(1)",
      quotedTweetId: "122#frag",
      related: [{
        ...tweet.related![0],
        id: "122#frag",
      }],
    }],
    pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
  });
  renderArchive();
  await screen.findByText("Quoted text available offline");
  await user.click(screen.getByRole("button", { name: "查看归档详情" }));
  const dialog = screen.getByRole("dialog");
  expect(within(dialog).getByRole("link", { name: "@bob" }).getAttribute("href")).toBe("/tweets?id=122%23frag");
  expect(within(dialog).queryByRole("link", { name: "archive.original" })).toBeNull();
});

it("ignores stale manual refresh responses after filters change", async () => {
  let resolveRefresh!: (page: { items: ArchivedTweet[]; pagination: { page: number; pageSize: number; total: number; totalPages: number } }) => void;
  let call = 0;
  vi.mocked(getTweets).mockImplementation(async (query) => {
    call += 1;
    if (query.get("retweets") === "exclude") {
      return {
        items: [{ ...tweet, id: "999", text: "Filtered result", related: [] }],
        pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
      };
    }
    if (call === 2) {
      return await new Promise(resolve => { resolveRefresh = resolve; });
    }
    return {
      items: [{ ...tweet, id: "111", text: "Initial result", related: [] }],
      pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
    };
  });

  const user = userEvent.setup();
  renderArchive();
  await screen.findByText("Initial result");

  await user.click(screen.getByRole("button", { name: "刷新数据" }));
  await waitFor(() => expect(resolveRefresh).toBeTypeOf("function"));

  await user.click(screen.getByRole("radio", { name: "隐藏转推" }));
  await screen.findByText("Filtered result");

  await act(async () => {
    resolveRefresh({
      items: [{ ...tweet, id: "111", text: "Stale initial result", related: [] }],
      pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
    });
  });

  expect(screen.getByText("Filtered result")).toBeTruthy();
  expect(screen.queryByText("Stale initial result")).toBeNull();
});

it("sanitizes invalid retweets and dates from query and replaces an empty snapshot immediately", async () => {
  window.history.replaceState(null, "", "/tweets?view=comfortable&retweets=bogus&from=2026-02-30&to=bad");
  let empty = true;
  vi.mocked(getTweets).mockImplementation(async () => ({
    items: empty ? [] : [{ ...tweet, id: "200", text: "Newly archived tweet", related: [] }],
    pagination: { page: 1, pageSize: 20, total: empty ? 0 : 1, totalPages: 1 },
  }));

  const user = userEvent.setup();
  renderArchive();
  await screen.findByText("没有符合条件的归档推文");

  const firstQuery = vi.mocked(getTweets).mock.calls[0][0];
  expect(firstQuery.get("retweets")).toBeNull();
  expect(firstQuery.get("from")).toBeNull();
  expect(firstQuery.get("to")).toBeNull();

  empty = false;
  await user.click(screen.getByRole("button", { name: "刷新数据" }));
  await screen.findByText("Newly archived tweet");
  expect(screen.queryByText(/有 \d+ 条新记录/)).toBeNull();
});

it("remounts video element when stepping between two videos in MediaModal", async () => {
  vi.mocked(getTweets).mockResolvedValue({
    items: [{
      ...tweet,
      downloads: [
        { ...tweet.downloads[0], id: 70, filePath: "asset:video/v1.mp4", fileUrl: "/api/assets/v1", assetUrls: {} },
        { ...tweet.downloads[0], id: 71, filePath: "asset:video/v2.mp4", fileUrl: "/api/assets/v2", assetUrls: {} },
      ],
    }],
    pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
  });
  const user = userEvent.setup();
  renderArchive();
  await screen.findByText(tweet.text, { collapseWhitespace: false, trim: false });
  await user.click(screen.getAllByRole("button", { name: /播放视频/ })[0]);
  const firstVideo = document.querySelector("[role=dialog] video");
  expect(firstVideo?.getAttribute("src")).toBe("/api/assets/v1");

  await user.click(screen.getByRole("button", { name: "下一个媒体" }));
  const secondVideo = document.querySelector("[role=dialog] video");
  expect(secondVideo?.getAttribute("src")).toBe("/api/assets/v2");
  expect(secondVideo).not.toBe(firstVideo);
});

it("recursively normalizes related tweets with null media without crashing", async () => {
  vi.mocked(getTweets).mockResolvedValue({
    items: [{
      ...tweet,
      related: [{
        ...tweet.related![0],
        media: null as unknown as ArchivedTweet["media"],
        related: [{
          ...tweet.related![0],
          id: "121",
          text: "Deeply nested quote",
          media: null as unknown as ArchivedTweet["media"],
        }],
      }],
    }],
    pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
  });
  renderArchive();
  expect(await screen.findByText("Quoted text available offline")).toBeTruthy();
});

it("merges head refreshes into the feed: drops deleted tweets, shows a new-records banner and resets on click", async () => {
  const tweetA: ArchivedTweet = { ...tweet, id: "a", text: "Tweet Alpha", related: [], createdAt: "2026-11-10T12:00:00Z" };
  const tweetB: ArchivedTweet = { ...tweet, id: "b", text: "Tweet Beta", related: [], createdAt: "2026-11-09T12:00:00Z" };
  const tweetC: ArchivedTweet = { ...tweet, id: "c", text: "Tweet Gamma", related: [], createdAt: "2026-11-12T12:00:00Z" };
  const tweetD: ArchivedTweet = { ...tweet, id: "d", text: "Tweet Delta", related: [], createdAt: "2026-11-11T12:00:00Z" };

  let step = 0;
  vi.mocked(getTweets).mockImplementation(async () => step === 0
    ? { items: [tweetA, tweetB], pagination: { page: 1, pageSize: 30, total: 2, totalPages: 1 }, hasMore: false }
    // Beta 被删除，同时新归档了 Gamma 和 Delta。
    : { items: [tweetC, tweetD, tweetA], pagination: { page: 1, pageSize: 30, total: 3, totalPages: 1 }, hasMore: false });

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithProviders(<QueryClientProvider client={client}><TweetsPage /></QueryClientProvider>);
  await screen.findByText("Tweet Alpha");
  expect(screen.getByText("Tweet Beta")).toBeTruthy();
  // 头部查询以时间线首页作初始数据，首屏只发一次请求。
  expect(getTweets).toHaveBeenCalledTimes(1);

  step = 1;
  scrollTimeline(150);
  // SSE 事件只会命中 tweetsQueryKey 前缀（头部查询），时间线本身不重拉。
  await act(async () => {
    await client.invalidateQueries({ queryKey: tweetsQueryKey });
  });
  await waitFor(() => expect(screen.queryByText("Tweet Beta")).toBeNull());
  expect(screen.getByText("Tweet Alpha")).toBeTruthy();
  expect(screen.queryByText("Tweet Gamma")).toBeNull();
  expect(getTweets).toHaveBeenCalledTimes(2);
  const banner = screen.getByRole("button", { name: "有 2 条新记录" });

  await userEvent.setup().click(banner);
  await screen.findByText("Tweet Gamma");
  expect(screen.getByText("Tweet Delta")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /条新记录/ })).toBeNull();
  expect(document.documentElement.scrollTop).toBe(0);
  const ids = Array.from(document.querySelectorAll(".tweet-entry")).map(el => el.getAttribute("data-tweet-id"));
  expect(ids).toEqual(["c", "d", "a"]);
});

it("detects a backfilled older record inside the head as a new record", async () => {
  const tweetA: ArchivedTweet = { ...tweet, id: "a", text: "Older Insert A", related: [], createdAt: "2026-11-10T12:00:00Z" };
  const tweetB: ArchivedTweet = { ...tweet, id: "b", text: "Older Insert B", related: [], createdAt: "2026-11-09T12:00:00Z" };
  const tweetC: ArchivedTweet = { ...tweet, id: "c", text: "Older Insert C", related: [], createdAt: "2026-11-08T12:00:00Z" };

  let step = 0;
  vi.mocked(getTweets).mockImplementation(async () => step === 0
    ? { items: [tweetA, tweetB], pagination: { page: 1, pageSize: 30, total: 2, totalPages: 1 }, hasMore: false }
    // 历史补档插入一条比当前最旧条目更早的记录。
    : { items: [tweetA, tweetB, tweetC], pagination: { page: 1, pageSize: 30, total: 3, totalPages: 1 }, hasMore: false });

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithProviders(<QueryClientProvider client={client}><TweetsPage /></QueryClientProvider>);
  await screen.findByText("Older Insert A");
  expect(screen.getByText("Older Insert B")).toBeTruthy();

  step = 1;
  scrollTimeline(150);
  await act(async () => {
    await client.invalidateQueries({ queryKey: tweetsQueryKey });
  });
  await waitFor(() => expect(screen.getByText("共 3 条推文")).toBeTruthy());
  expect(screen.getByRole("button", { name: "有 1 条新记录" })).toBeTruthy();
});

it("loads the next page with the cursor once the timeline is scrolled near the end and shows the end marker", async () => {
  const pageOne = Array.from({ length: 30 }, (_, index) => ({ ...tweet, id: `p1-${index}`, text: `Page one tweet ${index}`, related: [], downloads: [], media: [] }));
  const pageTwo = Array.from({ length: 5 }, (_, index) => ({ ...tweet, id: `p2-${index}`, text: `Page two tweet ${index}`, related: [], downloads: [], media: [] }));
  vi.mocked(getTweets).mockImplementation(async query => query.get("cursor") === "next-1"
    ? { items: pageTwo, pagination: { page: 0, pageSize: 30, total: 0, totalPages: 0 }, hasMore: false }
    : { items: pageOne, pagination: { page: 1, pageSize: 30, total: 35, totalPages: 2 }, nextCursor: "next-1", hasMore: true });

  renderArchive();
  await screen.findByText("Page one tweet 0");
  // 只渲染可视区附近的卡片，而不是整页 30 条。
  expect(document.querySelectorAll(".tweet-entry").length).toBeLessThan(30);
  expect(vi.mocked(getTweets).mock.calls.every(([query]) => query.get("cursor") === "")).toBe(true);
  expect(screen.getByText("共 35 条推文")).toBeTruthy();

  scrollTimeline(30 * ROW_HEIGHT);
  await waitFor(() => expect(vi.mocked(getTweets).mock.calls.some(([query]) => query.get("cursor") === "next-1")).toBe(true));
  const nextQuery = vi.mocked(getTweets).mock.calls.find(([query]) => query.get("cursor") === "next-1")![0];
  expect(nextQuery.get("pageSize")).toBe("30");
  expect(nextQuery.get("sort")).toBe("desc");

  scrollTimeline(35 * ROW_HEIGHT);
  await screen.findByText("Page two tweet 4");
  expect(await screen.findByText("已经到底了")).toBeTruthy();
  // 后续页 total 为 0，总数仍取第一页。
  expect(screen.getByText("共 35 条推文")).toBeTruthy();
  expect(vi.mocked(getTweets).mock.calls.filter(([query]) => query.get("cursor") === "next-1")).toHaveLength(1);
});

it("shows a retry action when loading the next page fails", async () => {
  const pageOne = Array.from({ length: 3 }, (_, index) => ({ ...tweet, id: `r-${index}`, text: `Retry tweet ${index}`, related: [], downloads: [], media: [] }));
  let failNext = true;
  vi.mocked(getTweets).mockImplementation(async query => {
    if (query.get("cursor") === "more") {
      if (failNext) throw new Error("network down");
      return { items: [{ ...pageOne[0], id: "r-9", text: "Recovered tweet" }], pagination: { page: 0, pageSize: 30, total: 0, totalPages: 0 }, hasMore: false };
    }
    return { items: pageOne, pagination: { page: 1, pageSize: 30, total: 4, totalPages: 1 }, nextCursor: "more", hasMore: true };
  });
  const user = userEvent.setup();
  renderArchive();
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toContain("加载更多失败");
  failNext = false;
  await user.click(within(alert).getByRole("button", { name: "重试" }));
  expect(await screen.findByText("Recovered tweet")).toBeTruthy();
});

it("de-duplicates tweets that appear on two consecutive cursor pages", async () => {
  const tweetA: ArchivedTweet = { ...tweet, id: "a", text: "Dedup Alpha", related: [], downloads: [], media: [] };
  const tweetB: ArchivedTweet = { ...tweet, id: "b", text: "Dedup Beta", related: [], downloads: [], media: [] };
  const tweetC: ArchivedTweet = { ...tweet, id: "c", text: "Dedup Gamma", related: [], downloads: [], media: [] };
  vi.mocked(getTweets).mockImplementation(async query => query.get("cursor") === "after-b"
    ? { items: [tweetB, tweetC], pagination: { page: 0, pageSize: 30, total: 0, totalPages: 0 }, hasMore: false }
    : { items: [tweetA, tweetB], pagination: { page: 1, pageSize: 30, total: 3, totalPages: 1 }, nextCursor: "after-b", hasMore: true });
  renderArchive();
  // 列表很短，最后一项本来就在预取阈值内，会立即加载第二页。
  await screen.findByText("Dedup Gamma");
  expect(screen.getAllByText("Dedup Beta")).toHaveLength(1);
  const ids = Array.from(document.querySelectorAll(".tweet-entry")).map(el => el.getAttribute("data-tweet-id"));
  expect(ids).toEqual(["a", "b", "c"]);
});

it("updates the starred state in the loaded feed in place without refetching the timeline", async () => {
  const user = userEvent.setup();
  vi.mocked(setTweetStar).mockResolvedValue({ starred: true });
  renderArchive();
  const bookmark = await screen.findByRole("button", { name: "收藏推文" });
  // 之后的任何请求都挂起：界面上的变化只能来自缓存原地改写。
  vi.mocked(getTweets).mockImplementation(() => new Promise(() => {}));
  const callsBefore = vi.mocked(getTweets).mock.calls.length;
  await user.click(bookmark);
  await waitFor(() => expect(setTweetStar).toHaveBeenCalledWith(tweet.id, true));
  expect(await screen.findByRole("button", { name: "取消收藏" })).toBeTruthy();
  expect(screen.getByText(tweet.text, { collapseWhitespace: false, trim: false })).toBeTruthy();
  // 收藏后原地改写缓存并仅标脏不主动重拉（非 starred=1 筛选下零额外 getTweets 请求）。
  expect(vi.mocked(getTweets).mock.calls.length - callsBefore).toBe(0);
});

it("refresh button resets the feed to its first page and scrolls back to the top", async () => {
  const pageOne = Array.from({ length: 3 }, (_, index) => ({ ...tweet, id: `f-${index}`, text: `Fresh tweet ${index}`, related: [], downloads: [], media: [] }));
  let firstPageText = "Fresh tweet 0";
  vi.mocked(getTweets).mockImplementation(async query => query.get("cursor") === "f-more"
    ? { items: [{ ...pageOne[0], id: "f-9", text: "Second page tweet" }], pagination: { page: 0, pageSize: 30, total: 0, totalPages: 0 }, hasMore: false }
    : { items: [{ ...pageOne[0], text: firstPageText }, ...pageOne.slice(1)], pagination: { page: 1, pageSize: 30, total: 4, totalPages: 1 }, nextCursor: "f-more", hasMore: true });
  const user = userEvent.setup();
  renderArchive();
  await screen.findByText("Second page tweet");
  scrollTimeline(300);
  firstPageText = "Refreshed first tweet";
  const before = vi.mocked(getTweets).mock.calls.length;
  await user.click(screen.getByRole("button", { name: "刷新数据" }));
  await screen.findByText("Refreshed first tweet");
  expect(document.documentElement.scrollTop).toBe(0);
  const refreshCalls = vi.mocked(getTweets).mock.calls.slice(before).map(([query]) => query.get("cursor"));
  expect(refreshCalls[0]).toBe("");
});

it("shows a back-to-top button after scrolling past 1.5 screens", async () => {
  const many = Array.from({ length: 20 }, (_, index) => ({ ...tweet, id: `s-${index}`, text: `Scroll tweet ${index}`, related: [], downloads: [], media: [] }));
  vi.mocked(getTweets).mockResolvedValue({ items: many, pagination: { page: 1, pageSize: 30, total: 20, totalPages: 1 }, hasMore: false });
  const user = userEvent.setup();
  renderArchive();
  await screen.findByText("Scroll tweet 0");
  expect(screen.queryByRole("button", { name: "回到顶部" })).toBeNull();
  scrollTimeline(VIEWPORT_HEIGHT * 2);
  const backToTop = await screen.findByRole("button", { name: "回到顶部" });
  await user.click(backToTop);
  expect(document.documentElement.scrollTop).toBe(0);
  await waitFor(() => expect(screen.queryByRole("button", { name: "回到顶部" })).toBeNull());
});

it("navigates archived tweet media lightbox with ArrowRight and ArrowLeft keys", async () => {
  const second = { ...tweet.downloads[0], id: 88, filePath: "asset:photo/second.jpg", fileUrl: "/api/assets/second" };
  vi.mocked(getTweets).mockResolvedValue({
    items: [{ ...tweet, downloads: [tweet.downloads[0], second] }],
    pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
  });
  const user = userEvent.setup();
  renderArchive();
  await screen.findByText("Quoted text available offline");

  await user.click(screen.getByRole("button", { name: /查看图片.*alice.*123.*7/ }));
  const dialog = screen.getByRole("dialog");
  expect(within(dialog).getByRole("img", { name: "@alice · 123" }).getAttribute("src")).toBe("/api/assets/original");

  fireEvent.keyDown(window, { key: "ArrowRight" });
  expect(within(dialog).getByRole("img", { name: "@alice · 123" }).getAttribute("src")).toBe("/api/assets/second");

  fireEvent.keyDown(window, { key: "ArrowLeft" });
  expect(within(dialog).getByRole("img", { name: "@alice · 123" }).getAttribute("src")).toBe("/api/assets/original");
});

it("keeps authors beyond the API's 500-row limit reachable from the sidebar", async () => {
  const authors = Array.from({ length: 501 }, (_, i) => ({ value: `user${i + 1}`, label: `User ${i + 1}` }));
  vi.mocked(getTweetAuthors).mockImplementation(async arg => {
    const { limit, offset = 0 } = (arg ?? {}) as { limit?: number; offset?: number };
    return authors.slice(offset, limit ? offset + Math.min(limit, 500) : undefined);
  });
  renderArchive();
  const nav = within(screen.getByRole("complementary", { name: "推文库用户导航" }));
  await nav.findByText("User 100");
  expect(nav.queryByText("User 101")).toBeNull();
  for (const last of [200, 300, 400, 500, 501]) {
    fireEvent.click(nav.getByText("更多用户"));
    await nav.findByText(`User ${last}`);
  }
  expect(nav.queryByText("更多用户")).toBeNull();
  fireEvent.click(nav.getByText("User 501"));
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("author")).toBe("user501"));
});

it("searches the author navigation without changing the timeline filter until a user is selected", async () => {
  vi.mocked(getTweetAuthors).mockImplementation(async arg => {
    const q = (arg as { q?: string } | undefined)?.q;
    if (q) {
      return q === "target"
        ? [{ value: "target_user", label: "Target User" }]
        : [];
    }
    return [{ value: "alice", label: "Alice" }, { value: "bob", label: "Bob" }];
  });
  const user = userEvent.setup();
  renderArchive();
  const nav = within(await screen.findByRole("complementary", { name: "推文库用户导航" }));
  await nav.findByRole("button", { name: "Alice" });
  const feedCalls = vi.mocked(getTweets).mock.calls.length;

  const searchInput = nav.getByRole("textbox", { name: "搜索用户..." });
  await user.type(searchInput, "@target");
  await nav.findByRole("button", { name: "Target User" });
  await waitFor(() => {
    expect(vi.mocked(getTweetAuthors).mock.calls.some(([arg]) => (arg as { q?: string } | undefined)?.q === "target")).toBe(true);
  });
  expect(new URLSearchParams(window.location.search).get("author")).toBeNull();
  expect(vi.mocked(getTweets).mock.calls.length).toBe(feedCalls);

  await user.clear(searchInput);
  await user.type(searchInput, "nobody");
  await nav.findByText("没有匹配的用户");

  await user.clear(searchInput);
  await user.type(searchInput, "target");
  await user.click(await nav.findByRole("button", { name: "Target User" }));
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("author")).toBe("target_user"));

  await user.clear(searchInput);
  await nav.findByRole("button", { name: "Alice" });
});

it("shows X-style author profile header when filtering by author, connects reply chains, and supports J/K/Enter// keyboard navigation", async () => {
  const parentTweet: ArchivedTweet = { ...tweet, id: "t1", text: "First tweet in thread", related: [], downloads: [] };
  const replyTweet: ArchivedTweet = { ...tweet, id: "t2", replyToId: "t1", conversationId: "t1", text: "Second tweet replying to first", related: [], downloads: [] };
  vi.mocked(getTweets).mockResolvedValue({
    items: [parentTweet, replyTweet],
    pagination: { page: 1, pageSize: 20, total: 2, totalPages: 1 },
  });

  const user = userEvent.setup();
  const { container } = renderArchive();
  await screen.findByText("First tweet in thread");

  // Adjacent parent/reply tweets connect via thread lines
  const entries = container.querySelectorAll(".tweet-entry");
  expect(entries[0].classList.contains("tweet-entry-connect-bottom")).toBe(true);
  expect(entries[1].classList.contains("tweet-entry-connect-top")).toBe(true);

  // Keyboard navigation: j selects first, j selects second, k returns to first, Enter opens detail
  fireEvent.keyDown(window, { key: "j" });
  expect(entries[0].classList.contains("tweet-entry-active")).toBe(true);
  fireEvent.keyDown(window, { key: "j" });
  expect(entries[1].classList.contains("tweet-entry-active")).toBe(true);
  fireEvent.keyDown(window, { key: "k" });
  expect(entries[0].classList.contains("tweet-entry-active")).toBe(true);

  fireEvent.keyDown(window, { key: "Enter" });
  expect(await screen.findByRole("dialog")).toBeTruthy();
  fireEvent.keyDown(document, { key: "Escape", keyCode: 27 });

  // "/" focuses search input
  fireEvent.keyDown(window, { key: "/" });
  expect(document.activeElement?.id).toBe("archive-search");
  (document.activeElement as HTMLElement).blur();

  // Clicking author name filters author and displays X-style author profile banner
  await user.click(screen.getAllByRole("button", { name: "@alice" })[0]);
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("author")).toBe("alice"));
  expect(screen.getByRole("link", { name: /在 X 上查看/ }).getAttribute("href")).toBe("https://x.com/alice");
  await user.click(screen.getByRole("button", { name: "返回全部时间线" }));
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("author")).toBeNull());
});

it("keeps Enter on a focused bookmark button after navigating with J", async () => {
  const user = userEvent.setup();
  vi.mocked(setTweetStar).mockResolvedValue({ starred: true });
  renderArchive();
  const bookmark = await screen.findByRole("button", { name: "收藏推文" });
  await user.keyboard("j");
  bookmark.focus();
  await user.keyboard("{Enter}");
  await waitFor(() => expect(setTweetStar).toHaveBeenCalledWith(tweet.id, true));
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("removes an unstarred second-page item from the starred feed", async () => {
  window.history.replaceState(null, "", "/tweets?starred=true");
  vi.mocked(setTweetStar).mockResolvedValue({ starred: false });
  vi.mocked(getTweets).mockImplementation(async query => query.get("cursor") === "more"
    ? { items: [{ ...tweet, starred: true, id: "2", text: "Second saved item" }], pagination: { page: 0, pageSize: 30, total: 0, totalPages: 0 }, hasMore: false }
    : { items: [{ ...tweet, starred: true }], pagination: { page: 1, pageSize: 30, total: 2, totalPages: 2 }, nextCursor: "more", hasMore: true });
  renderArchive();
  const row = (await screen.findByText("Second saved item")).closest(".tweet-entry") as HTMLElement;
  await userEvent.click(within(row).getByRole("button", { name: "取消收藏" }));
  await waitFor(() => expect(screen.queryByText("Second saved item")).toBeNull());
  expect(setTweetStar).toHaveBeenCalledWith("2", false);
});

it("can star again from the open detail after removing a tweet from starred-only results", async () => {
  const user = userEvent.setup();
  window.history.replaceState(null, "", "/tweets?starred=1");
  let starred = true;
  vi.mocked(getTweets).mockImplementation(async () => ({
    items: starred ? [{ ...tweet, starred }] : [],
    pagination: { page: 1, pageSize: 20, total: starred ? 1 : 0, totalPages: 1 },
  }));
  vi.mocked(setTweetStar).mockImplementation(async (_, next) => {
    starred = next;
    return { starred };
  });
  renderArchive();
  await user.click(await screen.findByRole("button", { name: "查看归档详情" }));
  const dialog = within(screen.getByRole("dialog"));
  await user.click(dialog.getByRole("button", { name: "取消收藏" }));
  await screen.findByText("没有匹配的推文");
  await user.click(await dialog.findByRole("button", { name: "收藏推文" }));
  await waitFor(() => expect(setTweetStar).toHaveBeenLastCalledWith(tweet.id, true));
});

it.each(["查看长串对话", "查看归档详情"])("shows quoted text once and opens its local image in %s", async (action) => {
  const user = userEvent.setup();
  const quote = { ...tweet.related![0], media: tweet.media };
  const item = { ...tweet, conversationId: tweet.id, media: [], related: [quote] };
  vi.mocked(getTweets).mockResolvedValue({ items: [item], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } });
  vi.mocked(getTweetThread).mockResolvedValue({ items: [item] });
  renderArchive();
  await user.click(await screen.findByRole("button", { name: action }));
  const drawer = within(screen.getByRole("dialog"));
  const openImage = await drawer.findByRole("button", { name: /查看图片.*bob/ });
  expect(drawer.getAllByText(quote.text)).toHaveLength(1);
  await user.click(openImage);
  expect((await screen.findByRole("img", { name: "@alice · 123" })).getAttribute("src")).toBe(tweet.downloads[0].fileUrl);
});

it("supports multi-selecting tweets on the page and batch deleting with optional local file removal", async () => {
  const user = userEvent.setup();
  const secondTweet: ArchivedTweet = { ...tweet, id: "124", url: "https://x.com/alice/status/124", text: "Second archived tweet" };
  vi.mocked(getTweets).mockResolvedValue({
    items: [tweet, secondTweet],
    pagination: { page: 1, pageSize: 20, total: 2, totalPages: 1 },
  });
  renderArchive();
  await screen.findByText("Second archived tweet");

  await user.click(screen.getByRole("checkbox", { name: "选择推文 123" }));
  await user.click(screen.getByRole("checkbox", { name: "选择推文 124" }));
  expect(screen.getByText("已选 2 条")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "批量删除" }));
  const dialog = within(screen.getByRole("dialog"));
  expect(dialog.getByText("确定删除已选中的 2 条归档推文？")).toBeTruthy();
  await user.click(dialog.getByRole("checkbox", { name: "同时删除不再被其他推文引用的本地磁盘媒体文件" }));
  await user.click(dialog.getByRole("button", { name: "确认删除" }));

  await waitFor(() => expect(batchDeleteTweets).toHaveBeenCalledWith(["123", "124"], true));
});

it("deletes at most 500 IDs per request and retries only the failed remainder", async () => {
  const items = Array.from({ length: 502 }, (_, i) => ({ ...tweet, id: String(i), text: "Batch " + i, related: [], downloads: [], media: [] }));
  vi.mocked(getTweets).mockResolvedValue({ items, pagination: { page: 1, pageSize: 502, total: 502, totalPages: 1 } });
  vi.mocked(batchDeleteTweets)
    .mockResolvedValueOnce({ deletedRecords: 500, deletedFiles: 0, skippedFiles: 0 })
    .mockRejectedValueOnce(new Error("busy"));
  renderArchive();
  await screen.findByText("Batch 0");
  await userEvent.click(screen.getByRole("checkbox", { name: "选择本页" }));
  await userEvent.click(screen.getByRole("button", { name: "批量删除" }));
  await userEvent.click(screen.getByRole("button", { name: "确认删除" }));
  await screen.findByText("确定删除已选中的 2 条归档推文？");
  expect(vi.mocked(batchDeleteTweets).mock.calls[0][0]).toHaveLength(500);
  expect(batchDeleteTweets).toHaveBeenLastCalledWith(["500", "501"], false);
  await userEvent.click(screen.getByRole("button", { name: "确认删除" }));
  await waitFor(() => expect(batchDeleteTweets).toHaveBeenCalledTimes(3));
  expect(batchDeleteTweets).toHaveBeenLastCalledWith(["500", "501"], false);
});

it.each([["true", true], ["0", false], ["false", false]] as const)("preserves starred=%s in author batch deletion", async (raw, starred) => {
  window.history.replaceState(null, "", "/tweets?author=alice&starred=" + raw);
  renderArchive();
  await screen.findByText("Quoted text available offline");
  await userEvent.click(screen.getByRole("checkbox", { name: "选择本页" }));
  await userEvent.click(screen.getByRole("button", { name: "全选当前筛选的全部 40 条" }));
  await userEvent.click(screen.getByRole("button", { name: "批量删除" }));
  await userEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "确认删除" }));
  await waitFor(() => expect(batchDeleteTweetsByFilter).toHaveBeenCalledWith(
    { author: "alice", starred }, { deleteFiles: false, deleteAll: false },
  ));
});

it("supports selecting all matching tweets across pages and deleting by author filter", async () => {
  const user = userEvent.setup();
  window.history.replaceState(null, "", "/tweets?author=alice");
  renderArchive();
  await screen.findByText("Quoted text available offline");

  // Select current page then expand selection to all matching tweets across pages
  await user.click(screen.getByRole("checkbox", { name: "选择本页" }));
  await user.click(screen.getByRole("button", { name: "全选当前筛选的全部 40 条" }));
  expect(screen.getByText("已全选当前筛选的全部 40 条")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "批量删除" }));
  const dialog = within(screen.getByRole("dialog"));
  expect(dialog.getByText("确定删除 @alice 在当前筛选条件下的全部 40 条归档推文？")).toBeTruthy();
  await user.click(dialog.getByRole("button", { name: "确认删除" }));

  await waitFor(() =>
    expect(batchDeleteTweetsByFilter).toHaveBeenCalledWith(
      { author: "alice" },
      { deleteFiles: false, deleteAll: false },
    ),
  );
});

it("requires explicit confirmation warning when selecting all archived tweets without filters", async () => {
  const user = userEvent.setup();
  renderArchive();
  await screen.findByText("Quoted text available offline");

  await user.click(screen.getByRole("checkbox", { name: "选择本页" }));
  await user.click(screen.getByRole("button", { name: "全选全部 40 条" }));
  await user.click(screen.getByRole("button", { name: "批量删除" }));

  const dialog = within(screen.getByRole("dialog"));
  expect(dialog.getByText("当前未设置筛选条件，此操作将清空全部 40 条归档推文且无法恢复。")).toBeTruthy();
  await user.click(dialog.getByRole("button", { name: "确认删除" }));

  await waitFor(() =>
    expect(batchDeleteTweetsByFilter).toHaveBeenCalledWith(
      {},
      { deleteFiles: false, deleteAll: true },
    ),
  );
});

it("sanitizes unsafe fileUrl in lightbox (falls back when id>0, blocks when id===0) and resolves ALT text for retweets and quotes", async () => {
  const user = userEvent.setup();
  const retweetWithAlt: ArchivedTweet = {
    ...tweet,
    id: "rt-alt",
    text: "RT @orig: hello",
    retweetedTweetId: "orig-1",
    media: [],
    related: [
      {
        id: "orig-1",
        url: "https://x.com/orig/status/orig-1",
        text: "original with alt",
        createdAt: "2026-11-10T12:00:00Z",
        author: { id: "u-orig", screenName: "orig", name: "Orig" },
        media: [{
          id: "m1",
          type: "photo",
          url: "https://pbs.twimg.com/media/orig.jpg",
          previewUrl: "",
          bestUrl: "",
          variants: [],
          altText: "Retweeted image description",
        }],
      },
      {
        id: "q-alt",
        url: "https://x.com/bob/status/q-alt",
        text: "quoted with alt",
        createdAt: "2026-11-09T12:00:00Z",
        author: { id: "u-bob", screenName: "bob", name: "Bob" },
        media: [{
          id: "m2",
          type: "photo",
          url: "https://pbs.twimg.com/media/quoted.jpg",
          previewUrl: "",
          bestUrl: "",
          variants: [],
          altText: "Quoted image description",
        }],
      },
    ],
    downloads: [
      {
        id: 77,
        jobId: 9,
        tweetId: "rt-alt",
        mediaUrl: "https://pbs.twimg.com/media/orig.jpg",
        filePath: "/downloads/orig.jpg",
        fileUrl: "javascript:alert(1)",
        bytes: 100,
        createdAt: "2026-11-10T12:00:00Z",
      },
      {
        id: 0,
        jobId: 9,
        tweetId: "rt-alt",
        mediaUrl: "https://pbs.twimg.com/media/quoted.jpg",
        filePath: "/downloads/quoted.jpg",
        fileUrl: "//evil.example/payload.jpg",
        bytes: 100,
        createdAt: "2026-11-10T12:00:00Z",
      },
    ],
  };
  vi.mocked(getTweets).mockResolvedValue({
    items: [retweetWithAlt],
    pagination: { page: 1, pageSize: 30, total: 1, totalPages: 1 },
    hasMore: false,
  });

  renderArchive();
  await screen.findByText("original with alt");
  await user.click(screen.getByRole("button", { name: /查看图片.*orig.*orig-1.*77/ }));

  const dialog = within(screen.getByRole("dialog"));
  expect(dialog.getByRole("img").getAttribute("src")).toBe("/api/library/downloads/77/file");
  expect(dialog.getByRole("link", { name: "下载原文件" }).getAttribute("href")).toBe("/api/library/downloads/77/file");
  expect(dialog.getByText("Retweeted image description")).toBeTruthy();

  // Step to second item (id=0 with unsafe // URL) -> blocks image & download link, resolves quoted ALT text
  await user.click(dialog.getByRole("button", { name: "下一个媒体" }));
  expect(dialog.queryByRole("img")).toBeNull();
  expect(dialog.queryByRole("link", { name: "下载原文件" })).toBeNull();
  expect(dialog.getByText("预览不可用")).toBeTruthy();
  expect(dialog.getByText("Quoted image description")).toBeTruthy();

  // SPA link in lightbox intercepts plain left click
  const galleryLink = dialog.getByRole("link", { name: "定位媒体库" });
  const clickEvent = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
  galleryLink.dispatchEvent(clickEvent);
  expect(clickEvent.defaultPrevented).toBe(true);
});

it("aborts in-flight jumpToMonth on refreshFeed and prevents stale/anchored refresh from overwriting headKey", async () => {
  const march = Array.from({ length: 30 }, (_, index) => ({
    ...tweet,
    id: `m3-${index}`,
    text: `March tweet ${index}`,
    createdAt: `2026-03-${String(28 - (index % 28)).padStart(2, "0")}T12:00:00Z`,
    related: [],
    downloads: [],
    media: [],
  }));
  const december = [{
    ...tweet,
    id: "d12-0",
    text: "December tweet 0",
    createdAt: "2025-12-20T12:00:00Z",
    related: [],
    downloads: [],
    media: [],
  }];
  let jumpSignal: AbortSignal | undefined;
  let resolveJump!: (page: TweetPage) => void;
  let resolveRefresh!: (page: TweetPage) => void;
  let headCalls = 0;

  vi.mocked(getTweetMonths).mockResolvedValue([{ month: "2026-03", count: 30 }, { month: "2025-12", count: 1 }]);
  vi.mocked(getTweets).mockImplementation(async (query, signal) => {
    if (query.get("at") === "2025-12") {
      jumpSignal = signal;
      return new Promise((resolve, reject) => {
        resolveJump = resolve;
        signal?.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")));
      });
    }
    if (query.get("cursor") === "older") return new Promise(() => {});
    headCalls += 1;
    if (headCalls === 1) {
      return { items: march, pagination: { page: 1, pageSize: 30, total: 31, totalPages: 2 }, nextCursor: "older", hasMore: true };
    }
    if (headCalls === 2) {
      return { items: [{ ...march[0], text: "Refreshed March 0" }, ...march.slice(1)], pagination: { page: 1, pageSize: 30, total: 31, totalPages: 2 }, nextCursor: "older", hasMore: true };
    }
    return new Promise((resolve) => { resolveRefresh = resolve; });
  });

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const user = userEvent.setup();
  renderWithProviders(<QueryClientProvider client={client}><TweetsPage /></QueryClientProvider>);
  const nav = await screen.findByRole("navigation", { name: "时间导航" });
  await screen.findByText("March tweet 0");

  // Case A: start jumpToMonth, then click refreshFeed -> aborts jump and keeps fresh head
  await user.click(within(nav).getByRole("button", { name: "2025" }));
  await waitFor(() => expect(jumpSignal).toBeDefined());
  expect(jumpSignal?.aborted).toBe(false);

  await user.click(screen.getByRole("button", { name: "刷新数据" }));
  expect(jumpSignal?.aborted).toBe(true);
  await screen.findByText("Refreshed March 0");

  // Case B: start refreshFeed, then immediately jumpToMonth -> anchored December page must NOT overwrite headKey
  await user.click(screen.getByRole("button", { name: "刷新数据" }));
  await waitFor(() => expect(resolveRefresh).toBeTypeOf("function"));
  await user.click(within(nav).getByRole("button", { name: "2025" }));
  await act(async () => {
    resolveJump({ items: december, pagination: { page: 1, pageSize: 30, total: 0, totalPages: 0 }, hasMore: false });
  });
  await screen.findByText("December tweet 0");
  await act(async () => {
    resolveRefresh({ items: march, pagination: { page: 1, pageSize: 30, total: 31, totalPages: 2 }, nextCursor: "older", hasMore: true });
  });
  const headData = client.getQueryData<{ items: ArchivedTweet[] }>([...tweetsQueryKey, "head", "sort=desc"]);
  expect(headData?.items[0]?.id).toBe("m3-0");
});

it("deduplicates overlapping page IDs in patchFeedItems total count, closes stale thread/preview overlays, and invalidates cross-view caches", async () => {
  const tweetA: ArchivedTweet = { ...tweet, id: "a", text: "Alpha", conversationId: "a", related: [], downloads: [tweet.downloads[0]], media: tweet.media };
  const tweetB: ArchivedTweet = { ...tweet, id: "b", text: "Beta", conversationId: "b", related: [], downloads: [], media: [] };
  const tweetC: ArchivedTweet = { ...tweet, id: "c", text: "Gamma", related: [], downloads: [], media: [] };
  vi.mocked(getTweets).mockImplementation(async (query) =>
    query.get("cursor") === "next"
      ? { items: [tweetB, tweetC], pagination: { page: 0, pageSize: 30, total: 0, totalPages: 0 }, hasMore: false }
      : { items: [tweetA, tweetB], pagination: { page: 1, pageSize: 30, total: 3, totalPages: 2 }, nextCursor: "next", hasMore: true },
  );
  vi.mocked(getTweetThread).mockResolvedValue({ items: [tweetB] });
  vi.mocked(setTweetStar).mockResolvedValue({ starred: true });

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(archivedMediaQueryRoot, { items: [] });
  client.setQueryData(libraryUsersQueryRoot, { items: [] });
  client.setQueryData(["tweet-thread", "b"], { items: [tweetB] });

  const user = userEvent.setup();
  renderWithProviders(<QueryClientProvider client={client}><TweetsPage /></QueryClientProvider>);
  await screen.findByText("Gamma");
  expect(screen.getByText("共 3 条推文")).toBeTruthy();

  // Star tweet A -> invalidates ["tweet-thread"]
  const rowA = screen.getByText("Alpha").closest(".tweet-entry") as HTMLElement;
  await user.click(within(rowA).getByRole("button", { name: "收藏推文" }));
  await waitFor(() => expect(client.getQueryState(["tweet-thread", "b"])?.isInvalidated).toBe(true));

  // Keep subsequent head refetches pending so UI reflects in-place patchFeedItems result
  vi.mocked(getTweets).mockImplementation(() => new Promise(() => {}));

  // Delete tweet B (present on BOTH page 1 and page 2) -> total decrements by 1 (to 2), not 2!
  const rowB = screen.getByText("Beta").closest(".tweet-entry") as HTMLElement;
  await user.click(within(rowB).getByRole("button", { name: "删除归档推文" }));
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "确认删除" }));
  await waitFor(() => expect(screen.queryByText("Beta")).toBeNull());
  const feedData = client.getQueryData<{ pages: TweetPage[] }>([...tweetsFeedQueryRoot, "sort=desc"]);
  expect(feedData?.pages[0]?.pagination.total).toBe(2);
  expect(screen.getByText("共 2 条推文")).toBeTruthy();
  expect(client.getQueryState(archivedMediaQueryRoot)?.isInvalidated).toBe(true);
  expect(client.getQueryState(libraryUsersQueryRoot)?.isInvalidated).toBe(true);
  expect(client.getQueryState(["tweet-thread", "b"])?.isInvalidated).toBe(true);
});

it("stops auto-prefetch loop on zero-growth duplicate/empty pages with hasMore=true", async () => {
  const pageOne = [{ ...tweet, id: "z-1", text: "Only unique tweet", related: [], downloads: [], media: [] }];
  let nextCalls = 0;
  vi.mocked(getTweets).mockImplementation(async (query) => {
    if (query.get("cursor")) {
      nextCalls += 1;
      // Returns empty/duplicate page while still reporting hasMore: true
      return { items: pageOne, pagination: { page: 0, pageSize: 30, total: 0, totalPages: 0 }, nextCursor: `dup-${nextCalls}`, hasMore: true };
    }
    return { items: pageOne, pagination: { page: 1, pageSize: 30, total: 10, totalPages: 2 }, nextCursor: "dup-0", hasMore: true };
  });

  renderArchive();
  await screen.findByText("Only unique tweet");
  const loadMoreBtn = await screen.findByRole("button", { name: "加载更多" });
  expect(loadMoreBtn).toBeTruthy();
  // Auto-prefetch ran once, detected zero growth, and halted instead of looping
  expect(nextCalls).toBe(1);
});

it("highlights search terms inside TweetThreadDrawer and omits remote avatars when offlineThumbnails fails closed", async () => {
  const user = userEvent.setup();
  const threadTweet: ArchivedTweet = {
    ...tweet,
    id: "th-1",
    conversationId: "th-1",
    text: "Offline keyword inside thread",
    author: { id: "42", name: "Alice", screenName: "alice", avatarUrl: "https://pbs.twimg.com/profile_images/alice.jpg" },
    related: [],
    downloads: [],
    media: [],
  };
  vi.mocked(getTweets).mockResolvedValue({
    items: [threadTweet],
    pagination: { page: 1, pageSize: 30, total: 1, totalPages: 1 },
    hasMore: false,
  });
  vi.mocked(getTweetThread).mockResolvedValue({ items: [threadTweet] });

  renderArchive();
  await screen.findByText("Offline keyword inside thread");

  // Avatar fails closed when config is pending: /api/avatars/alice error falls back to initial, not pbs.twimg.com
  const avatarImg = document.querySelector<HTMLImageElement>(".tweet-avatar-col img");
  expect(avatarImg?.getAttribute("src")).toBe("/api/avatars/alice");
  fireEvent.error(avatarImg!);
  expect(document.querySelector(".tweet-avatar-col img")).toBeNull();

  await user.type(screen.getByRole("textbox", { name: "搜索正文" }), "keyword");
  await waitFor(() => expect(document.querySelectorAll(".tweet-body mark").length).toBeGreaterThan(0));

  await user.click(screen.getByRole("button", { name: "查看长串对话" }));
  const drawer = await screen.findByRole("dialog");
  await waitFor(() => {
    const marks = drawer.querySelectorAll(".tweet-body mark");
    expect(marks.length).toBe(1);
    expect(marks[0].textContent?.toLowerCase()).toBe("keyword");
  });
});
