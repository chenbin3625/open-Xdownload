import { t, useTranslation } from "../../lib/i18n";
import { AlertTriangle, Download, History, X } from "lucide-react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import {
  getJobArchiveRuns,
  getJobArchiveUserHistory,
  jobArchiveRunsQueryRoot,
  type ArchiveRunShow,
  type ArchiveRunStatus,
  type ArchiveUserRun,
  type Job,
} from "../../lib/api";
import { cn } from "../../lib/cn";
import { formatDateTime, getErrorMessage } from "../../lib/format";
import { isJobTerminal } from "../../lib/jobStatus";
import { handleSPALinkClick } from "../../lib/navigation";
import { useDebouncedValue } from "../../lib/useDebouncedValue";
import { AppPagination, LoadingSurface } from "../common/CommonUI";
import { Select } from "../semi/controls";
import { Tag, type Tone } from "../semi/data";
import { Alert, Empty, ListSkeleton, Spinner } from "../semi/feedback";
import { Input } from "../semi/field";

export function jobTracksArchiveRuns(job: Pick<Job, "kind">) {
  return job.kind === "user" || job.kind === "following";
}

const statusMeta: Record<ArchiveRunStatus, { label: string; tone: Tone }> = {
  running: { label: "进行中", tone: "brand" },
  completed: { label: "已完成", tone: "success" },
  partial: { label: "部分失败", tone: "warning" },
  failed: { label: "失败", tone: "danger" },
  unchanged: { label: "无新内容", tone: "neutral" },
  skipped: { label: "已跳过", tone: "neutral" },
  suspended: { label: "已封禁", tone: "danger" },
};

const phaseMeta: Record<string, { label: string; tone: Tone }> = {
  queued: { label: "排队中", tone: "default" },
  fetching_tweets: { label: "推文获取中", tone: "brand" },
  tweets_done: { label: "推文获取完成，等待媒体采集", tone: "info" },
  downloading_media: { label: "推文结束，媒体采集中", tone: "brand" },
  completed: { label: "已完成", tone: "success" },
};

const stageMeta: Record<string, { label: string; tone: Tone }> = {
  pending: { label: "待处理", tone: "default" },
  queued: { label: "排队中", tone: "info" },
  running: { label: "进行中", tone: "brand" },
  completed: { label: "已完成", tone: "success" },
  partial: { label: "部分完成", tone: "warning" },
  failed: { label: "失败", tone: "danger" },
  skipped: { label: "已跳过", tone: "neutral" },
  not_requested: { label: "未请求", tone: "default" },
};

function StageTag({ name, stage }: { name: string; stage?: string }) {
  useTranslation();
  if (!stage) return null;
  const meta = stageMeta[stage];
  return <Tag tone={meta?.tone ?? "default"} size="sm">{t("{{value0}}：{{value1}}", { value0: name, value1: t(meta?.label ?? stage) })}</Tag>;
}

function collected(run: Pick<ArchiveUserRun, "tweets" | "media" | "existing">) {
  return run.tweets + run.media + run.existing;
}

function countText(run: Pick<ArchiveUserRun, "pipeline" | "tweets" | "media" | "existing">) {
  const parts = run.pipeline === "tweets"
    ? [t("推文 {{value0}}", { value0: run.tweets }), t("媒体 {{value0}}", { value0: run.media })]
    : [t("媒体 {{value0}}", { value0: run.media })];
  if (run.existing > 0) parts.push(t("已存在 {{value0}}", { value0: run.existing }));
  return parts.join(" · ");
}

function runModeLabel(run: ArchiveUserRun) {
  if (run.incremental) return t("增量");
  return run.prior ? t("全量") : t("首次");
}

function FirstArchiveTag({ run }: { run: ArchiveUserRun }) {
  useTranslation();
  if (run.first) {
    if (collected(run.first) === 0) {
      return <Tag tone="danger" size="sm" icon={<AlertTriangle className="size-3" />}>{t("首次采集为 0")}</Tag>;
    }
    return <Tag tone="success" size="sm">{t("首次 {{value0}}", { value0: countText({ ...run.first, pipeline: run.pipeline }) })}</Tag>;
  }
  if (run.prior) return <Tag tone="default" size="sm">{t("首次已完成（无采集记录）")}</Tag>;
  return <Tag tone="warning" size="sm">{t("首次未完成")}</Tag>;
}

function ArchiveUserHistory({ jobId, userId }: { jobId: number; userId: string }) {
  useTranslation();
  const query = useQuery({
    queryKey: [...jobArchiveRunsQueryRoot, jobId, "history", userId],
    queryFn: ({ signal }) => getJobArchiveUserHistory(jobId, userId, signal),
    staleTime: 30_000,
  });
  if (query.isLoading) return <div className="py-2"><Spinner className="size-4" /></div>;
  if (query.isError) return <Alert type="error" message={t("读取归档历史失败")} description={getErrorMessage(query.error)} />;
  const items = query.data?.items ?? [];
  if (items.length === 0) return <p className="text-xs text-fg-muted">{t("暂无归档历史")}</p>;
  return (
    <ol className="archive-run-history" aria-label={t("归档历史")}>
      {items.map(item => {
        const tone = statusMeta[item.status]?.tone ?? "default";
        return (
          <li key={`${item.jobId}-${item.pipeline}-${item.startedAt}`} className="archive-run-history-item flex flex-wrap items-center gap-x-2.5 gap-y-1 text-xs">
            <span className={cn("archive-run-history-dot", `archive-run-history-dot--${tone}`)} aria-hidden="true" />
            <span className="tabular-nums text-fg-muted">{formatDateTime(item.finishedAt ?? item.startedAt)}</span>
            <Tag tone={item.incremental ? "info" : "default"} size="sm">{runModeLabel(item)}</Tag>
            <span className={cn("tabular-nums", collected(item) === 0 ? "font-semibold text-danger" : "font-medium text-fg")}>{countText(item)}</span>
            <Tag tone={tone} size="sm">{t(statusMeta[item.status]?.label ?? item.status)}</Tag>
            {item.jobId !== jobId && (
              <a
                href={`/tasks?q=${item.jobId}`}
                className="archive-run-history-job tabular-nums"
                onClick={handleSPALinkClick(`/tasks?q=${item.jobId}`)}
              >
                #{item.jobId}
              </a>
            )}
            {item.error && <span className="min-w-0 break-all text-fg-subtle">{item.error}</span>}
          </li>
        );
      })}
    </ol>
  );
}

function ArchiveRunRow({ run, jobId }: { run: ArchiveUserRun; jobId: number }) {
  useTranslation();
  const [open, setOpen] = useState(false);
  const meta = statusMeta[run.status];
  const handle = run.screenName ? `@${run.screenName}` : run.userId;
  const zeroThisRun = run.status !== "running" && run.status !== "unchanged" && run.status !== "skipped" && run.status !== "suspended" && collected(run) === 0;
  return (
    <div className="archive-run-row">
      <div className="archive-run-head">
        <div className="archive-run-identity">
          <span className="archive-run-handle" title={run.name || handle}>{handle}</span>
          {run.name && <span className="archive-run-name" title={run.name}>{run.name}</span>}
          <FirstArchiveTag run={run} />
        </div>
        <div className="archive-run-actions">
          {run.phase && run.phase !== "completed" && <Tag tone={phaseMeta[run.phase]?.tone ?? "default"} size="sm">{t(phaseMeta[run.phase]?.label ?? run.phase)}</Tag>}
          <StageTag name={t("推文阶段")} stage={run.tweetStage} />
          <StageTag name={t("媒体阶段")} stage={run.mediaStage} />
          <Tag tone={run.incremental ? "info" : "default"} size="sm">{runModeLabel(run)}</Tag>
          <Tag tone={meta?.tone ?? "default"} size="sm">{t(meta?.label ?? run.status)}</Tag>
          <Button
            theme="borderless"
            type="tertiary"
            size="small"
            icon={<History className="size-4" />}
            aria-expanded={open}
            onClick={() => setOpen(value => !value)}
          >
            {open ? t("收起历史") : t("归档历史")}
          </Button>
        </div>
      </div>
      <div className="archive-run-meta">
        <span className={zeroThisRun ? "archive-run-count archive-run-count-zero" : "archive-run-count"}>{countText(run)}</span>
        <span className="archive-run-time">{formatDateTime(run.finishedAt ?? run.startedAt)}</span>
      </div>
      {run.error && <p className="archive-run-error">{run.error}</p>}
      {open && <ArchiveUserHistory jobId={jobId} userId={run.userId} />}
    </div>
  );
}

export function ArchiveRunsPanel({ job }: { job: Job }) {
  return <ArchiveRunsPanelContent key={job.id} job={job} />;
}

function ArchiveRunsPanelContent({ job }: { job: Job }) {
  useTranslation();
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [show, setShow] = useState<ArchiveRunShow>("all");
  const [search, setSearch] = useState("");
  const debouncedSearch = useDebouncedValue(search, 300);
  const active = !isJobTerminal(job.status);
  const query = useQuery({
    queryKey: [...jobArchiveRunsQueryRoot, job.id, page, pageSize, show, debouncedSearch],
    queryFn: ({ signal }) => getJobArchiveRuns(job.id, { page, pageSize, show, search: debouncedSearch, signal }),
    placeholderData: keepPreviousData,
    staleTime: active ? 0 : 60_000,
    refetchInterval: active ? 5_000 : false,
  });
  const prevActiveRef = useRef(active);
  useEffect(() => {
    const wasActive = prevActiveRef.current;
    prevActiveRef.current = active;
    if (wasActive && !active) {
      void query.refetch();
    }
  }, [active, query.refetch]);
  const summary = query.data?.summary;
  const items = query.data?.items ?? [];
  const total = query.data?.total ?? 0;
  useEffect(() => {
    if (!query.data || query.isPlaceholderData) return;
    const maxPage = Math.max(1, Math.ceil(total / pageSize));
    if (page > maxPage) {
      setPage(maxPage);
    }
  }, [page, pageSize, total, query.data, query.isPlaceholderData]);
  const showTweets = job.archiveMode !== "media" || (summary?.tweets ?? 0) > 0;
  const changeShow = (value: ArchiveRunShow) => { setShow(value); setPage(1); };

  const hasFilter = show !== "all" || search.trim() !== "";
  const clearFilters = () => { setSearch(""); setShow("all"); setPage(1); };

  if (query.isLoading) return <ListSkeleton rows={4} avatar={false} />;
  if (query.isError && !query.data) {
    return <Alert type="error" message={t("读取目标用户记录失败")} description={getErrorMessage(query.error)} action={<Button type="tertiary" onClick={() => void query.refetch()}>{t("重试")}</Button>} />;
  }
  if (!summary || summary.users === 0) {
    return <Empty className="task-detail-empty" description={active ? t("任务开始归档用户后，这里会显示每个用户的采集情况") : t("该任务没有逐用户采集记录（早于此功能的任务不会补录）")} />;
  }
  return (
    <div className="archive-runs-panel">
      {query.isError && (
        <Alert
          type="error"
          message={t("读取目标用户记录失败")}
          description={getErrorMessage(query.error)}
          action={<Button type="tertiary" onClick={() => void query.refetch()}>{t("重试")}</Button>}
        />
      )}
      <div className="archive-runs-summary">
        <div className="archive-runs-summary-tags">
          <Tag tone="default" className="tabular-nums">{t("目标用户 {{value0}}", { value0: summary.users })}</Tag>
          <Tag tone="success" className="tabular-nums">{t("已完成首次 {{value0}}/{{value1}}", { value0: summary.firstDone, value1: summary.users })}</Tag>
          {summary.incremental > 0 && <Tag tone="info" className="tabular-nums">{t("本次增量 {{value0}}", { value0: summary.incremental })}</Tag>}
          {summary.firstZero > 0 && <Tag tone="danger" className="tabular-nums">{t("首次为 0：{{value0}}", { value0: summary.firstZero })}</Tag>}
          {summary.failed > 0 && <Tag tone="warning" className="tabular-nums">{t("失败 {{value0}}", { value0: summary.failed })}</Tag>}
          {summary.running > 0 && <Tag tone="brand" className="tabular-nums">{t("进行中 {{value0}}", { value0: summary.running })}</Tag>}
        </div>
        <span className="archive-runs-collected">
          <Download className="size-3.5 shrink-0" aria-hidden="true" />
          <span>
            {t("本次采集：")}{showTweets ? `${t("推文 {{value0}}", { value0: summary.tweets })} · ` : ""}{t("媒体 {{value0}}", { value0: summary.media })}
            {summary.existing > 0 && ` · ${t("已存在 {{value0}}", { value0: summary.existing })}`}
          </span>
        </span>
      </div>
      {summary.firstZero > 0 && (
        <Alert
          type="warning"
          message={t("{{value0}} 个用户首次归档采集为 0", { value0: summary.firstZero })}
          description={t("可能是采集账号受限、目标为私密账号或屏蔽了本账号。请检查 X 账号状态后对这些用户重新归档。")}
          action={show !== "zero" ? <Button type="tertiary" onClick={() => changeShow("zero")}>{t("只看这些用户")}</Button> : undefined}
        />
      )}
      <div className="archive-runs-filters">
        <div className="archive-runs-search">
          <Input
            size="sm"
            value={search}
            allowClear
            placeholder={t("搜索用户名或 ID")}
            aria-label={t("搜索用户名或 ID")}
            onChange={event => { setSearch(event.target.value); setPage(1); }}
          />
        </div>
        <div className="archive-runs-select">
          <Select
            size="sm"
            ariaLabel={t("筛选目标用户")}
            value={show}
            onChange={value => changeShow(value as ArchiveRunShow)}
            options={[
              { value: "all", label: t("全部用户") },
              { value: "zero", label: t("首次采集为 0") },
              { value: "no_first", label: t("首次未完成") },
              { value: "failed", label: t("失败或封禁") },
            ]}
          />
        </div>
      </div>
      <LoadingSurface loading={query.isFetching && query.isPlaceholderData}>
        {items.length === 0 ? (
          <Empty className="task-detail-empty" description={t("没有匹配的用户")}>
            {hasFilter && (
              <Button size="small" type="tertiary" icon={<X className="size-3.5" />} onClick={clearFilters}>
                {t("清除筛选")}
              </Button>
            )}
          </Empty>
        ) : (
          <div className="archive-runs-list">
            {items.map(run => {
              const firstZero = Boolean(run.first && collected(run.first) === 0);
              const rowAccent =
                run.status === "failed" || run.status === "suspended" || firstZero
                  ? "danger"
                  : run.status === "partial"
                    ? "warning"
                    : run.status === "running"
                      ? "brand"
                      : run.status === "completed"
                        ? "success"
                        : "neutral";
              return (
                <div key={run.userId} className={cn("archive-run-item", `archive-run-item--${rowAccent}`)}>
                  <ArchiveRunRow run={run} jobId={job.id} />
                </div>
              );
            })}
          </div>
        )}
      </LoadingSurface>
      <AppPagination
        current={page}
        pageSize={pageSize}
        pageSizeOptions={[20, 50, 100]}
        itemName={t("个用户")}
        total={total}
        onChange={(nextPage, nextPageSize) => {
          if (nextPageSize !== pageSize) { setPageSize(nextPageSize); setPage(1); return; }
          setPage(nextPage);
        }}
      />
    </div>
  );
}
