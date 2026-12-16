// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import * as api from "../../lib/api";
import { TooltipProvider } from "../semi";
import { DuplicatesDrawer } from "./DuplicatesDrawer";

vi.mock("../../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../lib/api")>();
  return {
    ...actual,
    getDuplicates: vi.fn(),
    startDuplicateScan: vi.fn(),
    cleanDuplicates: vi.fn(),
  };
});

const list: api.DuplicateList = {
  scan: {
    jobId: 7,
    status: "completed",
    phase: "done",
    roots: ["/media"],
    files: 3,
    candidates: 2,
    groups: 1,
    duplicateFiles: 2,
    reclaimableBytes: 1024,
    freedBytes: 0,
    startedAt: "2026-11-17T10:00:00Z",
    error: "",
  },
  groups: [{
    id: 11,
    scanId: 7,
    hash: "hash",
    size: 1024,
    kind: "image",
    fileCount: 2,
    reclaimableBytes: 1024,
    status: "pending",
    keepPath: "",
    keepByStrategy: { referenced: "/media/a.png", oldest: "/media/a.png", newest: "/media/b.png", shortest: "/media/a.png" },
    freedBytes: 0,
    error: "",
    files: [
      {
        id: 1,
        path: "/media/a.png",
        size: 1024,
        modNs: 1,
        downloadRefs: 2,
        assetRefs: 1,
        sampleDownloadId: 1,
        sampleTweetId: "tweet-1",
        sampleUsername: "alice",
        status: "present",
        fileUrl: "/file?a",
        previewUrl: "/file?a",
      },
      {
        id: 2,
        path: "/media/b.png",
        size: 1024,
        modNs: 2,
        downloadRefs: 0,
        assetRefs: 0,
        status: "present",
        fileUrl: "/file?b",
        previewUrl: "/file?b",
      },
    ],
  }],
  total: 1,
  page: 1,
  pageSize: 20,
  counts: { pending: 1 },
};

function renderDrawer() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  return render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <DuplicatesDrawer open onClose={() => {}} />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

describe("DuplicatesDrawer", () => {
  beforeEach(() => {
    vi.mocked(api.getDuplicates).mockResolvedValue(list);
    vi.mocked(api.startDuplicateScan).mockResolvedValue({ id: 8 } as api.Job);
    vi.mocked(api.cleanDuplicates).mockResolvedValue({ job: { id: 9 } as api.Job, groups: 1, reclaimableBytes: 1024 });
  });

  afterEach(() => {
    cleanup();
    vi.clearAllMocks();
  });

  it("lists duplicate groups and predicts the kept file", async () => {
    renderDrawer();
    expect(await screen.findByText("/media/a.png")).toBeTruthy();
    expect(screen.getByText("/media/b.png")).toBeTruthy();
    expect(screen.getByText("2 个相同文件")).toBeTruthy();
    expect(screen.getByText("@alice")).toBeTruthy();
    // 引用数更多的 a.png 是默认保留项。
    const keepLabels = screen.getAllByText("将保留");
    expect(keepLabels).toHaveLength(1);
    expect(keepLabels[0].closest("li")?.textContent).toContain("/media/a.png");
    expect(screen.getByText("已选 1 组，可释放 1.0 KB")).toBeTruthy();
  });

  it("keeps an uncached second page selected while it loads", async () => {
    vi.mocked(api.getDuplicates).mockImplementation(async ({ page }) => ({
      ...list, page, total: 21, groups: [{ ...list.groups[0], id: page }],
    }));
    renderDrawer();
    await screen.findByText("/media/a.png");
    await userEvent.click(screen.getByRole("button", { name: "下一页" }));
    expect(await screen.findByLabelText("重复分组 2")).toBeTruthy();
  });

  it("keeps explicit exclusions across pages when selecting all on another page", async () => {
    vi.mocked(api.getDuplicates).mockImplementation(async ({ page }) => ({
      ...list, page, total: 21, groups: [{ ...list.groups[0], id: page }],
    }));
    renderDrawer();
    await screen.findByLabelText("重复分组 1");
    const pageOneGroup = screen.getByRole("checkbox", { name: "选择该分组" }) as HTMLInputElement;
    await userEvent.click(pageOneGroup);
    expect(pageOneGroup.checked).toBe(false);

    await userEvent.click(screen.getByRole("button", { name: "下一页" }));
    await screen.findByLabelText("重复分组 2");
    const pageTwoGroup = screen.getByRole("checkbox", { name: "选择该分组" }) as HTMLInputElement;
    await userEvent.click(pageTwoGroup);
    expect(pageTwoGroup.checked).toBe(false);

    const selectAll = screen.getByRole("checkbox", { name: "全选本页" }) as HTMLInputElement;
    await userEvent.click(selectAll);
    expect(pageTwoGroup.checked).toBe(true);

    await userEvent.click(screen.getByRole("button", { name: "上一页" }));
    await screen.findByLabelText("重复分组 1");
    expect((screen.getByRole("checkbox", { name: "选择该分组" }) as HTMLInputElement).checked).toBe(false);
  });

  it("uses the server ranking again after switching back from manual selection", async () => {
    // 交互步骤较多，整套测试并行时默认 5 秒用例超时容易不够；用角色定位选项，避免点到下拉关闭动画中的旧节点。
    const user = userEvent.setup({ delay: null });
    renderDrawer();
    await screen.findByText("/media/a.png");
    const chooseStrategy = async (label: string) => {
      await user.click(screen.getByRole("combobox", { name: "保留策略" }));
      await user.click(await screen.findByRole("option", { name: new RegExp(label) }));
      await waitFor(() => expect(screen.queryByRole("option", { name: new RegExp(label) })).toBeNull(), { timeout: 3000 });
    };
    // 默认策略就是「引用最多优先」，先切到手动再切回来。
    await chooseStrategy("手动选择保留文件");
    await user.click(await screen.findByText("改为保留"));
    expect(screen.getByText("将保留").closest("li")?.textContent).toContain("/media/b.png");
    await chooseStrategy("引用最多优先");
    await waitFor(() => expect(screen.getByText("将保留").closest("li")?.textContent).toContain("/media/a.png"), { timeout: 5000 });
  }, 20000);

  it("starts a scan from the toolbar", async () => {
    renderDrawer();
    await screen.findByText("/media/a.png");
    await userEvent.click(screen.getByRole("button", { name: "重新扫描" }));
    await waitFor(() => expect(api.startDuplicateScan).toHaveBeenCalledTimes(1));
  });

  it("submits selected groups for cleanup", async () => {
    renderDrawer();
    await screen.findByText("/media/a.png");
    await userEvent.click(screen.getByRole("button", { name: "清理选中分组" }));
    const confirm = await screen.findByRole("button", { name: "确认清理" });
    await userEvent.click(confirm);
    await waitFor(() => expect(api.cleanDuplicates).toHaveBeenCalledWith(expect.objectContaining({
      scanId: 7,
      strategy: "referenced",
      groupIds: [11],
    })));
  });

  it("uses thumbnail endpoint with async decoding for images and avoids rendering video .mp4 in img", async () => {
    vi.mocked(api.getDuplicates).mockResolvedValue({
      ...list,
      groups: [
        list.groups[0],
        {
          ...list.groups[0],
          id: 12,
          kind: "video",
          files: [
            {
              id: 3,
              path: "/media/clip.mp4",
              size: 4096,
              modNs: 3,
              downloadRefs: 1,
              assetRefs: 0,
              status: "present",
              fileUrl: "/api/library/downloads/3/file",
              previewUrl: "/media/clip.mp4",
            },
          ],
        },
      ],
      total: 2,
    });
    renderDrawer();
    await screen.findByText("/media/a.png");

    const imgs = Array.from(document.querySelectorAll(".dedup-thumb img"));
    expect(imgs.some(img => img.getAttribute("src") === "/api/library/downloads/1/thumbnail" && img.getAttribute("decoding") === "async")).toBe(true);
    expect(imgs.some(img => (img.getAttribute("src") ?? "").includes(".mp4"))).toBe(false);
  });
});
