import React, { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Database,
  FileJson,
  HardDriveDownload,
  Link2,
  RefreshCw,
  ScanSearch,
  Search,
  Sparkles,
  Trash2,
  Upload,
} from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import List from "@douyinfe/semi-ui/lib/es/list";
import Progress from "@douyinfe/semi-ui/lib/es/progress";
import SemiUpload from "@douyinfe/semi-ui/lib/es/upload";
import {
  archiveScheduleQueryRoot,
  cleanupMaintenance,
  collectionsQueryRoot,
  configQueryRoot,
  formatBytes,
  getMaintenanceStats,
  importConfigBundle,
  maintenanceStatsQueryRoot,
  scanMaintenance,
  tagsQueryRoot,
  type MaintenanceScanResult,
} from "../../lib/api";
import { t, useTranslation } from "../../lib/i18n";
import { archivedUsersQueryRoot, getArchivedUsers } from "../../lib/archive";
import { useDebouncedValue } from "../../lib/useDebouncedValue";
import { getErrorMessage, notifyError } from "../common/CommonUI";
import { UserCleanupModal, type UserCleanupTarget } from "../modals/UserCleanupModal";
import { Input } from "../semi/controls";
import { Alert, Empty, ListSkeleton } from "../semi/feedback";
import { Popconfirm } from "../semi/overlays";
import { toast } from "../semi/toast";
import { SettingsSection, SettingsStat, downloadUrl } from "./SettingsSection";

export function MaintenanceSettings() {
  useTranslation();
  const queryClient = useQueryClient();
  const sectionRef = useRef<HTMLElement>(null);
  const [scanResult, setScanResult] = useState<MaintenanceScanResult | null>(null);
  const [statsEnabled, setStatsEnabled] = useState(() => typeof IntersectionObserver === "undefined");
  const [userSearch, setUserSearch] = useState("");
  const [cleanupTarget, setCleanupTarget] = useState<UserCleanupTarget | null>(null);
  const debouncedUserSearch = useDebouncedValue(userSearch, 300);
  const trimmedUserSearch = debouncedUserSearch.trim();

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

  const archivedUsersQuery = useQuery({
    queryKey: [...archivedUsersQueryRoot, { q: trimmedUserSearch, page: 1, pageSize: 20, sort: "bytes_desc" }],
    queryFn: ({ signal }) => getArchivedUsers({
      q: trimmedUserSearch || undefined,
      page: 1,
      pageSize: 20,
      sort: "bytes_desc",
      signal,
    }),
    enabled: statsEnabled,
    retry: false,
    staleTime: 30_000,
  });
  const archivedUsers = Array.isArray(archivedUsersQuery.data?.items) ? archivedUsersQuery.data.items : [];

  const scanMutation = useMutation({
    mutationFn: scanMaintenance,
    onSuccess: (res) => {
      setScanResult(res);
      toast.success({
        message: t("库扫描完成"),
        description: t("断链 {{value0}} · 孤儿文件 {{value1}} · 重复组 {{value2}}", {
          value0: res.brokenCount,
          value1: res.orphanCount,
          value2: res.duplicateCount,
        }),
      });
    },
    onError: notifyError(t("扫描失败")),
  });

  const cleanupMutation = useMutation({
    mutationFn: cleanupMaintenance,
    onSuccess: (res) => {
      void queryClient.invalidateQueries({ queryKey: maintenanceStatsQueryRoot });
      toast.success({
        message: t("维护操作已完成"),
        description: t("处理 {{value0}} 项，释放 {{value1}}", {
          value0: res.affected,
          value1: formatBytes(res.reclaimedBytes),
        }),
      });
      scanMutation.mutate();
    },
    onError: notifyError(t("维护操作失败")),
  });

  const importMutation = useMutation({
    mutationFn: importConfigBundle,
    onSuccess: (res) => {
      void queryClient.invalidateQueries({ queryKey: configQueryRoot });
      void queryClient.invalidateQueries({ queryKey: archiveScheduleQueryRoot });
      void queryClient.invalidateQueries({ queryKey: tagsQueryRoot });
      void queryClient.invalidateQueries({ queryKey: collectionsQueryRoot });
      toast.success({
        message: t("配置包已导入"),
        description: t("新增计划 {{value0}} · 标签 {{value1}} · 合集 {{value2}}", {
          value0: res.createdSchedules,
          value1: res.createdTags,
          value2: res.createdCollections,
        }),
      });
    },
    onError: notifyError(t("导入失败")),
  });

  const handleImportFile = async (file: File) => {
    try {
      const text = await file.text();
      const parsed = JSON.parse(text);
      importMutation.mutate(parsed);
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
    <>
    <SettingsSection
      id="settings-maintenance"
      sectionRef={sectionRef}
      icon={<Database size={16} className="shrink-0" aria-hidden="true" />}
      title={t("存储统计与库维护")}
      actions={
        <>
          <Button
            type="tertiary"
            size="small"
            icon={<RefreshCw size={14} />}
            loading={statsQuery.isFetching}
            onClick={() => {
              if (!statsEnabled) setStatsEnabled(true);
              void statsQuery.refetch();
            }}
          >
            {t("刷新统计")}
          </Button>
          <Button
            type="tertiary"
            size="small"
            icon={<ScanSearch size={14} />}
            loading={scanMutation.isPending}
            onClick={() => scanMutation.mutate()}
          >
            {t("扫描异常与重复")}
          </Button>
        </>
      }
    >
      {stats && (
        <div className="flex flex-col gap-4">
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            <SettingsStat label={t("归档推文")} value={stats.totalTweets.toLocaleString()} />
            <SettingsStat label={t("媒体文件")} value={stats.totalDownloads.toLocaleString()} sub={formatBytes(stats.totalBytes)} />
            <SettingsStat label={t("数据库大小")} value={formatBytes(stats.databaseBytes)} />
            <SettingsStat label={t("重复文件组")} value={stats.duplicateGroups} sub={`${t("可省")} ${formatBytes(stats.duplicateBytes)}`} />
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
                      <span className="text-xs leading-4 text-fg-muted">{label}</span>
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
                      <span className="truncate text-fg">@{u.screenName} {u.displayName ? `(${u.displayName})` : ""}</span>
                      <span className="flex shrink-0 items-center gap-2">
                        <span className="font-mono text-xs text-fg-muted tabular-nums">
                          {u.mediaCount} · {formatBytes(u.totalBytes)}
                        </span>
                        <Button
                          size="small"
                          type="tertiary"
                          onClick={() => setCleanupTarget({
                            screenName: u.screenName,
                            displayName: u.displayName,
                            userId: u.userId,
                          })}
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

      <Card header={<h3 className="m-0 text-sm font-semibold leading-5 text-fg">{t("按用户清理")}</h3>}>
        <div className="space-y-3">
          <p className="m-0 text-xs leading-4 text-fg-muted">{t("搜索归档用户并清理其全部推文、媒体文件与同步状态。")}</p>
          <Input
            prefix={<Search size={14} />}
            aria-label={t("搜索用户名、昵称或 ID...")}
            placeholder={t("搜索用户名、昵称或 ID...")}
            value={userSearch}
            onChange={(event) => setUserSearch(event.target.value)}
            allowClear
            onClear={() => setUserSearch("")}
          />
          {archivedUsersQuery.isLoading ? (
            <ListSkeleton rows={3} avatar={false} />
          ) : archivedUsersQuery.isError ? (
            <Alert
              type="error"
              message={t("加载用户列表失败")}
              description={getErrorMessage(archivedUsersQuery.error)}
              action={
                <Button
                  size="small"
                  type="tertiary"
                  loading={archivedUsersQuery.isFetching}
                  onClick={() => void archivedUsersQuery.refetch()}
                >
                  {t("重试")}
                </Button>
              }
            />
          ) : archivedUsers.length === 0 ? (
            <Empty description={trimmedUserSearch ? t("没有匹配的用户") : t("暂无可清理用户")} />
          ) : (
            <List
              split
              dataSource={archivedUsers}
              renderItem={(u) => (
                <List.Item key={u.userId || u.screenName}>
                  <div className="flex w-full items-center justify-between gap-3 text-sm">
                    <div className="min-w-0">
                      <div className="truncate text-fg">@{u.screenName}{u.displayName ? ` (${u.displayName})` : ""}</div>
                      <div className="text-xs text-fg-muted tabular-nums">
                        {t("{{tweets}} 条推文 · {{media}} 个媒体 · {{bytes}}", {
                          tweets: u.tweetCount,
                          media: u.mediaCount,
                          bytes: formatBytes(u.totalBytes),
                        })}
                      </div>
                    </div>
                    <Button
                      size="small"
                      type="tertiary"
                      onClick={() => setCleanupTarget({
                        screenName: u.screenName,
                        displayName: u.displayName,
                        userId: u.userId,
                      })}
                    >
                      {t("清理")}
                    </Button>
                  </div>
                </List.Item>
              )}
            />
          )}
        </div>
      </Card>

      {scanResult && (
        <Card
          header={
            <div className="flex items-center gap-2 text-sm font-semibold leading-5 text-fg">
              <Sparkles size={16} className="shrink-0 text-brand-500" aria-hidden="true" />
              <span>{t("扫描结果")}</span>
            </div>
          }
        >
          <div className="grid gap-4 md:grid-cols-3">
            <div className="flex min-w-0 flex-col items-start gap-2">
              <div className="text-sm font-semibold text-fg">{t("断链记录")}: {scanResult.brokenCount}</div>
              <p className="m-0 text-xs leading-4 text-fg-muted">{t("数据库有索引但磁盘文件已缺失")}</p>
              <Button
                size="small"
                type="tertiary"
                icon={<Trash2 size={14} />}
                disabled={scanResult.brokenCount === 0 || cleanupMutation.isPending}
                onClick={() => cleanupMutation.mutate("prune_broken")}
              >
                {t("清理断链记录")}
              </Button>
            </div>
            <div className="flex min-w-0 flex-col items-start gap-2">
              <div className="text-sm font-semibold text-fg">{t("孤儿文件")}: {scanResult.orphanCount}</div>
              <p className="m-0 text-xs leading-4 text-fg-muted">{t("磁盘存在但未登记入库的媒体文件")}</p>
              <div className="flex flex-wrap gap-2">
                <Button
                  size="small"
                  type="tertiary"
                  icon={<Upload size={14} />}
                  disabled={scanResult.orphanCount === 0 || cleanupMutation.isPending}
                  onClick={() => cleanupMutation.mutate("import_orphans")}
                >
                  {t("导入入库")}
                </Button>
                <Popconfirm
                  title={t("删除孤儿文件")}
                  description={t("将从磁盘永久删除 {{value0}} 个未入库文件，确认继续？", { value0: scanResult.orphanCount })}
                  danger
                  disabled={scanResult.orphanCount === 0}
                  onConfirm={() => cleanupMutation.mutate("delete_orphans")}
                >
                  <Button
                    size="small"
                    type="danger"
                    icon={<Trash2 size={14} />}
                    disabled={scanResult.orphanCount === 0 || cleanupMutation.isPending}
                  >
                    {t("清理文件")}
                  </Button>
                </Popconfirm>
              </div>
            </div>
            <div className="flex min-w-0 flex-col items-start gap-2">
              <div className="text-sm font-semibold text-fg">
                {t("重复文件组")}: {scanResult.duplicateCount} ({formatBytes(scanResult.reclaimableBytes)})
              </div>
              <p className="m-0 text-xs leading-4 text-fg-muted">{t("相同 SHA-256 哈希文件可用硬链接合并节省空间")}</p>
              <Popconfirm
                title={t("硬链接去重")}
                description={t("将重复文件内容合并为同一 inode 硬链接，保留所有文件路径不受影响。")}
                disabled={scanResult.duplicateCount === 0}
                onConfirm={() => cleanupMutation.mutate("dedup_hardlink")}
              >
                <Button
                  size="small"
                  type="tertiary"
                  icon={<Link2 size={14} />}
                  disabled={scanResult.duplicateCount === 0 || cleanupMutation.isPending}
                >
                  {t("硬链接去重")}
                </Button>
              </Popconfirm>
            </div>
          </div>
        </Card>
      )}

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
            beforeUpload={({ file }) => {
              if (file.fileInstance) void handleImportFile(file.fileInstance);
              return { shouldUpload: false, autoRemove: true };
            }}
          >
            <Button
              type="tertiary"
              icon={<Upload size={16} />}
              loading={importMutation.isPending}
            >
              {t("导入配置包 (.json)")}
            </Button>
          </SemiUpload>
        </div>
      </Card>
    </SettingsSection>
    <UserCleanupModal
      open={Boolean(cleanupTarget)}
      target={cleanupTarget}
      onClose={() => setCleanupTarget(null)}
      onCleaned={() => {
        void queryClient.invalidateQueries({ queryKey: maintenanceStatsQueryRoot });
        void queryClient.invalidateQueries({ queryKey: archivedUsersQueryRoot });
      }}
    />
    </>
  );
}
