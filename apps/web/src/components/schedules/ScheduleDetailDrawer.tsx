import React, { useEffect, useState } from "react";
import {
  AlertCircle,
  CalendarClock,
  Clock,
  ExternalLink,
  Filter,
  Globe,
  Pencil,
  Play,
  RefreshCw,
  Timer,
} from "lucide-react";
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
import { handleSPALinkClick } from "../../lib/navigation";
import { AppPagination, formatDateTime, getErrorMessage, JobKindIcon, kindLabel } from "../common/CommonUI";
import { Tag, type Tone } from "../semi/data";
import { Alert, Empty, ListSkeleton } from "../semi/feedback";
import { Drawer, Tooltip } from "../semi/overlays";
import {
  countActiveFilterRules,
  formatRelativeScheduleTime,
  formatRunDuration,
  formatScheduleFrequency,
  runStatusLabel,
} from "./scheduleUtils";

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
  const successRate = stats.runs > 0 ? Math.round((stats.successRuns / stats.runs) * 100) : null;
  return (
    <div className="schedule-stats-panel" aria-label={t("历史统计")}>
      <div className="schedule-stats-grid">
        <div className="schedule-stat-tile">
          <span className="schedule-stat-tile-label">{t("累计执行")}</span>
          <strong className="schedule-stat-tile-num tabular-nums">{stats.runs}</strong>
        </div>
        <div className="schedule-stat-tile is-success">
          <span className="schedule-stat-tile-label">{t("成功")}</span>
          <strong className="schedule-stat-tile-num tabular-nums">{stats.successRuns}</strong>
        </div>
        <div className={`schedule-stat-tile ${stats.failedRuns > 0 ? "is-danger" : ""}`}>
          <span className="schedule-stat-tile-label">{t("失败")}</span>
          <strong className="schedule-stat-tile-num tabular-nums">{stats.failedRuns}</strong>
        </div>
        {stats.canceledRuns > 0 && (
          <div className="schedule-stat-tile">
            <span className="schedule-stat-tile-label">{t("已取消")}</span>
            <strong className="schedule-stat-tile-num tabular-nums">{stats.canceledRuns}</strong>
          </div>
        )}
      </div>
      <div className="schedule-stats-footer">
        <div className="schedule-stats-output">
          <span className="schedule-stat-pill tabular-nums">{t("推文 {{value0}}", { value0: stats.tweets })}</span>
          <span className="schedule-stat-pill tabular-nums">{t("媒体 {{value0}}", { value0: stats.media })}</span>
        </div>
        {successRate !== null && (
          <div className="schedule-success-rate">
            <span className="tabular-nums">{t("成功率 {{value0}}%", { value0: successRate })}</span>
            <div className="schedule-success-bar" aria-hidden="true">
              <div className="schedule-success-bar-fill" style={{ width: `${successRate}%` }} />
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

function ArchiveScheduleRunJobRow({ job }: { job: ArchiveScheduleRunJob }) {
  useTranslation();
  const meta = scheduleJobStatusMeta[job.status] ?? { label: job.status, tone: "default" as Tone };
  const detail = job.error || job.message;
  return (
    <div className={`schedule-run-job ${job.error ? "is-error" : ""}`}>
      <div className="schedule-run-job-main">
        <a
          href={`/tasks?q=${job.jobId}`}
          className="schedule-run-job-id text-brand-600 tabular-nums"
          onClick={handleSPALinkClick(`/tasks?q=${job.jobId}`)}
        >
          #{job.jobId}
        </a>
        <span className="schedule-run-job-kind">
          <JobKindIcon kind={job.kind} className="text-fg-muted" />
          <Tag size="sm">{kindLabel(job.kind)}</Tag>
        </span>
        <span className="min-w-0 flex-1 truncate font-medium text-fg" title={job.title || job.input}>
          {job.title || job.input}
        </span>
        <Tag size="sm" tone={meta.tone}>{t(meta.label)}</Tag>
        <span className="schedule-run-job-metrics tabular-nums">
          {t("推文 {{value0}}", { value0: job.tweets })} · {t("媒体 {{value0}}", { value0: job.media })}
        </span>
      </div>
      {detail && (
        <p className={`schedule-run-job-detail break-all text-xs ${job.error ? "text-danger" : "text-fg-subtle"}`}>
          {detail}
        </p>
      )}
    </div>
  );
}

function ArchiveScheduleRunRow({ run }: { run: ArchiveScheduleRun }) {
  useTranslation();
  const meta = scheduleRunStatusMeta[run.status] ?? { label: run.status, tone: "default" as Tone };
  const duration = formatRunDuration(run.startedAt, run.finishedAt);
  const counts = [
    `${t("任务数")} ${run.jobCount}`,
    `${t("成功")} ${run.successJobs}`,
  ];
  if (run.failedJobs > 0) counts.push(`${t("失败")} ${run.failedJobs}`);
  if (run.canceledJobs > 0) counts.push(`${t("已取消")} ${run.canceledJobs}`);

  const dotState =
    run.status === "running"
      ? "is-running"
      : run.status === "success"
        ? "is-success"
        : run.status === "failed"
          ? "is-failed"
          : "is-canceled";

  return (
    <div className="schedule-run-item">
      <span className={`schedule-run-dot ${dotState}`} aria-hidden="true" />
      <div className="schedule-run-card">
        <div className="schedule-run-head">
          <span className="schedule-run-time tabular-nums">{formatDateTime(run.startedAt)}</span>
          {duration && (
            <span className="schedule-run-duration tabular-nums" title={t("耗时 {{value0}}", { value0: duration })}>
              <Timer size={12} aria-hidden="true" />
              <span>{duration}</span>
            </span>
          )}
          <Tag size="sm" tone={run.trigger === "schedule" ? "info" : "default"}>
            {run.trigger === "schedule" ? t("定时触发") : t("手动触发")}
          </Tag>
          <Tag size="sm" tone={meta.tone}>{t(meta.label)}</Tag>
        </div>
        <div className="schedule-run-submeta tabular-nums">
          <span>{counts.join(" · ")}</span>
          <span>
            {t("推文 {{value0}}", { value0: run.tweets })} · {t("媒体 {{value0}}", { value0: run.media })}
          </span>
        </div>
        {run.error && (
          <div className="schedule-error-inline" role="status">
            <AlertCircle size={13} className="shrink-0" aria-hidden="true" />
            <span>{run.error}</span>
          </div>
        )}
        <div className="schedule-run-jobs">
          {run.jobs.length === 0 ? (
            <span className="text-xs text-fg-muted">{t("没有任务明细")}</span>
          ) : (
            run.jobs.map((job) => <ArchiveScheduleRunJobRow key={job.id} job={job} />)
          )}
        </div>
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
  timeZone: _timeZone,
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
  const relativeNext = detail?.enabled ? formatRelativeScheduleTime(detail.nextRunAt) : null;
  const heroTone = detail
    ? detail.lastRunStatus === "failed"
      ? "is-failed"
      : detail.enabled
        ? "is-enabled"
        : "is-paused"
    : "";

  return (
    <Drawer
      open={Boolean(detail)}
      onClose={onClose}
      title={detail?.name}
      width="38rem"
      className="schedule-detail-drawer"
    >
      {detail && (
        <div className="schedule-detail-content">
          <div className={`schedule-detail-hero ${heroTone}`}>
            <div className="schedule-detail-hero-top">
              <div className="schedule-detail-tags">
                <Tag tone={detail.enabled ? "success" : "default"}>
                  {detail.enabled ? t("已启用") : t("已暂停")}
                </Tag>
                <Tag icon={<Clock size={12} aria-hidden="true" />}>
                  {formatScheduleFrequency(detail)}
                </Tag>
                {detailRunStatus && <Tag tone={detailRunStatus.tone}>{detailRunStatus.label}</Tag>}
              </div>
              <div className="schedule-detail-actions">
                <Button
                  theme="solid"
                  size="small"
                  icon={<Play size={14} />}
                  disabled={runPending}
                  loading={runPending && runningScheduleId === detail.id}
                  onClick={() => onRun(detail.id)}
                >
                  {t("立即执行")}
                </Button>
                <Button
                  type="tertiary"
                  size="small"
                  icon={<Pencil size={14} />}
                  disabled={editDisabled}
                  onClick={() => onEdit(detail)}
                >
                  {t("编辑计划")}
                </Button>
              </div>
            </div>

            <dl className="schedule-detail-meta-grid">
              <div className="schedule-detail-meta-item">
                <dt>
                  <CalendarClock size={13} aria-hidden="true" />
                  <span>{t("下次运行")}</span>
                </dt>
                <dd className="tabular-nums">
                  {detail.enabled ? (
                    <>
                      <span>{detail.nextRunAt ? formatDateTime(detail.nextRunAt) : t("计算中")}</span>
                      {relativeNext && <span className="schedule-next-relative">{relativeNext}</span>}
                    </>
                  ) : (
                    <span className="text-fg-muted">—</span>
                  )}
                </dd>
              </div>
              <div className="schedule-detail-meta-item">
                <dt>
                  <Clock size={13} aria-hidden="true" />
                  <span>{t("上次运行")}</span>
                </dt>
                <dd className="tabular-nums">
                  {detail.lastRunAt ? formatDateTime(detail.lastRunAt) : t("从未")}
                </dd>
              </div>
              <div className="schedule-detail-meta-item">
                <dt>
                  <Globe size={13} aria-hidden="true" />
                  <span>{t("时区")}</span>
                </dt>
                <dd>{detail.timezone || "UTC"}</dd>
              </div>
            </dl>

            {detail.lastRunMessage && (
              <div
                className={`schedule-detail-summary-note ${detail.lastRunStatus === "failed" ? "is-failed" : ""}`}
              >
                {detail.lastRunStatus === "failed" && <AlertCircle size={14} className="shrink-0" aria-hidden="true" />}
                <div className="min-w-0 flex-1">
                  <span className="schedule-detail-summary-label">{t("执行摘要")}: </span>
                  <span className="break-all">{detail.lastRunMessage}</span>
                </div>
              </div>
            )}
          </div>

          <section className="schedule-detail-section">
            <div className="schedule-section-head">
              <h2 className="schedule-detail-heading text-sm font-semibold text-fg">
                {t("目标清单")}
              </h2>
              <Tag size="sm" className="tabular-nums">{detail.items.length}</Tag>
            </div>
            <div className="schedule-detail-targets">
              {detail.items.map((item, index) => {
                const filterCount = countActiveFilterRules(item.filter);
                return (
                  <div key={`${item.kind}-${item.input}-${index}`} className="schedule-detail-target">
                    <div className="schedule-detail-target-top">
                      <span className="schedule-detail-target-icon" aria-hidden="true">
                        <JobKindIcon kind={item.kind} />
                      </span>
                      <div className="min-w-0 flex-1">
                        <div className="schedule-detail-target-input text-sm font-semibold text-fg break-all">
                          {item.input}
                        </div>
                        {item.title && item.title !== item.input && (
                          <div className="truncate text-xs text-fg-muted">{item.title}</div>
                        )}
                      </div>
                    </div>
                    <div className="schedule-detail-target-tags">
                      <Tag size="sm">{kindLabel(item.kind)}</Tag>
                      <Tag size="sm">
                        {item.archiveMode === "media"
                          ? t("archive.mediaOnly")
                          : item.archiveMode === "tweets"
                            ? t("archive.textOnly")
                            : t("archive.both")}
                      </Tag>
                      {item.backfill && <Tag size="sm" tone="info">{t("archive.backfill")}</Tag>}
                      {filterCount > 0 && (
                        <Tag size="sm" tone="warning" icon={<Filter size={11} aria-hidden="true" />}>
                          {t("过滤规则")} ({filterCount})
                        </Tag>
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          </section>

          <section className="schedule-runs-section">
            <div className="schedule-section-head">
              <h2 className="schedule-detail-heading text-sm font-semibold text-fg">{t("历史统计")}</h2>
            </div>
            <ScheduleStatsSummary stats={runsQuery.data?.stats ?? detail.stats} />

            <div className="schedule-section-head mt-2">
              <div className="flex items-center gap-2">
                <h3 className="schedule-detail-heading text-sm font-semibold text-fg">{t("执行记录")}</h3>
                {runsQuery.data && runsQuery.data.total > 0 && (
                  <Tag size="sm" className="tabular-nums">{runsQuery.data.total}</Tag>
                )}
              </div>
              <Tooltip content={t("刷新执行记录")}>
                <Button
                  size="small"
                  theme="borderless"
                  type="tertiary"
                  icon={<RefreshCw size={14} className={runsQuery.isFetching ? "schedule-spin" : undefined} />}
                  aria-label={t("刷新执行记录")}
                  onClick={() => void runsQuery.refetch()}
                />
              </Tooltip>
            </div>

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
              <div className="schedule-run-timeline">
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

          {detail.lastJobIds?.length > 0 && (
            <div className="schedule-last-jobs">
              <h2 className="schedule-detail-heading text-sm font-semibold text-fg">
                {t("最近执行任务")}
              </h2>
              <a href="/tasks" className="schedule-last-jobs-link" onClick={handleSPALinkClick("/tasks")}>
                <span className="tabular-nums">{detail.lastJobIds.map((id) => `#${id}`).join(", ")}</span>
                <ExternalLink size={13} aria-hidden="true" />
              </a>
            </div>
          )}
        </div>
      )}
    </Drawer>
  );
});
