import { t, useTranslation } from "../lib/i18n";
import { ClearIcon } from "../components/semi/clearIcon";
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
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Input from "@douyinfe/semi-ui/lib/es/input";
import RadioGroup from "@douyinfe/semi-ui/lib/es/radio/radioGroup";
import Switch from "@douyinfe/semi-ui/lib/es/switch";
import {
  deleteArchiveSchedule,
  runArchiveSchedule,
  updateArchiveSchedule,
  type ArchiveSchedule,
} from "../lib/api";
import {
  formatDateTime,
  notifyError,
} from "../components/common/CommonUI";
import { invalidateWorkbenchQueries } from "../lib/useDashboardEvents";
import { Alert, Empty, ListSkeleton } from "../components/semi/feedback";
import { Popconfirm, Tooltip } from "../components/semi/overlays";
import { Tag } from "../components/semi/data";
import { Table, type TableColumn } from "../components/semi/table";
import { toast } from "../components/semi/toast";
import { cleanArchiveFilter } from "../components/common/ArchiveFilterFields";
import { ScheduleDetailDrawer } from "../components/schedules/ScheduleDetailDrawer";
import { ScheduleEditModal } from "../components/schedules/ScheduleEditModal";
import {
  formatScheduleFrequency,
  isValidIntervalMinutes,
  localTimeZone,
  parseIntervalMinutes,
  runStatusLabel,
  type EditingSchedule,
} from "../components/schedules/scheduleUtils";

const scheduleRowKey = (schedule: ArchiveSchedule) => schedule.id;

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
  const { i18n } = useTranslation();
  const queryClient = useQueryClient();
  const [search, setSearch] = useState("");
  const [status, setStatus] = useState("all");
  const [detailId, setDetailId] = useState<number | null>(null);
  const [editingSchedule, setEditingSchedule] = useState<ArchiveSchedule | null>(null);
  const [lastRun, setLastRun] = useState<number[] | null>(null);
  const timeZone = useMemo(() => localTimeZone(), []);
  const detail = useMemo(
    () => (detailId !== null ? schedules.find((schedule) => schedule.id === detailId) : undefined),
    [detailId, schedules],
  );
  const detailIdRef = useRef<number | null>(detailId);
  detailIdRef.current = detailId;

  useEffect(() => {
    if (detailId !== null && !detail) {
      setDetailId(null);
    }
  }, [detailId, detail]);

  const enabledCount = useMemo(
    () => schedules.filter((schedule) => schedule.enabled).length,
    [schedules],
  );
  const pausedCount = schedules.length - enabledCount;
  const filtered = useMemo(() => {
    const needle = search.trim().toLowerCase();
    return schedules.filter(
      (schedule) =>
        (status === "all" || schedule.enabled === (status === "enabled")) &&
        `${schedule.name} ${schedule.items.map((item) => item.input).join(" ")}`
          .toLowerCase()
          .includes(needle),
    );
  }, [schedules, status, search]);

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
      const trimmedItems = schedule.items.flatMap(({ _key: _ignored, ...target }) => {
        const item = schedule.applySharedFilter
          ? {
              ...target,
              filter: cleanArchiveFilter({
                ...schedule.sharedFilter,
                skipFollowingOverlap: target.kind === "following" && schedule.sharedFilter?.skipFollowingOverlap,
              }),
            }
          : target;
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
      setEditingSchedule(null);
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
    onSuccess: (_res, deletedId) => {
      if (detailIdRef.current === deletedId) {
        setDetailId(null);
      }
      void invalidateWorkbenchQueries(queryClient);
      toast.success({ message: t("计划已删除") });
    },
    onError: notifyError(t("删除失败")),
  });

  const handleCloseDetail = useCallback(() => setDetailId(null), []);
  const handleCloseEdit = useCallback(() => setEditingSchedule(null), []);
  const handleEditFromDetail = useCallback((schedule: ArchiveSchedule) => {
    setEditingSchedule(schedule);
    setDetailId(null);
  }, []);
  const handleRun = useCallback((id: number) => run.mutate(id), [run.mutate]);
  const handleSave = useCallback((editing: EditingSchedule) => save.mutate(editing), [save.mutate]);
  const handleToggle = useCallback((schedule: ArchiveSchedule) => toggle.mutate(schedule), [toggle.mutate]);
  const handleRemove = useCallback((id: number) => {
    if (!remove.isPending) remove.mutate(id);
  }, [remove.isPending, remove.mutate]);

  const togglePendingId = toggle.isPending ? toggle.variables?.id : undefined;
  const runPendingId = run.isPending ? run.variables : undefined;
  const removePendingId = remove.isPending ? remove.variables : undefined;
  const editDisabled = toggle.isPending || save.isPending;

  const scheduleColumns = useMemo<TableColumn<ArchiveSchedule>[]>(() => [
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
                <Tag size="sm" key={`${item.kind}-${item.input}-${index}`} title={item.input}>{item.input}</Tag>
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
            disabled={editDisabled}
            loading={togglePendingId === schedule.id}
            onChange={() => handleToggle(schedule)}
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
              disabled={editDisabled}
              onClick={() => setEditingSchedule(schedule)}
            />
          </Tooltip>
          <Button
            className="schedule-action-run"
            theme="borderless"
            type="tertiary"
            title={t("立即执行")}
            aria-label={`${t("立即执行")} ${schedule.name}`}
            disabled={runPendingId !== undefined}
            aria-busy={runPendingId === schedule.id}
            loading={runPendingId === schedule.id}
            icon={<Play size={16} />}
            onClick={() => handleRun(schedule.id)}
          />
          <Popconfirm
            title={t("删除定时计划")}
            description={t("确定删除计划 “{{value0}}”？已下载的媒体文件不受影响。", { value0: schedule.name })}
            onConfirm={() => handleRemove(schedule.id)}
          >
            <Button
              theme="borderless"
              type="danger"
              icon={<Trash2 size={16} />}
              aria-label={`${t("删除计划")} ${schedule.name}`}
              title={t("删除计划")}
              disabled={removePendingId !== undefined}
              loading={removePendingId === schedule.id}
            />
          </Popconfirm>
        </div>
      ),
    },
  ], [editDisabled, handleRemove, handleRun, handleToggle, i18n.resolvedLanguage, removePendingId, runPendingId, togglePendingId]);

  return (
    <div className="workspace-page schedules-page">
      <div className="page-toolbar schedules-toolbar">
        <div className="toolbar-row">
          <div className="schedule-summary flex flex-wrap items-center gap-3">
            <div role="radiogroup" aria-label={t("计划状态")}>
              <RadioGroup
                name="schedule-status"
                type="button"
                buttonSize="middle"
                value={status}
                onChange={(event) => setStatus(String(event.target.value))}
                options={[
                  { label: `${t("全部计划")} (${schedules.length})`, value: "all" },
                  { label: `${t("已启用")} (${enabledCount})`, value: "enabled" },
                  { label: `${t("已暂停")} (${pausedCount})`, value: "paused" },
                ]}
              />
            </div>
            <span className="schedule-summary-tz inline-flex items-center gap-1.5 text-xs text-fg-muted">
              <Globe size={14} aria-hidden="true" />
              {t("时区")}: {timeZone}
            </span>
          </div>
          <Button
            theme="solid"
            icon={<Plus size={16} />}
            onClick={onOpenCreateModal}
          >
            {t("新建归档计划")}
          </Button>
        </div>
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
              clearIcon={<ClearIcon />}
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
          action={
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={<X size={14} />}
              aria-label={t("关闭")}
              onClick={() => setLastRun(null)}
            />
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
          rowKey={scheduleRowKey}
          className="rounded-card border border-line bg-surface"
          emptyText={t("暂无定时归档计划")}
        />
      )}
      <ScheduleDetailDrawer
        detail={detail}
        timeZone={timeZone}
        runPending={run.isPending}
        runningScheduleId={runPendingId}
        editDisabled={editDisabled}
        onClose={handleCloseDetail}
        onRun={handleRun}
        onEdit={handleEditFromDetail}
      />
      <ScheduleEditModal
        schedule={editingSchedule}
        timeZone={timeZone}
        saving={save.isPending}
        onClose={handleCloseEdit}
        onSave={handleSave}
      />
    </div>
  );
}
