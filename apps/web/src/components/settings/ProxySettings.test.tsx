// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import {
  createProxy,
  deleteProxy,
  getProxies,
  updateProxy,
  type ProxyView,
} from "../../lib/api";
import { fireEvent, renderWithProviders, screen, waitFor } from "../../test/render";
import { ProxySettings, proxyHostname } from "./ProxySettings";

vi.mock("../../lib/api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../../lib/api")>(),
  getProxies: vi.fn(),
  createProxy: vi.fn(),
  updateProxy: vi.fn(),
  deleteProxy: vi.fn(),
}));

const GB = 1024 ** 3;

function makeProxy(overrides: Partial<ProxyView> = {}): ProxyView {
  return {
    id: 1,
    name: "主力代理",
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

function renderProxySettings() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithProviders(
    <QueryClientProvider client={client}>
      <ProxySettings />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(getProxies).mockResolvedValue({ proxies: [], envOverridden: false });
});

it("renders proxy rows with purposes, traffic usage, reset day and default marker", async () => {
  vi.mocked(getProxies).mockResolvedValue({
    envOverridden: false,
    proxies: [
      makeProxy({
        id: 1,
        name: "主力代理",
        isDefault: true,
        trafficLimitBytes: 2 * GB,
        usedBytes: 1.5 * GB,
        resetDay: 15,
        accountCount: 2,
      }),
      makeProxy({
        id: 2,
        name: "",
        url: "socks5://127.0.0.1:1080",
        api: false,
        media: true,
        enabled: false,
        usedBytes: 512 * 1024 * 1024,
        resetDay: 1,
      }),
      makeProxy({
        id: 3,
        name: "超限代理",
        url: "http://***@127.0.0.1:7891",
        api: true,
        media: false,
        trafficLimitBytes: GB,
        usedBytes: 2 * GB,
        overLimit: true,
        resetDay: 5,
      }),
    ],
  });
  renderProxySettings();

  expect(await screen.findByText("主力代理")).toBeTruthy();
  expect(screen.getByText("http://***@127.0.0.1:7890")).toBeTruthy();
  // 名称为空时回退显示主机名
  expect(screen.getByText("127.0.0.1:1080")).toBeTruthy();
  expect(screen.getAllByText("API 获取")).toHaveLength(2);
  expect(screen.getAllByText("媒体下载")).toHaveLength(2);
  expect(screen.getByText("全局默认")).toBeTruthy();
  expect(screen.getByText("已停用")).toBeTruthy();
  expect(screen.getByText("已超限")).toBeTruthy();
  expect(screen.getByText("已用 1.5 GB / 2.0 GB")).toBeTruthy();
  expect(screen.getByText("已用 512.0 MB / 不限")).toBeTruthy();
  expect(screen.getByText("已用 2.0 GB / 1.0 GB")).toBeTruthy();
  expect(screen.getByText(/每月 15 日重置/)).toBeTruthy();
  expect(screen.getByText(/绑定账号 2 个/)).toBeTruthy();
  expect(screen.queryByText(/OPEN_XDOWNLOAD_PROXY_URL/)).toBeNull();
});

it("shows the environment override notice when envOverridden is true", async () => {
  vi.mocked(getProxies).mockResolvedValue({
    proxies: [makeProxy()],
    envOverridden: true,
  });
  renderProxySettings();

  expect(
    await screen.findByText("全局默认代理由环境变量 OPEN_XDOWNLOAD_PROXY_URL 接管"),
  ).toBeTruthy();
});

it("creates a proxy with GB converted to bytes and the configured reset day", async () => {
  vi.mocked(createProxy).mockResolvedValue(makeProxy({ id: 4, name: "住宅代理" }));
  const user = userEvent.setup();
  renderProxySettings();
  await screen.findByText("尚未配置代理");

  await user.click(screen.getByRole("button", { name: "添加代理" }));
  await user.type(screen.getByRole("textbox", { name: "代理名称" }), "住宅代理");
  await user.type(
    screen.getByRole("textbox", { name: "代理地址" }),
    "http://127.0.0.1:7890",
  );
  fireEvent.change(screen.getByRole("spinbutton", { name: "流量上限（GB）" }), {
    target: { value: "1.5" },
  });
  fireEvent.change(screen.getByRole("spinbutton", { name: "每月重置日" }), {
    target: { value: "10" },
  });
  await user.click(screen.getByRole("switch", { name: "全局默认代理" }));
  await user.click(screen.getByRole("button", { name: "保存" }));

  await waitFor(() =>
    expect(createProxy).toHaveBeenCalledWith({
      name: "住宅代理",
      url: "http://127.0.0.1:7890",
      api: true,
      media: true,
      isDefault: true,
      enabled: true,
      trafficLimitBytes: Math.round(1.5 * GB),
      resetDay: 10,
    }),
  );
  await waitFor(() => expect(getProxies).toHaveBeenCalledTimes(2));
});

it("edits a proxy while keeping the masked url and locking the API purpose for bound accounts", async () => {
  vi.mocked(getProxies).mockResolvedValue({
    envOverridden: false,
    proxies: [
      makeProxy({
        id: 1,
        name: "主力代理",
        trafficLimitBytes: GB,
        resetDay: 10,
        accountCount: 3,
      }),
    ],
  });
  vi.mocked(updateProxy).mockResolvedValue(
    makeProxy({ id: 1, name: "新名称", trafficLimitBytes: 2 * GB, resetDay: 10, accountCount: 3 }),
  );
  const user = userEvent.setup();
  renderProxySettings();
  await screen.findByText("主力代理");

  await user.click(screen.getByRole("button", { name: "编辑代理 主力代理" }));
  expect((screen.getByRole("textbox", { name: "代理地址" }) as HTMLInputElement).value).toBe(
    "http://***@127.0.0.1:7890",
  );
  expect(screen.getByRole("checkbox", { name: "API 获取" }).hasAttribute("disabled")).toBe(true);
  expect(screen.getByText(/仍有 3 个账号绑定此代理/)).toBeTruthy();

  const nameInput = screen.getByRole("textbox", { name: "代理名称" });
  await user.clear(nameInput);
  await user.type(nameInput, "新名称");
  fireEvent.change(screen.getByRole("spinbutton", { name: "流量上限（GB）" }), {
    target: { value: "2" },
  });
  await user.click(screen.getByRole("button", { name: "保存" }));

  await waitFor(() =>
    expect(updateProxy).toHaveBeenCalledWith(1, {
      name: "新名称",
      url: "http://***@127.0.0.1:7890",
      api: true,
      media: true,
      isDefault: false,
      enabled: true,
      trafficLimitBytes: 2 * GB,
      resetDay: 10,
    }),
  );
  await waitFor(() => expect(getProxies).toHaveBeenCalledTimes(2));
});

it("sets a proxy as the global default", async () => {
  vi.mocked(getProxies).mockResolvedValue({
    envOverridden: false,
    proxies: [
      makeProxy({ id: 1, name: "主力代理", isDefault: false }),
      makeProxy({ id: 2, name: "备用代理", isDefault: true, url: "http://***@127.0.0.1:7891" }),
    ],
  });
  vi.mocked(updateProxy).mockResolvedValue(makeProxy({ id: 1, name: "主力代理", isDefault: true }));
  const user = userEvent.setup();
  renderProxySettings();
  await screen.findByText("主力代理");

  expect(screen.queryByRole("button", { name: "设为默认 备用代理" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "设为默认 主力代理" }));

  await waitFor(() => expect(updateProxy).toHaveBeenCalledWith(1, { isDefault: true }));
  await waitFor(() => expect(getProxies).toHaveBeenCalledTimes(2));
});

it("deletes a proxy after confirmation", async () => {
  vi.mocked(getProxies).mockResolvedValue({
    envOverridden: false,
    proxies: [makeProxy({ id: 1, name: "主力代理" })],
  });
  vi.mocked(deleteProxy).mockResolvedValue(undefined);
  const user = userEvent.setup();
  renderProxySettings();
  await screen.findByText("主力代理");

  await user.click(screen.getByRole("button", { name: "删除代理 主力代理" }));
  expect(await screen.findByText("确定删除代理 “主力代理”？")).toBeTruthy();
  expect(deleteProxy).not.toHaveBeenCalled();
  await user.click(screen.getByRole("button", { name: "删除" }));

  await waitFor(() => expect(deleteProxy).toHaveBeenCalledWith(1));
  await waitFor(() => expect(getProxies).toHaveBeenCalledTimes(2));
});

it("validates the proxy url and purpose before allowing submission", async () => {
  const user = userEvent.setup();
  renderProxySettings();
  await screen.findByText("尚未配置代理");

  await user.click(screen.getByRole("button", { name: "添加代理" }));
  const saveButton = screen.getByRole("button", { name: "保存" });
  expect(saveButton.hasAttribute("disabled")).toBe(true);

  await user.type(screen.getByRole("textbox", { name: "代理地址" }), "ftp://127.0.0.1:21");
  expect(
    screen.getByText("代理地址必须以 http://、https://、socks5:// 或 socks5h:// 开头"),
  ).toBeTruthy();
  expect(saveButton.hasAttribute("disabled")).toBe(true);

  await user.clear(screen.getByRole("textbox", { name: "代理地址" }));
  await user.type(screen.getByRole("textbox", { name: "代理地址" }), "socks5h://127.0.0.1:1080");
  await user.click(screen.getByRole("checkbox", { name: "API 获取" }));
  await user.click(screen.getByRole("checkbox", { name: "媒体下载" }));
  expect(screen.getByText("至少选择一个用途")).toBeTruthy();
  expect(saveButton.hasAttribute("disabled")).toBe(true);
});

it("sanitizes malformed proxy URLs in proxyHostname so credentials are never leaked", () => {
  expect(proxyHostname("http://alice:s3cret@127.0.0.1:7890")).toBe("127.0.0.1:7890");
  expect(proxyHostname("socks5://alice:s3cret@proxy.local:99999")).toBe("proxy.local:99999");
  expect(proxyHostname("http://alice:s3cret@proxy.local:badport")).toBe("");
  expect(proxyHostname("http://alice:s3cret@")).toBe("");
  expect(proxyHostname("alice:s3cret")).toBe("");
  expect(proxyHostname("http://alice:s3cret")).toBe("");
  expect(proxyHostname("http://alice:s3cret@bad host:7890")).toBe("");
});

it("sends empty name when creating without custom label so backend derives host label", async () => {
  vi.mocked(createProxy).mockResolvedValue(makeProxy({ id: 5, name: "127.0.0.1:7890" }));
  const user = userEvent.setup();
  renderProxySettings();
  await screen.findByText("尚未配置代理");

  await user.click(screen.getByRole("button", { name: "添加代理" }));
  await user.type(
    screen.getByRole("textbox", { name: "代理地址" }),
    "http://alice:s3cret@127.0.0.1:7890",
  );
  await user.click(screen.getByRole("button", { name: "保存" }));

  await waitFor(() =>
    expect(createProxy).toHaveBeenCalledWith({
      name: "",
      url: "http://alice:s3cret@127.0.0.1:7890",
      api: true,
      media: true,
      isDefault: false,
      enabled: true,
      trafficLimitBytes: 0,
      resetDay: 1,
    }),
  );
});

it("preserves sub-5 MB traffic limits with high precision and omits trafficLimitBytes when untouched on edit", async () => {
  const twoMbBytes = 2 * 1024 * 1024;
  vi.mocked(getProxies).mockResolvedValue({
    envOverridden: false,
    proxies: [
      makeProxy({
        id: 7,
        name: "小额度代理",
        trafficLimitBytes: twoMbBytes,
        resetDay: 3,
      }),
    ],
  });
  vi.mocked(updateProxy).mockResolvedValue(
    makeProxy({ id: 7, name: "改名后代理", trafficLimitBytes: twoMbBytes, resetDay: 3 }),
  );
  const user = userEvent.setup();
  renderProxySettings();
  await screen.findByText("小额度代理");

  await user.click(screen.getByRole("button", { name: "编辑代理 小额度代理" }));
  const limitInput = screen.getByRole("spinbutton", { name: "流量上限（GB）" }) as HTMLInputElement;
  expect(Number(limitInput.value)).toBeGreaterThan(0);
  expect(limitInput.value).toBe("0.002");

  const nameInput = screen.getByRole("textbox", { name: "代理名称" });
  await user.clear(nameInput);
  await user.type(nameInput, "改名后代理");
  await user.click(screen.getByRole("button", { name: "保存" }));

  await waitFor(() => expect(updateProxy).toHaveBeenCalledTimes(1));
  const [calledId, calledPatch] = vi.mocked(updateProxy).mock.calls[0];
  expect(calledId).toBe(7);
  expect(calledPatch).toEqual({
    name: "改名后代理",
    url: "http://***@127.0.0.1:7890",
    api: true,
    media: true,
    isDefault: false,
    enabled: true,
    resetDay: 3,
  });
  expect("trafficLimitBytes" in calledPatch).toBe(false);
});
