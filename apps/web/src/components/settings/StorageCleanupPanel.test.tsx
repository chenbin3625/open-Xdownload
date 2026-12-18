// @vitest-environment jsdom
import React from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import { renderWithProviders, screen } from "../../test/render";
import {
  executeStorageCleanup,
  getCleanupOptions,
  previewStorageCleanup,
  type CleanupOptions,
  type CleanupPreview,
  type CleanupResult,
} from "../../lib/api";
import { StorageCleanupPanel, type CleanupPreset } from "./StorageCleanupPanel";

vi.mock("../../lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/api")>()),
  getCleanupOptions: vi.fn(),
  previewStorageCleanup: vi.fn(),
  executeStorageCleanup: vi.fn(),
}));

const options: CleanupOptions = {
  targets: [
    { id: "local", name: "Local", type: "local", count: 3, bytes: 3000 },
    { id: "nas", name: "NAS", type: "nas", count: 1, bytes: 1000 },
    { id: "s3", name: "S3 Archive", type: "s3", count: 2, bytes: 5000 },
    { id: "__legacy_local__", name: "Legacy", type: "local", count: 1, bytes: 100 },
  ],
  users: [
    { screenName: "alice", displayName: "Alice", avatarUrl: "", mediaCount: 3, totalBytes: 3000, latestAt: "2026-01-01T00:00:00Z" },
  ],
  cache: {
    thumbnailsCount: 2,
    thumbnailsBytes: 100,
    avatarsCount: 1,
    avatarsBytes: 10,
    databaseBytes: 1000,
    reclaimableDatabaseBytes: 500,
  },
  duplicateGroups: 2,
  duplicateBytes: 400,
};

const mediaPreview: CleanupPreview = {
  mode: "media",
  fileCount: 2,
  recordCount: 2,
  reclaimableBytes: 2048,
  excludedStarredCount: 1,
  deletedTweetCount: 1,
  dedupedRecords: 0,
  duplicateGroups: 0,
  databaseReclaimableBytes: 0,
  byKind: { images: { count: 2, bytes: 2048 } },
  byTarget: { local: { count: 2, bytes: 2048 } },
  samples: [
    {
      path: "/downloads/a.jpg",
      kind: "images",
      user: "alice",
      targetId: "local",
      targetName: "Local",
      bytes: 2048,
      date: "2024-01-01T00:00:00Z",
    },
  ],
  truncated: false,
  warnings: ["已跳过 1 条已星标媒体"],
};

const executeResult: CleanupResult = {
  mode: "media",
  deletedFiles: 2,
  deletedRecords: 2,
  deletedTweets: 1,
  dedupedRecords: 0,
  reclaimedBytes: 2048,
  skippedFiles: 0,
  excludedStarredCount: 1,
  warnings: [],
};

function renderPanel(props: { preset?: CleanupPreset | null; onCleaned?: () => void } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithProviders(
    <QueryClientProvider client={client}>
      <StorageCleanupPanel {...props} />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(getCleanupOptions).mockResolvedValue(structuredClone(options));
  vi.mocked(previewStorageCleanup).mockResolvedValue(structuredClone(mediaPreview));
  vi.mocked(executeStorageCleanup).mockResolvedValue(structuredClone(executeResult));
});

it("renders all cleanup modes and options statistics", async () => {
  const user = userEvent.setup();
  renderPanel();
  await waitFor(() => expect(getCleanupOptions).toHaveBeenCalled());
  expect(await screen.findByRole("tab", { name: "按条件清理" })).toBeTruthy();
  expect(screen.getByText(/重复文件组: 2/)).toBeTruthy();
  // 条件表单中的存储目标展示类型标签与占用。
  expect(await screen.findByText("Local")).toBeTruthy();
  expect(screen.getByText("S3")).toBeTruthy();
  expect(screen.getByText("3 · 2.9 KB")).toBeTruthy();

  await user.click(screen.getByRole("tab", { name: "重复文件" }));
  expect(screen.getByRole("combobox", { name: "保留策略" })).toBeTruthy();
  await user.click(screen.getByRole("tab", { name: "孤儿文件" }));
  expect(screen.getByText(/仅扫描本地\/NAS 存储根/)).toBeTruthy();
  await user.click(screen.getByRole("tab", { name: "缓存与数据库" }));
  expect(screen.getByText("缩略图缓存")).toBeTruthy();
  expect(screen.getByText("头像缓存")).toBeTruthy();
  expect(screen.getByText("SQLite 数据库压缩")).toBeTruthy();
  expect(screen.getByText(/可回收 500 B/)).toBeTruthy();
});

it("previews conditions and invalidates the preview when conditions change", async () => {
  const user = userEvent.setup();
  renderPanel();
  await waitFor(() => expect(getCleanupOptions).toHaveBeenCalled());

  const executeButton = screen.getByRole("button", { name: "执行清理" }) as HTMLButtonElement;
  expect(executeButton.disabled).toBe(true);

  await user.click(screen.getByRole("checkbox", { name: "图片" }));
  await user.click(screen.getByRole("button", { name: "扫描预览" }));
  await waitFor(() => expect(previewStorageCleanup).toHaveBeenCalledTimes(1));
  expect(vi.mocked(previewStorageCleanup).mock.calls[0][0]).toMatchObject({
    mode: "media",
    kinds: ["images"],
    excludeStarred: true,
    deleteTweets: false,
    dateField: "created_at",
  });
  expect((await screen.findAllByText("2.0 KB")).length).toBeGreaterThan(0);
  expect(screen.getByText("已跳过 1 条已星标媒体")).toBeTruthy();
  expect(screen.getByText("查看样本明细 (1)")).toBeTruthy();
  expect(executeButton.disabled).toBe(false);

  // 任意条件变更立即使旧预览过期并禁用执行。
  await user.click(screen.getByRole("checkbox", { name: "视频" }));
  expect(executeButton.disabled).toBe(true);
  expect(screen.getByText("条件已变更，需重新扫描预览")).toBeTruthy();
  expect(screen.getByText("筛选条件已变更，请重新扫描预览后再执行清理。")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "扫描预览" }));
  await waitFor(() => expect(previewStorageCleanup).toHaveBeenCalledTimes(2));
  expect(vi.mocked(previewStorageCleanup).mock.calls[1][0]).toMatchObject({ kinds: ["images", "videos"] });
  expect(executeButton.disabled).toBe(false);
});

it("requires confirmation before executing and reports results", async () => {
  const onCleaned = vi.fn();
  const user = userEvent.setup();
  renderPanel({ onCleaned });
  await waitFor(() => expect(getCleanupOptions).toHaveBeenCalled());

  await user.click(screen.getByRole("button", { name: "90天前视频" }));
  await user.click(screen.getByRole("button", { name: "扫描预览" }));
  await waitFor(() => expect(previewStorageCleanup).toHaveBeenCalledTimes(1));
  expect(vi.mocked(previewStorageCleanup).mock.calls[0][0]).toMatchObject({
    mode: "media",
    kinds: ["videos"],
    olderThanDays: 90,
  });

  await user.click(screen.getByRole("button", { name: "执行清理" }));
  expect(screen.getByText("确认执行存储清理")).toBeTruthy();
  expect(executeStorageCleanup).not.toHaveBeenCalled();
  const confirmButton = screen.getByRole("button", { name: "确认执行" });
  await user.click(confirmButton);
  await waitFor(() => expect(executeStorageCleanup).toHaveBeenCalledTimes(1));
  expect(vi.mocked(executeStorageCleanup).mock.calls[0][0]).toMatchObject({
    mode: "media",
    kinds: ["videos"],
    olderThanDays: 90,
  });
  await waitFor(() => expect(onCleaned).toHaveBeenCalledTimes(1));
  expect((await screen.findAllByText("清理完成")).length).toBeGreaterThan(0);
  expect(screen.getAllByText("已释放 2.0 KB，删除 2 个文件").length).toBeGreaterThan(0);
});

it("applies external presets and builds duplicate requests", async () => {
  const user = userEvent.setup();
  renderPanel({ preset: { mode: "duplicates", keepStrategy: "newest", kinds: ["videos"], minBytes: 10 * 1024 * 1024 } });
  await waitFor(() => expect(getCleanupOptions).toHaveBeenCalled());
  expect(screen.getByRole("tab", { name: "重复文件" }).getAttribute("aria-selected")).toBe("true");
  await user.click(screen.getByRole("button", { name: "扫描预览" }));
  await waitFor(() => expect(previewStorageCleanup).toHaveBeenCalledTimes(1));
  expect(vi.mocked(previewStorageCleanup).mock.calls[0][0]).toEqual({
    mode: "duplicates",
    keepStrategy: "newest",
    kinds: ["videos"],
    minBytes: 10 * 1024 * 1024,
  });
});

it("builds cache cleanup requests with selected targets", async () => {
  const user = userEvent.setup();
  vi.mocked(previewStorageCleanup).mockResolvedValueOnce({
    mode: "cache",
    fileCount: 2,
    recordCount: 2,
    reclaimableBytes: 100,
    excludedStarredCount: 0,
    deletedTweetCount: 0,
    byKind: { thumbnails: { count: 2, bytes: 100 } },
    byTarget: {},
    samples: [],
    truncated: false,
    warnings: [],
  });
  renderPanel();
  await waitFor(() => expect(getCleanupOptions).toHaveBeenCalled());
  await user.click(screen.getByRole("tab", { name: "缓存与数据库" }));
  await user.click(screen.getByRole("checkbox", { name: /SQLite 数据库压缩/ }));
  await user.click(screen.getByRole("button", { name: "扫描预览" }));
  await waitFor(() => expect(previewStorageCleanup).toHaveBeenCalledTimes(1));
  expect(vi.mocked(previewStorageCleanup).mock.calls[0][0]).toEqual({
    mode: "cache",
    cacheTargets: ["thumbnails", "avatars", "vacuum"],
  });
  expect((await screen.findAllByText("100 B")).length).toBeGreaterThan(0);
});
