// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import React from "react";
import { expect, it, vi } from "vitest";
import * as api from "../../lib/api";
import { act, renderWithProviders as renderSettings, screen, waitFor } from "../../test/render";
import { ConfigForm } from "./ConfigForm";
import { TooltipProvider } from "../semi";

vi.mock("../../lib/api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../../lib/api")>(),
  updateConfig: vi.fn(),
  getXAccounts: vi.fn().mockResolvedValue({ scraper: "legacy", accounts: [] }),
  getProxies: vi.fn().mockResolvedValue({ proxies: [], envOverridden: false }),
}));

vi.mock("./StorageManagement", () => ({ StorageManagement: () => null }));

function renderWithProviders(ui: React.ReactElement) {
  return renderSettings(ui);
}

const baseConfig = (): api.AppConfig => ({
  downloadDir: "/downloads", maxConcurrency: 1, proxyUrl: "",
  autoRetryFailed: true, autoFollowProtected: false, includeNestedTweetMedia: false,
  incrementalArchive: false, fileNamingMode: "tweet_text", maxFilenameLength: 120,
  storageType: "local",
});

it("keeps edits made while a configuration save is pending", async () => {
  const config = baseConfig();
  let resolveSave!: (updated: api.AppConfig) => void;
  vi.mocked(api.updateConfig).mockImplementation(() => new Promise((resolve) => { resolveSave = resolve; }));
  const user = userEvent.setup();
  renderWithProviders(
    <QueryClientProvider client={new QueryClient()}><ConfigForm config={config} /></QueryClientProvider>,
  );
  const toggle = screen.getByRole("switch", { name: "切换保护账号自动关注" });
  await user.click(toggle);
  expect(toggle.getAttribute("aria-checked")).toBe("true");
  await user.click(screen.getByRole("button", { name: "保存" }));
  await waitFor(() => expect(api.updateConfig).toHaveBeenCalled());
  await user.click(toggle);
  expect(toggle.getAttribute("aria-checked")).toBe("false");

  await act(async () => resolveSave({ ...config, autoFollowProtected: true }));

  await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("false"));
});

it("associates settings controls with their visible labels and renders proxy management", () => {
  const config = baseConfig();
  renderWithProviders(
    <QueryClientProvider client={new QueryClient()}><ConfigForm config={config} /></QueryClientProvider>,
  );

  expect(screen.queryByRole("textbox", { name: "网络代理 (Proxy)" })).toBeNull();
  expect(screen.getByRole("heading", { name: "代理管理" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "代理管理" })).toBeTruthy();
  expect(screen.queryByRole("spinbutton", { name: "最大文件名长度" })).toBeNull();
  expect(screen.queryByRole("combobox", { name: "文件命名策略" })).toBeNull();
  expect(screen.getByRole("heading", { name: "下载与归档" })).toBeTruthy();
  expect(screen.getByRole("switch", { name: "切换保护账号自动关注" })).toBeTruthy();
  expect(document.querySelector("details")).toBeNull();
  expect(screen.queryByRole("group", { name: "明暗主题模式" })).toBeNull();
  expect(screen.queryByRole("group", { name: "主题强调色" })).toBeNull();
});

it("saves only local edits when fresh config arrives during editing", async () => {
  const config = baseConfig();
  vi.mocked(api.updateConfig).mockResolvedValue({ ...config, autoFollowProtected: true });
  const client = new QueryClient();
  const form = (value: api.AppConfig) => <QueryClientProvider client={client}><ConfigForm config={value} /></QueryClientProvider>;
  const view = renderWithProviders(form(config));
  const user = userEvent.setup();
  await user.click(screen.getByRole("switch", { name: "切换失败推文自动重试" }));
  view.rerender(<TooltipProvider>{form({ ...config, autoFollowProtected: true })}</TooltipProvider>);
  await user.click(screen.getByRole("button", { name: "保存" }));
  await waitFor(() => expect(api.updateConfig).toHaveBeenCalledWith({ autoRetryFailed: false }, expect.anything()));
});

it("disables save when there are no local edits", async () => {
  const config = baseConfig();
  vi.mocked(api.updateConfig).mockResolvedValue(config);
  renderWithProviders(<QueryClientProvider client={new QueryClient()}><ConfigForm config={config} /></QueryClientProvider>);
  const user = userEvent.setup();
  const saveButton = screen.getByRole("button", { name: "保存" });
  expect(saveButton.hasAttribute("disabled")).toBe(true);
  await user.click(saveButton);
  expect(api.updateConfig).not.toHaveBeenCalled();
});

it("syncs the latest GET config when a saved response cannot be confirmed", async () => {
  const config = baseConfig();
  vi.mocked(api.updateConfig).mockResolvedValue({ ...config, autoRetryFailed: false, autoFollowProtected: true });
  const client = new QueryClient();
  const form = (value: api.AppConfig) => <QueryClientProvider client={client}><ConfigForm config={value} /></QueryClientProvider>;
  const view = renderWithProviders(form(config));
  const user = userEvent.setup();
  await user.click(screen.getByRole("switch", { name: "切换失败推文自动重试" }));
  await user.click(screen.getByRole("button", { name: "保存" }));
  const toggle = screen.getByRole("switch", { name: "切换保护账号自动关注" });
  await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("true"));

  view.rerender(<TooltipProvider>{form({ ...config, maxConcurrency: 2 })}</TooltipProvider>);

  await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("false"), { timeout: 15_000 });
});

it("asks for confirmation before discarding a dirty draft on reload", async () => {
  const config = baseConfig();
  const onRefresh = vi.fn();
  renderWithProviders(<QueryClientProvider client={new QueryClient()}><ConfigForm config={config} onRefresh={onRefresh} /></QueryClientProvider>);
  const user = userEvent.setup();
  const toggle = screen.getByRole("switch", { name: "切换保护账号自动关注" });
  await user.click(toggle);
  expect(toggle.getAttribute("aria-checked")).toBe("true");

  // dirty 状态下点重新加载 → 先出确认气泡，不立即丢弃
  await user.click(screen.getByRole("button", { name: "重新加载配置" }));
  expect(onRefresh).not.toHaveBeenCalled();
  expect(screen.getByText("放弃未保存的修改？")).not.toBeNull();
  expect(toggle.getAttribute("aria-checked")).toBe("true");

  // 取消 → 草稿保留
  await user.click(screen.getByRole("button", { name: "取消" }));
  expect(onRefresh).not.toHaveBeenCalled();
  expect(toggle.getAttribute("aria-checked")).toBe("true");

  // 再次打开并确认 → 丢弃草稿并刷新
  await user.click(screen.getByRole("button", { name: "重新加载配置" }));
  await user.click(screen.getByRole("button", { name: "重新加载" }));
  expect(onRefresh).toHaveBeenCalledOnce();
  expect(toggle.getAttribute("aria-checked")).toBe("false");
});

it("reloads immediately when the draft is clean", async () => {
  const config = baseConfig();
  const onRefresh = vi.fn();
  renderWithProviders(<QueryClientProvider client={new QueryClient()}><ConfigForm config={config} onRefresh={onRefresh} /></QueryClientProvider>);
  const user = userEvent.setup();

  await user.click(screen.getByRole("button", { name: "重新加载配置" }));

  // 没有未保存修改时不该弹确认
  expect(screen.queryByText("放弃未保存的修改？")).toBeNull();
  expect(onRefresh).toHaveBeenCalledOnce();
});

it("does not overwrite saved values with stale pre-save props even after 3s, until a new server config arrives", async () => {
  const config = baseConfig();
  vi.mocked(api.updateConfig).mockResolvedValue({ ...config, autoRetryFailed: false, autoFollowProtected: true });
  const client = new QueryClient();
  const form = (value: api.AppConfig) => <QueryClientProvider client={client}><ConfigForm config={value} /></QueryClientProvider>;
  const view = renderWithProviders(form(config));
  const user = userEvent.setup();
  await user.click(screen.getByRole("switch", { name: "切换失败推文自动重试" }));
  await user.click(screen.getByRole("button", { name: "保存" }));
  const toggle = screen.getByRole("switch", { name: "切换保护账号自动关注" });
  await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("true"));

  // Wait > 3s and re-render with a fresh object holding the same stale pre-save snapshot
  await new Promise(resolve => setTimeout(resolve, 3_150));
  view.rerender(<TooltipProvider>{form({ ...config })}</TooltipProvider>);
  expect(toggle.getAttribute("aria-checked")).toBe("true");

  // Once a genuinely different server config arrives, form syncs to it
  view.rerender(<TooltipProvider>{form({ ...config, maxConcurrency: 2 })}</TooltipProvider>);
  await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("false"));
});

it("updates active quick-jump state on click, marks sticky header dirty on edit, and renders download toggles in a grid", async () => {
  const config = baseConfig();
  const user = userEvent.setup();
  const scrollIntoViewSpy = vi.spyOn(HTMLElement.prototype, "scrollIntoView").mockImplementation(() => {});

  try {
    const { container } = renderWithProviders(
      <QueryClientProvider client={new QueryClient()}><ConfigForm config={config} /></QueryClientProvider>,
    );

    const downloadJump = screen.getByRole("button", { name: "下载与归档" });
    const proxyJump = screen.getByRole("button", { name: "代理管理" });
    expect(downloadJump.getAttribute("aria-current")).toBe("location");
    expect(proxyJump.getAttribute("aria-current")).toBeNull();

    await user.click(proxyJump);
    expect(proxyJump.getAttribute("aria-current")).toBe("location");
    expect(downloadJump.getAttribute("aria-current")).toBeNull();
    expect(scrollIntoViewSpy).toHaveBeenCalledOnce();

    const stickyHeader = container.querySelector(".settings-sticky-header");
    expect(stickyHeader?.classList.contains("is-dirty")).toBe(false);
    const toolbar = stickyHeader?.querySelector(".settings-toolbar");
    expect(toolbar?.contains(screen.getByRole("navigation", { name: "快速跳转" }))).toBe(true);
    expect(toolbar?.contains(screen.getByRole("button", { name: "保存" }))).toBe(true);
    await user.click(screen.getByRole("switch", { name: "切换保护账号自动关注" }));
    expect(stickyHeader?.classList.contains("is-dirty")).toBe(true);

    const toggleGrid = container.querySelector(".settings-toggle-grid");
    expect(toggleGrid?.querySelectorAll('[role="switch"]').length).toBe(6);
  } finally {
    scrollIntoViewSpy.mockRestore();
  }
});

it("horizontally scrolls the overflowing quick-jump nav without calling scrollIntoView on the button", async () => {
  const config = baseConfig();
  const user = userEvent.setup();
  const scrollIntoViewSpy = vi.spyOn(HTMLElement.prototype, "scrollIntoView").mockImplementation(() => {});

  try {
    const { container } = renderWithProviders(
      <QueryClientProvider client={new QueryClient()}><ConfigForm config={config} /></QueryClientProvider>,
    );
    const nav = container.querySelector<HTMLElement>(".settings-jump-nav");
    expect(nav).not.toBeNull();
    if (!nav) return;

    const scrollToSpy = vi.fn();
    Object.defineProperty(nav, "scrollWidth", { configurable: true, value: 640 });
    Object.defineProperty(nav, "clientWidth", { configurable: true, value: 240 });
    Object.defineProperty(nav, "scrollLeft", { configurable: true, writable: true, value: 0 });
    Object.defineProperty(nav, "scrollTo", { configurable: true, writable: true, value: scrollToSpy });

    const maintenanceJump = screen.getByRole("button", { name: "统计与维护" });
    Object.defineProperty(maintenanceJump, "offsetLeft", { configurable: true, value: 480 });
    Object.defineProperty(maintenanceJump, "offsetWidth", { configurable: true, value: 120 });

    await user.click(maintenanceJump);
    expect(maintenanceJump.getAttribute("aria-current")).toBe("location");
    expect(scrollToSpy).toHaveBeenCalledWith({ left: 368, behavior: "smooth" });
    expect(scrollIntoViewSpy).toHaveBeenCalledOnce();
    expect(scrollIntoViewSpy.mock.instances[0]).toBe(document.getElementById("settings-maintenance"));

    // Fallback to scrollLeft when scrollTo is unavailable
    Object.defineProperty(nav, "scrollTo", { configurable: true, writable: true, value: undefined });
    nav.scrollLeft = 368;
    const downloadJump = screen.getByRole("button", { name: "下载与归档" });
    Object.defineProperty(downloadJump, "offsetLeft", { configurable: true, value: 6 });
    Object.defineProperty(downloadJump, "offsetWidth", { configurable: true, value: 100 });

    await user.click(downloadJump);
    expect(nav.scrollLeft).toBe(0);
    expect(scrollIntoViewSpy).toHaveBeenCalledTimes(2);
    expect(scrollIntoViewSpy.mock.instances[1]).toBe(document.getElementById("settings-download"));
  } finally {
    scrollIntoViewSpy.mockRestore();
  }
});

it("shows the unsaved-changes banner with discard and Ctrl+S save support", async () => {
  const config = baseConfig();
  const onRefresh = vi.fn();
  vi.mocked(api.updateConfig).mockReset().mockResolvedValue({ ...config, autoFollowProtected: true });
  const user = userEvent.setup();

  renderWithProviders(
    <QueryClientProvider client={new QueryClient()}>
      <ConfigForm config={config} onRefresh={onRefresh} />
    </QueryClientProvider>,
  );

  expect(screen.queryByRole("button", { name: "放弃修改" })).toBeNull();

  const toggle = screen.getByRole("switch", { name: "切换保护账号自动关注" });
  await user.click(toggle);
  expect(screen.getByText("有 1 项未保存的修改")).toBeTruthy();

  // Discard resets local edits without calling onRefresh
  await user.click(screen.getByRole("button", { name: "放弃修改" }));
  expect(toggle.getAttribute("aria-checked")).toBe("false");
  expect(onRefresh).not.toHaveBeenCalled();
  expect(screen.queryByRole("button", { name: "放弃修改" })).toBeNull();

  // Re-edit and save via Ctrl+S shortcut
  await user.click(toggle);
  expect(screen.getByRole("button", { name: "立即保存" })).toBeTruthy();
  await user.keyboard("{Control>}s{/Control}");
  await waitFor(() =>
    expect(api.updateConfig).toHaveBeenCalledWith({ autoFollowProtected: true }, expect.anything()),
  );
});

it("ignores global Ctrl+S when a dialog or alertdialog is open and marks settings-form dirty", async () => {
  const config = baseConfig();
  vi.mocked(api.updateConfig).mockReset().mockResolvedValue({ ...config, autoFollowProtected: true });
  const user = userEvent.setup();

  const { container } = renderWithProviders(
    <QueryClientProvider client={new QueryClient()}>
      <ConfigForm config={config} />
    </QueryClientProvider>,
  );

  const formEl = container.querySelector(".settings-form");
  expect(formEl?.classList.contains("is-dirty")).toBe(false);

  const toggle = screen.getByRole("switch", { name: "切换保护账号自动关注" });
  await user.click(toggle);
  expect(formEl?.classList.contains("is-dirty")).toBe(true);

  const dialog = document.createElement("div");
  dialog.setAttribute("role", "dialog");
  document.body.appendChild(dialog);
  try {
    await user.keyboard("{Control>}s{/Control}");
    expect(api.updateConfig).not.toHaveBeenCalled();

    dialog.setAttribute("role", "alertdialog");
    await user.keyboard("{Meta>}s{/Meta}");
    expect(api.updateConfig).not.toHaveBeenCalled();
  } finally {
    dialog.remove();
  }

  // Once dialogs close, Ctrl+S saves normally
  await user.keyboard("{Control>}s{/Control}");
  await waitFor(() =>
    expect(api.updateConfig).toHaveBeenCalledWith({ autoFollowProtected: true }, expect.anything()),
  );
});

it("uses .app-main as the SettingsJumpNav IntersectionObserver root when present", () => {
  const observedRoots: Array<Element | Document | null | undefined> = [];
  const OriginalIO = globalThis.IntersectionObserver;
  class MockIO {
    constructor(_cb: IntersectionObserverCallback, options?: IntersectionObserverInit) {
      observedRoots.push(options?.root);
    }
    observe() {}
    unobserve() {}
    disconnect() {}
    takeRecords() { return []; }
    root = null;
    rootMargin = "";
    thresholds = [];
  }
  globalThis.IntersectionObserver = MockIO as unknown as typeof IntersectionObserver;

  const appMain = document.createElement("main");
  appMain.className = "app-main";
  document.body.appendChild(appMain);
  try {
    renderWithProviders(
      <QueryClientProvider client={new QueryClient()}>
        <ConfigForm config={baseConfig()} />
      </QueryClientProvider>,
    );
    expect(observedRoots).toContain(appMain);
  } finally {
    appMain.remove();
    globalThis.IntersectionObserver = OriginalIO;
  }
});
