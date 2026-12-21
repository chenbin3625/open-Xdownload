// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import { act, fireEvent, renderWithProviders, screen, waitFor, within } from "../test/render";
import * as api from "../lib/api";
import { countArchiveFilterRules } from "../components/common/ArchiveFilterFields";
import { countActiveFilterRules, localTimeZone } from "../components/schedules/scheduleUtils";
import { SchedulesPage } from "./SchedulesPage";

vi.mock("../lib/api", async original => ({
  ...await original<typeof import("../lib/api")>(),
  updateArchiveSchedule: vi.fn(), runArchiveSchedule: vi.fn(), deleteArchiveSchedule: vi.fn(),
  getArchiveScheduleRuns: vi.fn(),
}));

const schedule: api.ArchiveSchedule = {
  id: 1, name: "Mixed archive", enabled: false, intervalMinutes: 90,
  items: [
    { kind: "user", input: "alice", title: "User alice", archiveMode: "tweets", backfill: true, batchSize: 37 },
    { kind: "list", input: "123456", title: "List archive", archiveMode: "media", backfill: false, batchSize: 0 },
  ],
  nextRunAt: "2026-11-14T12:00:00Z", lastJobIds: [9], createdAt: "", updatedAt: "",
};

function renderSchedules(schedules = [schedule]) {
  return renderWithProviders(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
    <SchedulesPage schedules={schedules} onOpenCreateModal={vi.fn()} />
  </QueryClientProvider>);
}

const emptyRunPage: api.ArchiveScheduleRunPage = {
  items: [], page: 1, pageSize: 10, total: 0,
  stats: {
    runs: 0, successRuns: 0, failedRuns: 0, canceledRuns: 0,
    jobs: 0, successJobs: 0, failedJobs: 0, canceledJobs: 0, tweets: 0, media: 0,
  },
};

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(api.getArchiveScheduleRuns).mockResolvedValue(emptyRunPage);
});

it("keeps schedule status filtering in one place", () => {
  renderSchedules();
  expect(screen.getAllByRole("radio", { name: /已启用/ })).toHaveLength(1);
  expect(screen.queryByRole("combobox", { name: "计划状态" })).toBeNull();
});

it("edits mixed targets without losing per-target options or rounding the interval", async () => {
  const user = userEvent.setup();
  vi.mocked(api.updateArchiveSchedule).mockResolvedValue(schedule);
  renderSchedules();
  await user.click(screen.getByRole("button", { name: "编辑计划 Mixed archive" }));
  await user.clear(screen.getByRole("textbox", { name: "目标 1" }));
  await user.type(screen.getByRole("textbox", { name: "目标 1" }), "bob");
  await user.click(screen.getByRole("button", { name: "保存计划" }));
  await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledWith(1, {
    name: "Mixed archive", enabled: false, intervalMinutes: 90,
    items: [{ ...schedule.items[0], input: "bob", title: undefined }, schedule.items[1]],
  }));
});

it("applies one filter to existing, added and split targets and reopens it from details", async () => {
  const user = userEvent.setup();
  const initial: api.ArchiveSchedule = {
    ...schedule,
    items: [
      { ...schedule.items[0], filter: { mediaTypes: ["video", "photo"] } },
      { ...schedule.items[1], kind: "following", filter: { mediaTypes: ["photo", "video"], skipFollowingOverlap: true } },
    ],
  };
  vi.mocked(api.updateArchiveSchedule).mockResolvedValue(initial);
  const view = renderSchedules([initial]);
  await user.click(screen.getByRole("button", { name: "编辑计划 Mixed archive" }));
  expect(screen.queryByRole("checkbox", { name: /覆盖所有目标/ })).toBeNull();
  await user.click(screen.getByRole("checkbox", { name: "跳过回复" }));
  await user.click(screen.getByRole("button", { name: "添加用户目标" }));
  await user.type(screen.getByRole("textbox", { name: "目标 3" }), "bob, carol");
  await user.click(screen.getByRole("button", { name: "保存计划" }));
  const filter = { mediaTypes: ["video", "photo"], excludeReplies: true };
  await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledWith(1, expect.objectContaining({
    items: [
      { ...initial.items[0], filter },
      { ...initial.items[1], filter: { ...filter, skipFollowingOverlap: true } },
      { kind: "user", input: "bob", archiveMode: "both", filter },
      { kind: "user", input: "carol", archiveMode: "both", filter },
    ],
  })));

  const saved = vi.mocked(api.updateArchiveSchedule).mock.calls[0][1];
  view.unmount();
  renderSchedules([{ ...initial, ...saved }]);
  await user.click(screen.getByRole("button", { name: "Mixed archive" }));
  await user.click(screen.getByRole("button", { name: "编辑计划" }));
  expect((screen.getByRole("checkbox", { name: "跳过回复" }) as HTMLInputElement).checked).toBe(true);
  expect((screen.getByRole("checkbox", { name: "关注归档中跳过已有单用户归档" }) as HTMLInputElement).checked).toBe(true);
  expect(screen.queryByRole("checkbox", { name: /覆盖所有目标/ })).toBeNull();
});

it("keeps different legacy filters unless the user explicitly replaces them", async () => {
  const user = userEvent.setup();
  const savedFilter = { excludeRetweets: true, minWidth: 640 };
  const filteredSchedule: api.ArchiveSchedule = {
    ...schedule,
    items: [
      { ...schedule.items[0], filter: savedFilter },
      { ...schedule.items[1], kind: "following", filter: { mediaTypes: ["video"], excludeReplies: true, skipFollowingOverlap: true } },
    ],
  };
  vi.mocked(api.updateArchiveSchedule).mockResolvedValue(filteredSchedule);
  renderSchedules([filteredSchedule]);

  await user.click(screen.getByRole("button", { name: "编辑计划 Mixed archive" }));
  expect((screen.getByRole("checkbox", { name: /覆盖所有目标/ }) as HTMLInputElement).checked).toBe(false);
  act(() => screen.getByText("跳过转推").click());
  expect((screen.getByRole("checkbox", { name: "跳过转推" }) as HTMLInputElement).checked).toBe(true);
  expect((screen.getByRole("spinbutton", { name: "最小宽度 (px)" }) as HTMLInputElement).value).toBe("640");
  await user.type(screen.getByRole("textbox", { name: "计划名称" }), " updated");
  await user.click(screen.getByRole("button", { name: "保存计划" }));
  await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledWith(1, expect.objectContaining({
    name: "Mixed archive updated", items: filteredSchedule.items,
  })));

  await user.click(screen.getByRole("button", { name: "编辑计划 Mixed archive" }));
  await user.click(screen.getByRole("checkbox", { name: /覆盖所有目标/ }));
  const overlap = screen.getByRole("checkbox", { name: "关注归档中跳过已有单用户归档" }) as HTMLInputElement;
  expect(overlap.checked).toBe(true);
  await user.click(overlap);
  await user.click(screen.getByRole("button", { name: "保存计划" }));

  await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledWith(1, expect.objectContaining({
    items: filteredSchedule.items.map((item) => ({ ...item, filter: savedFilter })),
  })));
});

it("detects conflicting following exclusions and allows clearing the entire group", async () => {
  const user = userEvent.setup();
  const following: api.ArchiveSchedule = {
    ...schedule,
    items: [
      { kind: "following", input: "alice", filter: { skipFollowingOverlap: true } },
      { kind: "following", input: "bob" },
    ],
  };
  vi.mocked(api.updateArchiveSchedule).mockResolvedValue(following);
  renderSchedules([following]);
  await user.click(screen.getByRole("button", { name: "编辑计划 Mixed archive" }));
  await user.click(screen.getByRole("checkbox", { name: /覆盖所有目标/ }));
  await user.click(screen.getByRole("checkbox", { name: "关注归档中跳过已有单用户归档" }));
  await user.click(screen.getByRole("button", { name: "保存计划" }));
  await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledWith(1, expect.objectContaining({
    items: [{ kind: "following", input: "alice" }, { kind: "following", input: "bob" }],
  })));
});

it("blocks repeated executions across rows while a request is pending", async () => {
  const user = userEvent.setup();
  let finish!: (jobs: api.Job[]) => void;
  vi.mocked(api.runArchiveSchedule).mockImplementation(() => new Promise(resolve => { finish = resolve; }));
  renderSchedules([schedule, { ...schedule, id: 2, name: "Second archive" }]);
  const first = screen.getByRole("button", { name: "立即执行 Mixed archive" }) as HTMLButtonElement;
  await user.click(first);
  await waitFor(() => expect((screen.getByRole("button", { name: "立即执行 Mixed archive" }) as HTMLButtonElement).disabled).toBe(true));
  expect((screen.getByRole("button", { name: "立即执行 Second archive" }) as HTMLButtonElement).disabled).toBe(true);
  await user.click(screen.getByRole("button", { name: "立即执行 Mixed archive" }));
  await user.click(screen.getByRole("button", { name: "立即执行 Second archive" }));
  expect(api.runArchiveSchedule).toHaveBeenCalledTimes(1);
  await act(async () => finish([]));
  await waitFor(() => expect((screen.getByRole("button", { name: "立即执行 Second archive" }) as HTMLButtonElement).disabled).toBe(false));
});

it("filters schedules by target and restores the list from an empty result", async () => {
  const user = userEvent.setup(); renderSchedules();
  const search = screen.getByRole("textbox", { name: "搜索计划" });
  await user.type(search, "alice");
  expect(screen.getByRole("button", { name: "Mixed archive" })).toBeTruthy();
  await user.clear(search); await user.type(search, "missing");
  expect(screen.getByText("没有匹配的计划")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "清除筛选" }));
  expect(screen.getByRole("button", { name: "Mixed archive" })).toBeTruthy();
});

it("disables per-target remove buttons while saving an edited schedule", async () => {
  const user = userEvent.setup();
  let finish!: (value: api.ArchiveSchedule) => void;
  vi.mocked(api.updateArchiveSchedule).mockImplementation(() => new Promise(resolve => { finish = resolve; }));
  renderSchedules();
  await user.click(screen.getByRole("button", { name: "编辑计划 Mixed archive" }));
  const removeBtn = screen.getByRole("button", { name: "移除目标 1" }) as HTMLButtonElement;
  expect(removeBtn.disabled).toBe(false);
  await user.click(screen.getByRole("button", { name: "保存计划" }));
  await waitFor(() => expect((screen.getByRole("button", { name: "移除目标 1" }) as HTMLButtonElement).disabled).toBe(true));
  await act(async () => finish(schedule));
});

it("shows run history with job details", async () => {
  const user = userEvent.setup();
  const stats: api.ArchiveScheduleStats = {
    runs: 2, successRuns: 1, failedRuns: 1, canceledRuns: 0,
    jobs: 4, successJobs: 3, failedJobs: 1, canceledJobs: 0, tweets: 12, media: 4,
  };
  const withStats: api.ArchiveSchedule = {
    ...schedule,
    name: "History schedule",
    stats,
  };
  const runPage: api.ArchiveScheduleRunPage = {
    items: [{
      id: 7, scheduleId: 1, scheduleName: "History schedule", trigger: "schedule", status: "success",
      startedAt: "2026-12-16T01:00:00Z", finishedAt: "2026-12-16T01:02:00Z",
      jobCount: 1, successJobs: 1, failedJobs: 0, canceledJobs: 0, runningJobs: 0,
      tweets: 5, media: 2, message: "done", updatedAt: "2026-12-16T01:02:00Z",
      jobs: [{
        id: 1, runId: 7, scheduleId: 1, jobId: 11, position: 0,
        kind: "user", input: "alice", title: "Job title", archiveMode: "both",
        status: "completed", tweets: 5, media: 2, message: "done",
        createdAt: "2026-12-16T01:00:00Z", updatedAt: "2026-12-16T01:02:00Z",
      }],
    }],
    page: 1, pageSize: 10, total: 1, stats,
  };
  vi.mocked(api.getArchiveScheduleRuns).mockResolvedValue(runPage);
  renderSchedules([withStats]);

  await user.click(screen.getByRole("button", { name: "History schedule" }));
  expect(await screen.findByText("执行记录")).toBeTruthy();
  expect(await screen.findByText("推文 12")).toBeTruthy();
  expect(screen.getByText("媒体 4")).toBeTruthy();
  expect(await screen.findByText("定时触发")).toBeTruthy();
  // 执行记录默认展开，任务明细直接可见
  expect(await screen.findByText("Job title")).toBeTruthy();
  expect(screen.getByRole("link", { name: "#11" }).getAttribute("href")).toBe("/tasks?q=11");
});

it("does not coerce cleared interval to 0 and trims target inputs before submission", async () => {
  const user = userEvent.setup();
  vi.mocked(api.updateArchiveSchedule).mockResolvedValue(schedule);
  renderSchedules();

  await user.click(screen.getByRole("button", { name: "编辑计划 Mixed archive" }));
  const intervalInput = screen.getByRole("spinbutton", { name: "调度频率 (分钟)" }) as HTMLInputElement;
  await user.clear(intervalInput);
  expect(intervalInput.value).toBe("");
  expect((screen.getByRole("button", { name: "保存计划" }) as HTMLButtonElement).disabled).toBe(true);

  await user.type(intervalInput, "30");
  const nameInput = screen.getByRole("textbox", { name: "计划名称" });
  await user.clear(nameInput);
  await user.type(nameInput, "  Trimmed schedule  ");
  const targetInput = screen.getByRole("textbox", { name: "目标 1" });
  await user.clear(targetInput);
  await user.type(targetInput, "  @charlie  ");

  await user.click(screen.getByRole("button", { name: "保存计划" }));
  await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledWith(1, {
    name: "Trimmed schedule",
    enabled: false,
    intervalMinutes: 30,
    items: [
      { ...schedule.items[0], input: "@charlie", title: undefined },
      schedule.items[1],
    ],
  }));
});

it("filters by recent failures via KPI summary strip and shows welcoming empty CTA", async () => {
  const user = userEvent.setup();
  const onCreate = vi.fn();
  const emptyView = renderWithProviders(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <SchedulesPage schedules={[]} onOpenCreateModal={onCreate} />
    </QueryClientProvider>,
  );
  expect(screen.getByText("暂无定时归档计划")).toBeTruthy();
  const createBtns = screen.getAllByRole("button", { name: "新建归档计划" });
  await user.click(createBtns[createBtns.length - 1]);
  expect(onCreate).toHaveBeenCalledTimes(1);
  emptyView.unmount();

  const failing: api.ArchiveSchedule = {
    ...schedule,
    id: 2,
    name: "Failing schedule",
    enabled: true,
    lastRunStatus: "failed",
    lastRunMessage: "HTTP 429 rate limited",
  };
  renderSchedules([schedule, failing]);
  expect(screen.getByText("HTTP 429 rate limited")).toBeTruthy();

  const failedKpi = screen.getByRole("button", { name: /上轮失败\s*1/ });
  await user.click(failedKpi);
  expect(failedKpi.getAttribute("aria-pressed")).toBe("true");
  expect(screen.getByRole("button", { name: "Failing schedule" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Mixed archive" })).toBeNull();

  // Clicking the active KPI card again resets back to all schedules.
  await user.click(failedKpi);
  expect(screen.getByRole("button", { name: "Mixed archive" })).toBeTruthy();
});

it("applies quick cadence presets in ScheduleEditModal and renders desktop table when wide", async () => {
  const user = userEvent.setup();
  vi.mocked(api.updateArchiveSchedule).mockResolvedValue(schedule);
  const originalMatchMedia = window.matchMedia;
  window.matchMedia = ((media: string) => ({
    media,
    matches: true,
    onchange: null,
    addListener() {},
    removeListener() {},
    addEventListener() {},
    removeEventListener() {},
    dispatchEvent: () => true,
  })) as typeof window.matchMedia;
  try {
    renderSchedules([{ ...schedule, enabled: true }]);
    expect(screen.getByText("计划 / 目标")).toBeTruthy();
    expect(document.querySelector(".schedules-table table")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "编辑计划 Mixed archive" }));
    await user.click(screen.getByRole("button", { name: "每 1 天" }));
    expect((screen.getByRole("spinbutton", { name: "调度频率 (分钟)" }) as HTMLInputElement).value).toBe("1440");
    await user.click(screen.getByRole("button", { name: "保存计划" }));
    await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledWith(1, expect.objectContaining({
      intervalMinutes: 1440,
    })));
  } finally {
    window.matchMedia = originalMatchMedia;
  }
});

it("H35.3: interval preset chips clear cronExpr, blank cron timezone submits preview timezone, and empty detail timezone shows UTC", async () => {
  const user = userEvent.setup();
  const tz = localTimeZone();
  const cronSchedule: api.ArchiveSchedule = {
    ...schedule,
    id: 5,
    name: "Cron archive",
    enabled: true,
    cronExpr: "0 3 * * *",
    timezone: "",
  };
  vi.mocked(api.updateArchiveSchedule).mockResolvedValue(cronSchedule);
  renderSchedules([cronSchedule]);

  // ScheduleDetailDrawer must show UTC (matching backend empty timezone) instead of browser local timezone
  await user.click(screen.getByRole("button", { name: "Cron archive" }));
  const drawer = within(await screen.findByRole("dialog"));
  const tzDt = drawer.getByText("时区").closest(".schedule-detail-meta-item")!;
  expect(tzDt.querySelector("dd")?.textContent).toBe("UTC");
  await user.click(drawer.getByRole("button", { name: "编辑计划" }));

  // Saving cron with blank timezone submits localTimeZone() matching preview
  const cronInput = screen.getByRole("textbox", { name: "Cron 表达式 (可选)" }) as HTMLInputElement;
  expect(cronInput.value).toBe("0 3 * * *");
  await user.click(screen.getByRole("button", { name: "保存计划" }));
  await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledWith(5, expect.objectContaining({
    cronExpr: "0 3 * * *",
    timezone: tz,
  })));

  // Reopen edit modal and click interval preset chip -> clears cronExpr and submits explicit empty cronExpr/timezone
  await user.click(screen.getByRole("button", { name: "编辑计划 Cron archive" }));
  await user.click(screen.getByRole("button", { name: "每 12 小时" }));
  expect((screen.getByRole("textbox", { name: "Cron 表达式 (可选)" }) as HTMLInputElement).value).toBe("");
  await user.click(screen.getByRole("button", { name: "保存计划" }));
  await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenLastCalledWith(5, expect.objectContaining({
    intervalMinutes: 720,
    cronExpr: "",
    timezone: "",
  })));
});

it("M31 & Low: Escape on target-kind Select keeps edit modal open, synchronous double-submit is blocked, empty lastRun has no dangling separator, SPA links navigate cleanly, and filter counts align", async () => {
  const user = userEvent.setup();
  let resolveRun!: (jobs: api.Job[]) => void;
  let resolveToggle!: (value: api.ArchiveSchedule) => void;
  vi.mocked(api.runArchiveSchedule).mockImplementation(() => new Promise(resolve => { resolveRun = resolve; }));
  vi.mocked(api.updateArchiveSchedule).mockImplementation(() => new Promise(resolve => { resolveToggle = resolve; }));
  renderSchedules([schedule]);

  // countActiveFilterRules matches ArchiveFilterFields.countArchiveFilterRules
  const complexFilter: api.ArchiveFilter = {
    mediaTypes: ["photo"],
    minWidth: 640,
    minHeight: 480,
    sinceDate: "2026-01-01",
    untilDate: "2026-12-31",
    excludeRetweets: true,
  };
  expect(countActiveFilterRules(complexFilter)).toBe(countArchiveFilterRules(complexFilter));
  expect(countActiveFilterRules(complexFilter)).toBe(4);

  // Synchronous double-click on Run only calls runArchiveSchedule once
  const runBtn = screen.getByRole("button", { name: "立即执行 Mixed archive" });
  fireEvent.click(runBtn);
  fireEvent.click(runBtn);
  await waitFor(() => expect(api.runArchiveSchedule).toHaveBeenCalledTimes(1));

  // Resolve with empty jobs array -> alert has no dangling " · " separator and SPA link uses pushState
  await act(async () => resolveRun([]));
  const alertLink = await screen.findByRole("link", { name: "查看任务" });
  expect(alertLink.parentElement?.textContent).not.toContain("·");
  const pushStateSpy = vi.spyOn(window.history, "pushState");
  await user.click(alertLink);
  expect(pushStateSpy).toHaveBeenCalledWith(null, "", "/tasks");
  pushStateSpy.mockRestore();

  // Synchronous double-click on Switch toggle only calls updateArchiveSchedule once
  const toggleSwitch = screen.getByRole("switch", { name: "切换计划 Mixed archive 状态" });
  fireEvent.click(toggleSwitch);
  fireEvent.click(toggleSwitch);
  await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledTimes(1));
  await act(async () => resolveToggle({ ...schedule, enabled: true }));
  await waitFor(() => expect((screen.getByRole("button", { name: "编辑计划 Mixed archive" }) as HTMLButtonElement).disabled).toBe(false));

  // Escape inside ScheduleEditModal Select closes dropdown without closing modal
  await user.click(screen.getByRole("button", { name: "编辑计划 Mixed archive" }));
  await user.click(screen.getByRole("combobox", { name: "目标类型 1" }));
  await user.keyboard("{Escape}");
  expect(screen.getByRole("dialog")).toBeTruthy();
});
