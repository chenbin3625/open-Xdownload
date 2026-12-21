// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import React from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import * as api from "../../lib/api";
import { detectQuickInputTab } from "../../lib/quickInput";
import { act, fireEvent, renderWithProviders, screen, waitFor } from "../../test/render";
import { toast } from "../semi";
import { CreateJobModal, parseBatchInput, parseScreenName } from "./CreateJobModal";

it("标记逐行重复和无效位置，保留待后端校验的数字 ID", () => {
  const result = parseBatchInput("@Alice\nhttps://x.com/alice\ninvalid handle!\n44196397", "user");
  expect(result.items.map(item => item.input)).toEqual(["Alice", "44196397"]);
  expect(result.lines.map(line => [line.lineNumber, line.status, line.duplicateOf])).toEqual([
    [1, "valid", undefined], [2, "duplicate", 1], [3, "invalid", undefined], [4, "pending", undefined],
  ]);
});

it("列表目标不截取非法 URL 内的数字 ID", () => {
  const result = parseBatchInput("https://example.com/lists/123\n1492019283xyz\nhttps://x.com/i/lists/1647289190", "list");
  expect(result.items.map(item => item.input)).toEqual(["1647289190"]);
  expect(result.invalid).toBe(2);
});

vi.mock("../../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../lib/api")>();
  return {
    ...actual,
    createJob: vi.fn(),
    createJobsBatch: vi.fn(),
    createArchiveSchedule: vi.fn(),
    parseTweetLink: vi.fn(),
  };
});

describe("parseScreenName", () => {
  it.each([
    ["https://x.com/OpenAI", "OpenAI"],
    ["https://x.com/OpenAI/media", "OpenAI"],
    ["https://x.com/OpenAI?s=20", "OpenAI"],
    ["https://x.com/OpenAI#top", "OpenAI"],
    ["x.com/OpenAI", "OpenAI"],
    ["http://www.twitter.com/sama/", "sama"],
    ["https://mobile.twitter.com/@elon_musk", "elon_musk"],
    ["@sama", "sama"],
    ["sama", "sama"],
    ["44196397", "44196397"],
  ])("%s -> %s", (input, expected) => {
    expect(parseScreenName(input)).toBe(expected);
  });

  it("returns null for a link without a usable handle", () => {
    expect(parseScreenName("https://x.com/")).toBeNull();
    expect(parseScreenName("https://example.com/OpenAI")).toBeNull();
    expect(parseScreenName("https://x.com/this_handle_is_too_long")).toBeNull();
  });
});

describe("detectQuickInputTab", () => {
  it.each([
    ["https://x.com/OpenAI/status/1234567890", "tweet_link"],
    ["twitter.com/OpenAI/status/1234567890?s=20", "tweet_link"],
    ["https://x.com/i/lists/1647289190", "list"],
    ["https://twitter.com/lists/1647289190", "list"],
    // 纯数字 ID 按用户处理（列表链接必须带 lists/ 才判 list），避免粘用户 ID 后还要手动切 tab
    ["1492019283", "user"],
    ["987654321", "user"],
    ["https://x.com/OpenAI", "user"],
    ["https://x.com/OpenAI/media", "user"],
    ["x.com/OpenAI?s=20", "user"],
    ["@sama", "user"],
    ["sama", "user"],
  ])("%s -> %s", (input, expected) => {
    expect(detectQuickInputTab(input)).toBe(expected);
  });
});

function renderModal(props: Partial<React.ComponentProps<typeof CreateJobModal>> = {}) {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithProviders(
    <QueryClientProvider client={queryClient}>
      <CreateJobModal open onClose={() => {}} {...props} />
    </QueryClientProvider>,
  );
}

describe("CreateJobModal", () => {
  beforeEach(() => {
    vi.mocked(api.createJob).mockReset();
    vi.mocked(api.createJobsBatch).mockReset();
    vi.mocked(api.createArchiveSchedule).mockReset();
    vi.mocked(api.parseTweetLink).mockReset();
  });

  it.each(["success", "error"])("preserves a reopened draft after an old creation %s", async (outcome) => {
    let resolveCreate!: (job: api.Job) => void;
    let rejectCreate!: (error: Error) => void;
    vi.mocked(api.createJob).mockImplementation(() => new Promise((resolve, reject) => {
      resolveCreate = resolve;
      rejectCreate = reject;
    }));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const invalidate = vi.spyOn(client, "invalidateQueries");
    const onClose = vi.fn();
    const errorToast = vi.spyOn(toast, "error");
    function Harness() {
      const [open, setOpen] = React.useState(true);
      return <>
        <button onClick={() => setOpen(true)}>Reopen</button>
        <CreateJobModal open={open} initialKind="tweet_link" onClose={() => { onClose(); setOpen(false); }} />
      </>;
    }
    renderWithProviders(<QueryClientProvider client={client}><Harness /></QueryClientProvider>);
    const user = userEvent.setup();
    await user.type(screen.getByPlaceholderText("https://x.com/username/status/1234567890"), "https://x.com/first/status/1");
    await user.click(screen.getByRole("button", { name: /立即下载/ }));
    await waitFor(() => expect(api.createJob).toHaveBeenCalledTimes(1));
    await user.click(screen.getByRole("button", { name: "取消" }));
    await user.click(screen.getByRole("button", { name: "Reopen" }));
    expect((screen.getByPlaceholderText("https://x.com/username/status/1234567890") as HTMLInputElement).value).toBe("https://x.com/first/status/1");
    await user.clear(screen.getByPlaceholderText("https://x.com/username/status/1234567890"));
    await user.type(screen.getByPlaceholderText("https://x.com/username/status/1234567890"), "https://x.com/second/status/2");
    await act(async () => {
      if (outcome === "success") {
        resolveCreate({ id: 1, kind: "tweet_link", status: "pending", input: "", title: "", progress: 0, message: "", createdAt: "", updatedAt: "" });
      } else {
        rejectCreate(new Error("stale failure"));
      }
    });
    await waitFor(() => {
      if (outcome === "success") expect(invalidate).toHaveBeenCalled();
      expect(screen.getByRole("button", { name: /立即下载/ }).hasAttribute("disabled")).toBe(false);
    });
    expect((screen.getByPlaceholderText("https://x.com/username/status/1234567890") as HTMLInputElement).value).toBe("https://x.com/second/status/2");
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(errorToast).not.toHaveBeenCalled();
    errorToast.mockRestore();
  });

  it.each(["success", "error"])("still surfaces %s toast when closed while submission is in flight", async (outcome) => {
    let resolveCreate!: (job: api.Job) => void;
    let rejectCreate!: (error: Error) => void;
    vi.mocked(api.createJob).mockImplementation(() => new Promise((resolve, reject) => {
      resolveCreate = resolve;
      rejectCreate = reject;
    }));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const successToast = vi.spyOn(toast, "success");
    const errorToast = vi.spyOn(toast, "error");
    function Harness() {
      const [open, setOpen] = React.useState(true);
      return <CreateJobModal open={open} initialKind="tweet_link" onClose={() => setOpen(false)} />;
    }
    renderWithProviders(<QueryClientProvider client={client}><Harness /></QueryClientProvider>);
    const user = userEvent.setup();
    await user.type(screen.getByPlaceholderText("https://x.com/username/status/1234567890"), "https://x.com/first/status/1");
    await user.click(screen.getByRole("button", { name: /立即下载/ }));
    await waitFor(() => expect(api.createJob).toHaveBeenCalledTimes(1));
    await user.click(screen.getByRole("button", { name: "取消" }));
    expect(screen.queryByRole("dialog")).toBeNull();

    await act(async () => {
      if (outcome === "success") {
        resolveCreate({ id: 1, kind: "tweet_link", status: "pending", input: "", title: "", progress: 0, message: "", createdAt: "", updatedAt: "" });
      } else {
        rejectCreate(new Error("boom"));
      }
    });

    if (outcome === "success") {
      await waitFor(() => expect(successToast).toHaveBeenCalledWith(expect.objectContaining({ message: "任务创建成功" })));
    } else {
      await waitFor(() => expect(errorToast).toHaveBeenCalled());
    }
    successToast.mockRestore();
    errorToast.mockRestore();
  });

  it("drops schedule wording once the single-tweet tab is selected", async () => {
    const user = userEvent.setup();
    renderModal({ initialKind: "schedule" });

    expect(screen.getByRole("button", { name: /保存定时计划/ })).toBeTruthy();

    await user.click(screen.getByRole("tab", { name: /单条推文/ }));

    expect(screen.queryByRole("button", { name: /保存定时计划/ })).toBeNull();
    expect(screen.getByRole("button", { name: /立即下载/ })).toBeTruthy();
    expect(screen.getByText("解析后点击立即下载入库")).toBeTruthy();
  });

  it("submits the tweet as a normal job and reports it as such", async () => {
    const user = userEvent.setup();
    const success = vi.spyOn(toast, "success");
    vi.mocked(api.createJob).mockResolvedValue({
      id: 9, kind: "tweet_link", status: "pending", input: "u", title: "t", progress: 0,
      message: "", createdAt: "", updatedAt: "",
    });
    renderModal({ initialKind: "schedule" });

    await user.click(screen.getByRole("tab", { name: /单条推文/ }));
    await user.type(
      screen.getByPlaceholderText("https://x.com/username/status/1234567890"),
      "https://x.com/OpenAI/status/1",
    );
    await user.click(screen.getByRole("button", { name: /立即下载/ }));

    await waitFor(() => expect(success).toHaveBeenCalled());
    expect(api.createJob).toHaveBeenCalledTimes(1);
    expect(api.createArchiveSchedule).not.toHaveBeenCalled();
    expect(success).toHaveBeenCalledWith(expect.objectContaining({ message: "任务创建成功" }));
    expect(success).not.toHaveBeenCalledWith(expect.objectContaining({ message: "定时归档计划已保存" }));
    success.mockRestore();
  });

  it("routes a profile link from quick input to the user tab", () => {
    renderModal({ initialInput: "https://x.com/OpenAI/media" });

    expect(screen.getByRole("tab", { name: /用户归档/, selected: true })).toBeTruthy();
    expect(screen.getByText("待校验目标 1 个")).toBeTruthy();
  });

  it("逐行展示校验并移除重复行", async () => {
    const user = userEvent.setup();
    renderModal({ initialInput: "@alice\n@alice\n44196397\ninvalid handle!" });
    expect(screen.getByText("第 2 行")).toBeTruthy();
    expect(screen.getByText("与第 1 行重复，已忽略")).toBeTruthy();
    expect(screen.getByText("待后端校验")).toBeTruthy();
    expect(screen.getByText("无效格式，已忽略")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "移除重复行" }));
    expect(screen.queryByText("与第 1 行重复，已忽略")).toBeNull();
    expect((screen.getByRole("textbox", { name: "用户归档" }) as HTMLTextAreaElement).value).toBe("@alice\n44196397\ninvalid handle!");
  });

  it("adds the scheme to a scheme-less tweet link from quick input", () => {
    renderModal({ initialInput: "x.com/OpenAI/status/123" });

    expect(screen.getByRole("tab", { name: /单条推文/, selected: true })).toBeTruthy();
    expect(
      (screen.getByPlaceholderText("https://x.com/username/status/1234567890") as HTMLInputElement).value,
    ).toBe("https://x.com/OpenAI/status/123");
  });

  it("ignores a parse response after the tweet input changes", async () => {
    let resolveParse!: (tweet: api.TweetData) => void;
    vi.mocked(api.parseTweetLink).mockImplementation(() => new Promise((resolve) => { resolveParse = resolve; }));
    const user = userEvent.setup();
    renderModal({ initialKind: "tweet_link" });
    const input = screen.getByPlaceholderText("https://x.com/username/status/1234567890");
    await user.type(input, "https://x.com/first/status/1");
    await user.click(screen.getByRole("button", { name: "解析推文" }));
    await waitFor(() => expect(api.parseTweetLink).toHaveBeenCalled());
    await user.clear(input);
    await user.type(input, "https://x.com/second/status/2");

    await act(async () => resolveParse({
      id: "1", url: "https://x.com/first/status/1", text: "stale tweet", createdAt: "",
      author: { id: "first", screenName: "first", name: "First" }, media: [],
    }));

    expect(screen.queryByText("stale tweet")).toBeNull();
  });

  it("normalizes a scheme-less tweet link typed in the single-tweet field", async () => {
    const user = userEvent.setup();
    vi.mocked(api.createJob).mockResolvedValue({
      id: 10, kind: "tweet_link", status: "pending", input: "", title: "", progress: 0,
      message: "", createdAt: "", updatedAt: "",
    });
    renderModal({ initialKind: "tweet_link" });
    await user.type(screen.getByPlaceholderText("https://x.com/username/status/1234567890"), "x.com/OpenAI/status/123");
    await user.click(screen.getByRole("button", { name: /立即下载/ }));

    await waitFor(() => expect(api.createJob).toHaveBeenCalledWith("tweet_link", "https://x.com/OpenAI/status/123", expect.any(String), { archiveMode: "both", backfill: false }));
  });

  it("submits batchSize for tweet-mode schedules and avoids duplicate field ids or overridden modal width", async () => {
    const user = userEvent.setup();
    vi.mocked(api.createArchiveSchedule).mockResolvedValue({
      id: 1, name: "weekly", enabled: true, intervalMinutes: 360,
      items: [], nextRunAt: "", lastJobIds: [], createdAt: "", updatedAt: "",
    });
    renderModal({ initialKind: "schedule" });

    // Modal width passed via Semi width prop rather than overridden utility class
    const dialog = screen.getByRole("dialog");
    expect((dialog.parentElement as HTMLElement | null)?.style.width).toBe("min(92vw, 44rem)");

    await user.type(screen.getByPlaceholderText(/elonmusk/), "alice");
    await user.click(screen.getByRole("combobox", { name: "常用执行频率" }));
    await user.click(screen.getByRole("option", { name: "自定义" }));
    await user.click(screen.getByRole("combobox", { name: "每轮目标范围" }));
    await user.click(screen.getByRole("option", { name: "限制数量" }));

    // Ensure no duplicate IDs inside the dialog when both multi-control Field blocks render secondary NumberInputs
    const ids = Array.from(dialog.querySelectorAll<HTMLElement>("[id]")).map(el => el.id);
    expect(new Set(ids).size).toBe(ids.length);

    const input = screen.getByRole("spinbutton", { name: "每轮最多用户数" });
    await user.clear(input);
    await user.type(input, "50");
    await user.click(screen.getByRole("button", { name: /保存定时计划/ }));

    await waitFor(() => expect(api.createArchiveSchedule).toHaveBeenCalledTimes(1));
    expect(api.createArchiveSchedule).toHaveBeenCalledWith(expect.objectContaining({
      items: [expect.objectContaining({ input: "alice", batchSize: 50 })],
    }));
  });

  it("computes effectiveBackfill as false for tweet_link and media-only mode, and resets options on success", async () => {
    const user = userEvent.setup();
    vi.mocked(api.createJob).mockResolvedValue({
      id: 21, kind: "tweet_link", status: "pending", input: "", title: "", progress: 0,
      message: "", createdAt: "", updatedAt: "",
    });
    vi.mocked(api.createJobsBatch).mockResolvedValue([{
      id: 22, kind: "user", status: "pending", input: "alice", title: "alice", progress: 0,
      message: "", createdAt: "", updatedAt: "",
    }]);

    function Harness() {
      const [open, setOpen] = React.useState(true);
      return <>
        <button onClick={() => setOpen(true)}>Open</button>
        <CreateJobModal open={open} onClose={() => setOpen(false)} />
      </>;
    }
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderWithProviders(<QueryClientProvider client={client}><Harness /></QueryClientProvider>);

    // Enable backfill on user tab, then switch to tweet_link
    const backfillCheckbox = () => screen.getByRole("checkbox", { name: "补抓完整推文历史" });
    await user.click(backfillCheckbox());
    await user.click(screen.getByRole("tab", { name: /单条推文/ }));
    await user.type(screen.getByPlaceholderText("https://x.com/username/status/1234567890"), "https://x.com/OpenAI/status/9");
    await user.click(screen.getByRole("button", { name: /立即下载/ }));

    await waitFor(() => expect(api.createJob).toHaveBeenCalledWith("tweet_link", "https://x.com/OpenAI/status/9", expect.any(String), { archiveMode: "both", backfill: false }));

    // Reopen and verify backfill was reset to false
    await user.click(screen.getByRole("button", { name: "Open" }));
    expect((backfillCheckbox() as HTMLInputElement).checked).toBe(false);

    // Enable backfill, switch archiveMode to media, and submit batch
    await user.click(backfillCheckbox());
    await user.click(screen.getByRole("combobox", { name: "归档内容" }));
    await user.click(screen.getByRole("option", { name: "仅媒体" }));
    await user.type(screen.getByPlaceholderText(/elonmusk/), "alice");
    await user.click(screen.getByRole("button", { name: /批量下载/ }));

    await waitFor(() => expect(api.createJobsBatch).toHaveBeenCalledWith({
      items: [{ kind: "user", input: "alice", archiveMode: "media", backfill: false }],
    }));
  });

  it("allows clearing custom intervalMinutes without snapping back and guards duplicate parseTweet", async () => {
    let resolveParse!: (tweet: api.TweetData) => void;
    vi.mocked(api.parseTweetLink).mockImplementation(() => new Promise(r => { resolveParse = r; }));
    const user = userEvent.setup();
    renderModal({ initialKind: "schedule" });

    await user.type(screen.getByPlaceholderText(/elonmusk/), "alice");
    await user.click(screen.getByRole("combobox", { name: "常用执行频率" }));
    await user.click(screen.getByRole("option", { name: "自定义" }));
    const intervalInput = screen.getByRole("spinbutton", { name: "调度频率 (分钟)" }) as HTMLInputElement;
    await user.clear(intervalInput);
    expect(intervalInput.value).toBe("");
    expect(screen.getByRole("button", { name: /保存定时计划/ }).hasAttribute("disabled")).toBe(true);

    // Switch to tweet_link and press Enter twice while parse is pending
    await user.click(screen.getByRole("tab", { name: /单条推文/ }));
    const tweetInput = screen.getByPlaceholderText("https://x.com/username/status/1234567890");
    await user.type(tweetInput, "https://x.com/OpenAI/status/1{Enter}{Enter}");
    expect(api.parseTweetLink).toHaveBeenCalledTimes(1);
    await act(async () => resolveParse({
      id: "1", url: "https://x.com/OpenAI/status/1", text: "ok", createdAt: "",
      author: { id: "OpenAI", screenName: "OpenAI", name: "OpenAI" }, media: [],
    }));
  });

  it("collapses archive filter card and surfaces active filter summary pills", async () => {
    const user = userEvent.setup();
    renderModal();

    const toggle = screen.getByRole("button", { name: /归档过滤规则/ });
    expect(toggle.getAttribute("aria-expanded")).toBe("true");

    await user.click(screen.getByRole("checkbox", { name: "跳过转推" }));
    await user.click(toggle);

    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByRole("checkbox", { name: "跳过转推" })).toBeNull();
    expect(screen.getByText("跳过转推")).toBeTruthy();

    await user.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect((screen.getByRole("checkbox", { name: "跳过转推" }) as HTMLInputElement).checked).toBe(true);
  });

  it("H35.5: splits space-separated plain usernames for user/following without splitting invalid phrases or list text", () => {
    const users = parseBatchInput("elonmusk sama @OpenAI 44196397", "user");
    expect(users.items.map(item => item.input)).toEqual(["elonmusk", "sama", "OpenAI", "44196397"]);
    expect(users.invalid).toBe(0);

    const following = parseBatchInput("alice bob", "following");
    expect(following.items.map(item => item.input)).toEqual(["alice", "bob"]);

    const invalidLine = parseBatchInput("invalid handle!", "user");
    expect(invalidLine.items).toEqual([]);
    expect(invalidLine.invalid).toBe(1);

    const listText = parseBatchInput("foo bar", "list");
    expect(listText.items).toEqual([]);
    expect(listText.invalid).toBe(1);
  });

  it("H35.5: sanitizes invalid intervalMinutes in Cron schedule payloads", async () => {
    const user = userEvent.setup();
    vi.mocked(api.createArchiveSchedule).mockResolvedValue({
      id: 7, name: "Cron", enabled: true, intervalMinutes: 360, cronExpr: "0 3 * * *", timezone: "UTC",
      items: [], nextRunAt: "", lastJobIds: [], createdAt: "", updatedAt: "",
    });
    renderModal({ initialKind: "schedule" });

    await user.type(screen.getByPlaceholderText(/elonmusk/), "alice");
    await user.click(screen.getByRole("combobox", { name: "常用执行频率" }));
    await user.click(screen.getByRole("option", { name: "自定义" }));
    const intervalInput = screen.getByRole("spinbutton", { name: "调度频率 (分钟)" });
    await user.clear(intervalInput);
    await user.type(intervalInput, "2");

    // Switch directly to Cron without blurring InputNumber (so intervalMinutes remains 2 in state)
    fireEvent.click(screen.getByRole("radio", { name: "Cron" }));
    await user.click(screen.getByRole("button", { name: /保存定时计划/ }));

    await waitFor(() => expect(api.createArchiveSchedule).toHaveBeenCalledWith(expect.objectContaining({
      intervalMinutes: 360,
      cronExpr: "0 3 * * *",
    })));
  });

  it("M31: stale onSuccess does not wipe a newly edited draft after closing again", async () => {
    let resolveFirst!: (job: api.Job) => void;
    vi.mocked(api.createJob).mockImplementation(() => new Promise(resolve => { resolveFirst = resolve; }));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    function Harness() {
      const [open, setOpen] = React.useState(true);
      return <>
        <button onClick={() => setOpen(true)}>Reopen</button>
        <CreateJobModal open={open} initialKind="tweet_link" onClose={() => setOpen(false)} />
      </>;
    }
    renderWithProviders(<QueryClientProvider client={client}><Harness /></QueryClientProvider>);
    const user = userEvent.setup();

    await user.type(screen.getByPlaceholderText("https://x.com/username/status/1234567890"), "https://x.com/first/status/1");
    await user.click(screen.getByRole("button", { name: /立即下载/ }));
    await waitFor(() => expect(api.createJob).toHaveBeenCalledTimes(1));

    // Close -> reopen -> edit draft -> close AGAIN before first submission resolves
    await user.click(screen.getByRole("button", { name: "取消" }));
    await user.click(screen.getByRole("button", { name: "Reopen" }));
    const input = screen.getByPlaceholderText("https://x.com/username/status/1234567890");
    await user.clear(input);
    await user.type(input, "https://x.com/second/status/2");
    await user.click(screen.getByRole("button", { name: "取消" }));
    expect(screen.queryByRole("dialog")).toBeNull();

    await act(async () => {
      resolveFirst({ id: 1, kind: "tweet_link", status: "pending", input: "", title: "", progress: 0, message: "", createdAt: "", updatedAt: "" });
    });

    // Reopen and confirm the second draft was NOT wiped by the stale onSuccess
    await user.click(screen.getByRole("button", { name: "Reopen" }));
    expect((screen.getByPlaceholderText("https://x.com/username/status/1234567890") as HTMLInputElement).value).toBe("https://x.com/second/status/2");
  });

  it("M31 & Low: applies new initialKind cleanly and normalizes numeric tweet IDs, likes profile URLs, empty bookmarks folder:, and invalid date ranges", async () => {
    const user = userEvent.setup();
    vi.mocked(api.createJob).mockResolvedValue({
      id: 30, kind: "tweet_link", status: "pending", input: "", title: "", progress: 0, message: "", createdAt: "", updatedAt: "",
    });
    vi.mocked(api.createJobsBatch).mockResolvedValue([
      { id: 31, kind: "likes", status: "pending", input: "OpenAI", title: "", progress: 0, message: "", createdAt: "", updatedAt: "" },
    ]);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    function Harness() {
      const [open, setOpen] = React.useState(true);
      const [kind, setKind] = React.useState<api.JobKind | "schedule">("user");
      return <>
        <button onClick={() => { setKind("likes"); setOpen(true); }}>OpenLikes</button>
        <CreateJobModal open={open} initialKind={kind} onClose={() => setOpen(false)} />
      </>;
    }
    const { unmount } = renderWithProviders(<QueryClientProvider client={client}><Harness /></QueryClientProvider>);

    // Type a draft in user tab, close, then reopen with initialKind="likes" -> switches cleanly to likes tab
    await user.type(screen.getByPlaceholderText(/elonmusk/), "alice");
    await user.click(screen.getByRole("button", { name: "取消" }));
    await user.click(screen.getByRole("button", { name: "OpenLikes" }));
    expect(screen.getByRole("tab", { name: /点赞归档/, selected: true })).toBeTruthy();

    // Likes profile URL normalizes to screen name
    await user.type(screen.getByRole("textbox", { name: "目标账号 (可选)" }), "https://x.com/OpenAI/likes");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));
    await waitFor(() => expect(api.createJobsBatch).toHaveBeenCalledWith({
      items: [expect.objectContaining({ kind: "likes", input: "OpenAI", title: "点赞 @OpenAI" })],
    }));
    unmount();

    // Single tweet numeric ID normalizes to full status URL
    const view2 = renderModal({ initialKind: "tweet_link" });
    await user.type(screen.getByPlaceholderText("https://x.com/username/status/1234567890"), "1888888888888888888");
    expect(screen.getByText("有效推文链接")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: /立即下载/ }));
    await waitFor(() => expect(api.createJob).toHaveBeenCalledWith(
      "tweet_link",
      "https://x.com/i/status/1888888888888888888",
      expect.any(String),
      { archiveMode: "both", backfill: false },
    ));
    view2.unmount();

    // Bookmarks "folder:" normalizes to "all"
    const view3 = renderModal({ initialKind: "bookmarks" });
    await user.type(screen.getByRole("textbox", { name: "书签文件夹 ID (可选)" }), "folder:   ");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));
    await waitFor(() => expect(api.createJobsBatch).toHaveBeenLastCalledWith({
      items: [expect.objectContaining({ kind: "bookmarks", input: "all" })],
    }));
    view3.unmount();

    // Rejects sinceDate > untilDate
    const errorToast = vi.spyOn(toast, "error");
    renderModal({ initialKind: "user" });
    await user.type(screen.getByPlaceholderText(/elonmusk/), "alice");
    await user.type(screen.getByLabelText("发布开始日期"), "2026-10-10");
    await user.type(screen.getByLabelText("发布结束日期"), "2026-09-01");
    await user.click(screen.getByRole("button", { name: /批量下载 \(1\)/ }));
    await waitFor(() => expect(errorToast).toHaveBeenCalledWith(expect.objectContaining({
      description: "开始日期不能晚于结束日期",
    })));
    expect(api.createJobsBatch).toHaveBeenCalledTimes(2);
    errorToast.mockRestore();
  });

});
