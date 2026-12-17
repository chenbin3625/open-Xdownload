import React, { useEffect, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import { t, useTranslation } from "../../lib/i18n";
import { ApiError, formatBytes, libraryDownloadsQueryRoot, libraryUsersQueryRoot, maintenanceStatsQueryRoot } from "../../lib/api";
import {
  archivedUsersQueryRoot,
  cleanupUserData,
  getUserCleanupPreview,
  tweetAuthorsQueryKey,
  tweetsFeedQueryRoot,
  tweetsQueryKey,
  type UserCleanupPreview,
  type UserCleanupResult,
} from "../../lib/archive";
import { getErrorMessage } from "../common/CommonUI";
import { Checkbox } from "../semi/controls";
import { Alert, Skeleton } from "../semi/feedback";
import { Modal } from "../semi/overlays";
import { toast } from "../semi/toast";

export interface UserCleanupTarget {
  screenName: string;
  displayName?: string;
  userId?: string;
}

export interface UserCleanupModalProps {
  open: boolean;
  target: UserCleanupTarget | null;
  onClose: () => void;
  onCleaned?: (result: UserCleanupResult) => void;
}

function hasCleanupData(preview: UserCleanupPreview) {
  return Boolean(
    preview.tweetCount ||
    preview.downloadCount ||
    preview.orphanFileCount ||
    preview.downloadRecords ||
    preview.failedTweetCount ||
    preview.hasSyncState,
  );
}

function PreviewStat({ label, value, sub }: { label: string; value: React.ReactNode; sub?: React.ReactNode }) {
  return (
    <div className="min-w-0">
      <div className="text-xs leading-4 text-fg-muted">{label}</div>
      <div className="mt-0.5 truncate text-sm font-semibold tabular-nums text-fg">{value}</div>
      {sub && <div className="text-xs leading-4 text-fg-subtle">{sub}</div>}
    </div>
  );
}

export function UserCleanupModal({ open, target, onClose, onCleaned }: UserCleanupModalProps) {
  useTranslation();
  const queryClient = useQueryClient();
  const [deleteFiles, setDeleteFiles] = useState(true);
  const [resetSync, setResetSync] = useState(true);
  const [submitError, setSubmitError] = useState("");
  const screenName = target?.screenName ?? "";
  const userId = target?.userId;
  const targetKey = `${userId ?? ""}:${screenName}`;

  const previewQuery = useQuery({
    queryKey: ["user-cleanup-preview", userId ?? "", screenName],
    queryFn: ({ signal }) => getUserCleanupPreview(screenName, userId, signal),
    enabled: open && Boolean(screenName),
    retry: false,
    staleTime: 0,
  });

  const cleanupMutation = useMutation({
    mutationFn: cleanupUserData,
    onSuccess: (result) => {
      void queryClient.invalidateQueries({ queryKey: tweetsFeedQueryRoot });
      void queryClient.invalidateQueries({ queryKey: tweetsQueryKey });
      void queryClient.invalidateQueries({ queryKey: tweetAuthorsQueryKey });
      void queryClient.invalidateQueries({ queryKey: libraryDownloadsQueryRoot });
      void queryClient.invalidateQueries({ queryKey: libraryUsersQueryRoot });
      void queryClient.invalidateQueries({ queryKey: maintenanceStatsQueryRoot });
      void queryClient.invalidateQueries({ queryKey: archivedUsersQueryRoot });
      toast.success({
        message: t("已清理 @{{value0}} 的全部数据", { value0: result.screenName }),
        description: t("删除 {{value0}} 条推文、{{value1}} 条媒体记录，释放 {{value2}}", {
          value0: result.deletedTweets,
          value1: result.deletedDownloads,
          value2: formatBytes(result.reclaimedBytes),
        }),
      });
      onCleaned?.(result);
      onClose();
    },
    onError: (error) => {
      if (error instanceof ApiError && error.status === 409) {
        void previewQuery.refetch();
      }
      const message = getErrorMessage(error);
      setSubmitError(message);
      toast.error({ message: t("清理失败"), description: message });
    },
  });
  const cleanupReset = cleanupMutation.reset;

  useEffect(() => {
    if (!open) return;
    setDeleteFiles(true);
    setResetSync(true);
    setSubmitError("");
    cleanupReset();
  }, [open, targetKey, cleanupReset]);

  const preview = previewQuery.data;
  const activeJobs = Array.isArray(preview?.activeJobs) ? preview.activeJobs : [];
  const matchedSchedules = Array.isArray(preview?.matchedSchedules) ? preview.matchedSchedules : [];
  const noData = Boolean(preview) && !hasCleanupData(preview!);
  const pending = cleanupMutation.isPending;

  const close = () => {
    if (pending) return;
    onClose();
  };

  const handleConfirm = () => {
    if (!preview || pending || activeJobs.length > 0 || noData) return;
    setSubmitError("");
    cleanupMutation.mutate({
      user: preview.screenName || screenName,
      userId: preview.userId || userId || undefined,
      deleteFiles,
      resetSync,
    });
  };

  const canSubmit = Boolean(preview) && !previewQuery.isLoading && !previewQuery.isError && activeJobs.length === 0 && !noData && !pending;

  return (
    <Modal
      open={open}
      onClose={close}
      title={t("清理 @{{value0}}", { value0: screenName })}
      width="min(94vw, 560px)"
      footer={
        <div className="flex justify-end gap-2">
          <Button type="tertiary" disabled={pending} onClick={close}>{t("取消")}</Button>
          <Button theme="solid" type="danger" loading={pending} disabled={!canSubmit} onClick={handleConfirm}>
            {t("确认清理")}
          </Button>
        </div>
      }
    >
      <div className="space-y-4 text-sm">
        {previewQuery.isLoading ? (
          <div className="space-y-3" aria-label={t("加载中")}>
            <Skeleton className="h-16 w-full rounded" />
            <Skeleton className="h-24 w-full rounded" />
            <Skeleton className="h-10 w-full rounded" />
          </div>
        ) : previewQuery.isError ? (
          <Alert
            type="error"
            message={t("加载清理预览失败")}
            description={getErrorMessage(previewQuery.error)}
            action={
              <Button size="small" type="tertiary" loading={previewQuery.isFetching} onClick={() => void previewQuery.refetch()}>
                {t("重试")}
              </Button>
            }
          />
        ) : preview ? (
          <>
            <Card bodyStyle={{ padding: 12 }}>
              <div className="min-w-0">
                <div className="truncate text-sm font-semibold text-fg">{preview.displayName || preview.screenName}</div>
                <div className="truncate text-xs text-fg-muted">
                  @{preview.screenName}{preview.userId ? ` · ID ${preview.userId}` : ""}
                </div>
              </div>
              <div className="mt-3 grid grid-cols-2 gap-x-4 gap-y-3 sm:grid-cols-3">
                <PreviewStat label={t("归档推文")} value={preview.tweetCount} />
                <PreviewStat label={t("媒体文件")} value={preview.downloadCount} sub={t("本地 {{value0}}", { value0: preview.localFileCount })} />
                <PreviewStat label={t("下载记录")} value={preview.downloadRecords} />
                <PreviewStat label={t("孤儿文件")} value={preview.orphanFileCount} />
                <PreviewStat label={t("远端 S3 对象")} value={preview.remoteAssetCount} />
                <PreviewStat label={t("预计释放空间")} value={formatBytes(preview.estimatedBytes)} />
                <PreviewStat label={t("共享保留文件")} value={preview.sharedFileCount} />
                <PreviewStat label={t("待清理失败队列")} value={preview.failedTweetCount} />
              </div>
            </Card>

            {activeJobs.length > 0 && (
              <Alert
                type="error"
                message={t("存在正在运行的关联任务，暂时无法清理")}
                description={
                  <div className="space-y-1">
                    <div>{t("请等待以下任务完成，或前往任务中心取消后再试。")}</div>
                    <ul className="m-0 list-disc pl-5">
                      {activeJobs.map((job) => (
                        <li key={`${job.kind}-${job.id}`}>
                          {job.title || t("任务 #{{value0}}", { value0: job.id })} · {job.kind} #{job.id} · {job.status}
                        </li>
                      ))}
                    </ul>
                  </div>
                }
              />
            )}

            {matchedSchedules.length > 0 && (
              <Alert
                type="warning"
                message={t("该用户命中定时归档计划")}
                description={
                  <div className="space-y-1">
                    <div>{t("清理后（尤其是重置同步游标后）下次定时执行会重新归档该用户。")}</div>
                    <ul className="m-0 list-disc pl-5">
                      {matchedSchedules.map((schedule) => (
                        <li key={schedule.id}>
                          {schedule.name} · {schedule.enabled ? t("已启用") : t("已暂停")}
                        </li>
                      ))}
                    </ul>
                  </div>
                }
              />
            )}

            {noData && (
              <Alert
                type="warning"
                message={t("暂无可清理数据")}
                description={t("该用户没有可清理的推文、媒体、孤儿文件或同步状态。")}
              />
            )}

            <div className="space-y-2">
              <Checkbox
                checked={deleteFiles}
                disabled={pending}
                onChange={setDeleteFiles}
                label={t("同时删除本地、NAS 与 S3 物理文件")}
              />
              <p className="m-0 pl-6 text-xs leading-4 text-fg-muted">{t("包含孤儿文件与空目录，跨用户共享文件会自动保留。")}</p>
              <Checkbox
                checked={resetSync}
                disabled={pending}
                onChange={setResetSync}
                label={t("同时重置同步游标与失败队列")}
              />
              <p className="m-0 pl-6 text-xs leading-4 text-fg-muted">{t("清理后可重新全量归档该用户。")}</p>
            </div>

            {submitError && <Alert type="error" message={submitError} />}
          </>
        ) : null}
      </div>
    </Modal>
  );
}
