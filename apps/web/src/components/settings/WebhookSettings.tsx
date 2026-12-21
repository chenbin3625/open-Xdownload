import React, { useMemo, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { BellRing, Pencil, Plus, Send, Trash2 } from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import List from "@douyinfe/semi-ui/lib/es/list";
import {
  createWebhook,
  deleteWebhook,
  getWebhooks,
  testWebhook,
  updateWebhook,
  webhooksQueryRoot,
  type Webhook,
  type WebhookPayload,
} from "../../lib/api";
import { useTranslation } from "../../lib/i18n";
import { formatDateTime, getErrorMessage, notifyError } from "../common/CommonUI";
import { Checkbox, Field, Input, PasswordInput, Select, Switch } from "../semi/controls";
import { Tag } from "../semi/data";
import { Alert, Empty } from "../semi/feedback";
import { cn } from "../../lib/cn";
import { SettingsSection } from "./SettingsSection";
import { Modal, Popconfirm } from "../semi/overlays";
import { toast } from "../semi/toast";

const WEBHOOK_KINDS = [
  { value: "generic", labelKey: "通用 Webhook (JSON + HMAC)" },
  { value: "telegram", labelKey: "Telegram Bot" },
  { value: "discord", labelKey: "Discord Webhook" },
  { value: "bark", labelKey: "Bark 推送" },
  { value: "feishu", labelKey: "飞书机器人" },
  { value: "wecom", labelKey: "企业微信机器人" },
  { value: "dingtalk", labelKey: "钉钉机器人" },
] as const;

const WEBHOOK_EVENTS = [
  { value: "job.completed", labelKey: "任务完成" },
  { value: "job.failed", labelKey: "任务失败" },
  { value: "job.completed_with_errors", labelKey: "任务部分失败" },
  { value: "schedule.ran", labelKey: "定时计划触发" },
  { value: "account.disabled", labelKey: "X 账号失效/停用" },
  { value: "account.rate_limited", labelKey: "X 账号触发限流" },
] as const;

function urlPlaceholderForKind(kind: string): string {
  switch (kind) {
    case "telegram":
      return "https://api.telegram.org/bot<TOKEN>/sendMessage?chat_id=<CHAT_ID>";
    case "discord":
      return "https://discord.com/api/webhooks/<ID>/<TOKEN>";
    case "bark":
      return "https://api.day.app/<DEVICE_KEY>/";
    case "feishu":
      return "https://open.feishu.cn/open-apis/bot/v2/hook/<TOKEN>";
    case "wecom":
      return "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=<KEY>";
    case "dingtalk":
      return "https://oapi.dingtalk.com/robot/send?access_token=<TOKEN>";
    default:
      return "https://example.com/webhook/open-xdownload";
  }
}

const CLEAR_SECRET_SENTINEL = "__CLEAR__";

const emptyDraft = (): WebhookPayload => ({
  name: "",
  kind: "generic",
  url: "",
  secret: "",
  events: ["job.completed", "job.failed", "account.disabled"],
  enabled: true,
});

function addPendingId(setter: React.Dispatch<React.SetStateAction<Set<number>>>, id: number) {
  setter((prev) => {
    const next = new Set(prev);
    next.add(id);
    return next;
  });
}

function removePendingId(setter: React.Dispatch<React.SetStateAction<Set<number>>>, id: number) {
  setter((prev) => {
    if (!prev.has(id)) return prev;
    const next = new Set(prev);
    next.delete(id);
    return next;
  });
}

export const WebhookSettings = React.memo(function WebhookSettings() {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey: webhooksQueryRoot,
    queryFn: ({ signal }) => getWebhooks(signal),
    retry: false,
  });

  const [modalOpen, setModalOpen] = useState(false);
  const [editingId, setEditingId] = useState<number | null>(null);
  const [draft, setDraft] = useState<WebhookPayload>(emptyDraft);
  const [hasExistingSecret, setHasExistingSecret] = useState(false);
  const [clearSecret, setClearSecret] = useState(false);
  const [togglingIds, setTogglingIds] = useState<Set<number>>(() => new Set());
  const [testingIds, setTestingIds] = useState<Set<number>>(() => new Set());
  const [deletingIds, setDeletingIds] = useState<Set<number>>(() => new Set());

  const webhooks = Array.isArray(query.data) ? query.data : [];
  const kindOptions = useMemo(
    () => WEBHOOK_KINDS.map((k) => ({ value: k.value, label: t(k.labelKey) })),
    [t],
  );

  const saveMutation = useMutation({
    mutationFn: ({ editingId: targetId, payload }: { editingId: number | null; payload: WebhookPayload }) =>
      targetId !== null
        ? updateWebhook(targetId, payload)
        : createWebhook(payload),
    onSuccess: () => {
      setModalOpen(false);
      setEditingId(null);
      setDraft(emptyDraft());
      setHasExistingSecret(false);
      setClearSecret(false);
      void queryClient.invalidateQueries({ queryKey: webhooksQueryRoot });
      toast.success({ message: t("通知通道已保存") });
    },
    onError: notifyError(t("保存失败")),
  });

  const toggleMutation = useMutation({
    mutationFn: (wh: Webhook) =>
      updateWebhook(wh.id, {
        name: wh.name,
        kind: wh.kind,
        url: wh.url,
        secret: "",
        events: wh.events,
        enabled: !wh.enabled,
      }),
    onMutate: (wh) => addPendingId(setTogglingIds, wh.id),
    onSettled: (_data, _error, wh) => removePendingId(setTogglingIds, wh.id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: webhooksQueryRoot });
    },
    onError: notifyError(t("更新失败")),
  });

  const deleteMutation = useMutation({
    mutationFn: deleteWebhook,
    onMutate: (id) => addPendingId(setDeletingIds, id),
    onSettled: (_data, _error, id) => removePendingId(setDeletingIds, id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: webhooksQueryRoot });
      toast.success({ message: t("通知通道已删除") });
    },
    onError: notifyError(t("删除失败")),
  });

  const testMutation = useMutation({
    mutationFn: testWebhook,
    onMutate: (id) => addPendingId(setTestingIds, id),
    onSettled: (_data, _error, id) => removePendingId(setTestingIds, id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: webhooksQueryRoot });
      toast.success({ message: t("测试通知已发送") });
    },
    onError: notifyError(t("测试推送失败")),
  });

  function openCreate() {
    setEditingId(null);
    setDraft(emptyDraft());
    setHasExistingSecret(false);
    setClearSecret(false);
    setModalOpen(true);
  }

  function openEdit(wh: Webhook) {
    setEditingId(wh.id);
    setHasExistingSecret(Boolean(wh.secret && wh.secret.trim() !== ""));
    setClearSecret(false);
    setDraft({
      name: wh.name,
      kind: wh.kind,
      url: wh.url,
      secret: "",
      events: Array.isArray(wh.events) ? wh.events : [],
      enabled: wh.enabled,
    });
    setModalOpen(true);
  }

  function closeModal() {
    if (saveMutation.isPending) return;
    setModalOpen(false);
    setHasExistingSecret(false);
    setClearSecret(false);
  }

  function submitSave() {
    if (saveMutation.isPending) return;
    const name = draft.name.trim();
    const url = draft.url.trim();
    if (!name || !url || draft.events.length === 0) return;
    const typedSecret = draft.secret ?? "";
    const resolvedSecret =
      typedSecret !== ""
        ? typedSecret
        : editingId !== null && clearSecret
          ? CLEAR_SECRET_SENTINEL
          : "";
    saveMutation.mutate({
      editingId,
      payload: { ...draft, name, url, secret: resolvedSecret },
    });
  }

  function toggleEvent(ev: string, checked: boolean) {
    setDraft((current) => ({
      ...current,
      events: checked
        ? Array.from(new Set([...current.events, ev]))
        : current.events.filter((item) => item !== ev),
    }));
  }

  return (
    <SettingsSection
      id="settings-webhooks"
      icon={<BellRing size={16} className="shrink-0" aria-hidden="true" />}
      title={t("Webhook 与推送通知")}
      titleExtra={
        webhooks.length > 0 ? (
          <Tag size="sm" tone="neutral" className="tabular-nums">
            {webhooks.filter((w) => w.enabled).length} / {webhooks.length}
          </Tag>
        ) : undefined
      }
      description={t("支持任务完成/失败、定时计划执行及 X 账号失效/限流告警推送至 Telegram、Discord、Bark、飞书、企微、钉钉或自定义 Webhook。")}
      actions={
        <Button type="tertiary" icon={<Plus size={16} />} onClick={openCreate}>
          {t("添加通知通道")}
        </Button>
      }
    >
      {query.isError ? (
        <Alert
          type="error"
          message={t("加载通知通道失败")}
          description={getErrorMessage(query.error)}
          action={<Button type="tertiary" onClick={() => void query.refetch()}>{t("重试")}</Button>}
        />
      ) : webhooks.length === 0 ? (
        <Empty className="py-4" description={query.isLoading ? t("加载中") : t("尚未配置推送通知通道")} />
      ) : (
        <List
          className="settings-list"
          bordered
          split
          dataSource={webhooks}
          renderItem={(wh) => {
            const isToggling = togglingIds.has(wh.id);
            const isTesting = testingIds.has(wh.id);
            const isDeleting = deletingIds.has(wh.id);
            const rowBusy = isToggling || isTesting || isDeleting;
            return (
              <List.Item
                key={wh.id}
                main={
                  <div className={cn("min-w-0 flex-1 space-y-1.5", !wh.enabled && "settings-list-item-muted")}>
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="text-sm font-semibold text-fg">{wh.name}</span>
                      <Tag size="sm" tone="info">{wh.kind}</Tag>
                      {wh.lastStatus === "ok" && <Tag tone="success" size="sm">{t("最近推送成功")}</Tag>}
                      {wh.lastStatus === "error" && <Tag tone="danger" size="sm">{t("最近推送失败")}</Tag>}
                    </div>
                    <div className="truncate font-mono text-xs text-fg-muted" title={wh.url}>{wh.url}</div>
                    <div className="flex flex-wrap items-center gap-1.5 text-xs text-fg-subtle">
                      {wh.events.map((ev) => {
                        const matched = WEBHOOK_EVENTS.find((item) => item.value === ev);
                        return (
                          <Tag key={ev} size="sm">{matched ? t(matched.labelKey) : ev}</Tag>
                        );
                      })}
                      {wh.lastSentAt && <span className="tabular-nums">· {formatDateTime(wh.lastSentAt)}</span>}
                    </div>
                    {wh.lastError && (
                      <div className="settings-danger-callout break-all px-2.5 py-1.5 text-xs text-danger">
                        {wh.lastError}
                      </div>
                    )}
                  </div>
                }
                extra={
                  <div className="flex shrink-0 flex-wrap items-center gap-2">
                    <Switch
                      checked={wh.enabled}
                      loading={isToggling}
                      disabled={isToggling || isDeleting}
                      ariaLabel={`${t("启用通道")} ${wh.name}`}
                      onChange={() => {
                        if (isToggling || isDeleting) return;
                        toggleMutation.mutate(wh);
                      }}
                    />
                    <Button
                      size="small"
                      type="tertiary"
                      icon={<Send size={14} />}
                      loading={isTesting}
                      disabled={isTesting || isDeleting}
                      onClick={() => {
                        if (isTesting || isDeleting) return;
                        testMutation.mutate(wh.id);
                      }}
                    >
                      {t("测试推送")}
                    </Button>
                    <Button
                      size="small"
                      type="tertiary"
                      icon={<Pencil size={14} />}
                      aria-label={`${t("编辑通道")} ${wh.name}`}
                      disabled={rowBusy}
                      onClick={() => openEdit(wh)}
                    >
                      {t("编辑")}
                    </Button>
                    <Popconfirm
                      title={t("删除通知通道")}
                      description={t("确定删除通知通道 “{{value0}}”？", { value0: wh.name })}
                      danger
                      disabled={rowBusy}
                      onConfirm={() => {
                        if (isDeleting) return;
                        deleteMutation.mutate(wh.id);
                      }}
                    >
                      <Button
                        size="small"
                        type="danger"
                        icon={<Trash2 size={14} />}
                        aria-label={`${t("删除通道")} ${wh.name}`}
                        loading={isDeleting}
                        disabled={rowBusy}
                      >
                        {t("删除")}
                      </Button>
                    </Popconfirm>
                  </div>
                }
              />
            );
          }}
        />
      )}

      <Modal
        open={modalOpen}
        onClose={closeModal}
        title={editingId !== null ? t("编辑通知通道") : t("添加通知通道")}
        footer={
          <div className="flex justify-end gap-2">
            <Button type="tertiary" disabled={saveMutation.isPending} onClick={closeModal}>{t("取消")}</Button>
            <Button
              theme="solid"
              disabled={!draft.name.trim() || !draft.url.trim() || draft.events.length === 0 || saveMutation.isPending}
              loading={saveMutation.isPending}
              onClick={submitSave}
            >
              {t("保存通道")}
            </Button>
          </div>
        }
      >
        <div className="flex flex-col gap-4">
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={t("通道名称")}>
              <Input
                value={draft.name}
                onChange={(e) => setDraft((c) => ({ ...c, name: e.target.value }))}
                placeholder={t("例如：Telegram 个人告警")}
              />
            </Field>
            <Field label={t("推送类型")}>
              <Select
                ariaLabel={t("推送类型")}
                value={draft.kind}
                onChange={(kind) => setDraft((c) => ({ ...c, kind }))}
                options={kindOptions}
              />
            </Field>
          </div>
          <Field label={t("Webhook URL")}>
            <Input
              value={draft.url}
              onChange={(e) => setDraft((c) => ({ ...c, url: e.target.value }))}
              placeholder={urlPlaceholderForKind(draft.kind)}
              className="font-mono text-xs"
            />
          </Field>
          <Field label={t("签名密钥 (可选，用于通用 HMAC-SHA256 / 飞书 / 钉钉加签)")}>
            <PasswordInput
              value={draft.secret ?? ""}
              autoComplete="new-password"
              onChange={(e) => {
                const value = e.target.value;
                if (value !== "" && clearSecret) {
                  setClearSecret(false);
                }
                setDraft((c) => ({ ...c, secret: value }));
              }}
              placeholder={
                editingId !== null && hasExistingSecret
                  ? clearSecret
                    ? t("保存后将清除已保存密钥，或输入新密钥覆盖")
                    : t("已保存 · 留空保持不变，输入新值将覆盖")
                  : t("留空表示不启用签名")
              }
            />
            {editingId !== null && hasExistingSecret && (
              <div className="mt-1.5 flex flex-wrap items-center justify-between gap-2 text-xs">
                {clearSecret ? (
                  <>
                    <span className="font-medium text-warning">{t("保存后将清除已保存密钥")}</span>
                    <Button
                      size="small"
                      type="tertiary"
                      theme="borderless"
                      onClick={() => setClearSecret(false)}
                    >
                      {t("撤销清除")}
                    </Button>
                  </>
                ) : (
                  <>
                    <span className="text-fg-muted">{t("已保存 · 留空保持不变")}</span>
                    <Button
                      size="small"
                      type="danger"
                      theme="borderless"
                      onClick={() => {
                        setClearSecret(true);
                        setDraft((c) => ({ ...c, secret: "" }));
                      }}
                    >
                      {t("清除已保存密钥")}
                    </Button>
                  </>
                )}
              </div>
            )}
          </Field>
          <div>
            <div className="mb-2 text-sm font-semibold text-fg">{t("订阅事件")}</div>
            <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
              {WEBHOOK_EVENTS.map((ev) => {
                const selected = draft.events.includes(ev.value);
                return (
                  <div key={ev.value} className={cn("settings-check-card !py-2 !px-3", selected && "is-selected")}>
                    <Checkbox
                      checked={selected}
                      onChange={(checked) => toggleEvent(ev.value, checked)}
                      label={t(ev.labelKey)}
                    />
                  </div>
                );
              })}
            </div>
          </div>
          <div className="flex items-center justify-between gap-3">
            <span className="text-sm text-fg-body">{t("启用此通知通道")}</span>
            <Switch
              checked={draft.enabled}
              ariaLabel={t("启用此通知通道")}
              onChange={(enabled) => setDraft((c) => ({ ...c, enabled }))}
            />
          </div>
        </div>
      </Modal>
    </SettingsSection>
  );
});
