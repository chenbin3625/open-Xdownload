import { t, useTranslation } from "../../lib/i18n";
import {
  BellRing,
  Database,
  Download,
  HardDrive,
  Network,
  RefreshCw,
  Save,
  Users,
} from "lucide-react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import React, { useEffect, useMemo, useRef, useState } from "react";
import {
  configQueryRoot,
  updateConfig,
  type AppConfig,
} from "../../lib/api";
import { notifyError } from "../common/CommonUI";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import { IconButton } from "../semi/button";
import { Popconfirm, Tooltip } from "../semi/overlays";
import { Tag } from "../semi/data";
import { toast } from "../semi/toast";
import { SettingsSection } from "./SettingsSection";
import { XAccountsSettings } from "./XAccountsSettings";
import { DownloadSettingsFields } from "./DownloadSettings";
import { StorageManagement } from "./StorageManagement";
import { LanguageSettings } from "./LanguageSettings";
import { AccountSecurity } from "./AccountSecurity";
import { ProxySettings } from "./ProxySettings";
import { WebhookSettings } from "./WebhookSettings";
import { MaintenanceSettings } from "./MaintenanceSettings";

const JUMP_SECTIONS = [
  { id: "settings-download", icon: <Download size={14} />, labelKey: "下载与归档" },
  { id: "settings-proxies", icon: <Network size={14} />, labelKey: "代理管理" },
  { id: "settings-storage", icon: <HardDrive size={14} />, labelKey: "存储设置" },
  { id: "settings-x-accounts", icon: <Users size={14} />, labelKey: "X 账号池" },
  { id: "settings-webhooks", icon: <BellRing size={14} />, labelKey: "通知推送" },
  { id: "settings-maintenance", icon: <Database size={14} />, labelKey: "统计与维护" },
] as const;

export function ConfigForm({
  config,
  onRefresh,
  refreshPending = false,
}: {
  config: AppConfig;
  onRefresh?: () => void;
  refreshPending?: boolean;
}) {
  useTranslation();
  const queryClient = useQueryClient();
  const [draftBase, setDraftBase] = useState(() => normalizeConfig(config));
  const [draft, setDraft] = useState(() => draftBase);
  const draftDirty = useMemo(
    () => configSyncKey(normalizeConfig(draft)) !== configSyncKey(normalizeConfig(draftBase)),
    [draft, draftBase],
  );
  const latestConfigRef = useRef(config);
  latestConfigRef.current = config;
  // 保存成功后记录当时 props 里的旧快照键，直到真正收到不同的服务端新数据时才解除屏蔽；
  // 避免 refetch 缓慢或失败时盲目回滚表单到保存前的旧 props。
  const ignoredPreSaveKeyRef = useRef<string | null>(null);
  const draftRevision = useRef(0);

  useEffect(() => {
    const normalized = normalizeConfig(config);
    const configKey = configSyncKey(normalized);
    if (ignoredPreSaveKeyRef.current !== null) {
      if (configKey === ignoredPreSaveKeyRef.current) {
        return;
      }
      ignoredPreSaveKeyRef.current = null;
    }
    if (!draftDirty) {
      setDraftBase(normalized);
      setDraft(normalized);
    }
  }, [config, draftDirty]);

  useEffect(() => {
    if (!draftDirty) return;
    const protectDraft = (event: BeforeUnloadEvent) => { event.preventDefault(); event.returnValue = ""; };
    const protectNavigation = (event: Event) => event.preventDefault();
    window.addEventListener("beforeunload", protectDraft);
    window.addEventListener("settings:before-navigate", protectNavigation);
    return () => { window.removeEventListener("beforeunload", protectDraft); window.removeEventListener("settings:before-navigate", protectNavigation); };
  }, [draftDirty]);

  function updateDraft(action: React.SetStateAction<AppConfig>) {
    draftRevision.current += 1;
    setDraft(action);
  }

  const mutation = useMutation({
    mutationFn: updateConfig,
    onMutate: () => ({ revision: draftRevision.current, draft }),
    onSuccess: (updated, _submitted, submitted) => {
      const normalized = normalizeConfig(updated);
      const currentPropKey = configSyncKey(normalizeConfig(latestConfigRef.current));
      const savedKey = configSyncKey(normalized);
      setDraftBase(normalized);
      if (submitted?.revision === draftRevision.current) {
        ignoredPreSaveKeyRef.current = savedKey !== currentPropKey ? currentPropKey : null;
        setDraft(normalized);
      } else if (submitted) {
        ignoredPreSaveKeyRef.current = savedKey !== currentPropKey ? currentPropKey : null;
        setDraft(current => ({ ...normalized, ...configDiff(submitted.draft, current) }));
      }
      void queryClient.invalidateQueries({ queryKey: configQueryRoot });
      onRefresh?.();
      toast.success({ message: t("配置已保存") });
    },
    onError: notifyError(t("保存失败")),
  });

  const saveHandlerRef = useRef<() => void>(() => {});
  saveHandlerRef.current = () => {
    if (!draftDirty || mutation.isPending) return;
    mutation.mutate(configDiff(draftBase, draft));
  };

  useEffect(() => {
    const handleKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "s") {
        if (!draftDirty || mutation.isPending) return;
        event.preventDefault();
        saveHandlerRef.current();
      }
    };
    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  }, [draftDirty, mutation.isPending]);

  // 重新加载：丢弃草稿并拉取服务器最新配置。
  // dirty 时由 Popconfirm 二次确认（见下方按钮），避免误点丢掉未保存的修改。
  function reloadConfig() {
    draftRevision.current += 1;
    ignoredPreSaveKeyRef.current = null;
    const normalized = normalizeConfig(config);
    setDraftBase(normalized);
    setDraft(normalized);
    onRefresh?.();
  }

  const reloadButton = (
    <IconButton
      type="tertiary"
      icon={<RefreshCw className={`size-4 ${refreshPending ? "animate-spin" : ""}`} />}
      tooltip={t("重新加载配置")}
      loading={refreshPending}
      disabled={refreshPending}
      aria-busy={refreshPending}
      aria-label={t("重新加载配置")}
    />
  );

  const [activeSectionId, setActiveSectionId] = useState<string>(JUMP_SECTIONS[0].id);
  const jumpNavRef = useRef<HTMLElement | null>(null);

  useEffect(() => {
    const nav = jumpNavRef.current;
    if (!nav || nav.scrollWidth <= nav.clientWidth) return;
    const activeBtn = nav.querySelector<HTMLElement>('[aria-current="location"]');
    if (!activeBtn) return;
    const padding = 8;
    const viewLeft = nav.scrollLeft;
    const viewRight = viewLeft + nav.clientWidth;
    const btnLeft = activeBtn.offsetLeft;
    const btnRight = btnLeft + activeBtn.offsetWidth;
    let targetLeft: number | null = null;
    if (btnLeft < viewLeft + padding) {
      targetLeft = Math.max(0, btnLeft - padding);
    } else if (btnRight > viewRight - padding) {
      targetLeft = Math.min(nav.scrollWidth - nav.clientWidth, btnRight - nav.clientWidth + padding);
    }
    if (targetLeft === null || targetLeft === viewLeft) return;
    if (typeof nav.scrollTo === "function") {
      nav.scrollTo({ left: targetLeft, behavior: "smooth" });
    } else {
      nav.scrollLeft = targetLeft;
    }
  }, [activeSectionId]);

  useEffect(() => {
    if (typeof IntersectionObserver === "undefined") return;
    const targets = JUMP_SECTIONS
      .map((item) => document.getElementById(item.id))
      .filter((node): node is HTMLElement => node !== null);
    if (targets.length === 0) return;
    const observer = new IntersectionObserver(
      (entries) => {
        const visible = entries
          .filter((entry) => entry.isIntersecting)
          .sort((a, b) => a.boundingClientRect.top - b.boundingClientRect.top);
        if (visible[0]?.target.id) {
          setActiveSectionId(visible[0].target.id);
        }
      },
      { rootMargin: "-90px 0px -60% 0px", threshold: 0 },
    );
    for (const node of targets) observer.observe(node);
    return () => observer.disconnect();
  }, []);

  return (
    <div className="workspace-page settings-form">
      <div className={`settings-sticky-header${draftDirty ? " is-dirty" : ""}`}>
        <div className="settings-toolbar">
          <nav ref={jumpNavRef} className="settings-jump-nav" aria-label={t("快速跳转")}>
            {JUMP_SECTIONS.map((item) => {
              const isActive = activeSectionId === item.id;
              return (
                <Button
                  key={item.id}
                  className="settings-jump-btn"
                  type={isActive ? "primary" : "tertiary"}
                  theme={isActive ? "light" : "borderless"}
                  size="small"
                  icon={item.icon}
                  aria-current={isActive ? "location" : undefined}
                  onClick={() => {
                    setActiveSectionId(item.id);
                    document.getElementById(item.id)?.scrollIntoView({ behavior: "smooth", block: "start" });
                  }}
                >
                  {t(item.labelKey)}
                </Button>
              );
            })}
          </nav>
          <div className="page-actions">
            {draftDirty && <Tag tone="warning" className="shrink-0">{t("未保存")}</Tag>}
            {draftDirty ? (
              <Popconfirm
                title={t("放弃未保存的修改？")}
                description={t("将重新加载服务器上的最新配置，当前编辑内容会丢失。")}
                okText={t("重新加载")}
                cancelText={t("取消")}
                onConfirm={reloadConfig}
              >
                {reloadButton}
              </Popconfirm>
            ) : (
              <Tooltip content={t("重新加载配置")}>
                <Button
                  type="tertiary"
                  icon={<RefreshCw className={`size-4 ${refreshPending ? "animate-spin" : ""}`} />}
                  loading={refreshPending}
                  disabled={refreshPending}
                  aria-busy={refreshPending}
                  onClick={reloadConfig}
                  aria-label={t("重新加载配置")}
                />
              </Tooltip>
            )}
            <Button
              theme="solid"
              icon={<Save className="size-4" />}
              loading={mutation.isPending}
              disabled={mutation.isPending}
              aria-busy={mutation.isPending}
              onClick={() => mutation.mutate(configDiff(draftBase, draft))}
            >
              {t("保存")}
            </Button>
          </div>
        </div>
      </div>

      <Card bodyStyle={{ padding: 20 }}>
        <div className="grid gap-5 md:grid-cols-12 md:items-start">
          <div className="min-w-0 md:col-span-5">
            <LanguageSettings />
          </div>
          <div className="min-w-0 border-t border-line pt-4 md:col-span-7 md:border-t-0 md:border-l md:pt-0 md:pl-6">
            <AccountSecurity />
          </div>
        </div>
      </Card>

      <SettingsSection
        id="settings-download"
        icon={<Download size={16} className="shrink-0" aria-hidden="true" />}
        title={t("下载与归档")}
      >
        <DownloadSettingsFields draft={draft} onChange={updateDraft} />
      </SettingsSection>

      <ProxySettings />

      <StorageManagement />

      <XAccountsSettings />

      <WebhookSettings />

      <MaintenanceSettings />
    </div>
  );
}

export function normalizeConfig(config: AppConfig): AppConfig {
  // envOverridden 是 GET 响应里的服务端元数据，不属于可保存的配置字段：
  // 丢掉它，避免草稿被整包 PUT 时又回传给后端。
  const { envOverridden: _envOverridden, ...rest } = config as AppConfig & {
    envOverridden?: string[];
  };
  return {
    ...rest,
    maxConcurrency: rest.maxConcurrency || 1,
    includeNestedTweetMedia: rest.includeNestedTweetMedia ?? false,
    incrementalArchive: rest.incrementalArchive ?? false,
    writeMetadataSidecar: rest.writeMetadataSidecar ?? false,
    offlineThumbnails: rest.offlineThumbnails ?? false,
    archiveFilter: rest.archiveFilter ?? null,
    storageType: rest.storageType ?? "local",
  };
}

export function configSyncKey(config: AppConfig) {
  return JSON.stringify(config);
}

/** 只返回 draft 相对于 base 有变化的字段（PATCH 语义），避免多标签页并发保存时
 *  后提交者把前提交者改的字段覆盖回旧值。 */
function configDiff(base: AppConfig, draft: AppConfig): Partial<AppConfig> {
  const diff: Record<string, unknown> = {};
  for (const key of Object.keys(draft) as (keyof AppConfig)[]) {
    if (JSON.stringify(draft[key]) !== JSON.stringify(base[key])) {
      diff[key] = draft[key];
    }
  }
  return diff as Partial<AppConfig>;
}
