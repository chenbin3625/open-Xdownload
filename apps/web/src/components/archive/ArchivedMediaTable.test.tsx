// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TooltipProvider } from "../semi";
import * as api from "../../lib/api";
import { ArchivedMediaTable } from "./ArchivedMediaTable";

vi.mock("../../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../lib/api")>();
  return {
    ...actual,
    getArchivedMediaPage: vi.fn(),
    downloadArchivedMedia: vi.fn(),
    downloadArchivedMediaByFilter: vi.fn(),
  };
});

const mockedGetArchivedMediaPage = vi.mocked(api.getArchivedMediaPage);
const mockedDownloadArchivedMedia = vi.mocked(api.downloadArchivedMedia);
const mockedDownloadArchivedMediaByFilter = vi.mocked(api.downloadArchivedMediaByFilter);

function makePage(page: number, mediaId: string): api.ArchivedMediaPage {
  return {
    items: [
      {
        tweetId: `tweet-${page}`,
        screenName: "alice",
        mediaId,
        position: 0,
        type: "image",
        sourceUrl: `https://pbs.twimg.com/media/${mediaId}.jpg`,
        status: "missing",
      },
    ],
    counts: { total: 51, downloaded: 0, missing: 51 },
    pagination: { page, pageSize: 50, total: 51, totalPages: 2 },
  };
}

afterEach(() => {
  mockedGetArchivedMediaPage.mockReset();
  mockedDownloadArchivedMedia.mockReset();
  mockedDownloadArchivedMediaByFilter.mockReset();
});

describe("ArchivedMediaTable", () => {
  it.each([
    { label: "status", nextProps: { status: "missing" as const, searchValue: "" } },
    { label: "searchValue", nextProps: { status: "" as const, searchValue: "bob" } },
  ])("resets page to 1 and clears selection during render when $label changes", async ({ nextProps }) => {
    mockedGetArchivedMediaPage.mockImplementation(async (options) => {
      const suffix = options.search || options.status || "all";
      return makePage(options.page, `m-${options.page}-${suffix}`);
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const renderTable = (props: { status: "" | "missing" | "downloaded"; searchValue: string }) => (
      <QueryClientProvider client={client}>
        <TooltipProvider>
          <ArchivedMediaTable status={props.status} searchValue={props.searchValue} />
        </TooltipProvider>
      </QueryClientProvider>
    );

    const user = userEvent.setup();
    const view = render(renderTable({ status: "", searchValue: "" }));

    await screen.findByText("tweet-1");
    await user.click(screen.getByRole("button", { name: "第 2 页" }));
    await screen.findByText("tweet-2");

    await user.click(screen.getByRole("checkbox", { name: "选择媒体 m-2-all" }));
    expect(screen.getByText("已选 1 个未下载媒体")).toBeTruthy();

    mockedGetArchivedMediaPage.mockClear();
    view.rerender(renderTable(nextProps));

    await waitFor(() => {
      expect(mockedGetArchivedMediaPage).toHaveBeenCalled();
    });
    expect(screen.queryByText("已选 1 个未下载媒体")).toBeNull();
    expect(screen.queryByRole("button", { name: "下载选中媒体" })).toBeNull();

    const calls = mockedGetArchivedMediaPage.mock.calls.map(([options]) => options);
    expect(calls.some((options) => options.page === 2 && options.status === nextProps.status && options.search === nextProps.searchValue)).toBe(false);
    expect(calls[0]).toMatchObject({
      page: 1,
      status: nextProps.status,
      search: nextProps.searchValue,
    });
    await screen.findByText("tweet-1");
    expect(screen.getByRole("button", { name: "第 1 页", current: "page" })).toBeTruthy();
  });

  it("clears page-1 selection immediately when filter changes", async () => {
    mockedGetArchivedMediaPage.mockImplementation(async (options) => makePage(options.page, `m-${options.page}`));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const renderTable = (searchValue: string) => (
      <QueryClientProvider client={client}>
        <TooltipProvider>
          <ArchivedMediaTable status="" searchValue={searchValue} />
        </TooltipProvider>
      </QueryClientProvider>
    );

    const user = userEvent.setup();
    const view = render(renderTable(""));

    await screen.findByText("tweet-1");
    await user.click(screen.getByRole("checkbox", { name: "选择媒体 m-1" }));
    expect(screen.getByText("已选 1 个未下载媒体")).toBeTruthy();

    view.rerender(renderTable("alice"));

    expect(screen.queryByText("已选 1 个未下载媒体")).toBeNull();
    await waitFor(() => {
      const checkbox = screen.getByRole("checkbox", { name: "选择媒体 m-1" }) as HTMLInputElement;
      expect(checkbox.checked).toBe(false);
    });
  });

  it("disables selection controls while search is settling or placeholderData is shown and sends debouncedSearch.trim() on select-all download", async () => {
    let releasePage2!: (value: api.ArchivedMediaPage) => void;
    mockedGetArchivedMediaPage.mockImplementation(async (options) => {
      if (options.page === 2) {
        return new Promise<api.ArchivedMediaPage>((resolve) => { releasePage2 = resolve; });
      }
      return makePage(options.page, `m-${options.page}-${options.search || "all"}`);
    });
    mockedDownloadArchivedMediaByFilter.mockResolvedValue({ jobs: [], remaining: 0 });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const renderTable = (searchValue: string) => (
      <QueryClientProvider client={client}>
        <TooltipProvider>
          <ArchivedMediaTable status="" searchValue={searchValue} />
        </TooltipProvider>
      </QueryClientProvider>
    );

    const user = userEvent.setup();
    const view = render(renderTable(""));
    await screen.findByText("tweet-1");

    // During placeholderData (page 2 in-flight), checkboxes and select-all-matching button are disabled
    await user.click(screen.getByRole("button", { name: "第 2 页" }));
    expect((screen.getByRole("checkbox", { name: "选择本页" }) as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByRole("checkbox", { name: "选择媒体 m-1-all" }) as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: /全选当前筛选的全部/ }) as HTMLButtonElement).disabled).toBe(true);
    releasePage2(makePage(2, "m-2-all"));
    await screen.findByText("tweet-2");

    // While searchValue is settling (debounce window), checkboxes and batch buttons are disabled
    view.rerender(renderTable("  alice  "));
    expect((screen.getByRole("checkbox", { name: "选择本页" }) as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: /全选当前筛选的全部/ }) as HTMLButtonElement).disabled).toBe(true);

    // After debounce settles, select-all-matching download sends trimmed debouncedSearch
    await waitFor(() => {
      expect((screen.getByRole("checkbox", { name: "选择本页" }) as HTMLInputElement).disabled).toBe(false);
    });
    await user.click(screen.getByRole("button", { name: /全选当前筛选的全部/ }));
    await user.click(screen.getByRole("button", { name: "下载选中媒体" }));
    await waitFor(() => {
      expect(mockedDownloadArchivedMediaByFilter).toHaveBeenCalledWith({
        search: "alice",
        author: undefined,
        tweetId: undefined,
        jobId: undefined,
      });
    });
  });

  it("clamps page back to totalPages when current page exceeds shrunk results", async () => {
    let totalPages = 2;
    mockedGetArchivedMediaPage.mockImplementation(async (options) => ({
      items: options.page <= totalPages
        ? [{
            tweetId: `tweet-p${options.page}`,
            screenName: "alice",
            mediaId: `m-${options.page}`,
            position: 0,
            type: "image",
            sourceUrl: `https://pbs.twimg.com/media/m-${options.page}.jpg`,
            status: "missing",
          }]
        : [],
      counts: { total: totalPages === 2 ? 51 : 1, downloaded: 0, missing: totalPages === 2 ? 51 : 1 },
      pagination: { page: options.page, pageSize: 50, total: totalPages === 2 ? 51 : 1, totalPages },
    }));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const user = userEvent.setup();
    render(
      <QueryClientProvider client={client}>
        <TooltipProvider>
          <ArchivedMediaTable />
        </TooltipProvider>
      </QueryClientProvider>,
    );

    await screen.findByText("tweet-p1");
    await user.click(screen.getByRole("button", { name: "第 2 页" }));
    await screen.findByText("tweet-p2");

    // Backend shrinks to 1 totalPage -> page clamps back to 1 and renders page 1 items
    totalPages = 1;
    await client.invalidateQueries({ queryKey: api.archivedMediaQueryRoot });
    await screen.findByText("tweet-p1");
  });
});
