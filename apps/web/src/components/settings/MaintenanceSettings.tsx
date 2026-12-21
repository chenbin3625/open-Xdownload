import React, { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Database,
  FileJson,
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
} from "../../lib/api";
import { tweetAuthorsQueryKey, tweetsFeedQueryRoot, tweetsQueryKey } from "../../lib/archive";
import { t, useTranslation } from "../../lib/i18n";
import { getErrorMessage, notifyError } from "../common/CommonUI";
import { Alert, ListSkeleton } from "../semi/feedback";
import { toast } from "../semi/toast";
import { SettingsSection, SettingsStat, downloadUrl } from "./SettingsSection";
import { StorageCleanupPanel, type CleanupPreset } from "./StorageCleanupPanel";

export const MaintenanceSettings = React.memo(function MaintenanceSettings() {
  useTranslation();
  const queryClient = useQueryClient();
  const sectionRef = useRef<HTMLElement>(null);
  const [statsEnabled, setStatsEnabled] = useState(() => typeof IntersectionObserver === "undefined");
  const [cleanupPreset, setCleanupPreset] = useState<CleanupPreset | null>(null);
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
    onSuccess: (res) => {
      void queryClient.invalidateQueries({ queryKey: configQueryRoot });
      void queryClient.invalidateQueries({ queryKey: archiveScheduleQueryRoot });
      toast.success({
        message: t("配置包已导入"),
        description: t("已新增 {{value0}} 个计划", {
          value0: res.createdSchedules,
        }),
      });
    },
    onError: notifyError(t("导入失败")),
  });

  const handleImportFile = async (file: File) => {
    if (importMutation.isPending) return;
    try {
      const text = await file.text();
      const parsed: unknown = JSON.parse(text);
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
        toast.error({ message: t("导入失败"), description: t("JSON 文件格式无效") });
        return;
      }
      importMutation.mutate(parsed as Record<string, unknown>);
    } catch {
      toast.error({ message: t("导入失败"), description: t("JSON 文件格式无效") });
    }
  };

  const stats = statsQuery.data && typeof statsQuery.data.totalTweets === "number" ? statsQuery.data : null;
  const diskUsedPct =
    stats && stats.diskAvailable && stats.diskTotalBytes > 0
      ? Math.min(100, Math.round(((stats.diskTotalBytes - stats.diskFreeBytes) / stats.diskTotalBytes) * 100))
      : 0;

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
            <Card bodyStyle={{ padding: 16 }}>
              <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
                <span className="min-w-0 break-all text-sm font-semibold leading-5 text-fg">{t("下载盘空间")} ({stats.downloadDir})</span>
                <span className="shrink-0 text-xs text-fg-muted tabular-nums">
                  {t("可用")} {formatBytes(stats.diskFreeBytes)} / {formatBytes(stats.diskTotalBytes)} ({diskUsedPct}%)
                </span>
              </div>
              <Progress percent={diskUsedPct} showInfo={false} />
            </Card>
          )}

          {stats.byKind && (
            <Card bodyStyle={{ padding: 16 }}>
              <div className="grid grid-cols-2 gap-4 sm:grid-cols-4">
                {(["images", "videos", "gifs", "other"] as const).map((key) => {
                  const item = stats.byKind[key] ?? { count: 0, bytes: 0 };
                  const label = key === "images" ? t("图片") : key === "videos" ? t("视频") : key === "gifs" ? "GIF" : t("其他");
                  return (
                    <div key={key} className="flex min-w-0 flex-col gap-1">
                      <div className="flex items-center justify-between gap-2">
                        <span className="text-xs leading-4 text-fg-muted">{label}</span>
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
                    </div>
                  );
                })}
              </div>
            </Card>
          )}

          {stats.topUsers && stats.topUsers.length > 0 && (
            <Card
              bodyStyle={{ padding: "4px 16px" }}
              header={<span className="text-sm font-semibold leading-5 text-fg">{t("空间占用 Top 账号")}</span>}
            >
              <List
                split
                dataSource={stats.topUsers.slice(0, 5)}
                renderItem={(u) => (
                  <List.Item key={u.userId || u.screenName}>
                    <div className="flex w-full items-center justify-between gap-3 text-sm">
                      <span className="truncate text-fg" title={`@${u.screenName}${u.displayName ? ` (${u.displayName})` : ""}`}>@{u.screenName} {u.displayName ? `(${u.displayName})` : ""}</span>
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
                )}
              />
            </Card>
          )}
        </div>
      )}

      <StorageCleanupPanel enabled={statsEnabled} preset={cleanupPreset} onCleaned={handleCleaned} />

      {/* 备份与配置迁移 */}
      <Card bodyStyle={{ padding: 16 }}>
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
      </Card>
    </SettingsSection>
  );
});
