// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import * as api from "../../lib/api";
import { act, fireEvent, renderWithProviders, screen, waitFor } from "../../test/render";
import { FailedTweetQueue } from "./FailedTweetQueue";

vi.mock("../../lib/api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../../lib/api")>(),
  getFailedTweets: vi.fn(),
  deleteFailedTweet: vi.fn(),
  retryFailedTweets: vi.fn(),
}));

function makeItem(id: number): api.FailedTweet {
  return {
    id,
    tweetId: `100${id}`,
    jobId: 1,
    entityId: 1,
    jobTitle: `Job ${id}`,
    entityName: "alice",
    entityParentDir: "/downloads",
    userId: "u1",
    userScreenName: "alice",
    userName: "Alice",
    error: "timeout",
    createdAt: "2026-11-01T00:00:00Z",
    updatedAt: "2026-11-01T00:00:00Z",
  };
}

beforeEach(() => {
  vi.clearAllMocks();
});

it("clamps page when totalPages shrinks and disables only the deleting row", async () => {
  let resolveDelete!: (value: { ok: boolean }) => void;
  vi.mocked(api.deleteFailedTweet).mockImplementation(() => new Promise<{ ok: boolean }>(r => { resolveDelete = r; }));
  vi.mocked(api.getFailedTweets).mockImplementation(async (params) => {
    if ((params?.page ?? 1) === 1) {
      return {
        items: [makeItem(1), makeItem(2)],
        pagination: { page: 1, pageSize: 10, total: 20, totalPages: 2 },
      };
    }
    return {
      items: [makeItem(11), makeItem(12)],
      pagination: { page: 2, pageSize: 10, total: 20, totalPages: 2 },
    };
  });

  const user = userEvent.setup();
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithProviders(
    <QueryClientProvider client={client}>
      <FailedTweetQueue total={20} />
    </QueryClientProvider>,
  );

  await screen.findByText("Job 1");
  await user.click(await screen.findByRole("button", { name: "第 2 页" }));
  await screen.findByText("Job 11");

  const deleteBtns = screen.getAllByRole("button", { name: "删除此条记录" });
  await user.click(deleteBtns[0]);
  await user.click(screen.getByRole("button", { name: "删除" }));
  await waitFor(() => expect(api.deleteFailedTweet).toHaveBeenCalledWith(11, expect.anything()));
  await waitFor(() => expect(screen.getAllByRole("button", { name: "删除此条记录" })[0].hasAttribute("disabled")).toBe(true));
  expect(screen.getAllByRole("button", { name: "删除此条记录" })[1].hasAttribute("disabled")).toBe(false);

  // Shrink totalPages to 1 on next fetch and resolve delete
  vi.mocked(api.getFailedTweets).mockResolvedValue({
    items: [makeItem(1)],
    pagination: { page: 1, pageSize: 10, total: 1, totalPages: 1 },
  });
  resolveDelete({ ok: true });
  await waitFor(() => expect(screen.getByText("Job 1")).toBeTruthy());
});

it("moves back from an empty last page when deleting the sole item on page 2", async () => {
  vi.mocked(api.deleteFailedTweet).mockResolvedValue({ ok: true });
  let deleted = false;
  vi.mocked(api.getFailedTweets).mockImplementation(async (params) => {
    const requestedPage = params?.page ?? 1;
    if (requestedPage === 1) {
      return {
        items: [makeItem(1)],
        pagination: { page: 1, pageSize: 10, total: deleted ? 10 : 11, totalPages: deleted ? 1 : 2 },
      };
    }
    return {
      items: deleted ? [] : [makeItem(11)],
      pagination: { page: 2, pageSize: 10, total: deleted ? 10 : 11, totalPages: deleted ? 1 : 2 },
    };
  });

  const user = userEvent.setup();
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithProviders(
    <QueryClientProvider client={client}>
      <FailedTweetQueue total={11} />
    </QueryClientProvider>,
  );

  await screen.findByText("Job 1");
  await user.click(await screen.findByRole("button", { name: "第 2 页" }));
  await screen.findByText("Job 11");

  deleted = true;
  await user.click(screen.getByRole("button", { name: "删除此条记录" }));
  await user.click(screen.getByRole("button", { name: "删除" }));

  await waitFor(() => expect(screen.getByText("Job 1")).toBeTruthy());
});

it("M31: guards retryAll and per-row delete against synchronous double-submit, and stays on page 2 when refetched page 2 is still non-empty", async () => {
  let resolveRetry!: (job: api.Job) => void;
  let resolveDelete!: (value: { ok: boolean }) => void;
  vi.mocked(api.retryFailedTweets).mockImplementation(() => new Promise<api.Job>(r => { resolveRetry = r; }));
  vi.mocked(api.deleteFailedTweet).mockImplementation(() => new Promise<{ ok: boolean }>(r => { resolveDelete = r; }));

  let deleted = false;
  vi.mocked(api.getFailedTweets).mockImplementation(async (params) => {
    const requestedPage = params?.page ?? 1;
    if (requestedPage === 1) {
      return {
        items: [makeItem(1)],
        pagination: { page: 1, pageSize: 10, total: 11, totalPages: 2 },
      };
    }
    return {
      // Simulate a new failed item appearing on page 2 right as item 11 is deleted
      items: deleted ? [makeItem(12)] : [makeItem(11)],
      pagination: { page: 2, pageSize: 10, total: 11, totalPages: 2 },
    };
  });

  const user = userEvent.setup();
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithProviders(
    <QueryClientProvider client={client}>
      <FailedTweetQueue total={11} />
    </QueryClientProvider>,
  );

  await screen.findByText("Job 1");

  // Synchronous double-click on retryAll only triggers retryFailedTweets once
  const retryAllBtn = screen.getByRole("button", { name: "全部重试" });
  fireEvent.click(retryAllBtn);
  fireEvent.click(retryAllBtn);
  await waitFor(() => expect(api.retryFailedTweets).toHaveBeenCalledTimes(1));
  await act(async () => resolveRetry({
    id: 50, kind: "failed_retry", status: "pending", input: "", title: "Retry",
    progress: 0, message: "", createdAt: "", updatedAt: "",
  }));

  // Navigate to page 2 (sole item Job 11), confirm delete twice synchronously -> only 1 delete call
  await user.click(await screen.findByRole("button", { name: "第 2 页" }));
  await screen.findByText("Job 11");
  await user.click(screen.getByRole("button", { name: "删除此条记录" }));
  const confirmBtn = screen.getByRole("button", { name: "删除" });
  fireEvent.click(confirmBtn);
  fireEvent.click(confirmBtn);
  await waitFor(() => expect(api.deleteFailedTweet).toHaveBeenCalledTimes(1));

  // Resolve delete when page 2 still has Job 12 -> declarative effect stays on page 2 instead of prematurely decrementing
  deleted = true;
  await act(async () => resolveDelete({ ok: true }));
  expect(await screen.findByText("Job 12")).toBeTruthy();
  expect(screen.queryByText("Job 1")).toBeNull();
});
