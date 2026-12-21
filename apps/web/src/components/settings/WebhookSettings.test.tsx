// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import {
  createWebhook,
  deleteWebhook,
  getWebhooks,
  testWebhook,
  updateWebhook,
  type Webhook,
} from "../../lib/api";
import { act, renderWithProviders, screen, waitFor } from "../../test/render";
import { WebhookSettings } from "./WebhookSettings";

vi.mock("../../lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/api")>()),
  getWebhooks: vi.fn(),
  createWebhook: vi.fn(),
  updateWebhook: vi.fn(),
  deleteWebhook: vi.fn(),
  testWebhook: vi.fn(),
}));

function makeWebhook(overrides: Partial<Webhook> = {}): Webhook {
  return {
    id: 1,
    name: "告警通道",
    kind: "generic",
    url: "https://example.com/hook",
    secret: "********",
    events: ["job.completed", "job.failed"],
    enabled: true,
    createdAt: "2026-12-01T00:00:00Z",
    updatedAt: "2026-12-01T00:00:00Z",
    ...overrides,
  };
}

function renderWebhooks() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return {
    client,
    ...renderWithProviders(
      <QueryClientProvider client={client}>
        <WebhookSettings />
      </QueryClientProvider>,
    ),
  };
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(getWebhooks).mockResolvedValue([makeWebhook()]);
  vi.mocked(createWebhook).mockResolvedValue(makeWebhook({ id: 2 }));
  vi.mocked(updateWebhook).mockResolvedValue(makeWebhook());
  vi.mocked(deleteWebhook).mockResolvedValue(undefined);
  vi.mocked(testWebhook).mockResolvedValue({ ok: true, webhook: makeWebhook() });
});

it("does not pre-fill masked secret placeholder and preserves saved secret when left empty", async () => {
  const user = userEvent.setup();
  renderWebhooks();
  await screen.findByText("告警通道");

  await user.click(screen.getByRole("button", { name: "编辑通道 告警通道" }));
  const secretInput = screen.getByLabelText(/签名密钥/) as HTMLInputElement;
  expect(secretInput.value).toBe("");
  expect(screen.getByText("已保存 · 留空保持不变")).toBeTruthy();
  expect(screen.getByRole("button", { name: "清除已保存密钥" })).toBeTruthy();

  const nameInput = screen.getByRole("textbox", { name: "通道名称" });
  await user.clear(nameInput);
  await user.type(nameInput, "告警通道-已更新");
  await user.click(screen.getByRole("button", { name: "保存通道" }));

  await waitFor(() =>
    expect(updateWebhook).toHaveBeenCalledWith(1, {
      name: "告警通道-已更新",
      kind: "generic",
      url: "https://example.com/hook",
      secret: "",
      events: ["job.completed", "job.failed"],
      enabled: true,
    }),
  );
});

it("sends __CLEAR__ when clearing saved secret and allows replacing with a new secret", async () => {
  const user = userEvent.setup();
  renderWebhooks();
  await screen.findByText("告警通道");

  // Clear saved secret -> sends "__CLEAR__"
  await user.click(screen.getByRole("button", { name: "编辑通道 告警通道" }));
  await user.click(screen.getByRole("button", { name: "清除已保存密钥" }));
  expect(screen.getByText("保存后将清除已保存密钥")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "保存通道" }));

  await waitFor(() =>
    expect(updateWebhook).toHaveBeenCalledWith(
      1,
      expect.objectContaining({ secret: "__CLEAR__" }),
    ),
  );

  // Re-open, click clear, then type a new secret -> new secret overrides clear state
  await user.click(screen.getByRole("button", { name: "编辑通道 告警通道" }));
  await user.click(screen.getByRole("button", { name: "清除已保存密钥" }));
  const secretInput = screen.getByLabelText(/签名密钥/) as HTMLInputElement;
  await user.type(secretInput, "brand-new-secret");
  await user.click(screen.getByRole("button", { name: "保存通道" }));

  await waitFor(() =>
    expect(updateWebhook).toHaveBeenLastCalledWith(
      1,
      expect.objectContaining({ secret: "brand-new-secret" }),
    ),
  );
});

it("disables the Edit button while toggling or deleting a webhook and omits masked secret on toggle", async () => {
  let resolveToggle!: (value: Webhook) => void;
  vi.mocked(updateWebhook).mockImplementation(
    () => new Promise((resolve) => { resolveToggle = resolve; }),
  );
  const user = userEvent.setup();
  renderWebhooks();
  await screen.findByText("告警通道");

  const editButton = screen.getByRole("button", { name: "编辑通道 告警通道" });
  expect(editButton.hasAttribute("disabled")).toBe(false);

  await user.click(screen.getByRole("switch", { name: "启用通道 告警通道" }));
  await waitFor(() => expect(updateWebhook).toHaveBeenCalledTimes(1));
  expect(updateWebhook).toHaveBeenCalledWith(
    1,
    expect.objectContaining({ enabled: false, secret: "" }),
  );
  expect(editButton.hasAttribute("disabled")).toBe(true);

  await act(async () => resolveToggle(makeWebhook({ enabled: false })));
  await waitFor(() => expect(editButton.hasAttribute("disabled")).toBe(false));
});
