// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import React from "react";
import { expect, it, vi } from "vitest";
import { renderWithProviders, screen } from "../test/render";
import { SettingsPage } from "./SettingsPage";
import { act, waitFor } from "@testing-library/react";
import i18n from "../lib/i18n";
import type { AppConfig } from "../lib/api";

vi.mock("../lib/api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../lib/api")>(),
  getXAccounts: vi.fn().mockResolvedValue({ scraper: "legacy", accounts: [] }),
  getProxies: vi.fn().mockResolvedValue({ proxies: [], envOverridden: false }),
  getCleanupOptions: vi.fn().mockResolvedValue({
    targets: [],
    users: [],
    cache: { thumbnailsCount: 0, thumbnailsBytes: 0, avatarsCount: 0, avatarsBytes: 0, databaseBytes: 0, reclaimableDatabaseBytes: 0 },
    duplicateGroups: 0, duplicateBytes: 0,
  }),
  getMaintenanceStats: vi.fn().mockResolvedValue({
    downloadDir: "/downloads", diskTotalBytes: 0, diskFreeBytes: 0, diskAvailable: false,
    totalTweets: 10, totalDownloads: 2, totalBytes: 200, byKind: {},
    topUsers: [{ userId: "42", screenName: "alice", displayName: "Alice", avatarUrl: "", mediaCount: 2, totalBytes: 200, latestAt: "2026-11-10T00:00:00Z" }],
    duplicateGroups: 0, duplicateBytes: 0, databaseBytes: 100,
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
