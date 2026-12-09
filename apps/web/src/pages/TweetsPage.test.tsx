// @vitest-environment jsdom
import React from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import { renderWithProviders, screen } from "../test/render";
import { getTweetAuthors, getTweetProgress, getTweets, getTweetThread, retryTweetMedia, setTweetStar, tweetsQueryKey, type ArchivedTweet } from "../lib/archive";
import { api, type Job } from "../lib/api";
import { TweetsPage } from "./TweetsPage";

vi.mock("../lib/archive", async original => ({ ...await original<typeof import("../lib/archive")>(), getTweetAuthors: vi.fn(), getTweets: vi.fn(), getTweetProgress: vi.fn(), getTweetThread: vi.fn(), retryTweetMedia: vi.fn(), setTweetStar: vi.fn() }));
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

function renderArchive() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithProviders(<QueryClientProvider client={client}><TweetsPage /></QueryClientProvider>);
}

beforeEach(() => {
  vi.clearAllMocks(); window.history.replaceState(null, "", "/tweets");
  vi.mocked(getTweets).mockImplementation(async query => ({ items: [tweet], pagination: { page: Number(query.get("page") ?? 1), pageSize: 20, total: 40, totalPages: 2 } }));
  vi.mocked(getTweetAuthors).mockResolvedValue([{ value: "alice", label: "Alice" }, { value: "bob", label: "Bob" }]);
  vi.mocked(getTweetProgress).mockResolvedValue({ items: [{ userId: "42", lastId: "123", headId: "123", cursor: "resume", status: "interrupted", error: "", count: 12, updatedAt: "2026-11-11T00:00:00Z" }] });
  vi.mocked(retryTweetMedia).mockResolvedValue(job);
  vi.mocked(api).mockResolvedValue(job);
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
  expect(image.getAttribute("src")).toBe("/api/assets/original");
  await user.click(screen.getByRole("button", { name: /查看图片.*alice.*123.*7/ }));
  expect(within(screen.getByRole("dialog")).getByRole("img", { name: "@alice · 123" }).getAttribute("src")).toBe("/api/assets/original");
  fireEvent.keyDown(document, { key: "Escape", keyCode: 27 });
  await user.click(screen.getByRole("button", { name: "重试媒体" }));
  await waitFor(() => expect(retryTweetMedia).toHaveBeenCalledWith("123", expect.anything()));
  expect(body.textContent).toBe(tweet.text);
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

it("显示全量作者候选，搜索正文时高亮命中并切换预览媒体", async () => {
  const second = { ...tweet.downloads[0], id: 8, filePath: "asset:photo/second.jpg", fileUrl: "/api/assets/second" };
  vi.mocked(getTweets).mockResolvedValue({
    items: [{ ...tweet, text: "Offline note and offline update", downloads: [tweet.downloads[0], second] }],
    pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 },
  });
  const user = userEvent.setup(); renderArchive();
  await screen.findByText("Offline note and offline update");
  expect(document.querySelector('#archive-author-options option[value="bob"]')).not.toBeNull();
  await user.type(screen.getByRole("textbox", { name: "搜索正文" }), "offline");
  await waitFor(() => expect(document.querySelectorAll(".tweet-body mark").length).toBe(3));
  await user.click(screen.getByRole("button", { name: /查看图片.*alice.*123.*7/ }));
  await user.click(screen.getByRole("button", { name: "下一个媒体" }));
  expect(within(screen.getByRole("dialog")).getByRole("img", { name: "@alice · 123" }).getAttribute("src")).toBe("/api/assets/second");
  expect(screen.getByRole("link", { name: "定位媒体库" }).getAttribute("href")).toContain("second.jpg");
});

it("persists search, author and pagination in the URL and restores browser navigation", async () => {
  window.history.replaceState(null, "", "/tweets?author=alice&from=2026-11-01&mediaType=text");
  const user = userEvent.setup(); renderArchive();
  await screen.findByText("Quoted text available offline");
  const initial = vi.mocked(getTweets).mock.calls[0][0];
  expect(initial.get("author")).toBe("alice"); expect(initial.get("from")).toBe("2026-11-01"); expect(initial.get("mediaType")).toBe("text");
  await user.type(screen.getByRole("textbox", { name: "搜索正文" }), "offline");
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("search")).toBe("offline"));
  await user.click(await screen.findByRole("button", { name: "第 2 页" }));
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("page")).toBe("2"));
  act(() => { window.history.replaceState(null, "", "/tweets?author=bob&search=restored"); window.dispatchEvent(new PopStateEvent("popstate")); });
  await waitFor(() => expect((screen.getByRole("textbox", { name: "搜索正文" }) as HTMLInputElement).value).toBe("restored"));
  expect((screen.getByRole("combobox", { name: "作者" }) as HTMLInputElement).value).toBe("bob");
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

it("filters reposts before pagination and restores and clears the filter through the URL", async () => {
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
  await waitFor(() => expect(vi.mocked(getTweets).mock.calls.at(-1)?.[0].get("retweets")).toBeNull());
});

it("shows reposted text once while preserving the source and other related tweets", async () => {
  const original = { ...tweet.related![0], text: "Original reposted text" };
  vi.mocked(getTweets).mockResolvedValue({ items: [{ ...tweet, text: "RT @bob: Original reposted text", retweetedTweetId: original.id, related: [original, { ...original, id: "121", text: "Additional quoted context" }] }], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } });
  renderArchive();
  expect(await screen.findByText("Original reposted text")).toBeTruthy();
  expect(screen.queryByText("RT @bob: Original reposted text")).toBeNull();
  expect(screen.getByText("Additional quoted context")).toBeTruthy();
  expect(screen.getByRole("link", { name: /转推来源.*122/ }).getAttribute("href")).toBe("/tweets?id=122");
  expect(screen.getByText("@alice 转推了")).toBeTruthy();
});

it("expands clipped text and keeps the chosen layout and page in the URL", async () => {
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
    expect(new URLSearchParams(window.location.search).get("page")).toBe("2");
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

it("drops deleted tweets during snapshot merge even when new tweets arrive and clamps page to totalPages", async () => {
  const tweetA: ArchivedTweet = { ...tweet, id: "a", text: "Tweet Alpha", related: [] };
  const tweetB: ArchivedTweet = { ...tweet, id: "b", text: "Tweet Beta", related: [] };
  const tweetC: ArchivedTweet = { ...tweet, id: "c", text: "Tweet Gamma", related: [] };
  const tweetD: ArchivedTweet = { ...tweet, id: "d", text: "Tweet Delta", related: [] };

  let step = 0;
  vi.mocked(getTweets).mockImplementation(async (query) => {
    const requested = Number(query.get("page") ?? 1);
    if (requested > 1 && step >= 2) {
      return { items: [], pagination: { page: requested, pageSize: 20, total: 1, totalPages: 1 } };
    }
    if (step === 0) {
      return { items: [tweetA, tweetB], pagination: { page: 1, pageSize: 20, total: 2, totalPages: 1 } };
    }
    if (step === 1) {
      // Tweet Beta deleted while Gamma + Delta added -> total rises from 2 to 3, but Beta is gone
      return { items: [tweetC, tweetD, tweetA], pagination: { page: 1, pageSize: 20, total: 3, totalPages: 1 } };
    }
    return { items: [tweetA], pagination: { page: 1, pageSize: 20, total: 1, totalPages: 1 } };
  });

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithProviders(<QueryClientProvider client={client}><TweetsPage /></QueryClientProvider>);
  await screen.findByText("Tweet Alpha");
  expect(screen.getByText("Tweet Beta")).toBeTruthy();

  step = 1;
  await act(async () => {
    await client.invalidateQueries({ queryKey: tweetsQueryKey });
  });
  await waitFor(() => expect(screen.queryByText("Tweet Beta")).toBeNull());
  expect(screen.getByText("Tweet Alpha")).toBeTruthy();
  expect(screen.getByText("有 2 条新记录")).toBeTruthy();

  // Navigate to page 3 when totalPages is 1 -> should clamp back to page 1
  step = 2;
  act(() => {
    window.history.replaceState(null, "", "/tweets?page=3");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("page")).toBeNull());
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

it("caps author datalist DOM options to 100 and filters dynamically on large author lists", async () => {
  const manyAuthors = Array.from({ length: 250 }, (_, index) => ({
    value: `author_${index}`,
    label: `Author ${index}`,
  }));
  manyAuthors.push({ value: "z_special_target", label: "Special Target" });
  vi.mocked(getTweetAuthors).mockResolvedValue(manyAuthors);

  const user = userEvent.setup();
  renderArchive();
  await screen.findByText("Quoted text available offline");

  await waitFor(() => {
    expect(document.querySelectorAll("#archive-author-options option").length).toBe(100);
  });
  expect(document.querySelector('#archive-author-options option[value="z_special_target"]')).toBeNull();

  await user.type(screen.getByRole("combobox", { name: "作者" }), "z_special");
  await waitFor(() => {
    expect(document.querySelector('#archive-author-options option[value="z_special_target"]')).not.toBeNull();
  });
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
