// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import * as commonUI from "../components/common/CommonUI";
import { TooltipProvider } from "../components/semi";
import { toast } from "../components/semi";
import type { DownloadRecord, FailedMedia, Job } from "../lib/api";
import * as api from "../lib/api";
import { TaskCenterPage } from "./TaskCenterPage";

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    getJobFiles: vi.fn(),
    getJobArchiveRuns: vi.fn(async () => ({
      items: [], page: 1, pageSize: 20, total: 0,
      summary: { users: 0, completed: 0, running: 0, failed: 0, skipped: 0, incremental: 0, firstDone: 0, firstZero: 0, tweets: 0, media: 0, existing: 0 },
    })),
    getJobArchiveUserHistory: vi.fn(async () => ({ items: [] })),
    retryFailedTweets: vi.fn(),
    cancelJob: vi.fn(),
    retryJob: vi.fn(),
  };
});

vi.mock("../components/common/CommonUI", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../components/common/CommonUI")>();
  return {
    ...actual,
    writeClipboard: vi.fn(),
  };
});

function renderWithClient(ui: React.ReactElement) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
    },
  });
  return render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>{ui}</TooltipProvider>
    </QueryClientProvider>,
  );
}

const mockJobs: Job[] = [
  {
    id: 1,
    kind: "tweet_link",
    status: "completed",
    input: "https://x.com/user/status/123",
    title: "推文 123",
    progress: 1,
    message: "下载完成",
    createdAt: "2026-09-15T08:00:00Z",
    updatedAt: "2026-09-15T08:01:00Z",
  },
  {
    id: 2,
    kind: "user",
    status: "failed",
    input: "@failed_user",
    title: "用户 failed_user",
    progress: 0.1,
    message: "任务失败",
    error: "用户不存在或已被封禁 (404 Not Found)",
    createdAt: "2026-09-15T09:00:00Z",
    updatedAt: "2026-09-15T09:01:00Z",
  },
  {
    id: 3,
    kind: "tweet_link",
    status: "completed_with_errors",
    input: "https://x.com/user/status/456",
    title: "推文 456",
    progress: 0.8,
    message: "部分媒体失败",
    error: "部分媒体链接已过期",
    createdAt: "2026-09-15T10:00:00Z",
    updatedAt: "2026-09-15T10:01:00Z",
  },
];

const mockDownloads: DownloadRecord[] = [
  {
    id: 101,
    jobId: 1,
    tweetId: "123",
    mediaUrl: "https://pbs.twimg.com/media/pic1.jpg",
    previewUrl: "",
    filePath: "/downloads/user/pic1.jpg",
    bytes: 204800,
    createdAt: "2026-09-15T08:00:30Z",
  },
  {
    id: 102,
    jobId: 1,
    tweetId: "123",
    mediaUrl: "https://video.twimg.com/video1.mp4",
    previewUrl: "",
    filePath: "/downloads/user/video1.mp4",
    bytes: 10485760,
    createdAt: "2026-09-15T08:00:45Z",
  },
];

const mockFailedMedia: FailedMedia[] = [
  {
    id: 201,
    jobId: 3,
    mediaUrl: "https://pbs.twimg.com/media/broken.jpg",
    error: "HTTP 403 Forbidden: 媒体已被删除",
    createdAt: "2026-09-15T10:00:20Z",
  },
];

beforeEach(() => {
  vi.stubGlobal("matchMedia", vi.fn(() => ({
    matches: true,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
  })));
});

afterEach(() => vi.unstubAllGlobals());

describe("TaskCenterPage 移动端", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.stubGlobal("matchMedia", vi.fn(() => ({
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })));
  });

  const props = {
    jobs: mockJobs,
    failedTweetCount: 0,
    pagination: { page: 1, pageSize: 20, total: 3, totalPages: 1 },
    onPageChange: vi.fn(),
    onPageSizeChange: vi.fn(),
    onOpenCreateModal: vi.fn(),
    onOpenFailedDrawer: vi.fn(),
  };

  it("用任务列表展示状态和进度，展开时才读取详情", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: mockDownloads, failed: [] });
    renderWithClient(<TaskCenterPage {...props} />);

    expect(screen.queryByRole("table")).toBeNull();
    expect(screen.getByRole("list", { name: "任务列表" })).toBeTruthy();
    expect(screen.getByLabelText("部分失败 · 80%")).toBeTruthy();
    expect(screen.queryByText("部分媒体链接已过期")).toBeNull();
    await user.hover(screen.getByLabelText("部分失败"));
    expect(await screen.findByText("部分媒体链接已过期")).toBeTruthy();
    expect(api.getJobFiles).not.toHaveBeenCalled();

    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    await waitFor(() => expect(screen.getByText("pic1.jpg")).toBeTruthy());
    expect(api.getJobFiles).toHaveBeenCalledWith(1, expect.any(AbortSignal));
    await user.click(screen.getByRole("dialog").querySelector<HTMLButtonElement>(".semi-sidesheet-close")!);
    await waitFor(() => expect(screen.queryByText("pic1.jpg")).toBeNull());
  });

  it.each([
    ["user", "@alice", "suspended", "已封禁"],
    ["following", "bob", "available", "资料可访问"],
    ["likes", "42", "suspended", "已封禁"],
    ["user", "@failed_user", undefined, "未知"],
    ["likes", "self", undefined, null],
    ["list", "42", undefined, null],
  ] as const)("任务详情按目标展示账户状态 %s %s", async (kind, input, targetStatus, label) => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
    const job = { ...(targetStatus ? mockJobs[0] : mockJobs[1]), kind, input, targetStatus };
    renderWithClient(<TaskCenterPage {...props} jobs={[job]} />);
    await user.click(screen.getByRole("button", { name: "查看任务详情" }));
    const dialog = within(await screen.findByRole("dialog"));
    if (label) {
      expect(dialog.getByText("目标账户状态")).toBeTruthy();
      expect(dialog.getByText(label)).toBeTruthy();
    } else {
      expect(dialog.queryByText("目标账户状态")).toBeNull();
    }
  });

  it("在任务列表里区分用户归档与关注归档", () => {
    const jobs: Job[] = [
      { ...mockJobs[1], id: 21, kind: "user", title: "用户 alice", input: "@alice" },
      { ...mockJobs[1], id: 22, kind: "following", title: "关注 alice", input: "@alice" },
    ];
    renderWithClient(
      <TaskCenterPage
        {...props}
        jobs={jobs}
        pagination={{ page: 1, pageSize: 20, total: 2, totalPages: 1 }}
      />,
    );

    expect(screen.getByText("用户归档")).toBeTruthy();
    expect(screen.getByText("关注归档")).toBeTruthy();
  });

  it("关注归档切换用户时同步更新列表和已打开的详情，单用户归档只展示实际计数", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const following: Job = {
      ...mockJobs[0], kind: "following", input: "owner", title: "关注 owner", status: "resolving",
      progress: 0, message: "关注 @owner：已获取 3 个关注用户，已处理用户 0/2，正在采集 @alice",
    };
    const single: Job = {
      ...mockJobs[0], id: 4, kind: "user", input: "carol", title: "用户 carol", status: "downloading",
      progress: 0.12, message: "已归档 1 条推文",
    };
    const page = (jobs: Job[]) => (
      <QueryClientProvider client={client}>
        <TooltipProvider><TaskCenterPage {...props} jobs={jobs} /></TooltipProvider>
      </QueryClientProvider>
    );
    const { rerender } = render(page([following, single]));
    expect(screen.getByRole("progressbar").getAttribute("aria-valuenow")).toBe("0");
    expect(screen.getByText(single.message)).toBeTruthy();
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    const dialog = await screen.findByRole("dialog");
    const next = "关注 @owner：已获取 3 个关注用户，已处理用户 1/2，正在采集 @bob";
    rerender(page([
      { ...following, status: "downloading", progress: 0.5, message: next },
      { ...single, message: "已归档 2 条推文" },
    ]));
    for (const container of [screen.getByRole("list", { name: "任务列表" }), dialog]) {
      expect(within(container).getAllByText(next).length).toBeGreaterThan(0);
      expect(within(container).getByRole("progressbar").getAttribute("aria-valuenow")).toBe("50");
    }
    expect(screen.queryByText(following.message)).toBeNull();
    expect(screen.getByText("已归档 2 条推文")).toBeTruthy();
  });

  it("保留取消、重试与搜索操作", async () => {
    const user = userEvent.setup();
    const activeJob = { ...mockJobs[0], id: 4, status: "downloading" as const };
    vi.mocked(api.cancelJob).mockResolvedValue(activeJob);
    vi.mocked(api.retryJob).mockResolvedValue(mockJobs[1]);
    renderWithClient(<TaskCenterPage {...props} jobs={[activeJob, mockJobs[1]]} />);

    const cancelButtons = screen.getAllByRole("button", { name: "取消" }) as HTMLButtonElement[];
    expect(cancelButtons.some(button => button.disabled)).toBe(true);
    await user.click(cancelButtons.find(button => !button.disabled)!);
    await waitFor(() => expect(api.cancelJob).toHaveBeenCalledWith(4, expect.anything()));
    const retryButtons = screen.getAllByRole("button", { name: "重试" }) as HTMLButtonElement[];
    expect(retryButtons.some(button => button.disabled)).toBe(true);
    await user.click(retryButtons.find(button => !button.disabled)!);
    await waitFor(() => expect(api.retryJob).toHaveBeenCalledWith(2, expect.anything()));
    await user.type(screen.getByPlaceholderText("搜索本页任务、用户名或错误..."), "failed_user");
    expect(screen.queryByText("推文 123")).toBeNull();
    expect(screen.getByText("用户 failed_user")).toBeTruthy();
  });
});

describe("TaskCenterPage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.retryJob).mockReset();
  });

  it("状态列只展示标签，进度和错误摘要悬停展示且详情仍按需加载", async () => {
    const user = userEvent.setup();
    renderWithClient(
      <TaskCenterPage
        jobs={[...mockJobs, { ...mockJobs[0], id: 4, status: "downloading", progress: 0.4, message: "正在下载媒体" }]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 3, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    expect(screen.queryByText("用户不存在或已被封禁 (404 Not Found)")).toBeNull();
    expect(screen.queryByText("下载完成")).toBeNull();
    expect(screen.queryByText("正在下载媒体")).toBeNull();
    expect(screen.queryByRole("progressbar")).toBeNull();

    await user.hover(screen.getByLabelText("失败 · 10%"));
    expect(await screen.findByText("用户不存在或已被封禁 (404 Not Found)")).toBeTruthy();

    await user.hover(screen.getByLabelText("已完成 · 100%"));
    expect(await screen.findByText("下载完成")).toBeTruthy();

    await user.hover(screen.getByLabelText("下载中 · 40%"));
    expect(await screen.findByText("正在下载媒体")).toBeTruthy();
    expect(api.getJobFiles).not.toHaveBeenCalled();
  });

  it("展开错误任务时，在详情顶部显示错误 Alert 和重试按钮", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({
      downloads: [],
      failed: [],
    });

    renderWithClient(
      <TaskCenterPage
        jobs={mockJobs}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 3, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    // 点击第二个任务（失败任务）的展开按钮
    const expandButtons = screen.getAllByLabelText("查看任务详情");
    await user.click(expandButtons[1]);

    // 验证展示了错误横幅以及具体错误信息
    await waitFor(() => {
      expect(screen.getByText("任务执行失败")).not.toBeNull();
    });
    await user.click(screen.getByRole("tab", { name: /文件/ }));
    expect(screen.getByText("任务未生成已下载文件记录")).not.toBeNull();
    // 应当展示重试按钮
    expect(screen.getByRole("button", { name: "重试此任务" })).not.toBeNull();
  });

  it.each([true, false])("prevents repeated detail retries on desktop=%s", async (desktop) => {
    vi.stubGlobal("matchMedia", vi.fn(() => ({
      matches: desktop,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })));
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
    let finishRetry!: (job: Job) => void;
    vi.mocked(api.retryJob).mockImplementation(() => new Promise<Job>((resolve) => { finishRetry = resolve; }));
    renderWithClient(
      <TaskCenterPage
        jobs={[mockJobs[1]]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );
    await user.click(screen.getByRole("button", { name: "查看任务详情" }));
    const button = screen.getByRole("button", { name: "重试此任务" }) as HTMLButtonElement;
    await user.click(button);
    await waitFor(() => expect(button.disabled).toBe(true));
    await user.click(button);
    expect(api.retryJob).toHaveBeenCalledTimes(1);
    await act(async () => finishRetry({ ...mockJobs[1], id: 99, status: "pending" }));
    await waitFor(() => expect(button.disabled).toBe(false));
  });

  it.each([true, false])("keeps other retry controls disabled while a request is pending on desktop=%s", async (desktop) => {
    vi.stubGlobal("matchMedia", vi.fn(() => ({
      matches: desktop,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })));
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
    let finishRetry!: (job: Job) => void;
    vi.mocked(api.retryJob).mockImplementation(() => new Promise<Job>((resolve) => { finishRetry = resolve; }));
    renderWithClient(
      <TaskCenterPage
        jobs={mockJobs.slice(1)}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 2, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    await user.click(screen.getByRole("button", { name: "重试此任务" }));
    await user.keyboard("{Escape}");
    const actions = screen.getAllByRole("button", { name: /^重试$/ }) as HTMLButtonElement[];
    expect(actions.every(button => button.disabled)).toBe(true);
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[1]);
    const detail = screen.getByRole("button", { name: "重试此任务" }) as HTMLButtonElement;
    expect(detail.disabled).toBe(true);
    await user.click(detail);
    expect(api.retryJob).toHaveBeenCalledTimes(1);
    await act(async () => finishRetry({ ...mockJobs[1], id: 99, status: "pending" }));
    await waitFor(() => expect(detail.disabled).toBe(false));
  });

  it("展开成功任务时，列表形式展示已下载文件及其大小和完整路径", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({
      downloads: mockDownloads,
      failed: [],
    });

    renderWithClient(
      <TaskCenterPage
        jobs={mockJobs}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 3, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    const expandButtons = screen.getAllByLabelText("查看任务详情");
    await user.click(expandButtons[0]);

    await waitFor(() => {
      expect(screen.getByText("pic1.jpg")).not.toBeNull();
    });
    expect(screen.getByText("video1.mp4")).not.toBeNull();
    expect(screen.getByText("/downloads/user/pic1.jpg")).not.toBeNull();
    expect(screen.getByText("/downloads/user/video1.mp4")).not.toBeNull();
    expect(screen.getByText("200.0 KB")).not.toBeNull();
    expect(screen.getByText("10.0 MB")).not.toBeNull();
  });

  it("下载中的任务在文件列表展示待下载与正在下载的文件", async () => {
    const user = userEvent.setup();
    const activeJob: Job = {
      ...mockJobs[0],
      id: 9,
      kind: "tweet_link",
      status: "downloading",
      progress: 0.5,
      message: "正在下载 @alice 的媒体",
    };
    vi.mocked(api.getJobFiles).mockResolvedValue({
      downloads: [],
      pending: [
        {
          tweetId: "123",
          mediaId: "m-1",
          position: 0,
          screenName: "alice",
          mediaUrl: "https://pbs.twimg.com/media/clip.mp4",
          type: "video",
          fileName: "视频文案.mp4",
        },
      ],
      failed: [],
    });

    renderWithClient(
      <TaskCenterPage
        jobs={[activeJob]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    await user.click(screen.getByLabelText("查看任务详情"));
    await waitFor(() => {
      expect(screen.getByText("视频文案.mp4")).toBeTruthy();
    });
    expect(screen.getByText("https://pbs.twimg.com/media/clip.mp4")).toBeTruthy();
    expect(screen.getAllByText("下载中").length).toBeGreaterThan(0);
    expect(screen.getByText(/正在下载的文件/)).toBeTruthy();
    expect(screen.queryByText("任务正在执行中，等待媒体拉取入库...")).toBeNull();
  });

  it("展开含有失败媒体的任务时，展示失败媒体列表", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({
      downloads: [],
      failed: mockFailedMedia,
    });

    renderWithClient(
      <TaskCenterPage
        jobs={mockJobs}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 3, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    const expandButtons = screen.getAllByLabelText("查看任务详情");
    await user.click(expandButtons[2]);

    await waitFor(() => {
      expect(screen.getByText("HTTP 403 Forbidden: 媒体已被删除")).not.toBeNull();
    });
    expect(screen.getByText("https://pbs.twimg.com/media/broken.jpg")).not.toBeNull();
  });

  it("状态筛选与搜索支持过滤失败任务", async () => {
    const user = userEvent.setup();
    renderWithClient(
      <TaskCenterPage
        jobs={mockJobs}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 3, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    // 点击部分失败分类
    const partialTab = screen.getByRole("radio", { name: /^部分失败/ });
    await user.click(partialTab);
    expect(screen.getByText("推文 456")).not.toBeNull();
    expect(screen.queryByText("用户 failed_user")).toBeNull();
    expect(screen.queryByText("推文 123")).toBeNull();

    // 切换失败分类只展示真正失败的任务
    const failedTab = screen.getByRole("radio", { name: /^失败 \(/ });
    await user.click(failedTab);
    expect(screen.getByText("用户 failed_user")).not.toBeNull();
    expect(screen.queryByText("推文 456")).toBeNull();
    expect(screen.queryByText("推文 123")).toBeNull();

    // 搜索特定错误关键词
    const searchInput = screen.getByPlaceholderText(/搜索本页任务、用户名或错误/);
    await user.type(searchInput, "封禁");
    expect(screen.getByText("用户 failed_user")).not.toBeNull();
    expect(screen.queryByText("推文 456")).toBeNull();
  });

  it("受控状态筛选：URL 还原值生效，切换时回调并回到第 1 页", async () => {
    const user = userEvent.setup();
    const onStatusFilterChange = vi.fn();
    const onPageChange = vi.fn();
    renderWithClient(
      <TaskCenterPage
        jobs={mockJobs}
        failedTweetCount={0}
        pagination={{ page: 3, pageSize: 20, total: 60, totalPages: 3 }}
        onPageChange={onPageChange}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
        statusFilter="failed"
        onStatusFilterChange={onStatusFilterChange}
      />,
    );

    // 由 URL 还原的 "failed" 直接生效：只剩真正失败的一条
    expect(screen.getByText("用户 failed_user")).not.toBeNull();
    expect(screen.queryByText("推文 456")).toBeNull();
    expect(screen.queryByText("推文 123")).toBeNull();

    const completedTabs = screen.getAllByText(/^已完成/);
    await user.click(completedTabs[completedTabs.length - 1]);
    expect(onStatusFilterChange).toHaveBeenCalledWith("completed");
    // 页码在 URL 里，切筛选必须同时回第 1 页（否则会停在空页）
    expect(onPageChange).toHaveBeenCalledWith(1);
  });

  it("受控筛选显示服务端总数，并在当前页批量重试", async () => {
    const user = userEvent.setup();
    vi.mocked(api.retryJob).mockResolvedValue({ ...mockJobs[1], id: 99, status: "pending" });
    renderWithClient(
      <TaskCenterPage
        jobs={[mockJobs[1]]}
        failedTweetCount={0}
        pagination={{ page: 2, pageSize: 1, total: 15, totalPages: 15 }}
        filterCounts={{ all: 20, active: 2, completed: 3, failed: 15, withErrors: 0 }}
        statusFilter="failed"
        kindFilter="user"
        searchKeyword="failed"
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onStatusFilterChange={vi.fn()}
        onKindFilterChange={vi.fn()}
        onSearchKeywordChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );
    expect(screen.getByText("匹配 15 条任务")).toBeTruthy();
    expect(screen.getByRole("radio", { name: /失败 \(15\)/ })).toBeTruthy();
    await user.click(screen.getByRole("checkbox", { name: "选择任务 #2" }));
    await user.click(screen.getByRole("button", { name: "批量重试" }));
    await waitFor(() => expect(api.retryJob).toHaveBeenCalledWith(2));
  });

  it("重试任务成功后提供新任务入口", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
    vi.mocked(api.retryJob).mockResolvedValue({ ...mockJobs[1], id: 99, status: "pending" });
    renderTaskCenter(0);
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[1]);
    await user.click(screen.getByRole("button", { name: "重试此任务" }));
    expect((await within(screen.getByRole("dialog")).findByRole("link", { name: "查看新任务" })).getAttribute("href")).toBe("/tasks?q=99");
  });

  it("翻页时清除上一页的批量选择", async () => {
    const user = userEvent.setup();
    function Harness() {
      const [page, setPage] = React.useState(1);
      return <TaskCenterPage
        jobs={page === 1 ? [mockJobs[1]] : [mockJobs[0]]}
        failedTweetCount={0}
        pagination={{ page, pageSize: 1, total: 2, totalPages: 2 }}
        onPageChange={setPage}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />;
    }
    renderWithClient(<Harness />);
    await user.click(screen.getByRole("checkbox", { name: "选择任务 #2" }));
    expect(screen.getByRole("toolbar", { name: "批量操作" })).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "第 2 页" }));
    await waitFor(() => expect(screen.queryByRole("toolbar", { name: "批量操作" })).toBeNull());
  });

  it("聚合展示多账号相同报错，提供账号标签云与诊断信息复制能力", async () => {
    const user = userEvent.setup();
    const mockAggregatedJob: Job = {
      id: 320,
      kind: "following",
      status: "completed_with_errors",
      input: "@chenbin3625",
      title: "关注 @chenbin3625",
      progress: 100,
      message: "归档完成：用户 262，推文 8794，下载 101，跳过 10893，失败 31",
      error:
        "读取 @ld98625239830 的媒体时间线失败: X 客户端暂时全部限流，请稍后重试 " +
        "读取 @Finngangpao 的媒体时间线失败: X 客户端暂时全部限流，请稍后重试 " +
        "另有 29 个错误",
      createdAt: "2026-09-15T15:13:00Z",
      updatedAt: "2026-09-15T15:22:00Z",
    };

    vi.mocked(api.getJobFiles).mockResolvedValue({
      downloads: [],
      failed: [],
    });

    renderWithClient(
      <TaskCenterPage
        jobs={[mockAggregatedJob]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    expect(screen.queryByText("X 客户端暂时全部限流，请稍后重试 (31项)")).toBeNull();
    await user.hover(screen.getByLabelText("部分失败 · 100%"));
    const tooltipText = await screen.findByText("X 客户端暂时全部限流，请稍后重试 (31项)");
    expect(tooltipText.parentElement?.textContent).toContain(mockAggregatedJob.message);

    // 查看任务详情
    const expandBtn = screen.getByLabelText("查看任务详情");
    await user.click(expandBtn);

    await waitFor(() => {
      expect(screen.getByText("任务处理存在异常或部分失败")).not.toBeNull();
    });

    // 验证聚合卡片与受影响账号标签
    expect(screen.getByText("31 个失败")).not.toBeNull();
    expect(screen.getByText("读取媒体时间线失败")).not.toBeNull();
    expect(screen.getByText("@ld98625239830")).not.toBeNull();
    expect(screen.getByText("@Finngangpao")).not.toBeNull();
    expect(
      screen.getByText("另有 29 个账号（相同原因已聚合）"),
    ).not.toBeNull();
    expect(screen.getByRole("button", { name: "复制错误信息" })).not.toBeNull();
  });
});


function renderTaskCenter(failedTweetCount: number) {
  return renderWithClient(
    <TaskCenterPage
      jobs={mockJobs}
      failedTweetCount={failedTweetCount}
      pagination={{ page: 1, pageSize: 20, total: 3, totalPages: 1 }}
      onPageChange={vi.fn()}
      onPageSizeChange={vi.fn()}
      onOpenCreateModal={vi.fn()}
      onOpenFailedDrawer={vi.fn()}
    />,
  );
}

describe("TaskCenterPage 失败推文重试", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("失败推文队列为空时不展示重试按钮，即使存在失败任务", () => {
    renderTaskCenter(0);
    expect(screen.queryByRole("button", { name: /重试失败推文|重试全部失败/ })).toBeNull();
  });

  it("失败推文队列非空时展示“重试失败推文”并调用失败推文重试接口", async () => {
    const user = userEvent.setup();
    vi.mocked(api.retryFailedTweets).mockResolvedValue({ ...mockJobs[0], id: 99, kind: "failed_retry" });
    renderTaskCenter(5);

    await user.click(screen.getByRole("button", { name: "重试失败推文" }));

    await waitFor(() => expect(api.retryFailedTweets).toHaveBeenCalledTimes(1));
  });
});

describe("TaskCenterPage 复制错误信息", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  async function openFailedJob() {
    const user = userEvent.setup();
    renderTaskCenter(0);
    await user.click(screen.getAllByLabelText("查看任务详情")[1]);
    await waitFor(() => expect(screen.getByText("任务执行失败")).not.toBeNull());
    return user;
  }

  it("通过 writeClipboard 复制并在成功后显示已复制", async () => {
    vi.mocked(commonUI.writeClipboard).mockResolvedValue(true);
    const user = await openFailedJob();

    await user.click(screen.getByRole("button", { name: "复制错误信息" }));

    expect(commonUI.writeClipboard).toHaveBeenCalledWith(expect.stringContaining("任务 ID: #2"));
    expect(await screen.findByRole("button", { name: "已复制诊断信息" })).not.toBeNull();
  });

  it("复制失败时给出警告而不是显示已复制", async () => {
    vi.mocked(commonUI.writeClipboard).mockResolvedValue(false);
    const warning = vi.spyOn(toast, "warning");
    const user = await openFailedJob();

    await user.click(screen.getByRole("button", { name: "复制错误信息" }));

    await waitFor(() => expect(warning).toHaveBeenCalledTimes(1));
    expect(screen.queryByRole("button", { name: "已复制诊断信息" })).toBeNull();
    expect(screen.getByRole("button", { name: "复制错误信息" })).not.toBeNull();
  });

  it("卸载时清理复位计时器", async () => {
    vi.mocked(commonUI.writeClipboard).mockResolvedValue(true);
    const setTimeoutSpy = vi.spyOn(window, "setTimeout");
    const clearTimeoutSpy = vi.spyOn(window, "clearTimeout");
    const user = await openFailedJob();
    await user.click(screen.getByRole("button", { name: "复制错误信息" }));
    await screen.findByRole("button", { name: "已复制诊断信息" });

    const resetCall = setTimeoutSpy.mock.calls.findIndex(([, delay]) => delay === 2000);
    expect(resetCall).toBeGreaterThanOrEqual(0);
    const resetTimer = setTimeoutSpy.mock.results[resetCall].value;

    cleanup();

    expect(clearTimeoutSpy).toHaveBeenCalledWith(resetTimer);
  });
});

describe("TaskCenterPage 状态兜底", () => {
  it("未知任务状态仍显示为可读的兜底状态", () => {
    const unknownJob = {
      ...mockJobs[0],
      id: 99,
      status: "server_added_status",
      title: "未知状态任务",
    } as unknown as Job;
    renderWithClient(
      <TaskCenterPage
        jobs={[unknownJob]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    expect(screen.getByText("未知")).not.toBeNull();
  });
});

describe("TaskCenterPage 回归修复", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("翻页或外部回退搜索词时，防抖不会把搜索词或页码重置回旧值", async () => {
    vi.useFakeTimers();
    try {
      const onPageChange = vi.fn();
      const onSearchKeywordChange = vi.fn();
      const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 } },
      });
      const baseProps = {
        jobs: mockJobs,
        failedTweetCount: 0,
        onPageChange,
        onPageSizeChange: vi.fn(),
        onOpenCreateModal: vi.fn(),
        onOpenFailedDrawer: vi.fn(),
        kindFilter: "all",
        searchKeyword: "alice",
        onSearchKeywordChange,
      };
      const { rerender } = render(
        <QueryClientProvider client={queryClient}>
          <TooltipProvider>
            <TaskCenterPage {...baseProps} pagination={{ page: 1, pageSize: 20, total: 40, totalPages: 2 }} />
          </TooltipProvider>
        </QueryClientProvider>,
      );

      // 模拟用户翻到第 2 页
      rerender(
        <QueryClientProvider client={queryClient}>
          <TooltipProvider>
            <TaskCenterPage {...baseProps} pagination={{ page: 2, pageSize: 20, total: 40, totalPages: 2 }} />
          </TooltipProvider>
        </QueryClientProvider>,
      );
      expect(onSearchKeywordChange).not.toHaveBeenCalled();
      expect(onPageChange).not.toHaveBeenCalled();

      // 模拟浏览器后退使外部 searchKeyword 回到空串
      rerender(
        <QueryClientProvider client={queryClient}>
          <TooltipProvider>
            <TaskCenterPage {...baseProps} searchKeyword="" pagination={{ page: 2, pageSize: 20, total: 40, totalPages: 2 }} />
          </TooltipProvider>
        </QueryClientProvider>,
      );

      await act(async () => {
        await vi.advanceTimersByTimeAsync(400);
      });
      expect(onSearchKeywordChange).not.toHaveBeenCalled();
      expect(onPageChange).not.toHaveBeenCalled();
      expect((screen.getByPlaceholderText("按标题、用户名、错误信息或 ID 搜索...") as HTMLInputElement).value).toBe("");
    } finally {
      vi.useRealTimers();
    }
  });

  it("运行中任务更新文件数时不抢占用户手动切换的详情标签，且切换任务后会重置", async () => {
    const user = userEvent.setup();
    const running1: Job = { ...mockJobs[0], id: 11, status: "downloading", title: "运行中 1" };
    const running2: Job = { ...mockJobs[0], id: 12, status: "downloading", title: "运行中 2" };
    let filesCount = 1;
    vi.mocked(api.getJobFiles).mockImplementation(async (id) => ({
      downloads: Array.from({ length: filesCount }, (_, idx) => ({
        ...mockDownloads[0],
        id: id * 100 + idx,
        jobId: id,
        filePath: `/downloads/f-${id}-${idx}.jpg`,
      })),
      failed: [],
    }));

    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const props = {
      jobs: [running1, running2],
      failedTweetCount: 0,
      pagination: { page: 1, pageSize: 20, total: 2, totalPages: 1 },
      onPageChange: vi.fn(),
      onPageSizeChange: vi.fn(),
      onOpenCreateModal: vi.fn(),
      onOpenFailedDrawer: vi.fn(),
    };
    render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <TaskCenterPage {...props} />
        </TooltipProvider>
      </QueryClientProvider>,
    );

    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    await waitFor(() => expect(screen.getByText("f-11-0.jpg")).toBeTruthy());

    // 用户手动切到“概览”
    await user.click(screen.getByRole("tab", { name: "概览" }));
    expect(screen.getByText("任务未报告错误")).toBeTruthy();

    // 模拟轮询刷新文件数增加
    filesCount = 2;
    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: [...api.jobFilesQueryRoot, 11] });
    });
    await waitFor(() => expect(api.getJobFiles).toHaveBeenCalledTimes(2));
    expect(screen.getByRole("tab", { name: "概览" }).getAttribute("aria-selected")).toBe("true");

    // 关闭并打开第二个任务，key 变化应重置标签回默认“文件”
    await user.keyboard("{Escape}");
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[1]);
    await waitFor(() => expect(screen.getByText("f-12-0.jpg")).toBeTruthy());
    expect(screen.getByRole("tab", { name: /文件/ }).getAttribute("aria-selected")).toBe("true");
  });

  it("移动端空状态点击清除筛选时优先调用原子回调 onClearFilters", async () => {
    vi.stubGlobal("matchMedia", vi.fn(() => ({
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })));
    const user = userEvent.setup();
    const onClearFilters = vi.fn();
    const onStatusFilterChange = vi.fn();
    const onKindFilterChange = vi.fn();
    const onSearchKeywordChange = vi.fn();
    renderWithClient(
      <TaskCenterPage
        jobs={[]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 0, totalPages: 0 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
        statusFilter="failed"
        kindFilter="user"
        searchKeyword="alice"
        onStatusFilterChange={onStatusFilterChange}
        onKindFilterChange={onKindFilterChange}
        onSearchKeywordChange={onSearchKeywordChange}
        onClearFilters={onClearFilters}
      />,
    );

    await user.click(screen.getByRole("button", { name: "清除筛选" }));
    expect(onClearFilters).toHaveBeenCalledTimes(1);
    expect(onStatusFilterChange).not.toHaveBeenCalled();
    expect(onKindFilterChange).not.toHaveBeenCalled();
    expect(onSearchKeywordChange).not.toHaveBeenCalled();
  });

  it("tableLoading 为 true 时禁用所有批量复选框并清空选择", () => {
    renderWithClient(
      <TaskCenterPage
        jobs={mockJobs}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 3, totalPages: 1 }}
        tableLoading={true}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    const selectAll = screen.getByRole("checkbox", { name: "选择当前页任务" }) as HTMLInputElement;
    expect(selectAll.disabled).toBe(true);
    const rowBox = screen.getByRole("checkbox", { name: "选择任务 #1" }) as HTMLInputElement;
    expect(rowBox.disabled).toBe(true);
  });

  it("快速切换详情抽屉任务时不闪退，且阻止同一任务的并发取消操作", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
    let finishCancel!: (job: Job) => void;
    vi.mocked(api.cancelJob).mockImplementation(() => new Promise((resolve) => { finishCancel = resolve; }));

    const runningJob: Job = { ...mockJobs[0], id: 10, status: "downloading", title: "运行中任务" };
    renderWithClient(
      <TaskCenterPage
        jobs={[runningJob, mockJobs[1]]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 2, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    // Open job #10, then immediately switch to job #2 without closing
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    expect(within(screen.getByRole("dialog")).getByText("#10")).toBeTruthy();

    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[1]);
    expect(within(screen.getByRole("dialog")).getByText("#2")).toBeTruthy();

    await user.keyboard("{Escape}");

    // Clicking cancel twice while in-flight only invokes cancelJob once
    const cancelBtn = (screen.getAllByRole("button", { name: "取消" }) as HTMLButtonElement[]).find(button => !button.disabled)!;
    await user.click(cancelBtn);
    await waitFor(() => expect(cancelBtn.disabled).toBe(true));
    expect(api.cancelJob).toHaveBeenCalledTimes(1);
    await act(async () => {
      finishCancel({ ...runningJob, status: "canceled" });
    });
  });

  it("工具栏状态筛选可切换失败任务并显示可移除筛选标签", async () => {
    const user = userEvent.setup();
    renderWithClient(
      <TaskCenterPage
        jobs={mockJobs}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 3, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    const failedTab = screen.getByRole("radio", { name: /^失败 \(/ }) as HTMLInputElement;
    expect(failedTab.checked).toBe(false);
    await user.click(failedTab);
    expect(failedTab.checked).toBe(true);
    expect(screen.queryByText("推文 123")).toBeNull();
    expect(screen.queryByText("推文 456")).toBeNull();
    expect(screen.getByText("用户 failed_user")).not.toBeNull();

    // 移除筛选标签可恢复全部任务
    await user.click(screen.getByRole("button", { name: "移除筛选 失败" }));
    expect(failedTab.checked).toBe(false);
    expect(screen.getByText("推文 123")).not.toBeNull();
  });

  it("KPI 总览卡片展示计数、运行中脉冲点，并支持点击筛选与二次点击取消", async () => {
    const user = userEvent.setup();
    const activeJob: Job = { ...mockJobs[0], id: 4, status: "downloading", title: "运行中任务", progress: 0.45 };
    renderWithClient(
      <TaskCenterPage
        jobs={[...mockJobs, activeJob]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 4, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    const kpiRegion = screen.getByRole("region", { name: "任务调度中心" });
    expect(kpiRegion.querySelector(".task-kpi-live-dot")).not.toBeNull();

    const failedCard = within(kpiRegion).getByRole("button", { name: /^失败/ });
    expect(failedCard.getAttribute("aria-pressed")).toBe("false");
    await user.click(failedCard);
    expect(failedCard.getAttribute("aria-pressed")).toBe("true");
    expect(screen.getByText("用户 failed_user")).toBeTruthy();
    expect(screen.queryByText("推文 123")).toBeNull();

    // 再次点击同一张激活卡片切回全部
    await user.click(failedCard);
    expect(failedCard.getAttribute("aria-pressed")).toBe("false");
    expect(screen.getByText("推文 123")).toBeTruthy();
  });
});

describe("TaskCenterPage 目标用户采集记录", () => {
  beforeEach(() => vi.clearAllMocks());

  it("关注归档详情默认展示逐用户首次/增量采集量，首次为 0 有明显提示，支持筛选与历史", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
    const zero = {
      jobId: 30, userId: "2", screenName: "bob", name: "Bob", pipeline: "media" as const, incremental: false, prior: false,
      status: "completed" as const, tweets: 0, media: 0, existing: 0, failed: 0,
      startedAt: "2026-12-01T08:00:00Z", finishedAt: "2026-12-01T08:01:00Z",
      first: { jobId: 30, tweets: 0, media: 0, existing: 0, completedAt: "2026-12-01T08:01:00Z" },
    };
    const alice = {
      ...zero, userId: "1", screenName: "alice", name: "Alice", incremental: true, prior: true, media: 3,
      first: { jobId: 10, tweets: 0, media: 120, existing: 0, completedAt: "2026-11-01T08:01:00Z" },
    };
    vi.mocked(api.getJobArchiveRuns).mockResolvedValue({
      items: [zero, alice], page: 1, pageSize: 20, total: 2,
      summary: { users: 2, completed: 2, running: 0, failed: 0, skipped: 0, incremental: 1, firstDone: 2, firstZero: 1, tweets: 0, media: 3, existing: 0 },
    });
    vi.mocked(api.getJobArchiveUserHistory).mockResolvedValue({
      items: [{ ...alice, jobId: 30 }, { ...alice, jobId: 10, incremental: false, prior: false, media: 120, finishedAt: "2026-11-01T08:01:00Z" }],
    });
    const job: Job = { ...mockJobs[0], id: 30, kind: "following", input: "owner", title: "关注 owner", status: "completed", archiveMode: "media" };
    renderWithClient(
      <TaskCenterPage
        jobs={[job]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    const dialog = within(await screen.findByRole("dialog"));
    expect(await dialog.findByText("1 个用户首次归档采集为 0")).toBeTruthy();
    expect(dialog.getByText("已完成首次 2/2")).toBeTruthy();
    expect(dialog.getByText("本次增量 1")).toBeTruthy();
    expect(dialog.getAllByText("首次采集为 0").length).toBeGreaterThan(0);
    expect(dialog.getByText("首次 媒体 120")).toBeTruthy();
    expect(api.getJobArchiveRuns).toHaveBeenCalledWith(30, expect.objectContaining({ page: 1, pageSize: 20, show: "all" }));

    await user.click(dialog.getByRole("button", { name: "只看这些用户" }));
    await waitFor(() => expect(api.getJobArchiveRuns).toHaveBeenLastCalledWith(30, expect.objectContaining({ show: "zero", page: 1 })));

    // 归档历史默认折叠，点击展开后再请求该用户历史
    expect(api.getJobArchiveUserHistory).not.toHaveBeenCalled();
    const historyButtons = await dialog.findAllByRole("button", { name: "归档历史" });
    await user.click(historyButtons[1]);
    const history = await dialog.findByRole("list", { name: "归档历史" });
    expect(within(history).getByText("媒体 120")).toBeTruthy();
    expect(within(history).getByText("#10")).toBeTruthy();
    expect(api.getJobArchiveUserHistory).toHaveBeenCalledWith(30, "1", expect.anything());
  });

  it("非用户/关注归档任务不显示目标用户页签", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: mockDownloads, failed: [] });
    renderWithClient(
      <TaskCenterPage
        jobs={[mockJobs[0]]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    const dialog = within(await screen.findByRole("dialog"));
    expect(dialog.queryByText("目标用户")).toBeNull();
    expect(api.getJobArchiveRuns).not.toHaveBeenCalled();
  });

  it("目标用户面板展示推文/媒体子任务阶段与执行细节", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobArchiveRuns).mockResolvedValue({
      items: [
        {
          jobId: 31, userId: "1", screenName: "alice", name: "Alice", pipeline: "tweets",
          incremental: false, prior: false, status: "running",
          tweets: 12, media: 0, existing: 0, failed: 0,
          phase: "downloading_media", tweetStage: "completed", mediaStage: "running",
          startedAt: "2026-12-17T08:00:00Z",
        },
        {
          jobId: 31, userId: "2", screenName: "bob", name: "Bob", pipeline: "tweets",
          incremental: false, prior: false, status: "completed",
          tweets: 5, media: 3, existing: 0, failed: 0,
          phase: "completed", tweetStage: "completed", mediaStage: "completed",
          startedAt: "2026-12-17T08:00:00Z", finishedAt: "2026-12-17T08:01:00Z",
        },
      ],
      page: 1,
      pageSize: 20,
      total: 2,
      summary: { users: 2, completed: 1, running: 1, failed: 0, skipped: 0, incremental: 0, firstDone: 1, firstZero: 0, tweets: 17, media: 3, existing: 0 },
    });
    const job: Job = { ...mockJobs[0], id: 31, kind: "following", input: "owner", title: "关注 owner", status: "downloading", archiveMode: "both" };
    renderWithClient(
      <TaskCenterPage
        jobs={[job]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    const dialog = within(await screen.findByRole("dialog"));
    expect(await dialog.findByText("推文结束，媒体采集中")).toBeTruthy();
    expect(dialog.getAllByText("推文阶段：已完成").length).toBe(2);
    expect(dialog.getByText("媒体阶段：进行中")).toBeTruthy();
    expect(dialog.getByText("媒体阶段：已完成")).toBeTruthy();
  });

  it("H35.1: 详情抽屉仅在 tableLoading 期间暂留快照，任务离开列表后自动关闭", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: mockDownloads, failed: [] });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const makePage = (jobs: Job[], tableLoading = false) => (
      <QueryClientProvider client={client}>
        <TooltipProvider>
          <TaskCenterPage
            jobs={jobs}
            tableLoading={tableLoading}
            failedTweetCount={0}
            pagination={{ page: 1, pageSize: 20, total: jobs.length, totalPages: 1 }}
            onPageChange={vi.fn()}
            onPageSizeChange={vi.fn()}
            onOpenCreateModal={vi.fn()}
            onOpenFailedDrawer={vi.fn()}
          />
        </TooltipProvider>
      </QueryClientProvider>
    );

    const { rerender } = render(makePage([mockJobs[0], mockJobs[1]], false));
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    expect(await screen.findByRole("dialog")).toBeTruthy();

    // tableLoading 期间列表暂时不含该任务，抽屉平滑保持打开
    rerender(makePage([], true));
    expect(screen.getByRole("dialog")).toBeTruthy();

    // tableLoading 结束且该任务仍不在列表中（已删除或已翻页），抽屉应自动关闭
    rerender(makePage([mockJobs[1]], false));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("H35.2: 运行中任务变为终态时，文件清单与目标用户面板各执行一次最终刷新", async () => {
    const user = userEvent.setup();
    let filesPhase = "mid";
    let runsPhase = "mid";
    vi.mocked(api.getJobFiles).mockImplementation(async () => ({
      downloads: filesPhase === "final" ? mockDownloads : [mockDownloads[0]],
      failed: [],
    }));
    vi.mocked(api.getJobArchiveRuns).mockImplementation(async () => ({
      items: [
        {
          jobId: 40, userId: "1", screenName: "alice", name: "Alice", pipeline: "tweets",
          incremental: false, prior: false, status: runsPhase === "final" ? "completed" : "running",
          tweets: runsPhase === "final" ? 20 : 5, media: runsPhase === "final" ? 8 : 1, existing: 0, failed: 0,
          startedAt: "2026-12-18T08:00:00Z",
        },
      ],
      page: 1, pageSize: 20, total: 1,
      summary: {
        users: 1, completed: runsPhase === "final" ? 1 : 0, running: runsPhase === "final" ? 0 : 1,
        failed: 0, skipped: 0, incremental: 0, firstDone: runsPhase === "final" ? 1 : 0, firstZero: 0,
        tweets: runsPhase === "final" ? 20 : 5, media: runsPhase === "final" ? 8 : 1, existing: 0,
      },
    }));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const runningJob: Job = { ...mockJobs[0], id: 40, kind: "following", input: "owner", title: "关注 owner", status: "downloading", archiveMode: undefined };
    const makePage = (job: Job) => (
      <QueryClientProvider client={client}>
        <TooltipProvider>
          <TaskCenterPage
            jobs={[job]}
            failedTweetCount={0}
            pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
            onPageChange={vi.fn()}
            onPageSizeChange={vi.fn()}
            onOpenCreateModal={vi.fn()}
            onOpenFailedDrawer={vi.fn()}
          />
        </TooltipProvider>
      </QueryClientProvider>
    );

    const { rerender } = render(makePage(runningJob));
    await user.click(screen.getByRole("button", { name: "查看任务详情" }));
    const dialog = within(await screen.findByRole("dialog"));
    expect((await dialog.findAllByText(/推文 5/)).length).toBeGreaterThan(0);
    await waitFor(() => expect(api.getJobFiles).toHaveBeenCalledTimes(1));
    const runsCallsBefore = vi.mocked(api.getJobArchiveRuns).mock.calls.length;

    filesPhase = "final";
    runsPhase = "final";
    rerender(makePage({ ...runningJob, status: "completed", progress: 1 }));

    await waitFor(() => expect(api.getJobFiles).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(api.getJobArchiveRuns).toHaveBeenCalledTimes(runsCallsBefore + 1));
    expect((await dialog.findAllByText(/推文 20/)).length).toBeGreaterThan(0);
    expect(dialog.getByText("成功 2")).toBeTruthy();
  });

  it("M31: ExpandedJobDetails 正确呈现文件加载与失败态、无扩展名 FILE 徽标与 SPA 链接", async () => {
    const user = userEvent.setup();
    let rejectFiles!: (err: Error) => void;
    vi.mocked(api.getJobFiles).mockImplementationOnce(() => new Promise((_, reject) => { rejectFiles = reject; }));

    renderWithClient(
      <TaskCenterPage
        jobs={[mockJobs[0]]}
        failedTweetCount={0}
        pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    await user.click(screen.getByRole("button", { name: "查看任务详情" }));
    const dialog = within(await screen.findByRole("dialog"));
    // 加载态展示“加载中”而非“成功 0”
    expect(dialog.getByText("加载中")).toBeTruthy();
    expect(dialog.queryByText("成功 0")).toBeNull();

    // 错误态下，摘要徽标和“错误与日志”标签均展示读取失败
    await act(async () => rejectFiles(new Error("files boom")));
    await waitFor(() => expect(dialog.getAllByText("读取文件清单失败").length).toBeGreaterThan(0));
    await user.click(dialog.getByRole("tab", { name: /错误与日志/ }));
    expect(dialog.getByText("files boom")).toBeTruthy();
    expect(dialog.queryByText("暂无错误与日志")).toBeNull();

    // 点击重试后返回无扩展名文件，徽标应为 FILE 而非整段文件名
    vi.mocked(api.getJobFiles).mockResolvedValueOnce({
      downloads: [{ ...mockDownloads[0], id: 501, filePath: "/downloads/user/README" }],
      failed: [],
    });
    await user.click(dialog.getByRole("button", { name: "重试" }));
    await user.click(dialog.getByRole("tab", { name: /文件/ }));
    expect(await dialog.findByText("README")).toBeTruthy();
    expect(dialog.getByText("FILE")).toBeTruthy();

    // 详情里的归档链接走 SPA 导航（pushState）
    const pushStateSpy = vi.spyOn(window.history, "pushState");
    const archiveLink = dialog.getByRole("link", { name: /推文归档/ });
    await user.click(archiveLink);
    expect(pushStateSpy).toHaveBeenCalledWith(null, "", "/tweets?jobId=1");
    pushStateSpy.mockRestore();
  });

  it("M31: ArchiveRunsPanel 缓存后刷新失败展示内联错误、总数缩小时夹紧页码，且 Select Escape 不关闭抽屉", async () => {
    const user = userEvent.setup();
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
    const makeRuns = (count: number, page: number) => ({
      items: Array.from({ length: Math.min(20, count) }, (_, i) => ({
        jobId: 50, userId: `${page}-${i}`, screenName: `user_${page}_${i}`, name: `User ${i}`,
        pipeline: "tweets" as const, incremental: false, prior: false, status: "completed" as const,
        tweets: 3, media: 1, existing: 0, failed: 0,
        startedAt: "2026-12-18T08:00:00Z", finishedAt: "2026-12-18T08:01:00Z",
      })),
      page, pageSize: 20, total: count,
      summary: { users: count, completed: count, running: 0, failed: 0, skipped: 0, incremental: 0, firstDone: count, firstZero: 0, tweets: count * 3, media: count, existing: 0 },
    });

    vi.mocked(api.getJobArchiveRuns)
      .mockResolvedValueOnce(makeRuns(25, 1))
      .mockResolvedValueOnce(makeRuns(25, 2))
      .mockResolvedValueOnce(makeRuns(5, 1));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const job: Job = { ...mockJobs[0], id: 50, kind: "following", input: "owner", title: "关注 owner", status: "completed", archiveMode: "media" };
    render(
      <QueryClientProvider client={client}>
        <TooltipProvider>
          <TaskCenterPage
            jobs={[job]}
            failedTweetCount={0}
            pagination={{ page: 1, pageSize: 20, total: 1, totalPages: 1 }}
            onPageChange={vi.fn()}
            onPageSizeChange={vi.fn()}
            onOpenCreateModal={vi.fn()}
            onOpenFailedDrawer={vi.fn()}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    );

    await user.click(screen.getByRole("button", { name: "查看任务详情" }));
    const dialog = within(await screen.findByRole("dialog"));
    // archiveMode === "media" 但 summary.tweets > 0 时仍展示推文数
    expect(await dialog.findByText(/推文 75/)).toBeTruthy();

    // 打开筛选 Select 后按 Escape，应只关闭下拉而不关闭抽屉
    await user.click(dialog.getByRole("combobox", { name: "筛选目标用户" }));
    await user.keyboard("{Escape}");
    expect(screen.getByRole("dialog")).toBeTruthy();

    // 翻到第 2 页后总数缩小到 5，应自动夹紧回第 1 页
    await user.click(dialog.getByRole("button", { name: "第 2 页" }));
    await waitFor(() => expect(api.getJobArchiveRuns).toHaveBeenCalledWith(50, expect.objectContaining({ page: 2 })));
    await act(async () => {
      await client.invalidateQueries({ queryKey: [...api.jobArchiveRunsQueryRoot, 50] });
    });
    await waitFor(() => expect(api.getJobArchiveRuns).toHaveBeenLastCalledWith(50, expect.objectContaining({ page: 1 })));

    // 已有数据时后续刷新失败应展示内联错误横幅与重试按钮
    vi.mocked(api.getJobArchiveRuns).mockRejectedValueOnce(new Error("refresh failed"));
    await act(async () => {
      await client.invalidateQueries({ queryKey: [...api.jobArchiveRunsQueryRoot, 50] });
    });
    expect(await dialog.findByText("读取目标用户记录失败")).toBeTruthy();
    expect(dialog.getByText("refresh failed")).toBeTruthy();
  });

  it("M31: 同步双击防护阻止同一 tick 重复触发重试、批量重试与重试失败推文，且复制卸载后不更新状态", async () => {
    let resolveRetry!: (job: Job) => void;
    let resolveRetryFailed!: (job: Job) => void;
    let resolveClip!: (ok: boolean) => void;
    vi.mocked(api.getJobFiles).mockResolvedValue({ downloads: [], failed: [] });
    vi.mocked(api.retryJob).mockImplementation(() => new Promise<Job>(r => { resolveRetry = r; }));
    vi.mocked(api.retryFailedTweets).mockImplementation(() => new Promise<Job>(r => { resolveRetryFailed = r; }));
    vi.mocked(commonUI.writeClipboard).mockImplementation(() => new Promise<boolean>(r => { resolveClip = r; }));

    const view = renderWithClient(
      <TaskCenterPage
        jobs={[mockJobs[1], mockJobs[2]]}
        failedTweetCount={4}
        pagination={{ page: 1, pageSize: 20, total: 2, totalPages: 1 }}
        onPageChange={vi.fn()}
        onPageSizeChange={vi.fn()}
        onOpenCreateModal={vi.fn()}
        onOpenFailedDrawer={vi.fn()}
      />,
    );

    // 同一 tick 连续触发两次 retryAllFailed
    const retryFailedBtn = screen.getByRole("button", { name: "重试失败推文" });
    fireEvent.click(retryFailedBtn);
    fireEvent.click(retryFailedBtn);
    await waitFor(() => expect(api.retryFailedTweets).toHaveBeenCalledTimes(1));
    await act(async () => resolveRetryFailed({ ...mockJobs[0], id: 88, kind: "failed_retry" }));

    // 同一 tick 连续触发两次单行重试
    const retryBtn = screen.getAllByRole("button", { name: "重试" })[0];
    fireEvent.click(retryBtn);
    fireEvent.click(retryBtn);
    await waitFor(() => expect(api.retryJob).toHaveBeenCalledTimes(1));
    await act(async () => resolveRetry({ ...mockJobs[1], id: 89, status: "pending" }));

    // 展开失败详情点击复制后立即卸载，resolve 不应报错或泄露定时器
    const user = userEvent.setup();
    await user.click(screen.getAllByRole("button", { name: "查看任务详情" })[0]);
    const copyBtn = await screen.findByRole("button", { name: "复制错误信息" });
    await user.click(copyBtn);
    view.unmount();
    await act(async () => resolveClip(true));
  });
});
