import React, { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Archive,
  Database,
  FileJson,
  HardDrive,
  HardDriveDownload,
  RefreshCw,
  Upload,
} from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import List from "@douyinfe/semi-ui/lib/es/list";
import Progress from "@douyinfe/semi-ui/lib/es/progress";
import SemiUpload from "@douyinfe/semi-ui/lib/es/upload";
import {
  archiveScheduleQueryRoot,
  cleanupOptionsQueryRoot,
  configQueryRoot,
  dashboardMetaQueryRoot,
  formatBytes,
  getMaintenanceStats,
  importConfigBundle,
  libraryDownloadsQueryRoot,
  libraryUsersQueryRoot,
  maintenanceStatsQueryRoot,
  proxiesQueryRoot,
  xAccountsQueryRoot,
  type ConfigImportResult,
} from "../../lib/api";
import { tweetAuthorsQueryKey, tweetsFeedQueryRoot, tweetsQueryKey } from "../../lib/archive";
import { t, useTranslation } from "../../lib/i18n";
import { cn } from "../../lib/cn";
import { getErrorMessage, notifyError } from "../common/CommonUI";
import { Tag } from "../semi/data";
import { Alert, ListSkeleton } from "../semi/feedback";
import { Modal } from "../semi/overlays";
import { toast } from "../semi/toast";
import { SettingsSection, SettingsStat, downloadUrl } from "./SettingsSection";
import { StorageCleanupPanel, type CleanupPreset } from "./StorageCleanupPanel";

const MAX_IMPORT_FILE_BYTES = 2 * 1024 * 1024;

type ExtendedConfigImportResult = ConfigImportResult & {
  createdProxies?: number;
  updatedProxies?: number;
  skippedProxies?: number;
  scheduleErrors?: string[];
};

interface PendingConfigImport {
  fileName: string;
  bundle: Record<string, unknown>;
  hasGlobalFilter: boolean;
  hasDownloadFlags: boolean;
  proxyCount: number;
  scheduleCount: number;
}

interface ConfigImportWarnings {
  skippedProxies: number;
  scheduleErrors: string[];
}

export const MaintenanceSettings = React.memo(function MaintenanceSettings() {
  useTranslation();
  const queryClient = useQueryClient();
  const sectionRef = useRef<HTMLElement>(null);
  const [statsEnabled, setStatsEnabled] = useState(() => typeof IntersectionObserver === "undefined");
  const [cleanupPreset, setCleanupPreset] = useState<CleanupPreset | null>(null);
  const [pendingImport, setPendingImport] = useState<PendingConfigImport | null>(null);
  const [importWarnings, setImportWarnings] = useState<ConfigImportWarnings | null>(null);
  const applyCleanupPreset = (preset: CleanupPreset) => setCleanupPreset({ ...preset });
  const handleCleaned = () => {
    void queryClient.invalidateQueries({ queryKey: maintenanceStatsQueryRoot });
    void queryClient.invalidateQueries({ queryKey: cleanupOptionsQueryRoot });
    void queryClient.invalidateQueries({ queryKey: libraryDownloadsQueryRoot });
    void queryClient.invalidateQueries({ queryKey: libraryUsersQueryRoot });
    void queryClient.invalidateQueries({ queryKey: ["library"] });
    void queryClient.invalidateQueries({ queryKey: tweetsQueryKey });
    void queryClient.invalidateQueries({ queryKey: tweetsFeedQueryRoot });
    void queryClient.invalidateQueries({ queryKey: tweetAuthorsQueryKey });
    void queryClient.invalidateQueries({ queryKey: ["dashboard"] });
    void queryClient.invalidateQueries({ queryKey: dashboardMetaQueryRoot });
  };

  useEffect(() => {
    if (statsEnabled) return;
    const node = sectionRef.current;
    if (!node || typeof IntersectionObserver === "undefined") {
      setStatsEnabled(true);
      return;
    }
    const observer = new IntersectionObserver(
      (entries) => {
        if (entries.some((entry) => entry.isIntersecting)) {
          setStatsEnabled(true);
          observer.disconnect();
        }
      },
      { rootMargin: "200px" },
    );
    observer.observe(node);
    return () => observer.disconnect();
  }, [statsEnabled]);

  const statsQuery = useQuery({
    queryKey: maintenanceStatsQueryRoot,
    queryFn: ({ signal }) => getMaintenanceStats(signal),
    enabled: statsEnabled,
    retry: false,
    staleTime: 60_000,
  });

  const importMutation = useMutation({
    mutationFn: importConfigBundle,
    onSuccess: (rawRes) => {
      const res = rawRes as ExtendedConfigImportResult;
      setPendingImport(null);
      void queryClient.invalidateQueries({ queryKey: configQueryRoot });
      void queryClient.invalidateQueries({ queryKey: archiveScheduleQueryRoot });
      void queryClient.invalidateQueries({ queryKey: proxiesQueryRoot });
      void queryClient.invalidateQueries({ queryKey: xAccountsQueryRoot });

      const createdSchedules = res.createdSchedules ?? 0;
      const createdProxies = res.createdProxies ?? 0;
      const updatedProxies = res.updatedProxies ?? 0;
      const skippedProxies = res.skippedProxies ?? 0;
      const scheduleErrors = Array.isArray(res.scheduleErrors) ? res.scheduleErrors : [];
      const hasWarnings = skippedProxies > 0 || scheduleErrors.length > 0;

      const summaryParts = [
        t("已新增 {{value0}} 个计划", { value0: createdSchedules }),
      ];
      if (createdProxies > 0 || updatedProxies > 0) {
        summaryParts.push(
          t("代理新增 {{value0}} 个、更新 {{value1}} 个", {
            value0: createdProxies,
            value1: updatedProxies,
          }),
        );
      }
      if (skippedProxies > 0) {
        summaryParts.push(
          t("跳过 {{value0}} 个代理（含脱敏凭据或地址无效）", { value0: skippedProxies }),
        );
      }
      if (scheduleErrors.length > 0) {
        summaryParts.push(
          t("{{value0}} 个计划导入失败", { value0: scheduleErrors.length }),
        );
      }

      if (hasWarnings) {
        setImportWarnings({ skippedProxies, scheduleErrors });
        toast.warning({
          message: t("配置包已部分导入"),
          description: summaryParts.join("；"),
        });
      } else {
        setImportWarnings(null);
        toast.success({
          message: t("配置包已导入"),
          description: summaryParts.join("；"),
        });
      }
    },
    onError: notifyError(t("导入失败")),
  });

  const handleImportFile = async (file: File) => {
    if (importMutation.isPending) return;
    if (file.size > MAX_IMPORT_FILE_BYTES) {
      toast.error({
        message: t("导入失败"),
        description: t("配置包文件大小不能超过 2 MB"),
      });
      return;
    }
    try {
      const text = await file.text();
      if (new Blob([text]).size > MAX_IMPORT_FILE_BYTES) {
        toast.error({
          message: t("导入失败"),
          description: t("配置包文件大小不能超过 2 MB"),
        });
        return;
      }
      const parsed: unknown = JSON.parse(text);
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
        toast.error({ message: t("导入失败"), description: t("JSON 文件格式无效") });
        return;
      }
      const record = parsed as Record<string, unknown>;
      if (record.proxies !== undefined && !Array.isArray(record.proxies)) {
        toast.error({ message: t("导入失败"), description: t("JSON 文件格式无效") });
        return;
      }
      if (record.schedules !== undefined && !Array.isArray(record.schedules)) {
        toast.error({ message: t("导入失败"), description: t("JSON 文件格式无效") });
        return;
      }
      if (
        record.archiveFilter !== undefined &&
        record.archiveFilter !== null &&
        (typeof record.archiveFilter !== "object" || Array.isArray(record.archiveFilter))
      ) {
        toast.error({ message: t("导入失败"), description: t("JSON 文件格式无效") });
        return;
      }
      const hasWriteSidecar = "writeMetadataSidecar" in record;
      const hasOfflineThumbnails = "offlineThumbnails" in record;
      const hasGlobalFilter =
        ("archiveFilter" in record && record.archiveFilter !== undefined) ||
        (hasWriteSidecar && hasOfflineThumbnails);
      const proxyCount = Array.isArray(record.proxies) ? record.proxies.length : 0;
      const scheduleCount = Array.isArray(record.schedules) ? record.schedules.length : 0;
      setPendingImport({
        fileName: file.name,
        bundle: record,
        hasGlobalFilter,
        hasDownloadFlags: hasWriteSidecar || hasOfflineThumbnails,
        proxyCount,
        scheduleCount,
      });
    } catch {
      toast.error({ message: t("导入失败"), description: t("JSON 文件格式无效") });
    }
  };

  const stats = statsQuery.data && typeof statsQuery.data.totalTweets === "number" ? statsQuery.data : null;
  const diskUsedPct =
    stats && stats.diskAvailable && stats.diskTotalBytes > 0
      ? Math.min(100, Math.round(((stats.diskTotalBytes - stats.diskFreeBytes) / stats.diskTotalBytes) * 100))
      : 0;
  const diskStroke =
    diskUsedPct >= 90
      ? "var(--semi-color-danger)"
      : diskUsedPct >= 75
        ? "var(--semi-color-warning)"
        : "var(--semi-color-primary)";
  const topUserMaxBytes = stats?.topUsers?.[0]?.totalBytes ?? 0;

  return (
    <SettingsSection
      id="settings-maintenance"
      sectionRef={sectionRef}
      icon={<Database size={16} className="shrink-0" aria-hidden="true" />}
      title={t("存储统计与库维护")}
      actions={
        <Button
          type="tertiary"
          size="small"
          icon={<RefreshCw size={14} />}
          loading={statsQuery.isFetching}
          disabled={statsQuery.isFetching}
          onClick={() => {
            if (statsQuery.isFetching) return;
            if (!statsEnabled) setStatsEnabled(true);
            else void statsQuery.refetch();
          }}
        >
          {t("刷新统计")}
        </Button>
      }
    >
      {statsQuery.isError && (
        <Alert
          type="error"
          message={t("加载统计失败")}
          description={getErrorMessage(statsQuery.error)}
          action={
            <Button
              type="tertiary"
              size="small"
              disabled={statsQuery.isFetching}
              onClick={() => {
                if (statsQuery.isFetching) return;
                void statsQuery.refetch();
              }}
            >
              {t("重试")}
            </Button>
          }
        />
      )}

      {!stats && statsQuery.isLoading && <ListSkeleton rows={3} avatar={false} />}

      {stats && (
        <div className="flex flex-col gap-4">
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            <SettingsStat label={t("归档推文")} value={stats.totalTweets.toLocaleString()} />
            <SettingsStat label={t("媒体文件")} value={stats.totalDownloads.toLocaleString()} sub={formatBytes(stats.totalBytes)} />
            <SettingsStat label={t("数据库大小")} value={formatBytes(stats.databaseBytes)} />
            <SettingsStat
              label={t("重复文件组")}
              value={stats.duplicateGroups}
              sub={`${t("可省")} ${formatBytes(stats.duplicateBytes)}`}
              tone={stats.duplicateGroups > 0 ? "warning" : "default"}
              action={
                <Button
                  type="tertiary"
                  size="small"
                  aria-label={`${t("清理重复文件")}`}
                  onClick={() => applyCleanupPreset({ mode: "duplicates" })}
                >
                  {t("清理")}
                </Button>
              }
            />
          </div>

          {stats.diskAvailable && stats.diskTotalBytes > 0 && (
            <Card bodyStyle={{ padding: 16 }} className="settings-subcard">
              <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
                <span className="flex min-w-0 items-center gap-2 break-all text-sm font-semibold leading-5 text-fg">
                  <HardDrive size={15} className="shrink-0 text-fg-muted" aria-hidden="true" />
                  <span>{t("下载盘空间")} ({stats.downloadDir})</span>
                </span>
                <div className="flex shrink-0 items-center gap-2">
                  <span className="font-mono text-xs text-fg-muted tabular-nums">
                    {t("可用")} {formatBytes(stats.diskFreeBytes)} / {formatBytes(stats.diskTotalBytes)}
                  </span>
                  <Tag
                    size="sm"
                    tone={diskUsedPct >= 90 ? "danger" : diskUsedPct >= 75 ? "warning" : "brand"}
                    className="tabular-nums"
                  >
                    {diskUsedPct}%
                  </Tag>
                </div>
              </div>
              <Progress percent={diskUsedPct} showInfo={false} stroke={diskStroke} />
            </Card>
          )}

          {stats.byKind && (
            <Card bodyStyle={{ padding: 16 }} className="settings-subcard">
              <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
                {(["images", "videos", "gifs", "other"] as const).map((key) => {
                  const item = stats.byKind[key] ?? { count: 0, bytes: 0 };
                  const label = key === "images" ? t("图片") : key === "videos" ? t("视频") : key === "gifs" ? "GIF" : t("其他");
                  const pct = stats.totalBytes > 0 ? Math.min(100, Math.round((item.bytes / stats.totalBytes) * 100)) : 0;
                  return (
                    <div key={key} className="flex min-w-0 flex-col gap-1.5 rounded-sm border border-line bg-surface p-3">
                      <div className="flex items-center justify-between gap-2">
                        <span className="text-xs font-medium leading-4 text-fg-muted">{label}</span>
                        <Button
                          type="tertiary"
                          size="small"
                          aria-label={`${t("清理")} ${label}`}
                          onClick={() => applyCleanupPreset({ mode: "media", kinds: [key] })}
                        >
                          {t("清理")}
                        </Button>
                      </div>
                      <span className="font-mono text-sm font-semibold text-fg tabular-nums">{item.count} · {formatBytes(item.bytes)}</span>
                      <div className="settings-usage-track !max-w-none" aria-hidden="true">
                        <div className="settings-usage-fill" style={{ width: `${pct}%` }} />
                      </div>
                    </div>
                  );
                })}
              </div>
            </Card>
          )}

          {stats.topUsers && stats.topUsers.length > 0 && (
            <Card
              className="settings-subcard"
              bodyStyle={{ padding: "4px 16px" }}
              header={<span className="text-sm font-semibold leading-5 text-fg">{t("空间占用 Top 账号")}</span>}
            >
              <List
                className="settings-list"
                split
                dataSource={stats.topUsers.slice(0, 5)}
                renderItem={(u, index) => {
                  const sharePct = topUserMaxBytes > 0 ? Math.max(4, Math.round((u.totalBytes / topUserMaxBytes) * 100)) : 0;
                  return (
                    <List.Item key={u.userId || u.screenName}>
                      <div className="flex w-full flex-wrap items-center justify-between gap-3 text-sm">
                        <div className="flex min-w-0 flex-1 items-center gap-2.5">
                          <span className={cn(
                            "inline-flex size-5 shrink-0 items-center justify-center rounded-full font-mono text-[11px] font-semibold tabular-nums",
                            index === 0 ? "bg-brand-50 text-brand-600" : "bg-surface-muted text-fg-muted",
                          )}>
                            {index + 1}
                          </span>
                          <div className="min-w-0 flex-1">
                            <div className="truncate font-medium text-fg" title={`@${u.screenName}${u.displayName ? ` (${u.displayName})` : ""}`}>
                              @{u.screenName} {u.displayName ? `(${u.displayName})` : ""}
                            </div>
                            <div className="mt-1 settings-usage-track !max-w-48" aria-hidden="true">
                              <div className="settings-usage-fill" style={{ width: `${sharePct}%` }} />
                            </div>
                          </div>
                        </div>
                        <span className="flex shrink-0 items-center gap-2">
                          <span className="font-mono text-xs text-fg-muted tabular-nums">
                            {u.mediaCount} · {formatBytes(u.totalBytes)}
                          </span>
                          <Button
                            type="tertiary"
                            size="small"
                            aria-label={`${t("清理")} @${u.screenName}`}
                            onClick={() => applyCleanupPreset({ mode: "media", users: [u.screenName] })}
                          >
                            {t("清理")}
                          </Button>
                        </span>
                      </div>
                    </List.Item>
                  );
                }}
              />
            </Card>
          )}
        </div>
      )}

      <StorageCleanupPanel enabled={statsEnabled} preset={cleanupPreset} onCleaned={handleCleaned} />

      {/* 备份与配置迁移 */}
      <Card
        className="settings-action-callout"
        bodyStyle={{ padding: 16 }}
        header={
          <div className="min-w-0">
            <h3 className="m-0 flex items-center gap-2 text-sm font-semibold leading-5 text-fg">
              <Archive size={15} className="shrink-0 text-brand-500" aria-hidden="true" />
              <span>{t("备份与配置迁移")}</span>
            </h3>
            <p className="m-0 mt-1 text-xs leading-4 text-fg-muted">
              {t("导出数据库备份或配置与定时计划，也可从导出的 JSON 配置包恢复。")}
            </p>
          </div>
        }
      >
        <div className="flex flex-wrap items-center gap-2.5">
          <Button
            type="tertiary"
            icon={<HardDriveDownload size={16} />}
            onClick={() => downloadUrl("/api/maintenance/backup")}
          >
            {t("下载数据库热备份 (.db)")}
          </Button>
          <Button
            type="tertiary"
            icon={<FileJson size={16} />}
            onClick={() => downloadUrl("/api/maintenance/export-config")}
          >
            {t("导出配置与计划 (.json)")}
          </Button>
          <SemiUpload
            action=""
            accept=".json,application/json"
            showUploadList={false}
            disabled={importMutation.isPending}
            beforeUpload={({ file }) => {
              if (importMutation.isPending) return { shouldUpload: false, autoRemove: true };
              if (file.fileInstance) void handleImportFile(file.fileInstance);
              return { shouldUpload: false, autoRemove: true };
            }}
          >
            <Button
              type="tertiary"
              icon={<Upload size={16} />}
              loading={importMutation.isPending}
              disabled={importMutation.isPending}
            >
              {t("导入配置包 (.json)")}
            </Button>
          </SemiUpload>
        </div>
        {importWarnings && (importWarnings.skippedProxies > 0 || importWarnings.scheduleErrors.length > 0) && (
          <div className="mt-3">
            <Alert
              type="warning"
              message={t("部分配置项未导入")}
              description={
                <div className="flex flex-col gap-1 text-xs">
                  {importWarnings.skippedProxies > 0 && (
                    <div>
                      {t("已跳过 {{value0}} 个代理（包含脱敏凭据或地址无效，需手动补充）", {
                        value0: importWarnings.skippedProxies,
                      })}
                    </div>
                  )}
                  {importWarnings.scheduleErrors.length > 0 && (
                    <ul className="m-0 list-disc pl-4">
                      {importWarnings.scheduleErrors.map((errMsg, index) => (
                        <li key={`${index}-${errMsg}`}>{errMsg}</li>
                      ))}
                    </ul>
                  )}
                </div>
              }
            />
          </div>
        )}
      </Card>

      <Modal
        open={pendingImport !== null}
        onClose={() => {
          if (!importMutation.isPending) setPendingImport(null);
        }}
        title={t("确认导入配置包")}
        footer={
          <div className="flex justify-end gap-2">
            <Button
              type="tertiary"
              disabled={importMutation.isPending}
              onClick={() => setPendingImport(null)}
            >
              {t("取消")}
            </Button>
            <Button
              theme="solid"
              loading={importMutation.isPending}
              disabled={importMutation.isPending}
              onClick={() => {
                if (!pendingImport || importMutation.isPending) return;
                importMutation.mutate(pendingImport.bundle);
              }}
            >
              {t("确认导入")}
            </Button>
          </div>
        }
      >
        {pendingImport && (
          <div className="flex flex-col gap-3 text-sm text-fg">
            <div className="text-xs text-fg-muted">
              {t("配置文件")}：<span className="font-mono text-fg">{pendingImport.fileName}</span>
            </div>
            <ul className="m-0 flex list-disc flex-col gap-1.5 pl-5 text-sm">
              <li>
                {pendingImport.hasGlobalFilter
                  ? t("全局归档过滤规则：将被配置包内容覆盖")
                  : t("全局归档过滤规则：保持不变")}
              </li>
              {pendingImport.hasDownloadFlags && (
                <li>{t("元信息 Sidecar / 离线缩略图开关：将被配置包内容覆盖")}</li>
              )}
              <li>
                {t("代理配置：包含 {{value0}} 条（匹配已有脱敏地址将更新，其余新增）", {
                  value0: pendingImport.proxyCount,
                })}
              </li>
              <li>
                {t("定时计划：将新增 {{value0}} 个计划", {
                  value0: pendingImport.scheduleCount,
                })}
              </li>
            </ul>
            <Alert
              type="warning"
              message={t("导入将覆盖全局过滤配置并追加定时计划，确定继续吗？")}
            />
          </div>
        )}
      </Modal>
    </SettingsSection>
  );
});
