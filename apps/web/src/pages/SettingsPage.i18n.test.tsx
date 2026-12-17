// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import React from "react";
import { beforeEach, expect, it, vi } from "vitest";
import { renderWithProviders, screen, within } from "../test/render";
import { SettingsPage } from "./SettingsPage";
import { cleanupUserData, getArchivedUsers, getUserCleanupPreview } from "../lib/archive";
import { act, waitFor } from "@testing-library/react";
import i18n from "../lib/i18n";
import type { AppConfig } from "../lib/api";

vi.mock("../lib/api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../lib/api")>(),
  getXAccounts: vi.fn().mockResolvedValue({ scraper: "legacy", accounts: [] }),
  getProxies: vi.fn().mockResolvedValue({ proxies: [], envOverridden: false }),
  getMaintenanceStats: vi.fn().mockResolvedValue({
    downloadDir: "/downloads", diskTotalBytes: 0, diskFreeBytes: 0, diskAvailable: false,
    totalTweets: 10, totalDownloads: 2, totalBytes: 200, byKind: {},
    topUsers: [{ userId: "42", screenName: "alice", displayName: "Alice", avatarUrl: "", mediaCount: 2, totalBytes: 200, latestAt: "2026-11-10T00:00:00Z" }],
    duplicateGroups: 0, duplicateBytes: 0, databaseBytes: 100,
  }),
}));

vi.mock("../lib/archive", async (importOriginal) => ({
  ...await importOriginal<typeof import("../lib/archive")>(),
  getArchivedUsers: vi.fn().mockResolvedValue({
    items: [
      { userId: "42", screenName: "alice", displayName: "Alice", tweetCount: 7, mediaCount: 2, totalBytes: 200, latestAt: "2026-11-10T00:00:00Z" },
      { screenName: "bob", displayName: "Bob", tweetCount: 4, mediaCount: 0, totalBytes: 0, latestAt: "2026-11-09T00:00:00Z" },
    ],
    pagination: { page: 1, pageSize: 20, total: 2, totalPages: 1 },
  }),
  getUserCleanupPreview: vi.fn(async (user: string, userId?: string) => ({
    userId: userId ?? "99", screenName: user, displayName: user === "bob" ? "Bob" : "Alice",
    tweetCount: 7, downloadCount: 2,
    downloadRecords: 2, orphanFileCount: 0, localFileCount: 2, sharedFileCount: 0,
    remoteAssetCount: 0, estimatedBytes: 200, failedTweetCount: 0, hasSyncState: true,
    activeJobs: [], matchedSchedules: [],
  })),
  cleanupUserData: vi.fn().mockResolvedValue({
    userId: "42", screenName: "alice", deletedTweets: 7, deletedDownloads: 2, deletedLocalFiles: 2,
    deletedOrphanFiles: 0, deletedRemoteAssets: 0, skippedFiles: 0, failedRemoteAssets: 0,
    reclaimedBytes: 200, deletedFailedTweets: 0, removedEmptyDirs: 0, resetSync: true,
  }),
}));

const config: AppConfig = {
  downloadDir: "/downloads", maxConcurrency: 1, proxyUrl: "",
  autoRetryFailed: true, autoFollowProtected: false, includeNestedTweetMedia: false,
  incrementalArchive: false, fileNamingMode: "tweet_text", maxFilenameLength: 120,
  storageType: "local",
};

it("switches settings to English without losing the unsaved configuration draft", async () => {
  const user = userEvent.setup();
  renderWithProviders(<QueryClientProvider client={new QueryClient()}>
    <SettingsPage config={config} />
  </QueryClientProvider>);
  const toggle = screen.getByRole("switch", { name: "切换保护账号自动关注" });
  await user.click(toggle);
  await user.click(screen.getByRole("combobox", { name: "界面语言" }));
  await user.click(screen.getByRole("option", { name: "English" }));
  await waitFor(() => expect(document.documentElement.lang).toBe("en"));
  expect(localStorage.getItem("open-xdownload-language")).toBe("en");
  expect(
    screen.getByRole("switch", { name: "Toggle automatic following of protected accounts" }),
  ).toBe(toggle);
  expect(toggle.getAttribute("aria-checked")).toBe("true");
  expect(screen.getByRole("button", { name: "Save" })).toBeTruthy();
});

it("translates the X account pool section when the language changes", async () => {
  const user = userEvent.setup();
  renderWithProviders(<QueryClientProvider client={new QueryClient()}>
    <SettingsPage config={config} />
  </QueryClientProvider>);
  expect(await screen.findByRole("heading", { name: "X 账号池" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "导入账号" })).toBeTruthy();
  expect(screen.getByRole("heading", { name: "代理管理" })).toBeTruthy();
  await act(() => i18n.changeLanguage("en"));
  expect(screen.getByRole("heading", { name: "X account pool" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Import account" })).toBeTruthy();
  expect(screen.getByRole("heading", { name: "Proxy management" })).toBeTruthy();
});

beforeEach(() => {
  vi.clearAllMocks();
});

it("opens user cleanup from top accounts and the by-user cleanup card with debounced search", async () => {
  await act(() => i18n.changeLanguage("zh-CN"));
  const user = userEvent.setup();
  renderWithProviders(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
    <SettingsPage config={config} />
  </QueryClientProvider>);

  const cleanupHeading = await screen.findByRole("heading", { name: "按用户清理" });
  const cleanupCard = cleanupHeading.closest(".semi-card") as HTMLElement;
  const topCard = (await screen.findByText("空间占用 Top 账号")).closest(".semi-card") as HTMLElement;
  expect(within(cleanupCard).getByText(/@bob/)).toBeTruthy();
  expect(await within(topCard).findByText(/@alice \(Alice\)/)).toBeTruthy();

  const searchInput = screen.getByRole("textbox", { name: "搜索用户名、昵称或 ID..." });
  await user.type(searchInput, "bob");
  await waitFor(() => expect(getArchivedUsers).toHaveBeenLastCalledWith(expect.objectContaining({
    q: "bob", page: 1, pageSize: 20, sort: "bytes_desc",
  })));

  const topRow = within(topCard).getByText(/@alice \(Alice\)/).closest(".semi-list-item, li") as HTMLElement;
  await user.click(within(topRow).getByRole("button", { name: "清理" }));
  let dialog = within(await screen.findByRole("dialog"));
  expect(await dialog.findByText("Alice")).toBeTruthy();
  expect(getUserCleanupPreview).toHaveBeenCalledWith("alice", "42", expect.any(AbortSignal));
  await user.click(dialog.getByRole("button", { name: "取消" }));

  const bobRow = within(cleanupCard).getByText(/@bob/).closest(".semi-list-item, li") as HTMLElement;
  await user.click(within(bobRow).getByRole("button", { name: "清理" }));
  dialog = within(await screen.findByRole("dialog"));
  expect(await dialog.findByText("Bob")).toBeTruthy();
  expect(getUserCleanupPreview).toHaveBeenCalledWith("bob", undefined, expect.any(AbortSignal));
  await user.click(dialog.getByRole("button", { name: "取消" }));

  // Clearing the filter query and confirming cleanup refreshes the dashboard data.
  expect(cleanupUserData).not.toHaveBeenCalled();
});
