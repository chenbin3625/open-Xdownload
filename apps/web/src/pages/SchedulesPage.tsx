import { t, useTranslation } from "../lib/i18n";
import {
  AlertCircle,
  CalendarClock,
  Clock,
  Globe,
  Pencil,
  Play,
  Plus,
  Search,
  Trash2,
  X,
} from "lucide-react";
import "../styles/schedules.css";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import React, { useEffect, useMemo, useState } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Input from "@douyinfe/semi-ui/lib/es/input";
import InputNumber from "@douyinfe/semi-ui/lib/es/inputNumber";
import Select from "@douyinfe/semi-ui/lib/es/select";
import RadioGroup from "@douyinfe/semi-ui/lib/es/radio/radioGroup";
import Switch from "@douyinfe/semi-ui/lib/es/switch";
import {
  archiveScheduleQueryRoot,
  cleanupArchiveScheduleRuns,
  deleteArchiveSchedule,
  getArchiveScheduleRuns,
  runArchiveSchedule,
  updateArchiveSchedule,
  type ArchiveFilter,
  type ArchiveSchedule,
  type ArchiveScheduleRun,
  type ArchiveScheduleRunJob,
  type ArchiveScheduleStats,
} from "../lib/api";
import {
  AppPagination,
  formatDateTime,
  formatIntervalMinutes,
  getErrorMessage,
  kindLabel,
  notifyError,
} from "../components/common/CommonUI";
import { invalidateWorkbenchQueries } from "../lib/useDashboardEvents";
import { Alert, Empty, ListSkeleton } from "../components/semi/feedback";
import { Checkbox, Field } from "../components/semi/controls";
import { Drawer, Modal, Popconfirm, Tooltip } from "../components/semi/overlays";
import { Tag, type Tone } from "../components/semi/data";
import { Table, type TableColumn } from "../components/semi/table";
import { toast } from "../components/semi/toast";
import { ArchiveFilterFields, cleanArchiveFilter } from "../components/common/ArchiveFilterFields";

type EditingSchedule = Omit<ArchiveSchedule, "intervalMinutes"> & {
  intervalMinutes: number | string;
  hadCron?: boolean;
  sharedFilter: ArchiveFilter | null;
  mixedFilters: boolean;
  applySharedFilter: boolean;
};

function editSchedule(schedule: ArchiveSchedule): EditingSchedule {
  const { items } = schedule;
  // 关注去重只在关注目标之间比较，媒体类型的选择顺序不影响规则。
  const skipFollowingOverlap = items.find((item) => item.kind === "following")?.filter?.skipFollowingOverlap;
  const sharedFilter = cleanArchiveFilter({ ...items[0]?.filter, skipFollowingOverlap });
  const rules = items.map(({ filter }) => JSON.stringify(cleanArchiveFilter({
    ...filter,
    mediaTypes: filter?.mediaTypes?.slice().sort(),
    skipFollowingOverlap: undefined,
  })));
  const mixedFilters = items.some((item, index) =>
    rules[index] !== rules[0] ||
    (item.kind === "following" && Boolean(item.filter?.skipFollowingOverlap) !== Boolean(skipFollowingOverlap)),
  );
  return {
    ...schedule,
    hadCron: Boolean(schedule.cronExpr),
    sharedFilter: sharedFilter ?? null,
    mixedFilters,
    applySharedFilter: !mixedFilters,
  };
}

function formatScheduleFrequency(schedule: Pick<ArchiveSchedule, "intervalMinutes" | "cronExpr" | "timezone">) {
  if (schedule.cronExpr?.trim()) {
    return schedule.timezone ? `${schedule.cronExpr} (${schedule.timezone})` : schedule.cronExpr;
  }
  return formatIntervalMinutes(schedule.intervalMinutes);
}

function parseIntervalMinutes(value: number | string): number {
  if (typeof value === "string") {
    if (value.trim() === "") return Number.NaN;
    return Number(value);
  }
  return value;
}

function isValidIntervalMinutes(value: number): boolean {
  return Number.isInteger(value) && value >= 5 && value <= 43200;
}

function localTimeZone() {
  try { return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC"; } catch { return "UTC"; }
}

function runStatusLabel(status: ArchiveSchedule["lastRunStatus"]) {
  if (status === "running") return { label: t("执行中"), tone: "brand" as const };
  if (status === "success") return { label: t("上轮成功"), tone: "success" as const };
  if (status === "failed") return { label: t("上轮失败"), tone: "danger" as const };
  if (status === "canceled") return { label: t("上轮已取消"), tone: "default" as const };
  return null;
}

const RUN_PAGE_SIZE = 10;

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

export interface SchedulesPageProps {
  schedules: ArchiveSchedule[];
  loading?: boolean;
  error?: string;
  onOpenCreateModal: () => void;
}

export function SchedulesPage({
  schedules,
  loading = false,
  error,
  onOpenCreateModal,
}: SchedulesPageProps) {
  useTranslation();
  const queryClient = useQueryClient();
  const [search, setSearch] = useState("");
  const [status, setStatus] = useState("all");
  const [detailId, setDetailId] = useState<number | null>(null);
  const [editing, setEditing] = useState<EditingSchedule | null>(null);
  const [lastRun, setLastRun] = useState<number[] | null>(null);
  const [runPage, setRunPage] = useState(1);
  const timeZone = useMemo(() => localTimeZone(), []);
  const detail = schedules.find((schedule) => schedule.id === detailId);
  const detailRunStatus = runStatusLabel(detail?.lastRunStatus);
  const detailStats = detail?.stats;

  useEffect(() => {
    setRunPage(1);
  }, [detailId]);

  const runsQuery = useQuery({
    queryKey: [...archiveScheduleQueryRoot, detailId, "runs", runPage],
    queryFn: ({ signal }) =>
      getArchiveScheduleRuns(detailId as number, { page: runPage, pageSize: RUN_PAGE_SIZE, signal }),
    enabled: detailId !== null,
    staleTime: 10_000,
    refetchInterval: (query) =>
      query.state.data?.items.some((run) => run.status === "running") ? 5_000 : false,
  });
  const cleanupRuns = useMutation({
    mutationFn: (id: number) => cleanupArchiveScheduleRuns(id),
    onSuccess: (result) => {
      setRunPage(1);
      void invalidateWorkbenchQueries(queryClient);
      void queryClient.invalidateQueries({ queryKey: [...archiveScheduleQueryRoot, detailId, "runs"] });
      toast.success({
        message: result.deletedRuns > 0
          ? t("已清理 {{value0}} 次执行记录、{{value1}} 条任务明细", {
            value0: result.deletedRuns,
            value1: result.deletedJobs,
          })
          : t("没有可清理的已完成记录"),
      });
    },
    onError: notifyError(t("清理失败")),
  });
  const editingInterval = editing ? parseIntervalMinutes(editing.intervalMinutes) : Number.NaN;
  const editingHasCron = Boolean(editing?.cronExpr?.trim());
  const editingIntervalValid = editingHasCron || isValidIntervalMinutes(editingInterval);
  const enabledCount = schedules.filter((schedule) => schedule.enabled).length;
  const pausedCount = schedules.length - enabledCount;
  const filtered = schedules.filter(
    (schedule) =>
      (status === "all" || schedule.enabled === (status === "enabled")) &&
      `${schedule.name} ${schedule.items.map((item) => item.input).join(" ")}`
        .toLowerCase()
        .includes(search.trim().toLowerCase()),
  );

  const toggle = useMutation({
    mutationFn: (schedule: ArchiveSchedule) =>
      updateArchiveSchedule(schedule.id, {
        name: schedule.name,
        intervalMinutes: schedule.intervalMinutes,
        ...(schedule.cronExpr ? { cronExpr: schedule.cronExpr, timezone: schedule.timezone } : {}),
        items: schedule.items,
        enabled: !schedule.enabled,
      }),
    onSuccess: () => {
      void invalidateWorkbenchQueries(queryClient);
    },
    onError: notifyError(t("更新失败")),
  });
  const save = useMutation({
    mutationFn: (schedule: EditingSchedule) => {
      const cronExpr = schedule.cronExpr?.trim() ?? "";
      const timezone = schedule.timezone?.trim() ?? "";
      const intervalMinutes = parseIntervalMinutes(schedule.intervalMinutes);
      if (!cronExpr && !isValidIntervalMinutes(intervalMinutes)) {
        throw new Error(t("调度频率需在 5 至 43200 分钟之间"));
      }
      const trimmedName = schedule.name.trim();
      const trimmedItems = schedule.items.flatMap((target) => {
        const item = schedule.applySharedFilter ? {
          ...target,
          filter: cleanArchiveFilter({
            ...schedule.sharedFilter,
            skipFollowingOverlap: target.kind === "following" && schedule.sharedFilter?.skipFollowingOverlap,
          }),
        } : target;
        const raw = item.input.trim();
        if (!raw) return [{ ...item, input: "" }];
        if (item.kind === "user" || item.kind === "list" || item.kind === "following") {
          const parts = raw.split(/[\s,，;；、]+/).map((part) => part.trim()).filter(Boolean);
          if (parts.length > 1) {
            return parts.map((part) => ({ ...item, input: part, title: undefined }));
          }
        }
        return [{ ...item, input: raw }];
      });
      if (!trimmedName || trimmedItems.length === 0 || trimmedItems.some((item) => !item.input)) {
        throw new Error(t("请填写完整的计划名称和目标"));
      }
      const effectiveInterval = isValidIntervalMinutes(intervalMinutes) ? intervalMinutes : 360;
      return updateArchiveSchedule(schedule.id, {
        name: trimmedName,
        intervalMinutes: effectiveInterval,
        ...(cronExpr || schedule.hadCron ? { cronExpr, ...(timezone ? { timezone } : {}) } : {}),
        enabled: schedule.enabled,
        items: trimmedItems,
      });
    },
    onSuccess: () => {
      setEditing(null);
      void invalidateWorkbenchQueries(queryClient);
      toast.success({ message: t("计划已更新") });
    },
    onError: notifyError(t("更新失败")),
  });
  const run = useMutation({
    mutationFn: runArchiveSchedule,
    onSuccess: (jobs) => {
      setLastRun(jobs.map((job) => job.id));
      void invalidateWorkbenchQueries(queryClient);
      toast.success({ message: t("计划运行已触发") });
    },
    onError: notifyError(t("执行失败")),
  });
  const remove = useMutation({
    mutationFn: deleteArchiveSchedule,
    onSuccess: () => {
      void invalidateWorkbenchQueries(queryClient);
      toast.success({ message: t("计划已删除") });
    },
    onError: notifyError(t("删除失败")),
  });

  const scheduleColumns: TableColumn<ArchiveSchedule>[] = [
    {
      key: "identity",
      title: t("计划 / 目标"),
      render: (schedule) => {
        const runStatus = runStatusLabel(schedule.lastRunStatus);
        return (
          <div className="flex min-w-0 flex-col gap-1">
            <div className="flex flex-wrap items-center gap-2">
              <Button theme="borderless" type="primary" className="h-auto p-0 font-semibold" onClick={() => setDetailId(schedule.id)}>
                {schedule.name}
              </Button>
              {runStatus && <Tag size="sm" tone={runStatus.tone}>{runStatus.label}</Tag>}
            </div>
            <div className="flex flex-wrap items-center gap-1.5 text-xs text-fg-muted">
              <span>{schedule.items.length} {t("个目标")}</span>
              {schedule.items.slice(0, 2).map((item, index) => (
                <Tag size="sm" key={`${item.kind}-${index}`} title={item.input}>{item.input}</Tag>
              ))}
              {schedule.items.length > 2 && <Tag size="sm">+{schedule.items.length - 2}</Tag>}
            </div>
            <div className="flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-fg-muted">
              <span>
                {t("上次: ")}
                {schedule.lastRunAt ? formatDateTime(schedule.lastRunAt) : t("从未")}
              </span>
              {schedule.stats && schedule.stats.runs > 0 && (
                <span>
                  {t("累计执行")} {schedule.stats.runs} · {t("推文 {{value0}}", { value0: schedule.stats.tweets })} · {t("媒体 {{value0}}", { value0: schedule.stats.media })}
                </span>
              )}
            </div>
            {schedule.lastRunStatus === "failed" && schedule.lastRunMessage && (
              <span className="flex items-center gap-1 break-all text-xs text-danger">
                <AlertCircle size={13} aria-hidden="true" />
                <span>{schedule.lastRunMessage}</span>
              </span>
            )}
          </div>
        );
      },
    },
    {
      key: "frequency",
      title: t("执行频率"),
      render: (schedule) => (
        <span className="inline-flex items-center gap-1.5 text-sm tabular-nums">
          <Clock size={14} className="shrink-0 text-fg-muted" aria-hidden="true" />
          <span>{formatScheduleFrequency(schedule)}</span>
        </span>
      ),
    },
    {
      key: "nextRun",
      title: t("下次运行"),
      render: (schedule) => (
        <time className="inline-flex items-center gap-1.5 text-sm tabular-nums" dateTime={schedule.nextRunAt}>
          <CalendarClock size={14} className="shrink-0 text-fg-muted" aria-hidden="true" />
          <span>
            {schedule.enabled
              ? schedule.nextRunAt
                ? formatDateTime(schedule.nextRunAt)
                : t("计算中")
              : "—"}
          </span>
        </time>
      ),
    },
    {
      key: "status",
      title: t("计划状态"),
      render: (schedule) => (
        <div className="flex items-center gap-2">
          <Switch
            size="small"
            checked={schedule.enabled}
            disabled={toggle.isPending || save.isPending}
            loading={toggle.isPending && toggle.variables?.id === schedule.id}
            onChange={() => toggle.mutate(schedule)}
            aria-label={t("切换计划 {{value0}} 状态", { value0: schedule.name })}
          />
          <span className="text-xs text-fg-muted">{schedule.enabled ? t("已启用") : t("已暂停")}</span>
        </div>
      ),
    },
    {
      key: "actions",
      title: t("操作"),
      render: (schedule) => (
        <div className="schedule-actions flex items-center gap-1">
          <Tooltip content={t("编辑计划")}>
            <Button
              theme="borderless"
              type="tertiary"
              icon={<Pencil size={16} />}
              aria-label={`${t("编辑计划")} ${schedule.name}`}
              disabled={toggle.isPending || save.isPending}
              onClick={() => setEditing(editSchedule(schedule))}
            />
          </Tooltip>
          <Button
            className="schedule-action-run"
            theme="borderless"
            type="tertiary"
            title={t("立即执行")}
            aria-label={`${t("立即执行")} ${schedule.name}`}
            disabled={run.isPending}
            aria-busy={run.isPending && run.variables === schedule.id}
            loading={run.isPending && run.variables === schedule.id}
            icon={<Play size={16} />}
            onClick={() => run.mutate(schedule.id)}
          />
          <Popconfirm
            title={t("删除定时计划")}
            description={t("确定删除计划 “{{value0}}”？已下载的媒体文件不受影响。", { value0: schedule.name })}
            onConfirm={() => { if (!remove.isPending) remove.mutate(schedule.id); }}
          >
            <Button
              theme="borderless"
              type="danger"
              icon={<Trash2 size={16} />}
              aria-label={t("删除计划")}
              title={t("删除计划")}
              disabled={remove.isPending}
              loading={remove.isPending && remove.variables === schedule.id}
            />
          </Popconfirm>
        </div>
      ),
    },
  ];

  return (
    <div className="workspace-page schedules-page">
      <div className="page-heading">
        <h1 className="page-title">{t("自动归档计划")}</h1>
        <Button
          theme="solid"
          icon={<Plus size={16} />}
          onClick={onOpenCreateModal}
        >
          {t("新建归档计划")}
        </Button>
      </div>
      <div className="schedule-summary flex flex-wrap items-center gap-3">
        <RadioGroup
          type="button"
          buttonSize="middle"
          value={status}
          aria-label={t("计划状态")}
          onChange={(event) => setStatus(String(event.target.value))}
          options={[
            { label: `${t("全部计划")} (${schedules.length})`, value: "all" },
            { label: `${t("已启用")} (${enabledCount})`, value: "enabled" },
            { label: `${t("已暂停")} (${pausedCount})`, value: "paused" },
          ]}
        />
        <span className="schedule-summary-tz ml-auto inline-flex items-center gap-1.5 text-xs text-fg-muted">
          <Globe size={14} aria-hidden="true" />
          {t("时区")}: {timeZone}
        </span>
      </div>
      <div className="page-toolbar">
        <div className="toolbar-row">
          <div className="toolbar-filters">
            <Input
              className="toolbar-search"
              prefix={<Search size={16} />}
              value={search}
              onChange={setSearch}
              placeholder={t("搜索计划名称或目标...")}
              aria-label={t("搜索计划")}
              showClear
            />
            <Select
              className="toolbar-select"
              aria-label={t("计划状态")}
              value={status}
              onChange={(value) => setStatus(String(value))}
              optionList={[
                { value: "all", label: t("全部状态") },
                { value: "enabled", label: t("已启用") },
                { value: "paused", label: t("已暂停") },
              ]}
            />
          </div>
          <span className="toolbar-summary" aria-live="polite">
            {t("匹配计划")} {filtered.length}
          </span>
        </div>
      </div>
      {lastRun && (
        <Alert
          className="schedule-alert"
          type="success"
          message={
            <span>
              {t("计划运行已触发")} · {lastRun.map((id) => `#${id}`).join(", ")}{" "}
              <a className="text-brand-600" href="/tasks">
                {t("查看任务")}
              </a>
            </span>
          }
        />
      )}
      {error ? (
        <Alert
          className="schedule-alert"
          type="error"
          message={t("定时计划加载失败")}
          description={error}
        />
      ) : loading && !schedules.length ? (
        <ListSkeleton />
      ) : !filtered.length ? (
        <Empty
          className="schedules-empty"
          description={
            schedules.length ? t("没有匹配的计划") : t("暂无定时归档计划")
          }
        >
          <Button
            type={schedules.length ? "tertiary" : "primary"}
            theme={schedules.length ? undefined : "solid"}
            icon={schedules.length ? <X size={16} /> : <Plus size={16} />}
            onClick={() => {
              if (schedules.length) {
                setSearch("");
                setStatus("all");
              } else onOpenCreateModal();
            }}
          >
            {schedules.length ? t("清除筛选") : t("新建归档计划")}
          </Button>
        </Empty>
      ) : (
        <Table<ArchiveSchedule>
          columns={scheduleColumns}
          data={filtered}
          rowKey={(schedule) => schedule.id}
          className="rounded-card border border-line bg-surface"
          emptyText={t("暂无定时归档计划")}
        />
      )}
      <Drawer
        open={Boolean(detail)}
        onClose={() => setDetailId(null)}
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
              <dd>
                {detail.lastRunAt
                  ? formatDateTime(detail.lastRunAt)
                  : t("从未")}
              </dd>
              <dt>{t("时区")}</dt>
              <dd>{detail.timezone || timeZone}</dd>
              {detail.lastRunMessage && <><dt>{t("执行摘要")}</dt><dd className={detail.lastRunStatus === "failed" ? "text-danger" : undefined}>{detail.lastRunMessage}</dd></>}
            </dl>
            <section className="schedule-runs-section">
              <div className="schedule-section-head flex items-center justify-between gap-2">
                <h2 className="schedule-detail-heading text-sm font-semibold text-fg">{t("历史统计")}</h2>
                <Popconfirm
                  title={t("清理已完成记录")}
                  description={t("确定清理该计划的已完成执行记录？将删除执行明细与日志，保留统计汇总；已归档的推文和媒体不受影响。")}
                  okText={t("清理")}
                  cancelText={t("取消")}
                  danger
                  disabled={cleanupRuns.isPending}
                  onConfirm={() => {
                    if (!cleanupRuns.isPending) cleanupRuns.mutate(detail.id);
                  }}
                >
                  <Button
                    className="schedule-cleanup-btn"
                    type="tertiary"
                    size="small"
                    icon={<Trash2 size={14} />}
                    loading={cleanupRuns.isPending && cleanupRuns.variables === detail.id}
                    disabled={cleanupRuns.isPending}
                    aria-label={t("清理已完成记录")}
                  >
                    {t("清理已完成记录")}
                  </Button>
                </Popconfirm>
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
              {runsQuery.data && runsQuery.data.total > RUN_PAGE_SIZE && (
                <AppPagination
                  current={runPage}
                  pageSize={RUN_PAGE_SIZE}
                  itemName={t("次执行")}
                  total={runsQuery.data.total}
                  onChange={(nextPage) => {
                    setRunPage(nextPage);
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
                  <div key={index} className="schedule-detail-target">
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
                disabled={run.isPending}
                loading={run.isPending && run.variables === detail.id}
                onClick={() => run.mutate(detail.id)}
              >
                {t("立即执行")}
              </Button>
              <Button
                type="tertiary"
                icon={<Pencil size={16} />}
                onClick={() => {
                  setEditing(editSchedule(detail));
                  setDetailId(null);
                }}
              >
                {t("编辑计划")}
              </Button>
            </div>
          </div>
        )}
      </Drawer>
      <Modal
        className="schedules-edit-modal"
        open={Boolean(editing)}
        onClose={() => {
          if (!save.isPending) setEditing(null);
        }}
        title={t("编辑计划")}
        footer={
          <div className="flex justify-end gap-2">
            <Button type="tertiary" disabled={save.isPending} onClick={() => setEditing(null)}>
              {t("取消")}
            </Button>
            <Button
              theme="solid"
              loading={save.isPending}
              disabled={
                !editing?.name.trim() ||
                !editing.items.length ||
                editing.items.some((item) => !item.input.trim()) ||
                save.isPending ||
                !editingIntervalValid
              }
              onClick={() => editing && save.mutate(editing)}
            >
              {t("保存计划")}
            </Button>
          </div>
        }
      >
        {editing && (
          <div className="schedule-edit-form">
            <div className="schedule-edit-basics">
              <Field label={t("计划名称")}>
                <Input
                  aria-label={t("计划名称")}
                  value={editing.name}
                  disabled={save.isPending}
                  onChange={(name) => setEditing({ ...editing, name })}
                />
              </Field>
              <Field label={t("调度频率 (分钟)")}>
                <InputNumber
                  min={5}
                  precision={0}
                  aria-label={t("调度频率 (分钟)")}
                  max={43200}
                  value={editing.intervalMinutes}
                  disabled={save.isPending}
                  onChange={(value) => {
                    setEditing({
                      ...editing,
                      intervalMinutes: value === "" || value === undefined || value === null ? "" : value,
                    });
                  }}
                />
                <span className="text-xs text-fg-muted">
                  {isValidIntervalMinutes(editingInterval) ? formatIntervalMinutes(editingInterval) : "—"}
                </span>
              </Field>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <Field label={t("Cron 表达式 (可选)")}>
                  <Input
                    aria-label={t("Cron 表达式 (可选)")}
                    value={editing.cronExpr ?? ""}
                    disabled={save.isPending}
                    placeholder="0 3 * * * / @daily"
                    onChange={(cronExpr) => setEditing({ ...editing, cronExpr })}
                  />
                </Field>
                <Field label={t("时区 (IANA)")}>
                  <Input
                    aria-label={t("时区 (IANA)")}
                    value={editing.timezone ?? ""}
                    disabled={save.isPending}
                    placeholder={timeZone}
                    onChange={(timezone) => setEditing({ ...editing, timezone })}
                  />
                </Field>
              </div>
            </div>
            <fieldset className="schedule-edit-filter" disabled={save.isPending}>
              <legend className="text-sm font-semibold text-fg">{t("归档过滤规则")}</legend>
              {editing.mixedFilters ? (
                <>
                  <Alert
                    type="warning"
                    message={t("各目标的过滤规则不同，默认保留各自的规则。")}
                    description={t("下方以首个目标的规则为基础，关注去重取自首个关注目标。")}
                  />
                  <Checkbox
                    label={t("用下方规则覆盖所有目标的过滤规则")}
                    checked={editing.applySharedFilter}
                    onChange={(applySharedFilter) => {
                      if (!save.isPending) setEditing({ ...editing, applySharedFilter });
                    }}
                  />
                </>
              ) : (
                <p className="text-xs text-fg-muted">{t("以下规则适用于计划中的所有目标。")}</p>
              )}
              <fieldset disabled={!editing.applySharedFilter} className="disabled:opacity-50">
                <ArchiveFilterFields
                  value={editing.sharedFilter}
                  showFollowingOverlap={editing.items.some((item) => item.kind === "following")}
                  onChange={(sharedFilter) => {
                    if (editing.applySharedFilter && !save.isPending) setEditing({ ...editing, sharedFilter });
                  }}
                />
              </fieldset>
            </fieldset>
            <div className="schedule-edit-targets">
              <h3 className="schedule-edit-heading text-sm font-semibold text-fg">{t("目标清单")}</h3>
              {editing.items.map((item, index) => (
                <div className="schedule-edit-target" key={index}>
                  <Select
                    aria-label={`${t("目标类型")} ${index + 1}`}
                    value={item.kind}
                    disabled={save.isPending}
                    onChange={(kind) =>
                      setEditing({
                        ...editing,
                        items: editing.items.map((current, position) =>
                          position === index ? {
                            ...current,
                            kind: String(kind) as ArchiveSchedule["items"][number]["kind"],
                            filter: kind !== "following" && current.filter?.skipFollowingOverlap
                              ? cleanArchiveFilter({ ...current.filter, skipFollowingOverlap: undefined })
                              : current.filter,
                          } : current,
                        ),
                      })
                    }
                    optionList={[
                      { value: "user", label: kindLabel("user") },
                      { value: "list", label: kindLabel("list") },
                      { value: "following", label: kindLabel("following") },
                      { value: "bookmarks", label: kindLabel("bookmarks") },
                      { value: "likes", label: kindLabel("likes") },
                      { value: "search", label: kindLabel("search") },
                    ]}
                  />
                  <Input
                    aria-label={`${t("目标")} ${index + 1}`}
                    value={item.input}
                    disabled={save.isPending}
                    onChange={(input) =>
                      setEditing({
                        ...editing,
                        items: editing.items.map((current, position) =>
                          position === index ? { ...current, input, title: undefined } : current,
                        ),
                      })
                    }
                  />
                  <Tooltip content={t("移除目标")}>
                    <Button
                      theme="borderless"
                      type="danger"
                      icon={<Trash2 size={16} />}
                      aria-label={`${t("移除目标")} ${index + 1}`}
                      disabled={save.isPending}
                      onClick={() =>
                        setEditing({
                          ...editing,
                          items: editing.items.filter(
                            (_, position) => position !== index,
                          ),
                        })
                      }
                    />
                  </Tooltip>
                </div>
              ))}
            </div>
            <Button
              className="schedule-edit-add-target"
              type="tertiary"
              icon={<Plus size={16} />}
              disabled={save.isPending}
              onClick={() =>
                setEditing({
                  ...editing,
                  items: [
                    ...editing.items,
                    { kind: "user", input: "", archiveMode: "both" },
                  ],
                })
              }
            >
              {t("添加用户目标")}
            </Button>
          </div>
        )}
      </Modal>
    </div>
  );
}
