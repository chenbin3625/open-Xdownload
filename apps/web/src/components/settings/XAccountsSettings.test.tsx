// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import {
  checkAllXAccounts,
  checkXAccount,
  deleteXAccount,
  getProxies,
  getXAccounts,
  importXAccounts,
  proxiesQueryRoot,
  unlockXAccount,
  updateXAccount,
  updateXAccountDailyLimits,
  type ProxyView,
  type XAccountCheckAllResult,
  type XAccountView,
} from "../../lib/api";
import { act, renderWithProviders, screen, waitFor } from "../../test/render";
import { XAccountsSettings } from "./XAccountsSettings";

vi.mock("../../lib/api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../../lib/api")>(),
  getXAccounts: vi.fn(),
  getProxies: vi.fn(),
  importXAccounts: vi.fn(),
  checkXAccount: vi.fn(),
  checkAllXAccounts: vi.fn(),
  updateXAccount: vi.fn(),
  updateXAccountDailyLimits: vi.fn(),
  deleteXAccount: vi.fn(),
  unlockXAccount: vi.fn(),
}));

function makeAccount(overrides: Partial<XAccountView> = {}): XAccountView {
  return {
    id: 1,
    screenName: "alice",
    authToken: "abcd…wxyz",
    csrfToken: "csrf…csrf",
    hasExtraCookies: false,
    userAgent: "",
    proxy: "",
    proxyId: 0,
    isPrimary: true,
    source: "db",
    active: true,
    errorMsg: "",
    lastUsed: null,
    verifiedAt: null,
    createdAt: "2026-11-01T00:00:00Z",
    locks: [],
    requestsToday: 0,
    requestsByQueue: [],
    dailyUserTweetsLimit: -1,
    daily429Limit: -1,
    userTweetsAttemptsToday: 0,
    http429Today: 0,
    ...overrides,
  };
}

function makeProxy(overrides: Partial<ProxyView> = {}): ProxyView {
  return {
    id: 1,
    name: "主代理",
    url: "http://***@127.0.0.1:7890",
    api: true,
    media: true,
    isDefault: false,
    enabled: true,
    trafficLimitBytes: 0,
    resetDay: 1,
    usedBytes: 0,
    periodStart: "2026-12-01",
    nextResetAt: "2027-01-01T00:00:00Z",
    overLimit: false,
    accountCount: 0,
    ...overrides,
  };
}

function renderAccounts() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return {
    client,
    ...renderWithProviders(
      <QueryClientProvider client={client}>
        <XAccountsSettings />
      </QueryClientProvider>,
    ),
  };
}

const dailyLimits = { userTweets: 1000, http429: 10 };

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(getXAccounts).mockResolvedValue({
    scraper: "legacy",
    dailyLimits,
    accounts: [makeAccount()],
  });
  vi.mocked(getProxies).mockResolvedValue({ proxies: [], envOverridden: false });
});

it("renders the scraper badge and account rows", async () => {
  vi.mocked(getXAccounts).mockResolvedValue({
    scraper: "xscrape",
    dailyLimits,
    accounts: [
      makeAccount({ requestsToday: 12 }),
      makeAccount({
        id: 2,
        screenName: "",
        authToken: "wx12…yz34",
        isPrimary: false,
        source: "env",
        active: false,
        errorMsg: "Cookie 已失效",
      }),
    ],
  });
  renderAccounts();

  expect(await screen.findByText("@alice")).toBeTruthy();
  expect(screen.getByText("xscrape")).toBeTruthy();
  expect(screen.getByText("wx12…yz34")).toBeTruthy();
  expect(screen.getByText("环境变量 · 只读")).toBeTruthy();
  expect(screen.getByText("停用")).toBeTruthy();
  expect(screen.getByText("Cookie 已失效")).toBeTruthy();
  // 表头 + alice 的主账号标记
  expect(screen.getAllByText("主账号")).toHaveLength(2);
  expect(screen.getByText("12")).toBeTruthy();
});

it("saves the default daily budget and clears an account override", async () => {
  vi.mocked(getXAccounts).mockResolvedValue({
    scraper: "xscrape",
    dailyLimits,
    accounts: [makeAccount({ daily429Limit: 3, http429Today: 3 })],
  });
  vi.mocked(updateXAccountDailyLimits).mockResolvedValue({ ...dailyLimits, userTweets: 500 });
  vi.mocked(updateXAccount).mockResolvedValue(makeAccount());
  const user = userEvent.setup();
  renderAccounts();

  expect(await screen.findByText("HTTP 429 3 / 3")).toHaveProperty("title", "每日预算已用尽");
  await user.click(screen.getByRole("button", { name: "默认每日预算" }));
  const tweetsLimit = screen.getByRole("textbox", { name: "UserTweets 每日请求上限" });
  await user.clear(tweetsLimit);
  await user.type(tweetsLimit, "500");
  await user.click(screen.getByRole("button", { name: "保存" }));
  await waitFor(() => expect(updateXAccountDailyLimits).toHaveBeenCalledWith({ userTweets: 500 }, expect.anything()));

  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  await user.clear(screen.getByRole("textbox", { name: "HTTP 429 每日上限" }));
  await user.click(screen.getByRole("button", { name: "保存" }));
  await waitFor(() => expect(updateXAccount).toHaveBeenCalledWith(1, { daily429Limit: -1 }));
});

it("shows an empty state that opens the import dialog", async () => {
  vi.mocked(getXAccounts).mockResolvedValue({ scraper: "legacy", accounts: [], dailyLimits });
  const user = userEvent.setup();
  renderAccounts();

  expect(
    await screen.findByText("还没有 X 账号。导入第一个账号后即可开始下载。"),
  ).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "导入第一个账号" }));
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(screen.getByRole("textbox", { name: "账号导入内容" })).toBeTruthy();
});

it("shows created count and import issues after importing and preserves textarea on partial failure", async () => {
  vi.mocked(importXAccounts).mockResolvedValue({
    created: [makeAccount({ id: 3, screenName: "bob" })],
    issues: [
      { index: 1, reason: "缺少 ct0" },
      { index: 2, reason: "无法解析 JSON" },
    ],
  });
  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");

  await user.click(screen.getByRole("button", { name: "导入账号" }));
  const importBox = screen.getByRole("textbox", { name: "账号导入内容" }) as HTMLTextAreaElement;
  expect(importBox.getAttribute("spellcheck")).toBe("false");
  expect(importBox.getAttribute("autocomplete")).toBe("off");
  await user.type(importBox, "bad-entry");
  await user.click(screen.getByRole("button", { name: "导入" }));

  expect(await screen.findByText("已导入 1 个账号")).toBeTruthy();
  expect(screen.getByText("@bob")).toBeTruthy();
  expect(screen.getByText("第 2 条")).toBeTruthy();
  expect(screen.getByText("缺少 ct0")).toBeTruthy();
  expect(screen.getByText("第 3 条")).toBeTruthy();
  expect(screen.getByText("无法解析 JSON")).toBeTruthy();
  // Partial failure must preserve pasted input so cookies are not lost
  expect(importBox.value).toBe("bad-entry");
  await waitFor(() => expect(getXAccounts).toHaveBeenCalledTimes(2));
});

it("disables deletion and cookie replacement for env accounts", async () => {
  vi.mocked(getXAccounts).mockResolvedValue({
    scraper: "legacy",
    dailyLimits,
    accounts: [makeAccount({ source: "env" })],
  });
  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");

  const deleteButton = screen.getByRole("button", { name: "删除 @alice" });
  expect(deleteButton.hasAttribute("disabled")).toBe(true);
  expect(deleteButton.getAttribute("title")).toBe("环境变量账号为只读，不能删除");

  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  expect(
    await screen.findByText("环境变量账号的 Cookie 由环境变量提供，不能在这里替换。"),
  ).toBeTruthy();
  expect(screen.queryByRole("textbox", { name: "替换 Cookie" })).toBeNull();
});

it("asks for confirmation before deleting and refreshes the list", async () => {
  vi.mocked(deleteXAccount).mockResolvedValue(undefined);
  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");

  await user.click(screen.getByRole("button", { name: "删除 @alice" }));
  expect(await screen.findByText("删除账号？")).toBeTruthy();
  expect(deleteXAccount).not.toHaveBeenCalled();

  await user.click(screen.getByRole("button", { name: "删除" }));
  await waitFor(() => expect(deleteXAccount).toHaveBeenCalledWith(1, expect.anything()));
  await waitFor(() => expect(getXAccounts).toHaveBeenCalledTimes(2));
});

it("refreshes the list after checking an account", async () => {
  vi.mocked(checkXAccount).mockResolvedValue({
    ok: true,
    screenName: "alice",
    account: makeAccount(),
  });
  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");

  await user.click(screen.getByRole("button", { name: "检测 @alice" }));

  await waitFor(() => expect(checkXAccount).toHaveBeenCalledWith(1, expect.anything()));
  await waitFor(() => expect(getXAccounts).toHaveBeenCalledTimes(2));
});

it("shows active locks with remaining time and hides expired ones", async () => {
  vi.mocked(unlockXAccount).mockResolvedValue(makeAccount());
  vi.mocked(getXAccounts).mockResolvedValue({
    scraper: "legacy",
    dailyLimits,
    accounts: [
      makeAccount({
        locks: [
          {
            queue: "UserMedia",
            until: new Date(Date.now() + 90_000).toISOString(),
            reason: "429",
          },
          {
            queue: "*",
            until: new Date(Date.now() - 1_000).toISOString(),
            reason: "已过期",
          },
        ],
      }),
    ],
  });
  const user = userEvent.setup();
  renderAccounts();

  expect(await screen.findByText("UserMedia")).toBeTruthy();
  expect(screen.getByText(/剩余/)).toBeTruthy();
  expect(screen.queryByText("账号级冷却")).toBeNull();

  await user.click(screen.getByRole("button", { name: "解锁 @alice" }));
  await waitFor(() => expect(unlockXAccount).toHaveBeenCalledWith(1, expect.anything()));
});

it("sends a patch when toggling an account", async () => {
  vi.mocked(updateXAccount).mockResolvedValue(makeAccount({ active: false }));
  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");

  await user.click(screen.getByRole("switch", { name: "启用状态 @alice" }));
  await waitFor(() =>
    expect(updateXAccount).toHaveBeenCalledWith(1, { active: false }),
  );
  await waitFor(() => expect(getXAccounts).toHaveBeenCalledTimes(2));
});

it("lists only API proxies in the edit dialog and patches proxyId when the binding changes", async () => {
  const apiProxy = makeProxy({ id: 1, name: "主代理", isDefault: true });
  const mediaOnlyProxy = makeProxy({ id: 2, name: "仅媒体", api: false, url: "http://***@127.0.0.1:7891" });
  vi.mocked(getProxies).mockResolvedValue({
    proxies: [apiProxy, mediaOnlyProxy],
    envOverridden: false,
  });
  vi.mocked(updateXAccount).mockResolvedValue(makeAccount({ proxyId: 1 }));
  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");

  // 未绑定代理的账号在表格中显示「全局默认」
  expect(screen.getByText("全局默认")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  await user.click(screen.getByRole("combobox", { name: "代理" }));
  expect(screen.getByRole("option", { name: "使用全局默认代理" })).toBeTruthy();
  expect(screen.queryByRole("option", { name: /仅媒体/ })).toBeNull();
  await user.click(screen.getByRole("option", { name: /主代理/ }));
  await user.click(screen.getByRole("button", { name: "保存" }));

  await waitFor(() => expect(updateXAccount).toHaveBeenCalledWith(1, { proxyId: 1 }));
  await waitFor(() => expect(getXAccounts).toHaveBeenCalledTimes(2));
});

it("shows the bound proxy name and sends proxyId 0 when switching back to global default", async () => {
  vi.mocked(getProxies).mockResolvedValue({
    proxies: [makeProxy({ id: 1, name: "主代理" })],
    envOverridden: false,
  });
  vi.mocked(getXAccounts).mockResolvedValue({
    scraper: "legacy",
    dailyLimits,
    accounts: [makeAccount({ proxyId: 1, proxy: "http://***@127.0.0.1:7890" })],
  });
  vi.mocked(updateXAccount).mockResolvedValue(makeAccount({ proxyId: 0 }));
  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");
  expect(screen.getByText("主代理")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  await user.click(screen.getByRole("combobox", { name: "代理" }));
  await user.click(screen.getByRole("option", { name: "使用全局默认代理" }));
  await user.click(screen.getByRole("button", { name: "保存" }));

  await waitFor(() => expect(updateXAccount).toHaveBeenCalledWith(1, { proxyId: 0 }));
});

it("keeps an unknown bound proxy option and omits proxyId when replacing only the cookie", async () => {
  const maskedProxy = "http://********@127.0.0.1:7890/?note=legacy";
  vi.mocked(getProxies).mockResolvedValue({
    proxies: [makeProxy({ id: 1, name: "主代理" })],
    envOverridden: false,
  });
  vi.mocked(getXAccounts).mockResolvedValue({
    scraper: "legacy",
    dailyLimits,
    accounts: [makeAccount({ proxyId: 7, proxy: maskedProxy })],
  });
  vi.mocked(updateXAccount).mockResolvedValue(makeAccount({ proxyId: 7, proxy: maskedProxy }));
  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");

  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  await user.click(screen.getByRole("combobox", { name: "代理" }));
  expect(screen.getByRole("option", { name: new RegExp("当前绑定代理") })).toBeTruthy();
  await user.click(screen.getByRole("option", { name: new RegExp("当前绑定代理") }));
  await user.type(
    screen.getByRole("textbox", { name: "替换 Cookie" }),
    "auth_token=new-auth-token; ct0=new-ct0-token",
  );
  await user.click(screen.getByRole("button", { name: "保存" }));

  await waitFor(() =>
    expect(updateXAccount).toHaveBeenCalledWith(1, {
      cookie: "auth_token=new-auth-token; ct0=new-ct0-token",
    }),
  );
});

it("enforces mutex between checkAll and row actions, and disables spellcheck/autocomplete on cookie textareas", async () => {
  let resolveCheckAll!: (value: XAccountCheckAllResult) => void;
  let resolveRowCheck!: (value: { ok: boolean; screenName: string; account: XAccountView }) => void;
  vi.mocked(checkAllXAccounts).mockImplementation(() => new Promise<XAccountCheckAllResult>((resolve) => { resolveCheckAll = resolve; }));
  vi.mocked(checkXAccount).mockImplementation(() => new Promise((resolve) => { resolveRowCheck = resolve; }));

  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");

  // Edit cookie textarea disables spellcheck & autocomplete
  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  const editCookieBox = screen.getByRole("textbox", { name: "替换 Cookie" });
  expect(editCookieBox.getAttribute("spellcheck")).toBe("false");
  expect(editCookieBox.getAttribute("autocomplete")).toBe("off");
  await user.click(screen.getByRole("button", { name: "取消" }));

  // While checkAll is pending, row edit & delete are disabled
  await user.click(screen.getByRole("button", { name: "全部检测" }));
  await waitFor(() => expect(checkAllXAccounts).toHaveBeenCalledTimes(1));
  expect(screen.getByRole("button", { name: "编辑 @alice" }).hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("button", { name: "删除 @alice" }).hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("button", { name: "检测 @alice" }).hasAttribute("disabled")).toBe(true);

  await act(async () => resolveCheckAll({ results: [], accounts: [makeAccount()] }));
  await waitFor(() => expect(screen.getByRole("button", { name: "编辑 @alice" }).hasAttribute("disabled")).toBe(false));

  // While a row action is pending, checkAll is disabled
  await user.click(screen.getByRole("button", { name: "检测 @alice" }));
  await waitFor(() => expect(checkXAccount).toHaveBeenCalledTimes(1));
  expect(screen.getByRole("button", { name: "全部检测" }).hasAttribute("disabled")).toBe(true);

  await act(async () => resolveRowCheck({ ok: true, screenName: "alice", account: makeAccount() }));
  await waitFor(() => expect(screen.getByRole("button", { name: "全部检测" }).hasAttribute("disabled")).toBe(false));
});

it("clears importText after import and editCookie after edit modal closes, and tracks concurrent row updates independently", async () => {
  vi.mocked(importXAccounts).mockResolvedValue({
    created: [makeAccount({ id: 3, screenName: "bob" })],
    issues: [],
  });
  let resolveRow1!: (v: XAccountView) => void;
  let resolveRow2!: (v: XAccountView) => void;
  vi.mocked(getXAccounts).mockResolvedValue({
    scraper: "legacy",
    dailyLimits,
    accounts: [makeAccount({ id: 1, screenName: "alice" }), makeAccount({ id: 2, screenName: "bob", isPrimary: false })],
  });
  vi.mocked(updateXAccount)
    .mockImplementationOnce(() => new Promise(r => { resolveRow1 = r; }))
    .mockImplementationOnce(() => new Promise(r => { resolveRow2 = r; }));

  const user = userEvent.setup();
  renderAccounts();
  await screen.findByText("@alice");

  // Import clears importText on success
  await user.click(screen.getByRole("button", { name: "导入账号" }));
  const importBox = screen.getByRole("textbox", { name: "账号导入内容" }) as HTMLTextAreaElement;
  await user.type(importBox, "auth_token=secret; ct0=token");
  await user.click(screen.getByRole("button", { name: "导入" }));
  await waitFor(() => expect(importBox.value).toBe(""));
  await user.click(screen.getAllByRole("button", { name: "关闭" }).at(-1)!);

  // Edit modal clears editCookie on close
  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  const cookieBox = screen.getByRole("textbox", { name: "替换 Cookie" }) as HTMLTextAreaElement;
  await user.type(cookieBox, "auth_token=new; ct0=new");
  await user.click(screen.getByRole("button", { name: "取消" }));
  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  expect((screen.getByRole("textbox", { name: "替换 Cookie" }) as HTMLTextAreaElement).value).toBe("");
  await user.click(screen.getByRole("button", { name: "取消" }));

  // Concurrent row switches don't disable or clobber other rows
  const switch1 = screen.getByRole("switch", { name: "启用状态 @alice" });
  const switch2 = screen.getByRole("switch", { name: "启用状态 @bob" });
  await user.click(switch1);
  expect(switch2.hasAttribute("disabled")).toBe(false);
  await user.click(switch2);
  expect(updateXAccount).toHaveBeenCalledTimes(2);
  resolveRow1(makeAccount({ id: 1, screenName: "alice", active: false }));
  resolveRow2(makeAccount({ id: 2, screenName: "bob", isPrimary: false, active: false }));
});

it("invalidates proxiesQueryRoot on proxyId edit, account deletion, and account import", async () => {
  vi.mocked(getProxies).mockResolvedValue({
    proxies: [makeProxy({ id: 1, name: "主代理", isDefault: true })],
    envOverridden: false,
  });
  vi.mocked(updateXAccount).mockResolvedValue(makeAccount({ proxyId: 1 }));
  vi.mocked(deleteXAccount).mockResolvedValue(undefined);
  vi.mocked(importXAccounts).mockResolvedValue({
    created: [makeAccount({ id: 9, screenName: "carol" })],
    issues: [],
  });
  const user = userEvent.setup();
  const { client } = renderAccounts();
  const invalidateSpy = vi.spyOn(client, "invalidateQueries");
  await screen.findByText("@alice");

  // 1. Edit only userAgent -> does NOT invalidate proxiesQueryRoot
  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  await user.type(screen.getByRole("textbox", { name: "User-Agent" }), "CustomUA/1.0");
  await user.click(screen.getByRole("button", { name: "保存" }));
  await waitFor(() => expect(updateXAccount).toHaveBeenCalledWith(1, { userAgent: "CustomUA/1.0" }));
  expect(invalidateSpy).not.toHaveBeenCalledWith({ queryKey: proxiesQueryRoot });

  // 2. Edit proxyId -> invalidates proxiesQueryRoot
  await user.click(screen.getByRole("button", { name: "编辑 @alice" }));
  await user.click(screen.getByRole("combobox", { name: "代理" }));
  await user.click(screen.getByRole("option", { name: /主代理/ }));
  await user.click(screen.getByRole("button", { name: "保存" }));
  await waitFor(() => expect(updateXAccount).toHaveBeenCalledWith(1, { proxyId: 1 }));
  await waitFor(() => expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: proxiesQueryRoot }));

  // 3. Delete account -> invalidates proxiesQueryRoot
  invalidateSpy.mockClear();
  await user.click(screen.getByRole("button", { name: "删除 @alice" }));
  await user.click(screen.getByRole("button", { name: "删除" }));
  await waitFor(() => expect(deleteXAccount).toHaveBeenCalledWith(1, expect.anything()));
  await waitFor(() => expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: proxiesQueryRoot }));

  // 4. Import accounts -> invalidates proxiesQueryRoot
  invalidateSpy.mockClear();
  await user.click(screen.getByRole("button", { name: "导入账号" }));
  await user.type(screen.getByRole("textbox", { name: "账号导入内容" }), "auth_token=a; ct0=b");
  await user.click(screen.getByRole("button", { name: "导入" }));
  await waitFor(() => expect(importXAccounts).toHaveBeenCalledTimes(1));
  await waitFor(() => expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: proxiesQueryRoot }));
});
