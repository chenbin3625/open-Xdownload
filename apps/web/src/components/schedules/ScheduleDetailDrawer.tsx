import React, { useEffect, useState } from "react";
import { Pencil, Play } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import Button from "@douyinfe/semi-ui/lib/es/button";
import {
  archiveScheduleQueryRoot,
  getArchiveScheduleRuns,
  type ArchiveSchedule,
  type ArchiveScheduleRun,
  type ArchiveScheduleRunJob,
  type ArchiveScheduleStats,
} from "../../lib/api";
import { t, useTranslation } from "../../lib/i18n";
import { AppPagination, formatDateTime, getErrorMessage, kindLabel } from "../common/CommonUI";
import { Tag, type Tone } from "../semi/data";
import { Alert, Empty, ListSkeleton } from "../semi/feedback";
import { Drawer } from "../semi/overlays";
import { formatScheduleFrequency, runStatusLabel } from "./scheduleUtils";

const DEFAULT_RUN_PAGE_SIZE = 10;

const scheduleRunStatusMeta: Record<string, { label: string; tone: Tone }> = {
  running: { label: "执行中", tone: "brand" },
  success: { label: "成功", tone: "success" },
  failed: { label: "失败", tone: "danger" },
  canceled: { label: "已取消", tone: "default" },
};

const scheduleJobStatusMeta: Record<string, { label: string; tone: Tone }> = {
  pending: { label: "排队中", tone: "default" },
  resolving: { label: "解析中", tone: "brand" },
  downloading: { label: "下载中", tone: "brand" },
  completed: { label: "已完成", tone: "success" },
  completed_with_errors: { label: "部分失败", tone: "warning" },
  failed: { label: "失败", tone: "danger" },
  canceled: { label: "已取消", tone: "default" },
};

function ScheduleStatsSummary({ stats }: { stats?: ArchiveScheduleStats }) {
  useTranslation();
  if (!stats) return null;
  return (
    <div className="schedule-stats" aria-label={t("历史统计")}>
      <span className="schedule-stat-metric">{t("累计执行")} <strong>{stats.runs}</strong></span>
      <span className="schedule-stat-metric">{t("成功")} <strong>{stats.successRuns}</strong></span>
      <span className="schedule-stat-metric">{t("失败")} <strong>{stats.failedRuns}</strong></span>
      {stats.canceledRuns > 0 && <span className="schedule-stat-metric">{t("已取消")} <strong>{stats.canceledRuns}</strong></span>}
      <span className="schedule-stat-value">{t("推文 {{value0}}", { value0: stats.tweets })}</span>
      <span className="schedule-stat-value">{t("媒体 {{value0}}", { value0: stats.media })}</span>
    </div>
  );
}

function ArchiveScheduleRunJobRow({ job }: { job: ArchiveScheduleRunJob }) {
  useTranslation();
  const meta = scheduleJobStatusMeta[job.status] ?? { label: job.status, tone: "default" as Tone };
  const detail = job.error || job.message;
  return (
    <div className="schedule-run-job">
      <div className="schedule-run-job-main flex flex-wrap items-center gap-2 text-xs">
        <a href={`/tasks?q=${job.jobId}`} className="schedule-run-job-id text-brand-600 tabular-nums">#{job.jobId}</a>
        <Tag size="sm">{kindLabel(job.kind)}</Tag>
        <span className="min-w-0 flex-1 truncate font-medium text-fg" title={job.title || job.input}>
          {job.title || job.input}
        </span>
        <Tag size="sm" tone={meta.tone}>{t(meta.label)}</Tag>
        <span className="tabular-nums text-fg-muted">
          {t("推文 {{value0}}", { value0: job.tweets })} · {t("媒体 {{value0}}", { value0: job.media })}
        </span>
      </div>
      {detail && <p className={`schedule-run-job-detail break-all text-xs ${job.error ? "text-danger" : "text-fg-subtle"}`}>{detail}</p>}
    </div>
  );
}

function ArchiveScheduleRunRow({ run }: { run: ArchiveScheduleRun }) {
  useTranslation();
  const meta = scheduleRunStatusMeta[run.status] ?? { label: run.status, tone: "default" as Tone };
  const counts = [
    `${t("任务数")} ${run.jobCount}`,
    `${t("成功")} ${run.successJobs}`,
  ];
  if (run.failedJobs > 0) counts.push(`${t("失败")} ${run.failedJobs}`);
  if (run.canceledJobs > 0) counts.push(`${t("已取消")} ${run.canceledJobs}`);
  return (
    <div className="schedule-run-row flex flex-col gap-2 border-b border-line py-3 last:border-b-0">
      <div className="schedule-run-head flex flex-wrap items-center gap-2 text-xs">
        <span className="schedule-run-time flex items-center gap-1 text-fg-muted tabular-nums">{formatDateTime(run.startedAt)}</span>
        <Tag size="sm" tone={run.trigger === "schedule" ? "info" : "default"}>
          {run.trigger === "schedule" ? t("定时触发") : t("手动触发")}
        </Tag>
        <Tag size="sm" tone={meta.tone}>{t(meta.label)}</Tag>
        <span className="schedule-run-counts text-fg-muted">{counts.join(" · ")}</span>
        <span className="tabular-nums text-fg-muted">
          {t("推文 {{value0}}", { value0: run.tweets })} · {t("媒体 {{value0}}", { value0: run.media })}
        </span>
      </div>
      {run.error && <p className="schedule-run-error m-0 break-all text-xs text-danger">{run.error}</p>}
      <div className="schedule-run-jobs flex flex-col gap-1.5 rounded-card bg-surface-muted p-2.5">
        {run.jobs.length === 0 ? (
          <span className="text-xs text-fg-muted">{t("没有任务明细")}</span>
        ) : run.jobs.map((job) => <ArchiveScheduleRunJobRow key={job.id} job={job} />)}
      </div>
    </div>
  );
}

export interface ScheduleDetailDrawerProps {
  detail?: ArchiveSchedule;
  timeZone: string;
  runPending: boolean;
  runningScheduleId?: number;
  editDisabled: boolean;
  onClose: () => void;
  onRun: (id: number) => void;
  onEdit: (schedule: ArchiveSchedule) => void;
}

export const ScheduleDetailDrawer = React.memo(function ScheduleDetailDrawer({
  detail,
  timeZone,
  runPending,
  runningScheduleId,
  editDisabled,
  onClose,
  onRun,
  onEdit,
}: ScheduleDetailDrawerProps) {
  useTranslation();
  const [runPage, setRunPage] = useState(1);
  const [runPageSize, setRunPageSize] = useState(DEFAULT_RUN_PAGE_SIZE);
  const detailId = detail?.id ?? null;

  useEffect(() => {
    setRunPage(1);
  }, [detailId]);

  const runsQuery = useQuery({
    queryKey: [...archiveScheduleQueryRoot, detailId, "runs", runPage, runPageSize],
    queryFn: ({ signal }) =>
      getArchiveScheduleRuns(detailId as number, { page: runPage, pageSize: runPageSize, signal }),
    enabled: Boolean(detail),
    staleTime: 10_000,
    refetchInterval: (query) =>
      query.state.data?.items.some((run) => run.status === "running") ? 5_000 : false,
  });

  const detailRunStatus = runStatusLabel(detail?.lastRunStatus);

  return (
    <Drawer
      open={Boolean(detail)}
      onClose={onClose}
      title={detail?.name}
      width="36rem"
      className="schedule-detail-drawer"
    >
      {detail && (
        <div className="schedule-detail-content">
          <div className="schedule-detail-tags">
            <Tag tone={detail.enabled ? "success" : "default"}>
              {detail.enabled ? t("已启用") : t("已暂停")}
            </Tag>
            <Tag>{formatScheduleFrequency(detail)}</Tag>
            {detailRunStatus && <Tag tone={detailRunStatus.tone}>{detailRunStatus.label}</Tag>}
          </div>
          <dl className="schedule-detail-meta">
            <dt>{t("下次运行")}</dt>
            <dd>{detail.enabled ? formatDateTime(detail.nextRunAt) : "—"}</dd>
            <dt>{t("上次运行")}</dt>
            <dd>{detail.lastRunAt ? formatDateTime(detail.lastRunAt) : t("从未")}</dd>
            <dt>{t("时区")}</dt>
            <dd>{detail.timezone || timeZone}</dd>
            {detail.lastRunMessage && (
              <>
                <dt>{t("执行摘要")}</dt>
                <dd className={detail.lastRunStatus === "failed" ? "text-danger" : undefined}>{detail.lastRunMessage}</dd>
              </>
            )}
          </dl>
          <section className="schedule-runs-section">
            <div className="schedule-section-head flex items-center justify-between gap-2">
              <h2 className="schedule-detail-heading text-sm font-semibold text-fg">{t("历史统计")}</h2>
            </div>
            <ScheduleStatsSummary stats={runsQuery.data?.stats ?? detail.stats} />
            <h3 className="schedule-detail-heading schedule-runs-heading mt-4 text-sm font-semibold text-fg">{t("执行记录")}</h3>
            {runsQuery.isLoading ? (
              <ListSkeleton rows={3} avatar={false} />
            ) : runsQuery.isError ? (
              <Alert
                type="error"
                message={t("执行记录加载失败")}
                description={getErrorMessage(runsQuery.error)}
                action={<Button type="tertiary" onClick={() => void runsQuery.refetch()}>{t("重试")}</Button>}
              />
            ) : !runsQuery.data?.items.length ? (
              <Empty description={t("暂无执行记录")} />
            ) : (
              <div className="schedule-run-list">
                {runsQuery.data.items.map((run) => (
                  <ArchiveScheduleRunRow key={run.id} run={run} />
                ))}
              </div>
            )}
            {runsQuery.data && (runsQuery.data.total > DEFAULT_RUN_PAGE_SIZE || runPageSize !== DEFAULT_RUN_PAGE_SIZE) && (
              <AppPagination
                current={runPage}
                pageSize={runPageSize}
                itemName={t("次执行")}
                total={runsQuery.data.total}
                onChange={(nextPage, nextPageSize) => {
                  if (nextPageSize !== runPageSize) {
                    setRunPageSize(nextPageSize);
                    setRunPage(1);
                  } else {
                    setRunPage(nextPage);
                  }
                }}
              />
            )}
          </section>
          <section className="schedule-detail-section">
            <h2 className="schedule-detail-heading text-sm font-semibold text-fg">
              {t("目标清单")} ({detail.items.length})
            </h2>
            <div className="schedule-detail-targets">
              {detail.items.map((item, index) => (
                <div key={`${item.kind}-${item.input}-${index}`} className="schedule-detail-target">
                  <div className="schedule-detail-target-input text-sm font-semibold text-fg break-all">
                    {item.input}
                  </div>
                  <div className="schedule-detail-target-tags flex flex-wrap gap-2 mt-2">
                    <Tag>{kindLabel(item.kind)}</Tag>
                    <Tag>
                      {item.archiveMode === "media"
                        ? t("archive.mediaOnly")
                        : item.archiveMode === "tweets"
                          ? t("archive.textOnly")
                          : t("archive.both")}
                    </Tag>
                    {item.backfill && <Tag>{t("archive.backfill")}</Tag>}
                  </div>
                </div>
              ))}
            </div>
          </section>
          {detail.lastJobIds?.length > 0 && (
            <div className="schedule-last-jobs">
              <h2 className="schedule-detail-heading text-sm font-semibold text-fg mb-2">
                {t("最近执行任务")}
              </h2>
              <a href="/tasks" className="schedule-last-jobs-link text-sm text-brand-600">
                {detail.lastJobIds.map((id) => `#${id}`).join(", ")} →
              </a>
            </div>
          )}
          <div className="schedule-detail-actions flex flex-wrap items-center gap-2 border-t border-line pt-3">
            <Button
              theme="solid"
              icon={<Play size={16} />}
              disabled={runPending}
              loading={runPending && runningScheduleId === detail.id}
              onClick={() => onRun(detail.id)}
            >
              {t("立即执行")}
            </Button>
            <Button
              type="tertiary"
              icon={<Pencil size={16} />}
              disabled={editDisabled}
              onClick={() => onEdit(detail)}
            >
              {t("编辑计划")}
            </Button>
          </div>
        </div>
      )}
    </Drawer>
  );
});
