// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import React from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import * as api from "../../lib/api";
import { act, renderWithProviders, screen, waitFor } from "../../test/render";
import { toast } from "../semi";
import { CreateJobModal } from "./CreateJobModal";
import { sinceDateDaysAgo, suggestedRangeDays } from "./LargeFollowingDialog";

vi.mock("../../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../lib/api")>();
  return {
    ...actual,
    createJob: vi.fn(),
    createJobsBatch: vi.fn(),
    createArchiveSchedule: vi.fn(),
    updateArchiveSchedule: vi.fn(),
    deleteArchiveSchedule: vi.fn(),
    runArchiveSchedule: vi.fn(),
    previewFollowing: vi.fn(),
    parseTweetLink: vi.fn(),
  };
});

const preview: api.FollowingPreview = {
  input: "elonmusk",
  id: "1",
  screenName: "elonmusk",
  name: "Elon",
  protected: false,
  followingCount: 10,
};

const schedule: api.ArchiveSchedule = {
  id: 42,
  name: "自动归档 (1 个目标)",
  enabled: true,
  intervalMinutes: 1440,
  cronExpr: "",
  timezone: "",
  items: [],
  nextRunAt: "",
  lastJobIds: [],
  createdAt: "",
  updatedAt: "",
};

function renderModal() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithProviders(
    <QueryClientProvider client={queryClient}>
      <CreateJobModal open onClose={() => {}} />
    </QueryClientProvider>,
  );
}

describe("CreateJobModal large following flow", () => {
  beforeEach(() => {
    vi.mocked(api.createJob).mockReset();
    vi.mocked(api.createJobsBatch).mockReset();
    vi.mocked(api.createArchiveSchedule).mockReset();
    vi.mocked(api.updateArchiveSchedule).mockReset();
    vi.mocked(api.deleteArchiveSchedule).mockReset();
    vi.mocked(api.deleteArchiveSchedule).mockResolvedValue({ ok: true });
    vi.mocked(api.runArchiveSchedule).mockReset();
    vi.mocked(api.previewFollowing).mockReset();
    vi.mocked(api.parseTweetLink).mockReset();
  });

  it("does not create jobs when the modal is cancelled while following previews are pending", async () => {
    let resolvePreview!: (value: api.FollowingPreview) => void;
    vi.mocked(api.previewFollowing).mockImplementation(() => new Promise(resolve => { resolvePreview = resolve; }));
    function Harness() {
      const [open, setOpen] = React.useState(true);
      return <CreateJobModal open={open} onClose={() => setOpen(false)} />;
    }
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderWithProviders(
      <QueryClientProvider client={queryClient}>
        <Harness />
      </QueryClientProvider>,
    );
    const user = userEvent.setup();
    await user.click(screen.getByRole("tab", { name: /关注关系归档/ }));
    await user.type(screen.getByRole("textbox", { name: "关注关系归档" }), "elonmusk");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));
    await waitFor(() => expect(api.previewFollowing).toHaveBeenCalledTimes(1));

    await user.click(screen.getByRole("button", { name: "取消" }));
    await act(async () => {
      resolvePreview(preview);
    });

    expect(api.createJobsBatch).not.toHaveBeenCalled();
    expect(api.createArchiveSchedule).not.toHaveBeenCalled();
    expect(api.runArchiveSchedule).not.toHaveBeenCalled();
  });

  it("reruns the created schedule instead of creating a duplicate when the immediate run fails", async () => {
    vi.mocked(api.previewFollowing).mockResolvedValue({ ...preview, followingCount: 500 });
    vi.mocked(api.createArchiveSchedule).mockResolvedValue(schedule);
    vi.mocked(api.runArchiveSchedule)
      .mockRejectedValueOnce(new Error("run failed"))
      .mockResolvedValueOnce([]);
    const user = userEvent.setup();
    renderModal();
    await user.click(screen.getByRole("tab", { name: /关注关系归档/ }));
    await user.type(screen.getByRole("textbox", { name: "关注关系归档" }), "elonmusk");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));

    await user.click(await screen.findByRole("button", { name: "按所选方式创建" }));
    await waitFor(() => expect(api.runArchiveSchedule).toHaveBeenCalledTimes(1));
    expect(api.runArchiveSchedule).toHaveBeenCalledWith(42);
    expect(api.createArchiveSchedule).toHaveBeenCalledTimes(1);
    await waitFor(() => expect((screen.getByRole("button", { name: "按所选方式创建" }) as HTMLButtonElement).disabled).toBe(false));

    await user.click(screen.getByRole("button", { name: "按所选方式创建" }));
    await waitFor(() => expect(api.runArchiveSchedule).toHaveBeenCalledTimes(2));
    expect(api.runArchiveSchedule).toHaveBeenLastCalledWith(42);
    expect(api.createArchiveSchedule).toHaveBeenCalledTimes(1);
  });

  it("suggests a shorter time range for larger following lists", () => {
    expect(suggestedRangeDays(200)).toBe(365);
    expect(suggestedRangeDays(400)).toBe(180);
    expect(suggestedRangeDays(800)).toBe(90);
    expect(suggestedRangeDays(1500)).toBe(30);
    expect(suggestedRangeDays(5000)).toBe(30);
  });

  it("defaults the time range to the suggestion for the following count", async () => {
    vi.mocked(api.previewFollowing).mockResolvedValue({ ...preview, followingCount: 2000 });
    vi.mocked(api.createArchiveSchedule).mockResolvedValue(schedule);
    vi.mocked(api.runArchiveSchedule).mockResolvedValue([]);
    const user = userEvent.setup();
    renderModal();
    await user.click(screen.getByRole("tab", { name: /关注关系归档/ }));
    await user.type(screen.getByRole("textbox", { name: "关注关系归档" }), "elonmusk");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));

    expect(await screen.findByText(/按关注 2000 人估算，建议只归档最近 30 天/)).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "按所选方式创建" }));
    await waitFor(() => expect(api.createArchiveSchedule).toHaveBeenCalledTimes(1));
    const payload = vi.mocked(api.createArchiveSchedule).mock.calls[0][0];
    expect(payload.items[0].filter?.sinceDate).toBe(sinceDateDaysAgo(30));
  });

  it("H35.4: invalidates schedule queries, warns clearly, updates in-place on plan change, and deletes orphan schedule on cancel when runArchiveSchedule fails", async () => {
    vi.mocked(api.previewFollowing).mockResolvedValue({ ...preview, followingCount: 500 });
    vi.mocked(api.createArchiveSchedule).mockResolvedValue(schedule);
    vi.mocked(api.updateArchiveSchedule).mockResolvedValue(schedule);
    vi.mocked(api.runArchiveSchedule)
      .mockRejectedValueOnce(new Error("worker busy"))
      .mockRejectedValueOnce(new Error("still busy"));
    const warningToast = vi.spyOn(toast, "warning");
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const invalidateSpy = vi.spyOn(queryClient, "invalidateQueries");
    const user = userEvent.setup();
    renderWithProviders(
      <QueryClientProvider client={queryClient}>
        <CreateJobModal open onClose={() => {}} />
      </QueryClientProvider>,
    );

    await user.click(screen.getByRole("tab", { name: /关注关系归档/ }));
    await user.type(screen.getByRole("textbox", { name: "关注关系归档" }), "elonmusk");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));

    // First attempt: create succeeds (#42), run fails -> invalidates schedule query & warns clearly
    await user.click(await screen.findByRole("button", { name: "按所选方式创建" }));
    await waitFor(() => expect(api.runArchiveSchedule).toHaveBeenCalledTimes(1));
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: api.archiveScheduleQueryRoot });
    expect(warningToast).toHaveBeenCalledWith(expect.objectContaining({
      message: expect.stringContaining("定时归档计划已保存"),
      description: "worker busy",
    }));

    // Modify plan (change days) and confirm -> updates schedule #42 in place instead of creating a duplicate
    const daysInput = screen.getByRole("spinbutton", { name: "分批天数" });
    await user.clear(daysInput);
    await user.type(daysInput, "10");
    await user.click(screen.getByRole("button", { name: "按所选方式创建" }));
    await waitFor(() => expect(api.updateArchiveSchedule).toHaveBeenCalledTimes(1));
    expect(api.updateArchiveSchedule).toHaveBeenCalledWith(42, expect.objectContaining({
      items: [expect.objectContaining({ batchSize: 50 })],
    }));
    expect(api.createArchiveSchedule).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(api.runArchiveSchedule).toHaveBeenCalledTimes(2));

    // Cancel dialog -> deletes orphan schedule #42 so no active orphan is left behind
    const cancelBtns = screen.getAllByRole("button", { name: "取消" });
    await user.click(cancelBtns[cancelBtns.length - 1]);
    await waitFor(() => expect(api.deleteArchiveSchedule).toHaveBeenCalledWith(42));
    warningToast.mockRestore();
  });

  it("H35.4: blocks Escape close on LargeFollowingDialog while submission is pending", async () => {
    let resolveCreate!: (value: api.ArchiveSchedule) => void;
    vi.mocked(api.previewFollowing).mockResolvedValue({ ...preview, followingCount: 500 });
    vi.mocked(api.createArchiveSchedule).mockImplementation(() => new Promise(resolve => { resolveCreate = resolve; }));
    vi.mocked(api.runArchiveSchedule).mockResolvedValue([]);
    const user = userEvent.setup();
    renderModal();

    await user.click(screen.getByRole("tab", { name: /关注关系归档/ }));
    await user.type(screen.getByRole("textbox", { name: "关注关系归档" }), "elonmusk");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));
    await user.click(await screen.findByRole("button", { name: "按所选方式创建" }));
    await waitFor(() => expect(api.createArchiveSchedule).toHaveBeenCalledTimes(1));

    // Escape must not close LargeFollowingDialog while pending
    await user.keyboard("{Escape}");
    expect(screen.getByText("关注列表较大")).toBeTruthy();

    await act(async () => resolveCreate(schedule));
  });

  it("H35.5: disables rangeEnabled when existingUntilDate precedes suggested sinceDate so no sinceDate > untilDate conflict occurs", async () => {
    vi.mocked(api.previewFollowing).mockResolvedValue({ ...preview, followingCount: 2000 });
    vi.mocked(api.createArchiveSchedule).mockResolvedValue(schedule);
    vi.mocked(api.runArchiveSchedule).mockResolvedValue([]);
    const user = userEvent.setup();
    renderModal();

    await user.click(screen.getByRole("tab", { name: /关注关系归档/ }));
    await user.type(screen.getByRole("textbox", { name: "关注关系归档" }), "elonmusk");
    await user.type(screen.getByLabelText("发布结束日期"), "2020-01-01");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));

    expect(await screen.findByText("关注列表较大")).toBeTruthy();
    const rangeCheckbox = screen.getByRole("checkbox", { name: "只归档最近一段时间" }) as HTMLInputElement;
    expect(rangeCheckbox.checked).toBe(false);
    expect(rangeCheckbox.disabled).toBe(true);

    await user.click(screen.getByRole("button", { name: "按所选方式创建" }));
    await waitFor(() => expect(api.createArchiveSchedule).toHaveBeenCalledTimes(1));
    const payload = vi.mocked(api.createArchiveSchedule).mock.calls[0][0];
    expect(payload.items[0].filter?.untilDate).toBe("2020-01-01");
    expect(payload.items[0].filter?.sinceDate).toBeUndefined();
  });

  it("H35.5 & M31: respects pre-configured schedule batchSize instead of overwriting it, and aborts pending preview on unmount", async () => {
    vi.mocked(api.previewFollowing).mockResolvedValue({ ...preview, followingCount: 500 });
    vi.mocked(api.createArchiveSchedule).mockResolvedValue(schedule);
    const user = userEvent.setup();
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const view = renderWithProviders(
      <QueryClientProvider client={queryClient}>
        <CreateJobModal open initialKind="schedule" onClose={() => {}} />
      </QueryClientProvider>,
    );

    await user.click(screen.getByRole("tab", { name: /关注关系归档/ }));
    await user.type(screen.getByRole("textbox", { name: "关注关系归档" }), "elonmusk");
    await user.click(screen.getByRole("combobox", { name: "每轮目标范围" }));
    await user.click(screen.getByRole("option", { name: "限制数量" }));
    const batchInput = screen.getByRole("spinbutton", { name: "每轮最多用户数" });
    await user.clear(batchInput);
    await user.type(batchInput, "25");
    await user.click(screen.getByRole("button", { name: /保存定时计划/ }));

    expect(await screen.findByText("关注列表较大")).toBeTruthy();
    const splitCheckbox = screen.getByRole("checkbox", { name: "分批执行" }) as HTMLInputElement;
    expect(splitCheckbox.checked).toBe(false);

    // Confirming range-only keeps user's pre-configured batchSize = 25 (not overwritten to 72)
    await user.click(screen.getByRole("button", { name: "按所选方式创建" }));
    await waitFor(() => expect(api.createArchiveSchedule).toHaveBeenCalledTimes(1));
    expect(vi.mocked(api.createArchiveSchedule).mock.calls[0][0].items[0].batchSize).toBe(25);
    view.unmount();

    // Unmounting while previewFollowing is pending aborts its AbortSignal
    let capturedSignal: AbortSignal | undefined;
    vi.mocked(api.previewFollowing).mockImplementation((_input, signal) => {
      capturedSignal = signal;
      return new Promise(() => {});
    });
    const view2 = renderModal();
    await user.click(screen.getByRole("tab", { name: /关注关系归档/ }));
    await user.type(screen.getByRole("textbox", { name: "关注关系归档" }), "elonmusk");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));
    await waitFor(() => expect(capturedSignal).toBeDefined());
    expect(capturedSignal?.aborted).toBe(false);
    view2.unmount();
    expect(capturedSignal?.aborted).toBe(true);
  });
});
