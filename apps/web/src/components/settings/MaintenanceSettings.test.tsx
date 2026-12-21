// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import {
  archiveScheduleQueryRoot,
  configQueryRoot,
  getCleanupOptions,
  getMaintenanceStats,
  importConfigBundle,
  proxiesQueryRoot,
  xAccountsQueryRoot,
} from "../../lib/api";
import { fireEvent, renderWithProviders, screen, waitFor } from "../../test/render";
import { MaintenanceSettings } from "./MaintenanceSettings";

vi.mock("../../lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/api")>()),
  getMaintenanceStats: vi.fn(),
  getCleanupOptions: vi.fn(),
  importConfigBundle: vi.fn(),
}));

function makeJsonFile(content: string, name = "config-bundle.json", sizeOverride?: number): File {
  const file = new File([content], name, { type: "application/json" });
  if (typeof file.text !== "function") {
    Object.defineProperty(file, "text", { value: async () => content });
  }
  if (sizeOverride !== undefined) {
    Object.defineProperty(file, "size", { value: sizeOverride });
  }
  return file;
}

function renderMaintenance() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return {
    client,
    ...renderWithProviders(
      <QueryClientProvider client={client}>
        <MaintenanceSettings />
      </QueryClientProvider>,
    ),
  };
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(getMaintenanceStats).mockResolvedValue({
    downloadDir: "/downloads",
    diskTotalBytes: 1000,
    diskFreeBytes: 500,
    diskAvailable: true,
    totalTweets: 10,
    totalDownloads: 20,
    totalBytes: 2048,
    byKind: { images: { count: 20, bytes: 2048 } },
    topUsers: [],
    duplicateGroups: 0,
    duplicateBytes: 0,
    databaseBytes: 1024,
  });
  vi.mocked(getCleanupOptions).mockResolvedValue({
    targets: [],
    users: [],
    cache: {
      thumbnailsCount: 0,
      thumbnailsBytes: 0,
      avatarsCount: 0,
      avatarsBytes: 0,
      databaseBytes: 1024,
      reclaimableDatabaseBytes: 0,
    },
    duplicateGroups: 0,
    duplicateBytes: 0,
  });
  vi.mocked(importConfigBundle).mockResolvedValue({
    ok: true,
    createdSchedules: 2,
    createdProxies: 1,
    updatedProxies: 1,
    skippedProxies: 0,
  } as never);
});

it("shows confirmation modal summarizing global filter, proxies, and schedules before importing and invalidates related queries", async () => {
  const user = userEvent.setup();
  const { client, container } = renderMaintenance();
  const invalidateSpy = vi.spyOn(client, "invalidateQueries");

  await screen.findByText("备份与配置迁移");
  const fileInput = container.querySelector('input[type="file"]') as HTMLInputElement;
  expect(fileInput).toBeTruthy();

  const bundle = {
    version: 2,
    archiveFilter: { excludeRetweets: true },
    proxies: [
      { name: "p1", url: "http://127.0.0.1:7890", api: true, media: true },
      { name: "p2", url: "http://***@127.0.0.1:7891", api: true, media: false },
    ],
    schedules: [
      { name: "每日归档", enabled: true, intervalMinutes: 1440, items: [] },
    ],
  };
  const file = makeJsonFile(JSON.stringify(bundle), "backup-2026.json");

  fireEvent.change(fileInput, { target: { files: [file] } });

  // Confirmation modal opens BEFORE calling importConfigBundle
  expect(await screen.findByText("确认导入配置包")).toBeTruthy();
  expect(screen.getByText("backup-2026.json")).toBeTruthy();
  expect(screen.getByText(/全局归档过滤规则：将被配置包内容覆盖/)).toBeTruthy();
  expect(screen.getByText(/代理配置：包含 2 条/)).toBeTruthy();
  expect(screen.getByText(/定时计划：将新增 1 个计划/)).toBeTruthy();
  expect(importConfigBundle).not.toHaveBeenCalled();

  // Cancel closes modal without importing
  await user.click(screen.getByRole("button", { name: "取消" }));
  await waitFor(() => expect(screen.queryByText("确认导入配置包")).toBeNull());
  expect(importConfigBundle).not.toHaveBeenCalled();

  // Re-select and confirm import (SemiUpload remounts <input type="file"> via resetInput)
  const freshInput = container.querySelector('input[type="file"]') as HTMLInputElement;
  const reselectedFile = makeJsonFile(JSON.stringify(bundle), "backup-2026.json");
  fireEvent.change(freshInput, { target: { files: [reselectedFile] } });
  expect(await screen.findByText("确认导入配置包")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "确认导入" }));

  await waitFor(() => expect(importConfigBundle).toHaveBeenCalledWith(bundle, expect.anything()));
  await waitFor(() => {
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: configQueryRoot });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: archiveScheduleQueryRoot });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: proxiesQueryRoot });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: xAccountsQueryRoot });
  });
});

it("rejects config bundle files larger than 2 MiB without opening confirmation modal or calling API", async () => {
  const { container } = renderMaintenance();
  await screen.findByText("备份与配置迁移");
  const fileInput = container.querySelector('input[type="file"]') as HTMLInputElement;

  const oversized = makeJsonFile("{}", "huge.json", 2 * 1024 * 1024 + 1);
  fireEvent.change(fileInput, { target: { files: [oversized] } });

  await waitFor(() => expect(screen.getByText("配置包文件大小不能超过 2 MB")).toBeTruthy());
  expect(screen.queryByText("确认导入配置包")).toBeNull();
  expect(importConfigBundle).not.toHaveBeenCalled();
});

it("displays warning feedback when skippedProxies > 0 or scheduleErrors are returned", async () => {
  vi.mocked(importConfigBundle).mockResolvedValue({
    ok: true,
    createdSchedules: 1,
    createdProxies: 0,
    updatedProxies: 1,
    skippedProxies: 2,
    scheduleErrors: ["计划 #2: cron 表达式无效"],
  } as never);
  const user = userEvent.setup();
  const { container } = renderMaintenance();
  await screen.findByText("备份与配置迁移");
  const fileInput = container.querySelector('input[type="file"]') as HTMLInputElement;

  const file = makeJsonFile(
    JSON.stringify({
      version: 2,
      proxies: [{ name: "p1", url: "http://***@127.0.0.1:7890", api: true, media: true }],
      schedules: [{ name: "bad", enabled: true, intervalMinutes: 60, items: [] }],
    }),
  );
  fireEvent.change(fileInput, { target: { files: [file] } });
  expect(await screen.findByText("确认导入配置包")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "确认导入" }));

  expect(await screen.findByText("部分配置项未导入")).toBeTruthy();
  expect(screen.getByText(/已跳过 2 个代理/)).toBeTruthy();
  expect(screen.getByText("计划 #2: cron 表达式无效")).toBeTruthy();
});
