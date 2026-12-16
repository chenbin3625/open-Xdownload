// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import React from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import * as api from "../../lib/api";
import { act, renderWithProviders, screen, waitFor } from "../../test/render";
import { CreateJobModal } from "./CreateJobModal";
import { sinceDateDaysAgo, suggestedRangeDays } from "./LargeFollowingDialog";

vi.mock("../../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../lib/api")>();
  return {
    ...actual,
    createJob: vi.fn(),
    createJobsBatch: vi.fn(),
    createArchiveSchedule: vi.fn(),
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
});
