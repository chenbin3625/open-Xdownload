import React, { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Network, Pencil, Plus, Star, Trash2 } from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import List from "@douyinfe/semi-ui/lib/es/list";
import {
  createProxy,
  deleteProxy,
  formatBytes,
  getProxies,
  proxiesQueryRoot,
  updateProxy,
  xAccountsQueryRoot,
  type ProxyCreateRequest,
  type ProxyView,
} from "../../lib/api";
import { t, useTranslation } from "../../lib/i18n";
import { getErrorMessage, notifyError } from "../common/CommonUI";
import { Alert, Empty } from "../semi/feedback";
import { Checkbox, Field, Input, NumberInput, Switch } from "../semi/controls";
import { Tag } from "../semi/data";
import { Modal, Popconfirm, Tooltip } from "../semi/overlays";
import { toast } from "../semi/toast";
import { cn } from "../../lib/cn";
import { SettingsSection } from "./SettingsSection";

const GB = 1024 ** 3;

export function proxyHostname(url: string) {
  const trimmed = url.trim();
  if (!trimmed || /\s/.test(trimmed)) return "";
  try {
    const parsed = new URL(trimmed);
    if (parsed.host) return parsed.host;
  } catch {
    // Malformed URL: extract only host[:port] without leaking embedded userinfo/credentials.
  }
  const schemeMatch = trimmed.match(/^[a-z][a-z0-9+.-]*:\/\/(.*)$/i);
  const rest = schemeMatch ? schemeMatch[1] : trimmed;
  const authority = rest.split(/[/?#]/, 1)[0] ?? "";
  if (!authority) return "";
  const atIndex = authority.lastIndexOf("@");
  const hostPort = atIndex >= 0 ? authority.slice(atIndex + 1) : schemeMatch ? authority : "";
  if (!hostPort || hostPort.includes("@")) return "";
  if (!hostPort.startsWith("[")) {
    const parts = hostPort.split(":");
    if (parts.length > 2) return "";
    if (parts.length === 2 && !/^\d+$/.test(parts[1])) return "";
  }
  return hostPort;
}

export function proxyDisplayName(proxy: Pick<ProxyView, "name" | "url">) {
  return proxy.name.trim() || proxyHostname(proxy.url);
}

function gbToBytes(gb: number | null) {
  if (gb === null || !Number.isFinite(gb) || gb <= 0) return 0;
  return Math.round(gb * GB);
}

function bytesToGb(bytes: number) {
  if (!bytes || bytes <= 0) return null;
  const gb = bytes / GB;
  const rounded = Math.round(gb * 10_000) / 10_000;
  return rounded > 0 ? rounded : Number(gb.toPrecision(4));
}

function isSupportedProxyUrl(url: string) {
  return /^(https?|socks5h?):\/\/\S+$/i.test(url.trim());
}

interface ProxyDraft {
  name: string;
  url: string;
  api: boolean;
  media: boolean;
  isDefault: boolean;
  enabled: boolean;
  trafficLimitGb: number | null;
  resetDay: number | null;
}

function emptyDraft(): ProxyDraft {
  return {
    name: "",
    url: "",
    api: true,
    media: true,
    isDefault: false,
    enabled: true,
    trafficLimitGb: null,
    resetDay: 1,
  };
}

function draftFromProxy(proxy: ProxyView): ProxyDraft {
  return {
    name: proxy.name,
    url: proxy.url,
    api: proxy.api,
    media: proxy.media,
    isDefault: proxy.isDefault,
    enabled: proxy.enabled,
    trafficLimitGb: bytesToGb(proxy.trafficLimitBytes),
    resetDay: proxy.resetDay || 1,
  };
}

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

export const ProxySettings = React.memo(function ProxySettings() {
  useTranslation();
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey: proxiesQueryRoot,
    queryFn: ({ signal }) => getProxies(signal),
    retry: false,
  });

  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<ProxyView | null>(null);
  const [draft, setDraft] = useState<ProxyDraft>(emptyDraft);
  const [trafficLimitDirty, setTrafficLimitDirty] = useState(false);
  const [defaultingIds, setDefaultingIds] = useState<Set<number>>(() => new Set());
  const [deletingIds, setDeletingIds] = useState<Set<number>>(() => new Set());

  const proxies = query.data?.proxies ?? [];
  const envOverridden = query.data?.envOverridden ?? false;

  const trimmedUrl = draft.url.trim();
  const urlValid = isSupportedProxyUrl(trimmedUrl);
  const purposeValid = draft.api || draft.media;
  const resetDayValid =
    draft.resetDay !== null &&
    Number.isInteger(draft.resetDay) &&
    draft.resetDay >= 1 &&
    draft.resetDay <= 28;
  const limitValid =
    draft.trafficLimitGb === null ||
    (Number.isFinite(draft.trafficLimitGb) && draft.trafficLimitGb >= 0);
  const apiLocked = editing !== null && editing.accountCount > 0 && draft.api;

  const saveMutation = useMutation({
    mutationFn: () => {
      const baseRequest: ProxyCreateRequest = {
        name: draft.name.trim(),
        url: trimmedUrl,
        api: draft.api,
        media: draft.media,
        isDefault: draft.isDefault,
        enabled: draft.enabled,
        resetDay: draft.resetDay ?? 1,
      };
      if (editing) {
        const patch: Partial<ProxyCreateRequest> = { ...baseRequest };
        if (trafficLimitDirty) {
          patch.trafficLimitBytes = gbToBytes(draft.trafficLimitGb);
        }
        return updateProxy(editing.id, patch);
      }
      return createProxy({
        ...baseRequest,
        trafficLimitBytes: gbToBytes(draft.trafficLimitGb),
      });
    },
    onSuccess: () => {
      const wasEditing = editing !== null;
      setModalOpen(false);
      setEditing(null);
      setDraft(emptyDraft());
      setTrafficLimitDirty(false);
      void queryClient.invalidateQueries({ queryKey: proxiesQueryRoot });
      void queryClient.invalidateQueries({ queryKey: xAccountsQueryRoot });
      toast.success({ message: wasEditing ? t("代理已更新") : t("代理已添加") });
    },
    onError: notifyError(t("保存失败")),
  });

  const defaultMutation = useMutation({
    mutationFn: (proxy: ProxyView) => updateProxy(proxy.id, { isDefault: true }),
    onMutate: (proxy) => addPendingId(setDefaultingIds, proxy.id),
    onSettled: (_data, _error, proxy) => removePendingId(setDefaultingIds, proxy.id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: proxiesQueryRoot });
      void queryClient.invalidateQueries({ queryKey: xAccountsQueryRoot });
      toast.success({ message: t("已设为全局默认代理") });
    },
    onError: notifyError(t("更新失败")),
  });

  const deleteMutation = useMutation({
    mutationFn: (id: number) => deleteProxy(id),
    onMutate: (id) => addPendingId(setDeletingIds, id),
    onSettled: (_data, _error, id) => removePendingId(setDeletingIds, id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: proxiesQueryRoot });
      void queryClient.invalidateQueries({ queryKey: xAccountsQueryRoot });
      toast.success({ message: t("代理已删除") });
    },
    onError: notifyError(t("删除失败")),
  });

  const canSubmit =
    urlValid && purposeValid && resetDayValid && limitValid && !saveMutation.isPending;

  const modalTitle = editing ? t("编辑代理") : t("添加代理");

  function openCreate() {
    setEditing(null);
    setDraft(emptyDraft());
    setTrafficLimitDirty(false);
    setModalOpen(true);
  }

  function openEdit(proxy: ProxyView) {
    setEditing(proxy);
    setDraft(draftFromProxy(proxy));
    setTrafficLimitDirty(false);
    setModalOpen(true);
  }

  function closeModal() {
    if (saveMutation.isPending) return;
    setModalOpen(false);
    setEditing(null);
    setDraft(emptyDraft());
    setTrafficLimitDirty(false);
  }

  return (
    <SettingsSection
      id="settings-proxies"
      icon={<Network size={16} className="shrink-0" aria-hidden="true" />}
      title={t("代理管理")}
      titleExtra={
        proxies.length > 0 ? (
          <Tag size="sm" tone="neutral" className="tabular-nums">
            {proxies.filter((p) => p.enabled).length} / {proxies.length}
          </Tag>
        ) : undefined
      }
      description={t("管理用于 X API 获取与媒体下载的代理，可设置全局默认代理与每月流量上限。")}
      actions={
        <Button type="tertiary" icon={<Plus size={16} />} onClick={openCreate}>
          {t("添加代理")}
        </Button>
      }
    >
      {envOverridden && (
        <Alert
          type="warning"
          message={t("全局默认代理由环境变量 OPEN_XDOWNLOAD_PROXY_URL 接管")}
        />
      )}

      {query.isError ? (
        <Alert
          type="error"
          message={t("加载代理列表失败")}
          description={getErrorMessage(query.error)}
          action={<Button type="tertiary" onClick={() => void query.refetch()}>{t("重试")}</Button>}
        />
      ) : proxies.length === 0 ? (
        <Empty className="py-4" description={query.isLoading ? t("加载中") : t("尚未配置代理")} />
      ) : (
        <List
          className="settings-list"
          bordered
          split
          dataSource={proxies}
          renderItem={(proxy) => {
            const displayName = proxyDisplayName(proxy);
            const limitLabel =
              proxy.trafficLimitBytes > 0 ? formatBytes(proxy.trafficLimitBytes) : t("不限");
            const usagePct =
              proxy.trafficLimitBytes > 0
                ? Math.min(100, Math.round((proxy.usedBytes / proxy.trafficLimitBytes) * 100))
                : null;
            return (
              <List.Item
                key={proxy.id}
                main={
                  <div className={cn("min-w-0 flex-1 space-y-1.5", !proxy.enabled && "settings-list-item-muted")}>
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="text-sm font-semibold text-fg">{displayName}</span>
                      {proxy.api && <Tag tone="brand" size="sm">{t("API 获取")}</Tag>}
                      {proxy.media && <Tag tone="info" size="sm">{t("媒体下载")}</Tag>}
                      {proxy.isDefault && <Tag tone="success" size="sm">{t("全局默认")}</Tag>}
                      {proxy.enabled ? (
                        <Tag size="sm">{t("已启用")}</Tag>
                      ) : (
                        <Tag tone="neutral" size="sm">{t("已停用")}</Tag>
                      )}
                      {proxy.overLimit && <Tag tone="danger" size="sm">{t("已超限")}</Tag>}
                    </div>
                    <div className="truncate font-mono text-xs text-fg-muted" title={proxy.url}>
                      {proxy.url}
                    </div>
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs tabular-nums text-fg-subtle">
                      <span>
                        {t("已用 {{value0}} / {{value1}}", {
                          value0: formatBytes(proxy.usedBytes),
                          value1: limitLabel,
                        })}
                      </span>
                      <span>· {t("每月 {{value0}} 日重置", { value0: proxy.resetDay })}</span>
                      <span>· {t("绑定账号 {{value0}} 个", { value0: proxy.accountCount })}</span>
                    </div>
                    {usagePct !== null && (
                      <div className="flex items-center gap-2 pt-0.5">
                        <div className="settings-usage-track" aria-hidden="true">
                          <div
                            className={cn(
                              "settings-usage-fill",
                              proxy.overLimit || usagePct >= 100
                                ? "is-danger"
                                : usagePct >= 80
                                  ? "is-warning"
                                  : undefined,
                            )}
                            style={{ width: `${usagePct}%` }}
                          />
                        </div>
                        <span className="font-mono text-[11px] tabular-nums text-fg-muted">{usagePct}%</span>
                      </div>
                    )}
                  </div>
                }
                extra={
                  <div className="flex shrink-0 items-center gap-1">
                    {!proxy.isDefault && (
                      <Tooltip content={t("设为默认")}>
                        <Button
                          size="small"
                          theme="borderless"
                          type="tertiary"
                          icon={<Star size={14} />}
                          aria-label={`${t("设为默认")} ${displayName}`}
                          loading={defaultingIds.has(proxy.id)}
                          disabled={defaultingIds.has(proxy.id) || deletingIds.has(proxy.id)}
                          onClick={() => {
                            if (defaultingIds.has(proxy.id) || deletingIds.has(proxy.id)) return;
                            defaultMutation.mutate(proxy);
                          }}
                        />
                      </Tooltip>
                    )}
                    <Tooltip content={t("编辑代理")}>
                      <Button
                        size="small"
                        theme="borderless"
                        type="tertiary"
                        icon={<Pencil size={14} />}
                        aria-label={`${t("编辑代理")} ${displayName}`}
                        disabled={deletingIds.has(proxy.id)}
                        onClick={() => openEdit(proxy)}
                      />
                    </Tooltip>
                    <Popconfirm
                      title={t("删除代理")}
                      description={t("确定删除代理 “{{value0}}”？", { value0: displayName })}
                      okText={t("删除")}
                      cancelText={t("取消")}
                      danger
                      disabled={deletingIds.has(proxy.id) || defaultingIds.has(proxy.id)}
                      onConfirm={() => {
                        if (deletingIds.has(proxy.id)) return;
                        deleteMutation.mutate(proxy.id);
                      }}
                    >
                      <Button
                        size="small"
                        theme="borderless"
                        type="danger"
                        icon={<Trash2 size={14} />}
                        aria-label={`${t("删除代理")} ${displayName}`}
                        title={t("删除代理")}
                        loading={deletingIds.has(proxy.id)}
                        disabled={deletingIds.has(proxy.id) || defaultingIds.has(proxy.id)}
                      />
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
        title={modalTitle}
        footer={
          <>
            <Button type="tertiary" disabled={saveMutation.isPending} onClick={closeModal}>
              {t("取消")}
            </Button>
            <Button
              theme="solid"
              disabled={!canSubmit}
              loading={saveMutation.isPending}
              onClick={() => {
                if (!canSubmit) return;
                saveMutation.mutate();
              }}
            >
              {t("保存")}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3.5">
          <div className="grid gap-3.5 md:grid-cols-2">
            <Field label={t("代理名称")}>
              <Input
                value={draft.name}
                onChange={(e) => setDraft((c) => ({ ...c, name: e.target.value }))}
                placeholder={t("例如：住宅代理（留空显示主机名）")}
              />
            </Field>
            <Field label={t("每月重置日")}>
              <NumberInput
                value={draft.resetDay}
                onChange={(value) => setDraft((c) => ({ ...c, resetDay: value }))}
                min={1}
                max={28}
                step={1}
              />
            </Field>
          </div>
          {!resetDayValid && (
            <p className="m-0 text-xs font-medium text-danger">{t("重置日需在 1-28 之间")}</p>
          )}
          <Field label={t("代理地址")}>
            <Input
              value={draft.url}
              onChange={(e) => setDraft((c) => ({ ...c, url: e.target.value }))}
              placeholder={t("http://127.0.0.1:7890 或 socks5://127.0.0.1:1080")}
              className="font-mono text-xs"
            />
            {editing && draft.url === editing.url && (
              <p className="m-0 mt-1.5 text-xs leading-4 text-fg-muted">
                {t("当前显示脱敏地址，保持不变不会覆盖已保存的密码。")}
              </p>
            )}
            {trimmedUrl !== "" && !urlValid && (
              <p className="m-0 mt-1.5 text-xs font-medium text-danger">
                {t("代理地址必须以 http://、https://、socks5:// 或 socks5h:// 开头")}
              </p>
            )}
          </Field>
          <div>
            <div className="mb-2 text-xs font-semibold leading-4 text-fg-muted">{t("用途")}</div>
            <div className="flex flex-wrap items-center gap-4">
              <Checkbox
                checked={draft.api}
                disabled={apiLocked}
                onChange={(checked) => setDraft((c) => ({ ...c, api: checked }))}
                label={t("API 获取")}
              />
              <Checkbox
                checked={draft.media}
                onChange={(checked) => setDraft((c) => ({ ...c, media: checked }))}
                label={t("媒体下载")}
              />
            </div>
            {apiLocked && editing && (
              <p className="m-0 mt-1.5 text-xs leading-4 text-fg-muted">
                {t("仍有 {{value0}} 个账号绑定此代理，不能取消 API 获取用途", {
                  value0: editing.accountCount,
                })}
              </p>
            )}
            {!purposeValid && (
              <p className="m-0 mt-1.5 text-xs font-medium text-danger">{t("至少选择一个用途")}</p>
            )}
          </div>
          <Field label={t("流量上限（GB）")}>
            <NumberInput
              value={draft.trafficLimitGb}
              onChange={(value) => {
                if (value !== draft.trafficLimitGb) {
                  setTrafficLimitDirty(true);
                }
                setDraft((c) => ({ ...c, trafficLimitGb: value }));
              }}
              min={0}
              step={0.1}
              placeholder={t("留空或 0 表示不限")}
            />
            {!limitValid && (
              <p className="m-0 mt-1.5 text-xs font-medium text-danger">{t("流量上限不能小于 0")}</p>
            )}
          </Field>
          <div className="flex flex-wrap items-center gap-x-6 gap-y-3">
            <div className="flex items-center gap-2">
              <span className="text-sm text-fg-body">{t("全局默认代理")}</span>
              <Switch
                checked={draft.isDefault}
                ariaLabel={t("全局默认代理")}
                onChange={(isDefault) => setDraft((c) => ({ ...c, isDefault }))}
              />
            </div>
            <div className="flex items-center gap-2">
              <span className="text-sm text-fg-body">{t("启用此代理")}</span>
              <Switch
                checked={draft.enabled}
                ariaLabel={t("启用此代理")}
                onChange={(enabled) => setDraft((c) => ({ ...c, enabled }))}
              />
            </div>
          </div>
        </div>
      </Modal>
    </SettingsSection>
  );
});
