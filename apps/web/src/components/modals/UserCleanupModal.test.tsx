// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import React from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, libraryDownloadsQueryRoot, libraryUsersQueryRoot, maintenanceStatsQueryRoot } from "../../lib/api";
import {
  archivedUsersQueryRoot,
  cleanupUserData,
  getUserCleanupPreview,
  tweetAuthorsQueryKey,
  tweetsFeedQueryRoot,
  tweetsQueryKey,
  type UserCleanupPreview,
  type UserCleanupResult,
} from "../../lib/archive";
import { renderWithProviders, screen, waitFor } from "../../test/render";
import { toast } from "../semi";
import { UserCleanupModal, type UserCleanupModalProps } from "./UserCleanupModal";

vi.mock("../../lib/archive", async (original) => ({
  ...await original<typeof import("../../lib/archive")>(),
  cleanupUserData: vi.fn(),
  getUserCleanupPreview: vi.fn(),
}));

const preview: UserCleanupPreview = {
  userId: "42",
  screenName: "alice",
  displayName: "Alice",
  avatarUrl: "https://example.com/alice.jpg",
  tweetCount: 5,
  downloadCount: 3,
  downloadRecords: 4,
  orphanFileCount: 2,
  localFileCount: 2,
  sharedFileCount: 1,
  remoteAssetCount: 1,
  estimatedBytes: 2048,
  failedTweetCount: 2,
  hasSyncState: true,
  activeJobs: [],
  matchedSchedules: [],
};

const result: UserCleanupResult = {
  userId: "42",
  screenName: "alice",
  deletedTweets: 5,
  deletedDownloads: 3,
  deletedLocalFiles: 2,
  deletedOrphanFiles: 2,
  deletedRemoteAssets: 1,
  skippedFiles: 1,
  failedRemoteAssets: 0,
  reclaimedBytes: 2048,
  deletedFailedTweets: 2,
  removedEmptyDirs: 1,
  resetSync: true,
};

function renderModal(props: Partial<UserCleanupModalProps> = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const invalidate = vi.spyOn(client, "invalidateQueries");
  const onClose = vi.fn();
  const onCleaned = vi.fn();
  const ui = (next: Partial<UserCleanupModalProps> = {}) => (
    <QueryClientProvider client={client}>
      <UserCleanupModal
        open
        target={{ screenName: "alice", displayName: "Alice", userId: "42" }}
        onClose={onClose}
        onCleaned={onCleaned}
        {...props}
        {...next}
      />
    </QueryClientProvider>
  );
  const view = renderWithProviders(ui());
  return { client, invalidate, onClose, onCleaned, view, rerender: (next: Partial<UserCleanupModalProps>) => view.rerender(ui(next)) };
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(getUserCleanupPreview).mockResolvedValue(preview);
  vi.mocked(cleanupUserData).mockResolvedValue(result);
});

describe("UserCleanupModal", () => {
  it("loads preview data, defaults both options to checked, and submits the expected payload", async () => {
    const user = userEvent.setup();
    const { onClose, onCleaned } = renderModal();

    expect(getUserCleanupPreview).toHaveBeenCalledWith("alice", "42", expect.any(AbortSignal));
    expect(await screen.findByText("Alice")).toBeTruthy();
    expect(screen.getByText("5")).toBeTruthy();
    expect(screen.getByText("3")).toBeTruthy();
    expect(screen.getByText("2.0 KB")).toBeTruthy();

    const deleteFiles = screen.getByRole("checkbox", { name: "同时删除本地、NAS 与 S3 物理文件" }) as HTMLInputElement;
    const resetSync = screen.getByRole("checkbox", { name: "同时重置同步游标与失败队列" }) as HTMLInputElement;
    expect(deleteFiles.checked).toBe(true);
    expect(resetSync.checked).toBe(true);

    await user.click(screen.getByRole("button", { name: "确认清理" }));
    await waitFor(() => expect(vi.mocked(cleanupUserData).mock.calls[0]?.[0]).toEqual({
      user: "alice",
      userId: "42",
      deleteFiles: true,
      resetSync: true,
    }));
    await waitFor(() => expect(onCleaned).toHaveBeenCalledWith(result));
    expect(onClose).toHaveBeenCalled();
  });

  it("sends unselected options when checkboxes are cleared", async () => {
    const user = userEvent.setup();
    renderModal();
    await screen.findByText("Alice");
    await user.click(screen.getByRole("checkbox", { name: "同时删除本地、NAS 与 S3 物理文件" }));
    await user.click(screen.getByRole("checkbox", { name: "同时重置同步游标与失败队列" }));
    await user.click(screen.getByRole("button", { name: "确认清理" }));
    await waitFor(() => expect(vi.mocked(cleanupUserData).mock.calls[0]?.[0]).toEqual({
      user: "alice",
      userId: "42",
      deleteFiles: false,
      resetSync: false,
    }));
  });

  it("invalidates all related queries and shows a success toast after cleanup", async () => {
    const user = userEvent.setup();
    const successToast = vi.spyOn(toast, "success");
    const { invalidate } = renderModal();
    await screen.findByText("Alice");
    await user.click(screen.getByRole("button", { name: "确认清理" }));
    await waitFor(() => expect(successToast).toHaveBeenCalled());
    const call = successToast.mock.calls.find(([options]) => String(options?.message).includes("alice"));
    expect(call).toBeTruthy();
    expect(String(call![0].description)).toContain("2.0 KB");
    for (const key of [
      tweetsFeedQueryRoot,
      tweetsQueryKey,
      tweetAuthorsQueryKey,
      libraryDownloadsQueryRoot,
      libraryUsersQueryRoot,
      maintenanceStatsQueryRoot,
      archivedUsersQueryRoot,
    ]) {
      expect(invalidate).toHaveBeenCalledWith({ queryKey: key });
    }
  });

  it("disables confirmation when active jobs conflict and shows the schedule warning", async () => {
    vi.mocked(getUserCleanupPreview).mockResolvedValue({
      ...preview,
      activeJobs: [{ id: 9, kind: "user", status: "running", title: "Alice archive" }],
      matchedSchedules: [{ id: 3, name: "Daily alice", enabled: true }],
    });
    renderModal();
    expect(await screen.findByText("存在正在运行的关联任务，暂时无法清理")).toBeTruthy();
    expect(screen.getByText(/Alice archive/)).toBeTruthy();
    expect(screen.getByText("该用户命中定时归档计划")).toBeTruthy();
    expect(screen.getByText(/Daily alice/)).toBeTruthy();
    const confirm = screen.getByRole("button", { name: "确认清理" }) as HTMLButtonElement;
    expect(confirm.disabled).toBe(true);
  });

  it("disables confirmation when there is nothing to clean up", async () => {
    vi.mocked(getUserCleanupPreview).mockResolvedValue({
      ...preview,
      tweetCount: 0,
      downloadCount: 0,
      downloadRecords: 0,
      orphanFileCount: 0,
      failedTweetCount: 0,
      hasSyncState: false,
    });
    renderModal();
    expect(await screen.findByText("暂无可清理数据")).toBeTruthy();
    expect((screen.getByRole("button", { name: "确认清理" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("refetches the preview and displays the error on 409 conflict", async () => {
    const user = userEvent.setup();
    const errorToast = vi.spyOn(toast, "error");
    vi.mocked(cleanupUserData).mockRejectedValueOnce(new ApiError("存在活跃任务，无法清理", 409));
    vi.mocked(getUserCleanupPreview)
      .mockResolvedValueOnce(preview)
      .mockResolvedValueOnce({
        ...preview,
        activeJobs: [{ id: 11, kind: "user", status: "queued", title: "Queued alice" }],
      });
    renderModal();
    await screen.findByText("Alice");
    await user.click(screen.getByRole("button", { name: "确认清理" }));
    await waitFor(() => expect(getUserCleanupPreview).toHaveBeenCalledTimes(2));
    expect((await screen.findAllByText("存在活跃任务，无法清理")).length).toBeGreaterThan(0);
    expect(await screen.findByText("存在正在运行的关联任务，暂时无法清理")).toBeTruthy();
    expect(errorToast).toHaveBeenCalled();
    expect((screen.getByRole("button", { name: "确认清理" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("shows preview error with retry and reloads when target changes", async () => {
    const user = userEvent.setup();
    vi.mocked(getUserCleanupPreview)
      .mockRejectedValueOnce(new Error("预览失败"))
      .mockResolvedValueOnce(preview)
      .mockResolvedValue({ ...preview, screenName: "bob", userId: "43", displayName: "Bob" });
    const { rerender } = renderModal();
    expect(await screen.findByText("加载清理预览失败")).toBeTruthy();
    expect(screen.getByText("预览失败")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "重试" }));
    await screen.findByText("Alice");

    rerender({ target: { screenName: "bob", displayName: "Bob", userId: "43" } });
    await waitFor(() => expect(getUserCleanupPreview).toHaveBeenLastCalledWith("bob", "43", expect.any(AbortSignal)));
    expect(await screen.findByText("Bob")).toBeTruthy();
  });
});
