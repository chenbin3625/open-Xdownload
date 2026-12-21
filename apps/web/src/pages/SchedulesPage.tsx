import { t, useTranslation } from "../lib/i18n";
import { ClearIcon } from "../components/semi/clearIcon";
import {
  AlertCircle,
  AlertTriangle,
  CalendarClock,
  CheckCircle2,
  Clock,
  Globe,
  History,
  PauseCircle,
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
  JobKindIcon,
  kindLabel,
  notifyError,
} from "../components/common/CommonUI";
import { invalidateWorkbenchQueries } from "../lib/useDashboardEvents";
import { handleSPALinkClick } from "../lib/navigation";
import { Alert, Empty, ListSkeleton } from "../components/semi/feedback";
import { Popconfirm, Tooltip } from "../components/semi/overlays";
import { Tag } from "../components/semi/data";
import { Table, type TableColumn } from "../components/semi/table";
import { toast } from "../components/semi/toast";
import { cleanArchiveFilter } from "../components/common/ArchiveFilterFields";
import { ScheduleDetailDrawer } from "../components/schedules/ScheduleDetailDrawer";
import { ScheduleEditModal } from "../components/schedules/ScheduleEditModal";
import {
  formatRelativeScheduleTime,
  formatScheduleFrequency,
  isValidIntervalMinutes,
  localTimeZone,
  parseIntervalMinutes,
  runStatusLabel,
  type EditingSchedule,
} from "../components/schedules/scheduleUtils";

type ScheduleStatusFilter = "all" | "enabled" | "paused" | "failed";

const scheduleRowKey = (schedule: ArchiveSchedule) => schedule.id;

export interface SchedulesPageProps {
  schedules: ArchiveSchedule[];
  loading?: boolean;
  error?: string;
  onOpenCreateModal: () => void;
}

function ScheduleTargetPreview({ items }: { items: ArchiveSchedule["items"] }) {
  useTranslation();
  const visible = items.slice(0, 3);
  const overflow = items.length - visible.length;
  return (
    <div className="schedule-targets-preview">
      <span className="schedule-targets-count tabular-nums">
        {items.length} {t("个目标")}
      </span>
      {visible.map((item, index) => (
        <span
          className="schedule-target-chip"
          key={`${item.kind}-${item.input}-${index}`}
          title={`${kindLabel(item.kind)}: ${item.input}`}
        >
          <JobKindIcon kind={item.kind} className="schedule-target-chip-icon" />
          <span className="schedule-target-chip-text">{item.input}</span>
        </span>
      ))}
      {overflow > 0 && (
        <Tag size="sm" className="tabular-nums">+{overflow}</Tag>
      )}
    </div>
  );
}

const DESKTOP_MEDIA_QUERY = "(min-width: 768px)";

function useIsDesktopViewport() {
  const [matches, setMatches] = useState(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return true;
    return window.matchMedia(DESKTOP_MEDIA_QUERY).matches;
  });

  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const list = window.matchMedia(DESKTOP_MEDIA_QUERY);
    setMatches(list.matches);
    const onChange = (event: MediaQueryListEvent) => setMatches(event.matches);
    list.addEventListener("change", onChange);
    return () => list.removeEventListener("change", onChange);
  }, []);

  return matches;
}

function ScheduleStatusDot({ schedule }: { schedule: ArchiveSchedule }) {
  const state =
    schedule.lastRunStatus === "running"
      ? "is-running"
      : !schedule.enabled
        ? "is-paused"
        : schedule.lastRunStatus === "failed"
          ? "is-failed"
          : "is-enabled";
  return <span className={`schedule-status-dot ${state}`} aria-hidden="true" />;
}

export function SchedulesPage({
  schedules,
  loading = false,
  error,
  onOpenCreateModal,
}: SchedulesPageProps) {
  const { i18n } = useTranslation();
  const queryClient = useQueryClient();
  const isDesktop = useIsDesktopViewport();
  const [search, setSearch] = useState("");
  const [status, setStatus] = useState<ScheduleStatusFilter>("all");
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

  const { enabledCount, pausedCount, failedCount } = useMemo(() => {
    let enabled = 0;
    let failed = 0;
    for (const schedule of schedules) {
      if (schedule.enabled) enabled += 1;
      if (schedule.lastRunStatus === "failed") failed += 1;
    }
    return {
      enabledCount: enabled,
      pausedCount: schedules.length - enabled,
      failedCount: failed,
    };
  }, [schedules]);

  const filtered = useMemo(() => {
    const needle = search.trim().toLowerCase();
    return schedules.filter((schedule) => {
      const matchesStatus =
        status === "all" ||
        (status === "enabled" && schedule.enabled) ||
        (status === "paused" && !schedule.enabled) ||
        (status === "failed" && schedule.lastRunStatus === "failed");
      if (!matchesStatus) return false;
      if (!needle) return true;
      return `${schedule.name} ${schedule.items.map((item) => item.input).join(" ")}`
        .toLowerCase()
        .includes(needle);
    });
  }, [schedules, status, search]);

  const hasActiveFilter = Boolean(search.trim() || status !== "all");
  const runPendingRef = useRef(false);
  const savePendingRef = useRef(false);
  const togglePendingRef = useRef(false);
  const removePendingRef = useRef(false);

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
    onSettled: () => {
      togglePendingRef.current = false;
    },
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
      const cronPayload = cronExpr
        ? { cronExpr, timezone: timezone || timeZone }
        : schedule.hadCron
          ? { cronExpr: "", timezone: "" }
          : {};
      return updateArchiveSchedule(schedule.id, {
        name: trimmedName,
        intervalMinutes: effectiveInterval,
        ...cronPayload,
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
    onSettled: () => {
      savePendingRef.current = false;
    },
  });

  const run = useMutation({
    mutationFn: runArchiveSchedule,
    onSuccess: (jobs) => {
      setLastRun(jobs.map((job) => job.id));
      void invalidateWorkbenchQueries(queryClient);
      toast.success({ message: t("计划运行已触发") });
    },
    onError: notifyError(t("执行失败")),
    onSettled: () => {
      runPendingRef.current = false;
    },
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
    onSettled: () => {
      removePendingRef.current = false;
    },
  });

  const handleCloseDetail = useCallback(() => setDetailId(null), []);
  const handleCloseEdit = useCallback(() => setEditingSchedule(null), []);
  const handleEditFromDetail = useCallback((schedule: ArchiveSchedule) => {
    setEditingSchedule(schedule);
    setDetailId(null);
  }, []);
  const handleRun = useCallback((id: number) => {
    if (runPendingRef.current) return;
    runPendingRef.current = true;
    run.mutate(id);
  }, [run.mutate]);
  const handleSave = useCallback((editing: EditingSchedule) => {
    if (savePendingRef.current || togglePendingRef.current) return;
    savePendingRef.current = true;
    save.mutate(editing);
  }, [save.mutate]);
  const handleToggle = useCallback((schedule: ArchiveSchedule) => {
    if (togglePendingRef.current || savePendingRef.current) return;
    togglePendingRef.current = true;
    toggle.mutate(schedule);
  }, [toggle.mutate]);
  const handleRemove = useCallback((id: number) => {
    if (removePendingRef.current) return;
    removePendingRef.current = true;
    remove.mutate(id);
  }, [remove.mutate]);

  const handleKpiClick = useCallback((target: ScheduleStatusFilter) => {
    setStatus((current) => (target !== "all" && current === target ? "all" : target));
  }, []);

  const clearFilters = useCallback(() => {
    setSearch("");
    setStatus("all");
  }, []);

  const togglePendingId = toggle.isPending ? toggle.variables?.id : undefined;
  const runPendingId = run.isPending ? run.variables : undefined;
  const removePendingId = remove.isPending ? remove.variables : undefined;
  const editDisabled = toggle.isPending || save.isPending;

  const renderActions = useCallback(
    (schedule: ArchiveSchedule) => (
      <div className="schedule-actions">
        <Tooltip content={t("执行记录")}>
          <Button
            theme="borderless"
            type="tertiary"
            icon={<History size={16} />}
            aria-label={`${t("执行记录")} ${schedule.name}`}
            onClick={() => setDetailId(schedule.id)}
          />
        </Tooltip>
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
          danger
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
    [editDisabled, handleRemove, handleRun, removePendingId, runPendingId],
  );

  const scheduleColumns = useMemo<TableColumn<ArchiveSchedule>[]>(() => [
    {
      key: "identity",
      title: t("计划 / 目标"),
      render: (schedule) => {
        const runStatus = runStatusLabel(schedule.lastRunStatus);
        return (
          <div className={`schedule-identity-cell ${schedule.enabled ? "" : "is-paused"}`}>
            <div className="schedule-identity-head">
              <ScheduleStatusDot schedule={schedule} />
              <Button
                theme="borderless"
                type="primary"
                className="schedule-name-btn"
                onClick={() => setDetailId(schedule.id)}
              >
                {schedule.name}
              </Button>
              {runStatus && <Tag size="sm" tone={runStatus.tone}>{runStatus.label}</Tag>}
            </div>
            <ScheduleTargetPreview items={schedule.items} />
            <div className="schedule-identity-meta">
              <span className="tabular-nums">
                {t("上次: ")}
                {schedule.lastRunAt ? formatDateTime(schedule.lastRunAt) : t("从未")}
              </span>
              {schedule.stats && schedule.stats.runs > 0 && (
                <span className="tabular-nums">
                  {t("累计执行")} {schedule.stats.runs} · {t("推文 {{value0}}", { value0: schedule.stats.tweets })} · {t("媒体 {{value0}}", { value0: schedule.stats.media })}
                </span>
              )}
            </div>
            {schedule.lastRunStatus === "failed" && schedule.lastRunMessage && (
              <div className="schedule-error-inline" role="status">
                <AlertCircle size={13} className="shrink-0" aria-hidden="true" />
                <span>{schedule.lastRunMessage}</span>
              </div>
            )}
          </div>
        );
      },
    },
    {
      key: "frequency",
      title: t("执行频率"),
      render: (schedule) => (
        <span className={`schedule-freq-pill ${schedule.enabled ? "" : "is-paused"}`}>
          <Clock size={13} className="shrink-0" aria-hidden="true" />
          <span className="tabular-nums">{formatScheduleFrequency(schedule)}</span>
        </span>
      ),
    },
    {
      key: "nextRun",
      title: t("下次运行"),
      render: (schedule) => {
        if (!schedule.enabled) {
          return (
            <div className="schedule-next-cell is-paused">
              <span className="tabular-nums">—</span>
            </div>
          );
        }
        const relative = formatRelativeScheduleTime(schedule.nextRunAt);
        return (
          <div className="schedule-next-cell">
            <time className="schedule-next-time tabular-nums" dateTime={schedule.nextRunAt}>
              <CalendarClock size={14} className="shrink-0 text-fg-muted" aria-hidden="true" />
              <span>{schedule.nextRunAt ? formatDateTime(schedule.nextRunAt) : t("计算中")}</span>
            </time>
            {relative && <span className="schedule-next-relative tabular-nums">{relative}</span>}
          </div>
        );
      },
    },
    {
      key: "status",
      title: t("计划状态"),
      render: (schedule) => (
        <div className="schedule-status-cell">
          <Switch
            size="small"
            checked={schedule.enabled}
            disabled={editDisabled}
            loading={togglePendingId === schedule.id}
            onChange={() => handleToggle(schedule)}
            aria-label={t("切换计划 {{value0}} 状态", { value0: schedule.name })}
          />
          <span className={`schedule-status-label ${schedule.enabled ? "is-enabled" : "is-paused"}`}>
            {schedule.enabled ? t("已启用") : t("已暂停")}
          </span>
        </div>
      ),
    },
    {
      key: "actions",
      title: t("操作"),
      align: "right",
      render: (schedule) => renderActions(schedule),
    },
  ], [editDisabled, handleToggle, i18n.resolvedLanguage, renderActions, togglePendingId]);

  const statusOptions = useMemo(() => {
    const base = [
      { label: `${t("全部计划")} (${schedules.length})`, value: "all" },
      { label: `${t("已启用")} (${enabledCount})`, value: "enabled" },
      { label: `${t("已暂停")} (${pausedCount})`, value: "paused" },
    ];
    if (failedCount > 0 || status === "failed") {
      base.push({ label: `${t("上轮失败")} (${failedCount})`, value: "failed" });
    }
    return base;
  }, [enabledCount, failedCount, i18n.resolvedLanguage, pausedCount, schedules.length, status]);

  return (
    <div className="workspace-page schedules-page">
      {!error && schedules.length > 0 && (
        <div className="schedule-kpi-grid" role="group" aria-label={t("按状态快速筛选")}>
          <button
            type="button"
            className={`schedule-kpi-card ${status === "all" ? "is-active" : ""}`}
            aria-pressed={status === "all"}
            onClick={() => handleKpiClick("all")}
          >
            <span className="schedule-kpi-head">
              <span className="schedule-kpi-label">{t("全部计划")}</span>
              <CalendarClock size={15} className="schedule-kpi-icon" aria-hidden="true" />
            </span>
            <strong className="schedule-kpi-value tabular-nums">{schedules.length}</strong>
          </button>
          <button
            type="button"
            className={`schedule-kpi-card is-success ${status === "enabled" ? "is-active" : ""}`}
            aria-pressed={status === "enabled"}
            onClick={() => handleKpiClick("enabled")}
          >
            <span className="schedule-kpi-head">
              <span className="schedule-kpi-label">{t("已启用")}</span>
              <CheckCircle2 size={15} className="schedule-kpi-icon" aria-hidden="true" />
            </span>
            <strong className="schedule-kpi-value tabular-nums">{enabledCount}</strong>
          </button>
          <button
            type="button"
            className={`schedule-kpi-card is-paused ${status === "paused" ? "is-active" : ""}`}
            aria-pressed={status === "paused"}
            onClick={() => handleKpiClick("paused")}
          >
            <span className="schedule-kpi-head">
              <span className="schedule-kpi-label">{t("已暂停")}</span>
              <PauseCircle size={15} className="schedule-kpi-icon" aria-hidden="true" />
            </span>
            <strong className="schedule-kpi-value tabular-nums">{pausedCount}</strong>
          </button>
          <button
            type="button"
            className={`schedule-kpi-card ${failedCount > 0 ? "is-danger" : "is-muted"} ${status === "failed" ? "is-active" : ""}`}
            aria-pressed={status === "failed"}
            onClick={() => handleKpiClick("failed")}
          >
            <span className="schedule-kpi-head">
              <span className="schedule-kpi-label">{t("上轮失败")}</span>
              <AlertTriangle size={15} className="schedule-kpi-icon" aria-hidden="true" />
            </span>
            <strong className="schedule-kpi-value tabular-nums">{failedCount}</strong>
          </button>
        </div>
      )}

      <div className="page-toolbar schedules-toolbar">
        <div className="toolbar-row">
          <div className="schedule-summary">
            <div role="radiogroup" aria-label={t("计划状态")} className="toolbar-status">
              <RadioGroup
                name="schedule-status"
                type="button"
                buttonSize="middle"
                value={status}
                onChange={(event) => setStatus(String(event.target.value) as ScheduleStatusFilter)}
                options={statusOptions}
              />
            </div>
          </div>
          <div className="schedules-toolbar-right">
            <span className="schedule-summary-tz" title={`${t("时区")}: ${timeZone}`}>
              <Globe size={13} aria-hidden="true" />
              <span>{t("时区")}: {timeZone}</span>
            </span>
            <Button
              theme="solid"
              icon={<Plus size={16} />}
              onClick={onOpenCreateModal}
            >
              {t("新建归档计划")}
            </Button>
          </div>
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
          <div className="schedules-toolbar-meta">
            {hasActiveFilter && filtered.length > 0 && (
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={<X size={14} />}
                onClick={clearFilters}
              >
                {t("清除筛选")}
              </Button>
            )}
            <span className="toolbar-summary schedules-match-pill tabular-nums" aria-live="polite">
              {t("匹配计划")} {filtered.length}
            </span>
          </div>
        </div>
      </div>

      {lastRun && (
        <Alert
          className="schedule-alert"
          type="success"
          message={
            <span>
              {t("计划运行已触发")}
              {lastRun.length > 0 && ` · ${lastRun.map((id) => `#${id}`).join(", ")}`}{" "}
              <a className="text-brand-600" href="/tasks" onClick={handleSPALinkClick("/tasks")}>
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
      ) : !schedules.length ? (
        <div className="schedules-empty-card">
          <div className="schedules-empty-icon" aria-hidden="true">
            <CalendarClock size={26} />
          </div>
          <h2 className="schedules-empty-title">{t("暂无定时归档计划")}</h2>
          <p className="schedules-empty-desc">
            {t("创建定时归档计划后，系统将按设定频率自动抓取并归档指定目标的推文与媒体。")}
          </p>
          <Button
            theme="solid"
            type="primary"
            icon={<Plus size={16} />}
            onClick={onOpenCreateModal}
          >
            {t("新建归档计划")}
          </Button>
        </div>
      ) : !filtered.length ? (
        <div className="schedules-empty-card is-filtered">
          <Empty
            className="schedules-empty"
            description={t("没有匹配的计划")}
          >
            <Button
              type="tertiary"
              icon={<X size={16} />}
              onClick={clearFilters}
            >
              {t("清除筛选")}
            </Button>
          </Empty>
        </div>
      ) : isDesktop ? (
        <Table<ArchiveSchedule>
          columns={scheduleColumns}
          data={filtered}
          rowKey={scheduleRowKey}
          className="schedules-table rounded-card border border-line bg-surface"
          emptyText={t("暂无定时归档计划")}
        />
      ) : (
        <div className="schedule-mobile-list">
          {filtered.map((schedule) => {
            const runStatus = runStatusLabel(schedule.lastRunStatus);
            const relativeNext = schedule.enabled ? formatRelativeScheduleTime(schedule.nextRunAt) : null;
            return (
              <article
                key={schedule.id}
                className={`schedule-mobile-card ${schedule.enabled ? "" : "is-paused"} ${schedule.lastRunStatus === "failed" ? "is-failed" : ""}`}
              >
                <div className="schedule-mobile-head">
                  <div className="schedule-mobile-title-wrap">
                    <div className="schedule-identity-head">
                      <ScheduleStatusDot schedule={schedule} />
                      <Button
                        theme="borderless"
                        type="primary"
                        className="schedule-name-btn"
                        onClick={() => setDetailId(schedule.id)}
                      >
                        {schedule.name}
                      </Button>
                    </div>
                    <div className="schedule-mobile-badges">
                      <span className={`schedule-freq-pill ${schedule.enabled ? "" : "is-paused"}`}>
                        <Clock size={12} className="shrink-0" aria-hidden="true" />
                        <span className="tabular-nums">{formatScheduleFrequency(schedule)}</span>
                      </span>
                      {runStatus && <Tag size="sm" tone={runStatus.tone}>{runStatus.label}</Tag>}
                    </div>
                  </div>
                  <div className="schedule-mobile-switch">
                    <Switch
                      size="small"
                      checked={schedule.enabled}
                      disabled={editDisabled}
                      loading={togglePendingId === schedule.id}
                      onChange={() => handleToggle(schedule)}
                      aria-label={t("切换计划 {{value0}} 状态", { value0: schedule.name })}
                    />
                  </div>
                </div>

                <ScheduleTargetPreview items={schedule.items} />

                <div className="schedule-mobile-timing">
                  <div className="schedule-mobile-timing-item">
                    <span className="schedule-mobile-timing-label">{t("下次运行")}</span>
                    {schedule.enabled ? (
                      <div className="schedule-mobile-timing-value">
                        <time className="tabular-nums" dateTime={schedule.nextRunAt}>
                          {schedule.nextRunAt ? formatDateTime(schedule.nextRunAt) : t("计算中")}
                        </time>
                        {relativeNext && <span className="schedule-next-relative tabular-nums">{relativeNext}</span>}
                      </div>
                    ) : (
                      <span className="schedule-mobile-timing-value text-fg-muted">{t("已暂停")}</span>
                    )}
                  </div>
                  <div className="schedule-mobile-timing-item">
                    <span className="schedule-mobile-timing-label">{t("上次运行")}</span>
                    <span className="schedule-mobile-timing-value tabular-nums">
                      {schedule.lastRunAt ? formatDateTime(schedule.lastRunAt) : t("从未")}
                    </span>
                  </div>
                </div>

                {schedule.stats && schedule.stats.runs > 0 && (
                  <div className="schedule-identity-meta tabular-nums">
                    <span>
                      {t("累计执行")} {schedule.stats.runs} · {t("推文 {{value0}}", { value0: schedule.stats.tweets })} · {t("媒体 {{value0}}", { value0: schedule.stats.media })}
                    </span>
                  </div>
                )}

                {schedule.lastRunStatus === "failed" && schedule.lastRunMessage && (
                  <div className="schedule-error-inline" role="status">
                    <AlertCircle size={13} className="shrink-0" aria-hidden="true" />
                    <span>{schedule.lastRunMessage}</span>
                  </div>
                )}

                <div className="schedule-mobile-footer">
                  <span className={`schedule-status-label ${schedule.enabled ? "is-enabled" : "is-paused"}`}>
                    {schedule.enabled ? t("已启用") : t("已暂停")}
                  </span>
                  {renderActions(schedule)}
                </div>
              </article>
            );
          })}
        </div>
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
