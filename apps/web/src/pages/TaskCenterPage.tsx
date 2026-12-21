import { t, useTranslation } from "../lib/i18n";
import {
  Activity,
  AlertCircle,
  AlertTriangle,
  Check,
  CheckCircle2,
  CheckSquare,
  Clock,
  Copy,
  FolderCheck,
  HelpCircle,
  Layers,
  RefreshCw,
  RotateCcw,
  SlidersHorizontal,
  Trash2,
  X,
  XCircle,
} from "lucide-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import React, { Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Checkbox from "@douyinfe/semi-ui/lib/es/checkbox";
import Progress from "@douyinfe/semi-ui/lib/es/progress";
import Typography from "@douyinfe/semi-ui/lib/es/typography";
import { getJobProgressDisplay, parseAggregatedErrors } from "../lib/jobErrors";
import {
  cancelJob,
  deleteJob,
  formatBytes,
  getJobFiles,
  jobFilesQueryRoot,
  retryFailedTweets,
  retryJob,
  type DashboardPagination,
  type DownloadRecord,
  type FailedMedia,
  type Job,
  type PendingMedia,
} from "../lib/api";
import {
  CopyButton,
  PaginatedList,
  clampPercent,
  formatDateTime,
  getErrorMessage,
  JobKindIcon,
  kindLabel,
  notifyError,
  writeClipboard,
} from "../components/common/CommonUI";
import {
  cancelableStatuses,
  isJobTerminal,
  jobStatusBucket,
  retryableStatuses,
} from "../lib/jobStatus";
import { invalidateWorkbenchQueries, removeJobFromCaches } from "../lib/useDashboardEvents";
import { handleSPALinkClick } from "../lib/navigation";
import { useBreakpointUp } from "../lib/useMediaQuery";
import { TaskFilterToolbar } from "../components/tasks/TaskFilterToolbar";
import { Drawer, Tooltip, Popconfirm } from "../components/semi/overlays";
import { Alert, Empty, LoadingOverlay, Spinner } from "../components/semi/feedback";
import { Pagination, Avatar, Tag, type Tone } from "../components/semi/data";
import { Table, type TableColumn } from "../components/semi/table";
import { Tabs } from "../components/semi/tabs";
import { toast } from "../components/semi/toast";
import { cn } from "../lib/cn";

const LazyArchiveRunsPanel = React.lazy(() =>
  import("../components/jobs/ArchiveRunsPanel").then((m) => ({ default: m.ArchiveRunsPanel })),
);

function jobTracksArchiveRuns(job: Pick<Job, "kind">) {
  return job.kind === "user" || job.kind === "following";
}

export type StatusFilterType = "all" | "active" | "completed" | "failed" | "with_errors";

function jobKindAvatarColor(kind: Job["kind"]) {
  const map: Record<string, "blue" | "indigo" | "cyan" | "amber" | "red" | "purple" | "green"> = {
    user: "blue",
    list: "indigo",
    following: "cyan",
    tweet_link: "amber",
    thread: "amber",
    bookmarks: "purple",
    likes: "red",
    search: "cyan",
    failed_retry: "red",
    media_url: "purple",
    asset_migration: "green",
  };
  return map[kind] ?? "blue";
}

function jobKindTagTone(kind: Job["kind"]): Tone {
  switch (kind) {
    case "user":
      return "brand";
    case "following":
    case "search":
    case "list":
      return "info";
    case "tweet_link":
    case "thread":
      return "warning";
    case "failed_retry":
    case "likes":
      return "danger";
    case "asset_migration":
      return "success";
    default:
      return "default";
  }
}

function getJobAccentTone(status: Job["status"]): "active" | "completed" | "warning" | "failed" | "neutral" {
  if (status === "downloading" || status === "resolving" || status === "pending") return "active";
  if (status === "completed") return "completed";
  if (status === "completed_with_errors") return "warning";
  if (status === "failed") return "failed";
  return "neutral";
}

function getFileBadgeTone(ext: string): "video" | "gif" | "image" | "other" {
  const upper = ext.toUpperCase();
  if (upper === "MP4" || upper === "MOV" || upper === "WEBM" || upper === "MKV" || upper === "VIDEO") return "video";
  if (upper === "GIF") return "gif";
  if (upper === "JPG" || upper === "JPEG" || upper === "PNG" || upper === "WEBP" || upper === "AVIF" || upper === "IMG") return "image";
  return "other";
}

export interface TaskCenterPageProps {
  jobs: Job[];
  failedTweetCount: number;
  pagination: DashboardPagination;
  tableLoading?: boolean;
  onPageChange: (page: number) => void;
  onPageSizeChange: (pageSize: number) => void;
  onOpenCreateModal: () => void;
  onOpenFailedDrawer: () => void;
  /** 受控的状态筛选（App 从 URL 还原）；不传则内部自管。 */
  statusFilter?: StatusFilterType;
  onStatusFilterChange?: (status: StatusFilterType) => void;
  /** 受控的类型筛选；传入后由服务端分页筛选。 */
  kindFilter?: string;
  onKindFilterChange?: (kind: string) => void;
  /** 受控的关键词筛选；传入后由服务端分页筛选。 */
  searchKeyword?: string;
  onSearchKeywordChange?: (keyword: string) => void;
  onClearFilters?: () => void;
  filterCounts?: { all: number; active: number; completed: number; failed: number; withErrors: number };
}

function getJobStatusPresentation(status: Job["status"]): { label: string; tone: Tone; icon?: React.ReactNode } {
  switch (status) {
    case "pending":
      return { label: t("排队中"), tone: "default", icon: <Clock className="size-3" /> };
    case "resolving":
      return { label: t("解析中"), tone: "brand", icon: <RefreshCw className="size-3 animate-spin" /> };
    case "downloading":
      return { label: t("下载中"), tone: "brand", icon: <RefreshCw className="size-3 animate-spin" /> };
    case "completed":
      return { label: t("已完成"), tone: "success", icon: <CheckCircle2 className="size-3" /> };
    case "completed_with_errors":
      return { label: t("部分失败"), tone: "warning", icon: <AlertTriangle className="size-3" /> };
    case "failed":
      return { label: t("失败"), tone: "danger", icon: <XCircle className="size-3" /> };
    case "canceled":
      return { label: t("已取消"), tone: "default" };
    default:
      return { label: t("未知"), tone: "default", icon: <HelpCircle className="size-3" /> };
  }
}

const pinFailedRetryStorageKey = "open_xdownload_pin_failed_retry";
const BULK_ACTION_CONCURRENCY = 5;

async function runWithConcurrency<T, R>(
  items: T[],
  limit: number,
  worker: (item: T) => Promise<R>,
): Promise<PromiseSettledResult<R>[]> {
  const results = new Array<PromiseSettledResult<R>>(items.length);
  let nextIndex = 0;
  const workerCount = Math.min(Math.max(1, limit), items.length);
  await Promise.all(
    Array.from({ length: workerCount }, async () => {
      while (nextIndex < items.length) {
        const currentIndex = nextIndex++;
        try {
          results[currentIndex] = { status: "fulfilled", value: await worker(items[currentIndex]) };
        } catch (reason) {
          results[currentIndex] = { status: "rejected", reason };
        }
      }
    }),
  );
  return results;
}

function readPinFailedRetryPreference(): boolean {
  try {
    return typeof window !== "undefined" && window.localStorage?.getItem(pinFailedRetryStorageKey) === "1";
  } catch {
    return false;
  }
}

export const TaskCenterPage = React.memo(function TaskCenterPage({
  jobs,
  failedTweetCount,
  pagination,
  tableLoading = false,
  onPageChange,
  onPageSizeChange,
  onOpenCreateModal,
  onOpenFailedDrawer,
  statusFilter: controlledStatusFilter,
  onStatusFilterChange,
  kindFilter: controlledKindFilter,
  onKindFilterChange,
  searchKeyword: controlledSearchKeyword,
  onSearchKeywordChange,
  onClearFilters,
  filterCounts,
}: TaskCenterPageProps) {
  const { i18n } = useTranslation();
  const queryClient = useQueryClient();
  const isMobile = !useBreakpointUp("xl");
  const [localStatusFilter, setLocalStatusFilter] = useState<StatusFilterType>("all");
  const statusFilter = controlledStatusFilter ?? localStatusFilter;
  const pageRef = useRef(pagination.page);
  pageRef.current = pagination.page;
  const onPageChangeRef = useRef(onPageChange);
  onPageChangeRef.current = onPageChange;
  // 受控时筛选条件由 App 交给服务端；未受控时保留本地筛选，便于独立使用和测试。
  const changeStatusFilter = useCallback((status: StatusFilterType) => {
    if (controlledStatusFilter === undefined) setLocalStatusFilter(status);
    onStatusFilterChange?.(status);
    if (pageRef.current > 1) onPageChangeRef.current(1);
  }, [controlledStatusFilter, onStatusFilterChange]);
  const [localKindFilter, setLocalKindFilter] = useState<string>("all");
  const [localSearchKeyword, setLocalSearchKeyword] = useState<string>("");
  const kindFilter = controlledKindFilter ?? localKindFilter;
  const searchKeyword = controlledSearchKeyword ?? localSearchKeyword;
  const serverFiltering = controlledKindFilter !== undefined || controlledSearchKeyword !== undefined;
  const isSearchControlled = controlledSearchKeyword !== undefined;
  const resetSearchRef = useRef<((keyword: string) => void) | null>(null);
  const filterKeyword = searchKeyword;
  const changeKindFilter = useCallback((kind: string) => {
    if (controlledKindFilter === undefined) setLocalKindFilter(kind);
    onKindFilterChange?.(kind);
    if (pageRef.current > 1) onPageChangeRef.current(1);
  }, [controlledKindFilter, onKindFilterChange]);
  const handleSearchCommit = useCallback((keyword: string) => {
    if (controlledSearchKeyword === undefined) setLocalSearchKeyword(keyword);
    onSearchKeywordChange?.(keyword);
  }, [controlledSearchKeyword, onSearchKeywordChange]);
  const handleSearchImmediate = useCallback((keyword: string) => {
    setLocalSearchKeyword(keyword);
  }, []);
  // 程序化改动（清除筛选等）立即生效，不经过防抖。
  const changeSearchKeyword = useCallback((keyword: string) => {
    resetSearchRef.current?.(keyword);
    if (controlledSearchKeyword === undefined) setLocalSearchKeyword(keyword);
    onSearchKeywordChange?.(keyword);
    if (pageRef.current > 1) onPageChangeRef.current(1);
  }, [controlledSearchKeyword, onSearchKeywordChange]);

  const clearFilters = useCallback(() => {
    resetSearchRef.current?.("");
    if (controlledStatusFilter === undefined) setLocalStatusFilter("all");
    if (controlledKindFilter === undefined) setLocalKindFilter("all");
    if (controlledSearchKeyword === undefined) setLocalSearchKeyword("");
    if (onClearFilters) {
      onClearFilters();
      return;
    }
    onSearchKeywordChange?.("");
    onKindFilterChange?.("all");
    onStatusFilterChange?.("all");
    if (pageRef.current > 1) onPageChangeRef.current(1);
  }, [
    controlledKindFilter,
    controlledSearchKeyword,
    controlledStatusFilter,
    onClearFilters,
    onKindFilterChange,
    onSearchKeywordChange,
    onStatusFilterChange,
  ]);

  const [detailId, setDetailId] = useState<number | null>(null);
  const [detailSnapshot, setDetailSnapshot] = useState<Job | null>(null);
  const [retryCreatedJobId, setRetryCreatedJobId] = useState<number | null>(null);
  const [selectedJobIds, setSelectedJobIds] = useState<Set<number>>(new Set());
  const [cancelingJobIds, setCancelingJobIds] = useState<Set<number>>(() => new Set());
  const [removingJobIds, setRemovingJobIds] = useState<Set<number>>(() => new Set());
  const [pinFailedRetry, setPinFailedRetry] = useState<boolean>(() => readPinFailedRetryPreference());

  const togglePinFailedRetry = useCallback(() => {
    setPinFailedRetry(current => {
      const next = !current;
      try {
        window.localStorage?.setItem(pinFailedRetryStorageKey, next ? "1" : "0");
      } catch {
        // ignore storage errors in restricted environments
      }
      return next;
    });
  }, []);

  const detailIdRef = useRef(detailId);
  detailIdRef.current = detailId;
  const jobsRef = useRef(jobs);
  jobsRef.current = jobs;
  const tableLoadingRef = useRef(tableLoading);
  tableLoadingRef.current = tableLoading;
  const cancelingIdsRef = useRef(new Set<number>());
  const removingIdsRef = useRef(new Set<number>());
  const retryingRef = useRef(false);
  const bulkRetryingRef = useRef(false);
  const retryingAllFailedRef = useRef(false);

  const liveDetailJob = detailId === null ? undefined : jobs.find(job => job.id === detailId);
  const detailJob = liveDetailJob ?? (
    tableLoading && detailId !== null && detailSnapshot?.id === detailId ? detailSnapshot : undefined
  );

  useEffect(() => {
    if (liveDetailJob && liveDetailJob !== detailSnapshot) {
      setDetailSnapshot(liveDetailJob);
    }
  }, [liveDetailJob, detailSnapshot]);

  useEffect(() => {
    if (detailId !== null && !detailJob) {
      setDetailId(null);
      setDetailSnapshot(null);
      setRetryCreatedJobId(null);
    }
  }, [detailId, detailJob]);

  const openJobDetails = useCallback((id: number) => {
    const target = jobsRef.current.find(job => job.id === id) ?? null;
    setRetryCreatedJobId(null);
    setDetailSnapshot(target);
    setDetailId(target ? id : null);
  }, []);

  const closeJobDetails = useCallback(() => {
    setDetailId(null);
    setDetailSnapshot(null);
    setRetryCreatedJobId(null);
  }, []);

  const isJobFailed = (job: Job) => job.status === "failed";

  const filteredJobs = useMemo(() => {
    const keyword = filterKeyword.trim().toLowerCase();
    const base = serverFiltering
      ? jobs
      : jobs.filter((job) => {
          if (statusFilter === "active" && jobStatusBucket(job.status) !== "active") {
            return false;
          }
          if (statusFilter === "completed" && job.status !== "completed") {
            return false;
          }
          if (statusFilter === "failed" && !isJobFailed(job)) {
            return false;
          }
          if (statusFilter === "with_errors" && job.status !== "completed_with_errors") {
            return false;
          }
          if (kindFilter !== "all" && job.kind !== kindFilter) {
            return false;
          }
          if (!keyword) {
            return true;
          }
          return (
            (job.title || "").toLowerCase().includes(keyword) ||
            (job.input || "").toLowerCase().includes(keyword) ||
            String(job.id).includes(keyword) ||
            (job.error || "").toLowerCase().includes(keyword) ||
            (job.message || "").toLowerCase().includes(keyword)
          );
        });
    if (!pinFailedRetry) return base;
    const pinned: Job[] = [];
    const rest: Job[] = [];
    for (const job of base) {
      if (job.kind === "failed_retry") pinned.push(job);
      else rest.push(job);
    }
    return pinned.length > 0 ? [...pinned, ...rest] : base;
  }, [jobs, statusFilter, kindFilter, filterKeyword, serverFiltering, pinFailedRetry]);

  useEffect(() => {
    setSelectedJobIds(current => (current.size === 0 ? current : new Set()));
  }, [pagination.page, pagination.pageSize, statusFilter, kindFilter, filterKeyword]);

  useEffect(() => {
    if (tableLoading) {
      setSelectedJobIds(current => (current.size === 0 ? current : new Set()));
      return;
    }
    setSelectedJobIds(current => {
      if (current.size === 0) return current;
      const visible = new Set(filteredJobs.map(job => job.id));
      const next = new Set([...current].filter(id => visible.has(id)));
      return next.size === current.size ? current : next;
    });
  }, [filteredJobs, tableLoading]);

  const markCanceling = useCallback((ids: number[], active: boolean) => {
    ids.forEach(id => {
      if (active) cancelingIdsRef.current.add(id);
      else cancelingIdsRef.current.delete(id);
    });
    setCancelingJobIds(new Set(cancelingIdsRef.current));
  }, []);

  const markRemoving = useCallback((ids: number[], active: boolean) => {
    ids.forEach(id => {
      if (active) removingIdsRef.current.add(id);
      else removingIdsRef.current.delete(id);
    });
    setRemovingJobIds(new Set(removingIdsRef.current));
  }, []);

  const cancel = useMutation({
    mutationFn: cancelJob,
    onSuccess: () => {
      void invalidateWorkbenchQueries(queryClient);
      toast.success({ message: t("任务已取消") });
    },
    onError: notifyError(t("取消失败")),
    onSettled: (_data, _error, jobId) => {
      markCanceling([jobId], false);
    },
  });

  const retry = useMutation({
    mutationFn: retryJob,
    onSuccess: (job, retriedId) => {
      if (detailIdRef.current === retriedId) setRetryCreatedJobId(job.id);
      void invalidateWorkbenchQueries(queryClient);
      const href = `/tasks?q=${job.id}`;
      toast.success({
        message: t("已创建重试任务 #{{value0}}", { value0: job.id }),
        description: <a href={href} className="text-brand-600" onClick={handleSPALinkClick(href)}>{t("查看新任务")}</a>,
      });
    },
    onError: notifyError(t("重试失败")),
    onSettled: () => {
      retryingRef.current = false;
    },
  });

  const bulkCancel = useMutation({
    mutationFn: async (ids: number[]) => {
      const results = await runWithConcurrency(ids, BULK_ACTION_CONCURRENCY, async (id) => ({ id, job: await cancelJob(id) }));
      const succeeded: number[] = [];
      const errors: string[] = [];
      for (const result of results) {
        if (result.status === "fulfilled") succeeded.push(result.value.id);
        else errors.push(getErrorMessage(result.reason));
      }
      return { succeeded, errors };
    },
    onSuccess: ({ succeeded, errors }) => {
      if (succeeded.length > 0) {
        setSelectedJobIds(current => {
          const next = new Set(current);
          succeeded.forEach(id => next.delete(id));
          return next;
        });
      }
      if (errors.length === 0) {
        toast.success({ message: t("已取消 {{value0}} 个任务", { value0: succeeded.length }) });
      } else if (succeeded.length > 0) {
        toast.warning({
          message: t("已取消 {{value0}} 个任务，{{value1}} 个失败", { value0: succeeded.length, value1: errors.length }),
          description: errors[0],
        });
      } else {
        toast.error({ message: t("批量取消失败"), description: errors[0] });
      }
    },
    onError: notifyError(t("批量取消失败")),
    onSettled: (_data, _error, ids) => {
      markCanceling(ids, false);
      void invalidateWorkbenchQueries(queryClient);
    },
  });

  const bulkRetry = useMutation({
    mutationFn: async (ids: number[]) => {
      const results = await runWithConcurrency(ids, BULK_ACTION_CONCURRENCY, async (id) => ({ id, job: await retryJob(id) }));
      const succeeded: number[] = [];
      const errors: string[] = [];
      for (const result of results) {
        if (result.status === "fulfilled") succeeded.push(result.value.id);
        else errors.push(getErrorMessage(result.reason));
      }
      return { succeeded, errors };
    },
    onSuccess: ({ succeeded, errors }) => {
      if (succeeded.length > 0) {
        setSelectedJobIds(current => {
          const next = new Set(current);
          succeeded.forEach(id => next.delete(id));
          return next;
        });
      }
      if (errors.length === 0) {
        toast.success({ message: t("已创建 {{value0}} 个重试任务", { value0: succeeded.length }) });
      } else if (succeeded.length > 0) {
        toast.warning({
          message: t("已创建 {{value0}} 个重试任务，{{value1}} 个失败", { value0: succeeded.length, value1: errors.length }),
          description: errors[0],
        });
      } else {
        toast.error({ message: t("批量重试失败"), description: errors[0] });
      }
    },
    onError: notifyError(t("批量重试失败")),
    onSettled: () => {
      bulkRetryingRef.current = false;
      void invalidateWorkbenchQueries(queryClient);
    },
  });

  const bulkDelete = useMutation({
    mutationFn: async (ids: number[]) => {
      const results = await runWithConcurrency(ids, BULK_ACTION_CONCURRENCY, async (id) => ({ id, result: await deleteJob(id) }));
      const succeeded: number[] = [];
      const errors: string[] = [];
      for (const result of results) {
        if (result.status === "fulfilled") succeeded.push(result.value.id);
        else errors.push(getErrorMessage(result.reason));
      }
      return { succeeded, errors };
    },
    onSuccess: ({ succeeded, errors }) => {
      if (succeeded.length > 0) {
        succeeded.forEach(id => {
          if (detailIdRef.current === id) closeJobDetails();
          removeJobFromCaches(queryClient, id);
        });
        setSelectedJobIds(current => {
          const next = new Set(current);
          succeeded.forEach(id => next.delete(id));
          return next;
        });
      }
      if (errors.length === 0) {
        toast.success({ message: t("已删除 {{value0}} 个任务", { value0: succeeded.length }) });
      } else if (succeeded.length > 0) {
        toast.warning({
          message: t("已删除 {{value0}} 个任务，{{value1}} 个失败", { value0: succeeded.length, value1: errors.length }),
          description: errors[0],
        });
      } else {
        toast.error({ message: t("批量删除失败"), description: errors[0] });
      }
    },
    onError: notifyError(t("批量删除失败")),
    onSettled: (_data, _error, ids) => {
      markRemoving(ids, false);
      void invalidateWorkbenchQueries(queryClient);
    },
  });

  const removeJob = useMutation({
    mutationFn: deleteJob,
    onSuccess: (_result, deletedId) => {
      if (detailIdRef.current === deletedId) {
        closeJobDetails();
      }
      setSelectedJobIds(current => {
        if (!current.has(deletedId)) return current;
        const next = new Set(current);
        next.delete(deletedId);
        return next;
      });
      removeJobFromCaches(queryClient, deletedId);
      void invalidateWorkbenchQueries(queryClient);
      toast.success({ message: t("任务已删除") });
    },
    onError: notifyError(t("删除失败")),
    onSettled: (_data, _error, deletedId) => {
      markRemoving([deletedId], false);
    },
  });

  const retryAllFailed = useMutation({
    mutationFn: retryFailedTweets,
    onSuccess: (newJob) => {
      void invalidateWorkbenchQueries(queryClient);
      toast.success({
        message: t("已创建重试任务"),
        description: newJob.title || t("失败推文已重新加入执行队列"),
      });
    },
    onError: notifyError(t("重试失败")),
    onSettled: () => {
      retryingAllFailedRef.current = false;
    },
  });

  const handleCancelJob = useCallback((id: number) => {
    if (tableLoadingRef.current || cancelingIdsRef.current.has(id) || removingIdsRef.current.has(id)) return;
    markCanceling([id], true);
    cancel.mutate(id);
  }, [cancel.mutate, markCanceling]);

  const handleRemoveJob = useCallback((id: number) => {
    if (tableLoadingRef.current || removingIdsRef.current.has(id) || cancelingIdsRef.current.has(id)) return;
    markRemoving([id], true);
    removeJob.mutate(id);
  }, [markRemoving, removeJob.mutate]);

  const handleBulkCancel = useCallback((ids: number[]) => {
    if (tableLoadingRef.current) return;
    const eligible = ids.filter(id => !cancelingIdsRef.current.has(id) && !removingIdsRef.current.has(id));
    if (eligible.length === 0) return;
    markCanceling(eligible, true);
    bulkCancel.mutate(eligible);
  }, [bulkCancel.mutate, markCanceling]);

  const handleBulkRetry = useCallback((ids: number[]) => {
    if (tableLoadingRef.current || bulkRetryingRef.current || retryingRef.current) return;
    const eligible = ids.filter(id => !cancelingIdsRef.current.has(id) && !removingIdsRef.current.has(id));
    if (eligible.length === 0) return;
    bulkRetryingRef.current = true;
    bulkRetry.mutate(eligible);
  }, [bulkRetry.mutate]);

  const handleBulkDelete = useCallback((ids: number[]) => {
    if (tableLoadingRef.current) return;
    const eligible = ids.filter(id => !removingIdsRef.current.has(id) && !cancelingIdsRef.current.has(id));
    if (eligible.length === 0) return;
    markRemoving(eligible, true);
    bulkDelete.mutate(eligible);
  }, [bulkDelete.mutate, markRemoving]);

  const hasActiveFilter =
    statusFilter !== "all" || kindFilter !== "all" || filterKeyword.trim() !== "";

  const handleRetryAllFailed = useCallback(() => {
    if (retryingAllFailedRef.current) return;
    retryingAllFailedRef.current = true;
    retryAllFailed.mutate();
  }, [retryAllFailed.mutate]);

  const bucketCounts = useMemo(() => {
    if (filterCounts) return null;
    const counts = { active: 0, completed: 0, failed: 0, withErrors: 0 };
    for (const job of jobs) {
      if (isJobFailed(job)) {
        counts.failed += 1;
      } else if (job.status === "completed_with_errors") {
        counts.withErrors += 1;
      } else if (jobStatusBucket(job.status) === "active") {
        counts.active += 1;
      } else if (job.status === "completed") {
        counts.completed += 1;
      }
    }
    return counts;
  }, [jobs, filterCounts]);

  const globalFilterCounts = useMemo(() => filterCounts ?? {
    all: jobs.length,
    active: bucketCounts?.active ?? 0,
    completed: bucketCounts?.completed ?? 0,
    failed: bucketCounts?.failed ?? 0,
    withErrors: bucketCounts?.withErrors ?? 0,
  }, [filterCounts, jobs.length, bucketCounts]);

  const selectedJobs = useMemo(
    () => filteredJobs.filter(job => selectedJobIds.has(job.id)),
    [filteredJobs, selectedJobIds],
  );
  const cancelableSelectedIds = useMemo(
    () => selectedJobs.filter(job => cancelableStatuses.includes(job.status)).map(job => job.id),
    [selectedJobs],
  );
  const retryableSelectedIds = useMemo(
    () => selectedJobs.filter(job => retryableStatuses.includes(job.status)).map(job => job.id),
    [selectedJobs],
  );
  const deletableSelectedIds = useMemo(
    () => selectedJobs.filter(job => isJobTerminal(job.status)).map(job => job.id),
    [selectedJobs],
  );
  const allVisibleSelected = useMemo(
    () => filteredJobs.length > 0 && filteredJobs.every(job => selectedJobIds.has(job.id)),
    [filteredJobs, selectedJobIds],
  );
  const filteredJobsRef = useRef(filteredJobs);
  filteredJobsRef.current = filteredJobs;
  const toggleSelected = useCallback((id: number, checked: boolean) => {
    if (tableLoadingRef.current) return;
    setSelectedJobIds(current => {
      const next = new Set(current);
      if (checked) next.add(id); else next.delete(id);
      return next;
    });
  }, []);
  const toggleAllVisible = useCallback((checked: boolean) => {
    if (tableLoadingRef.current) return;
    setSelectedJobIds(current => {
      const next = new Set(current);
      filteredJobsRef.current.forEach(job => checked ? next.add(job.id) : next.delete(job.id));
      return next;
    });
  }, []);
  const jobRowKey = useCallback((job: Job) => job.id, []);

  // 把 mutation 的瞬时状态收敛成标量，列定义不必随 useMutation 返回的新对象每次重建。
  const retryPendingId = retry.isPending ? retry.variables : undefined;
  const retryGloballyDisabled = retryPendingId !== undefined || bulkRetry.isPending;
  const handleRetryJob = useCallback((id: number) => {
    if (
      tableLoadingRef.current ||
      cancelingIdsRef.current.has(id) ||
      removingIdsRef.current.has(id) ||
      retryingRef.current ||
      bulkRetryingRef.current
    ) return;
    retryingRef.current = true;
    retry.mutate(id);
  }, [retry.mutate]);

  const columns = useMemo<TableColumn<Job>[]>(() => [
    {
      key: "select",
      title: (
        <Checkbox
          aria-label={t("选择当前页任务")}
          checked={allVisibleSelected}
          indeterminate={selectedJobs.length > 0 && !allVisibleSelected}
          disabled={tableLoading || filteredJobs.length === 0}
          onChange={event => toggleAllVisible(event.target.checked === true)}
        />
      ),
      width: 42,
      render: record => (
        <JobSelectCell
          id={record.id}
          checked={selectedJobIds.has(record.id)}
          disabled={tableLoading}
          onToggle={toggleSelected}
        />
      ),
    },
    {
      key: "title",
      title: t("任务目标 / 描述"),
      render: (record) => <JobTitleCell job={record} pinned={pinFailedRetry && record.kind === "failed_retry"} onOpenDetails={openJobDetails} />,
    },
    {
      key: "kind",
      title: t("类型"),
      width: 128,
      render: (record) => <JobKindCell job={record} />,
    },
    {
      key: "status",
      title: t("当前状态"),
      width: 148,
      render: (record) => <JobProgress job={record} compact />,
    },
    {
      key: "updatedAt",
      title: t("更新时间"),
      width: 140,
      render: (record) => <JobUpdatedCell updatedAt={record.updatedAt} />,
    },
    {
      key: "action",
      title: t("操作"),
      /* 详情 + 取消/重试 + 删除，四枚控件固定占位以保证各行对齐。 */
      width: 184,
      align: "right",
      render: record => (
        <JobActionCell
          id={record.id}
          status={record.status}
          includeDetails
          isCanceling={cancelingJobIds.has(record.id)}
          isRemoving={removingJobIds.has(record.id)}
          isRetrying={retryPendingId === record.id}
          retryDisabled={retryGloballyDisabled}
          tableLoading={tableLoading}
          onOpenDetails={openJobDetails}
          onCancel={handleCancelJob}
          onRetry={handleRetryJob}
          onRemove={handleRemoveJob}
        />
      ),
    },
  ], [allVisibleSelected, cancelingJobIds, filteredJobs.length, handleCancelJob, handleRemoveJob, handleRetryJob, i18n.resolvedLanguage, openJobDetails, pinFailedRetry, removingJobIds, retryGloballyDisabled, retryPendingId, selectedJobIds, selectedJobs.length, tableLoading, toggleAllVisible, toggleSelected]);

  const summaryLabel = hasActiveFilter
    ? serverFiltering
      ? t("匹配 {{value0}} 条任务", { value0: pagination.total })
      : t("本页匹配 {{value0}} 条（共 {{value1}} 个任务）", { value0: filteredJobs.length, value1: pagination.total })
    : t("共 {{value0}} 个下载任务", { value0: pagination.total });

  const paginationFooter = useMemo(() => (
    <Pagination
      page={pagination.page}
      pageSize={pagination.pageSize}
      total={pagination.total}
      onPageChange={onPageChange}
      onPageSizeChange={onPageSizeChange}
      totalLabel={() => summaryLabel}
    />
  ), [onPageChange, onPageSizeChange, pagination.page, pagination.pageSize, pagination.total, summaryLabel]);

  return (
    <div className="workspace-page task-center">
      {/* KPI 总览卡片 */}
      <TaskOverviewCards
        counts={globalFilterCounts}
        statusFilter={statusFilter}
        serverFiltering={serverFiltering}
        onSelectStatus={(next) => changeStatusFilter(next === statusFilter && next !== "all" ? "all" : next)}
      />

      {/* 过滤筛选工具栏 */}
      <TaskFilterToolbar
        statusFilter={statusFilter}
        onStatusFilterChange={changeStatusFilter}
        kindFilter={kindFilter}
        onKindFilterChange={changeKindFilter}
        searchKeyword={searchKeyword}
        isSearchControlled={isSearchControlled}
        onSearchCommit={handleSearchCommit}
        onSearchImmediate={handleSearchImmediate}
        resetSearchRef={resetSearchRef}
        serverFiltering={serverFiltering}
        isMobile={isMobile}
        page={pagination.page}
        onPageChange={onPageChange}
        globalFilterCounts={globalFilterCounts}
        failedTweetCount={failedTweetCount}
        retryAllFailedPending={retryAllFailed.isPending}
        onRetryAllFailed={handleRetryAllFailed}
        onOpenFailedDrawer={onOpenFailedDrawer}
        onOpenCreateModal={onOpenCreateModal}
        pinFailedRetry={pinFailedRetry}
        onTogglePinFailedRetry={togglePinFailedRetry}
      />

      {hasActiveFilter && (
        <div className="active-filter-tags">
          <span className="task-filter-anchor">
            <SlidersHorizontal className="size-3.5" aria-hidden="true" />
            <span>{t("筛选条件")}</span>
          </span>
          {statusFilter !== "all" && (
            <Button
              size="small"
              type="tertiary"
              className="filter-chip"
              icon={<X size={12} />}
              iconPosition="right"
              aria-label={`${t("移除筛选")} ${statusFilter === "active" ? t("下载中") : statusFilter === "completed" ? t("已完成") : statusFilter === "with_errors" ? t("部分失败") : t("失败")}`}
              onClick={() => changeStatusFilter("all")}
            >
              {t("当前状态")}: {statusFilter === "active" ? t("下载中") : statusFilter === "completed" ? t("已完成") : statusFilter === "with_errors" ? t("部分失败") : t("失败")}
            </Button>
          )}
          {kindFilter !== "all" && (
            <Button
              size="small"
              type="tertiary"
              className="filter-chip"
              icon={<X size={12} />}
              iconPosition="right"
              aria-label={`${t("移除筛选")} ${kindLabel(kindFilter as Job["kind"])}`}
              onClick={() => changeKindFilter("all")}
            >
              {t("类型")}: {kindLabel(kindFilter as Job["kind"])}
            </Button>
          )}
          {filterKeyword.trim() !== "" && (
            <Button
              size="small"
              type="tertiary"
              className="filter-chip"
              icon={<X size={12} />}
              iconPosition="right"
              aria-label={`${t("移除筛选")} ${filterKeyword.trim()}`}
              onClick={() => changeSearchKeyword("")}
            >
              {filterKeyword.trim()}
            </Button>
          )}
          {!(isMobile && filteredJobs.length === 0) && (
            <Button size="small" theme="borderless" type="tertiary" icon={<X className="size-4" />} onClick={clearFilters}>
              {t("清除筛选")}
            </Button>
          )}
        </div>
      )}

      {pinFailedRetry && failedTweetCount > 0 && (
        <Alert
          type="warning"
          showIcon
          message={t("当前有 {{value0}} 条失败推文待重试", { value0: failedTweetCount })}
          action={
            <div className="flex flex-wrap items-center gap-2">
              <Button
                size="small"
                type="tertiary"
                icon={<RotateCcw className="size-4" />}
                loading={retryAllFailed.isPending}
                disabled={retryAllFailed.isPending}
                onClick={handleRetryAllFailed}
              >
                {t("重试失败推文")}
              </Button>
              <Button size="small" type="tertiary" icon={<AlertCircle className="size-4" />} onClick={onOpenFailedDrawer}>
                {t("查看失败队列")}
              </Button>
            </div>
          }
        />
      )}

      {selectedJobs.length > 0 && (
        <div className="task-bulk-toolbar" role="toolbar" aria-label={t("批量操作")}>
          <span className="task-bulk-count">
            <CheckSquare className="size-4 shrink-0" aria-hidden="true" />
            <span>{t("已选择 {{value0}} 个任务", { value0: selectedJobs.length })}</span>
          </span>
          <div className="task-bulk-actions">
            {cancelableSelectedIds.length > 0 && (
              <Button
                type="danger"
                theme="light"
                size="small"
                icon={<XCircle className="size-4" />}
                loading={bulkCancel.isPending}
                disabled={tableLoading || bulkCancel.isPending || bulkRetry.isPending || bulkDelete.isPending}
                onClick={() => handleBulkCancel(cancelableSelectedIds)}
              >
                {t("批量取消")}
              </Button>
            )}
            {retryableSelectedIds.length > 0 && (
              <Button
                size="small"
                type="primary"
                theme="light"
                icon={<RotateCcw className="size-4" />}
                loading={bulkRetry.isPending}
                disabled={tableLoading || bulkCancel.isPending || bulkRetry.isPending || bulkDelete.isPending}
                onClick={() => handleBulkRetry(retryableSelectedIds)}
              >
                {t("批量重试")}
              </Button>
            )}
            {deletableSelectedIds.length > 0 && (
              <Popconfirm
                title={t("批量删除")}
                description={t("确认删除选中的 {{value0}} 个已结束任务？", { value0: deletableSelectedIds.length })}
                okText={t("删除")}
                cancelText={t("取消")}
                disabled={tableLoading || bulkCancel.isPending || bulkRetry.isPending || bulkDelete.isPending}
                onConfirm={() => handleBulkDelete(deletableSelectedIds)}
              >
                <Button
                  size="small"
                  type="danger"
                  theme="light"
                  icon={<Trash2 className="size-4" />}
                  loading={bulkDelete.isPending}
                  disabled={tableLoading || bulkCancel.isPending || bulkRetry.isPending || bulkDelete.isPending}
                >
                  {t("批量删除")}
                </Button>
              </Popconfirm>
            )}
            <Button size="small" theme="borderless" type="tertiary" icon={<X className="size-4" />} disabled={tableLoading} onClick={() => setSelectedJobIds(new Set())}>{t("清除选择")}</Button>
          </div>
        </div>
      )}

      {/* 任务核心数据表格 */}
      {isMobile ? (
        <div className="min-w-0 space-y-4">
          {filteredJobs.length > 0 && (
            <div className="mobile-job-toolbar">
              <Checkbox
                aria-label={t("选择当前页任务")}
                checked={allVisibleSelected}
                indeterminate={selectedJobs.length > 0 && !allVisibleSelected}
                disabled={tableLoading || filteredJobs.length === 0}
                onChange={event => toggleAllVisible(event.target.checked === true)}
              >
                {t("全选本页")}
              </Checkbox>
              <span>{summaryLabel}</span>
            </div>
          )}
          <LoadingOverlay loading={tableLoading}>
            {filteredJobs.length === 0 ? (
              <Empty className="task-empty-state" description={hasActiveFilter ? t(serverFiltering ? "没有匹配的任务" : "本页没有匹配的任务") : t("暂无任务")}>
                {hasActiveFilter && <Button icon={<X className="size-4" />} onClick={clearFilters}>{t("清除筛选")}</Button>}
              </Empty>
            ) : (
              <ul aria-label={t("任务列表")} className="mobile-job-list">
                {filteredJobs.map((job) => (
                  <MobileJobCard
                    key={job.id}
                    job={job}
                    pinned={pinFailedRetry && job.kind === "failed_retry"}
                    selected={selectedJobIds.has(job.id)}
                    selectionDisabled={tableLoading}
                    isCanceling={cancelingJobIds.has(job.id)}
                    isRemoving={removingJobIds.has(job.id)}
                    isRetrying={retryPendingId === job.id}
                    retryDisabled={retryGloballyDisabled}
                    onSelect={toggleSelected}
                    onCancel={handleCancelJob}
                    onRetry={handleRetryJob}
                    onRemove={handleRemoveJob}
                    onOpenDetails={openJobDetails}
                  />
                ))}
              </ul>
            )}
          </LoadingOverlay>
          {paginationFooter}
        </div>
      ) : (
          <Table<Job>
            columns={columns}
            data={filteredJobs}
            rowKey={jobRowKey}
            loading={tableLoading}
            className="task-table data-table"
            emptyText={hasActiveFilter ? t(serverFiltering ? "没有匹配的任务" : "本页没有匹配的任务") : t("暂无任务")}
            footer={paginationFooter}
          />
      )}
      <Drawer
        open={Boolean(detailJob)}
        onClose={closeJobDetails}
        width="min(100vw, 860px)"
        title={
          detailJob ? (
            <div className="task-detail-drawer-title">
              <Avatar color={jobKindAvatarColor(detailJob.kind)} size="small" className="shrink-0">
                <JobKindIcon kind={detailJob.kind} className="size-4" />
              </Avatar>
              <span className="min-w-0 truncate">{detailJob.title || kindLabel(detailJob.kind)}</span>
              <Tag tone={jobKindTagTone(detailJob.kind)} size="sm" className="shrink-0">
                {kindLabel(detailJob.kind)}
              </Tag>
            </div>
          ) : (
            t("任务详情")
          )
        }
        className="task-detail-drawer"
      >
        {detailJob && <>
          <div className={cn("task-detail-summary", `task-detail-summary--${getJobAccentTone(detailJob.status)}`)}>
            <JobProgress job={detailJob} />
            {detailJob.input && (
              <div className="task-detail-input-row">
                <span className="task-detail-input-label">{t("目标")}</span>
                <code className="task-detail-input-value" title={detailJob.input}>{detailJob.input}</code>
                <CopyButton value={detailJob.input} label={t("复制链接")} />
              </div>
            )}
          </div>
          {retryCreatedJobId && (
            <Alert
              type="success"
              message={t("重试任务已创建")}
              action={
                <a
                  href={`/tasks?q=${retryCreatedJobId}`}
                  className="text-brand-600"
                  onClick={handleSPALinkClick(`/tasks?q=${retryCreatedJobId}`)}
                >
                  {t("查看新任务")}
                </a>
              }
            />
          )}
          <ExpandedJobDetails
            key={detailJob.id}
            job={detailJob}
            onRetry={() => handleRetryJob(detailJob.id)}
            retryingJobId={retryPendingId}
            retryDisabled={retryGloballyDisabled || tableLoading || cancelingJobIds.has(detailJob.id) || removingJobIds.has(detailJob.id)}
          />
        </>}
      </Drawer>
    </div>
  );
});

const TaskOverviewCards = React.memo(function TaskOverviewCards({
  counts,
  statusFilter,
  serverFiltering,
  onSelectStatus,
}: {
  counts: { all: number; active: number; completed: number; failed: number; withErrors: number };
  statusFilter: StatusFilterType;
  serverFiltering: boolean;
  onSelectStatus: (status: StatusFilterType) => void;
}) {
  useTranslation();
  const items: Array<{
    key: StatusFilterType;
    label: string;
    value: number;
    tone: "neutral" | "brand" | "success" | "warning" | "danger";
    icon: React.ReactNode;
    live?: boolean;
  }> = [
    { key: "all", label: t("全部"), value: counts.all, tone: "neutral", icon: <Layers className="size-4" /> },
    { key: "active", label: t("下载中"), value: counts.active, tone: "brand", icon: <Activity className="size-4" />, live: counts.active > 0 },
    { key: "completed", label: t("已完成"), value: counts.completed, tone: "success", icon: <CheckCircle2 className="size-4" /> },
    { key: "with_errors", label: t("部分失败"), value: counts.withErrors, tone: "warning", icon: <AlertTriangle className="size-4" /> },
    { key: "failed", label: t("失败"), value: counts.failed, tone: "danger", icon: <XCircle className="size-4" /> },
  ];

  return (
    <section className="task-kpi-grid" aria-label={t("任务调度中心")}>
      {items.map((item) => {
        const isActive = statusFilter === item.key;
        const share = counts.all > 0 && item.key !== "all" ? Math.round((item.value / counts.all) * 100) : null;
        return (
          <button
            key={item.key}
            type="button"
            className={cn(
              "task-kpi-card",
              `task-kpi-card--${item.tone}`,
              isActive && "is-active",
              item.value === 0 && !isActive && "is-zero",
            )}
            aria-pressed={isActive}
            onClick={() => onSelectStatus(item.key)}
          >
            <span className="task-kpi-head">
              <span className="task-kpi-label">
                {item.live && <span className="task-kpi-live-dot" aria-hidden="true" />}
                <span>{item.label}</span>
              </span>
              <span className="task-kpi-icon" aria-hidden="true">{item.icon}</span>
            </span>
            <span className="task-kpi-body">
              <span className="task-kpi-value">{item.value}</span>
              {item.key === "all" ? (
                <span className="task-kpi-hint">{serverFiltering ? t("全量筛选") : t("本页筛选")}</span>
              ) : share !== null ? (
                <span className="task-kpi-share">{share}%</span>
              ) : null}
            </span>
          </button>
        );
      })}
    </section>
  );
});

// 每个单元格自己 useTranslation()：语言切换会通过 context 触发重渲染，
// React.memo 只拦住"任务对象没变"的普通列表刷新。
const JobSelectCell = React.memo(function JobSelectCell({
  id,
  checked,
  disabled,
  onToggle,
}: {
  id: number;
  checked: boolean;
  disabled: boolean;
  onToggle: (id: number, checked: boolean) => void;
}) {
  useTranslation();
  return (
    <Checkbox
      aria-label={t("选择任务 #{{value0}}", { value0: id })}
      checked={checked}
      disabled={disabled}
      onChange={event => onToggle(id, event.target.checked === true)}
    />
  );
});

const JobActionCell = React.memo(function JobActionCell({
  id,
  status,
  includeDetails = false,
  isCanceling,
  isRemoving,
  isRetrying,
  retryDisabled,
  tableLoading,
  onOpenDetails,
  onCancel,
  onRetry,
  onRemove,
}: {
  id: number;
  status: Job["status"];
  includeDetails?: boolean;
  isCanceling: boolean;
  isRemoving: boolean;
  isRetrying: boolean;
  retryDisabled: boolean;
  tableLoading: boolean;
  onOpenDetails: (id: number) => void;
  onCancel: (id: number) => void;
  onRetry: (id: number) => void;
  onRemove: (id: number) => void;
}) {
  useTranslation();
  const isRowMutating = isCanceling || isRemoving;
  const canCancel = cancelableStatuses.includes(status);
  const canRetry = retryableStatuses.includes(status);
  const canRemove = isJobTerminal(status);
  const removeDisabled = tableLoading || isRowMutating || !canRemove;
  return (
    <div className="task-action-cell">
      {includeDetails && (
        <Button
          theme="borderless"
          type="tertiary"
          icon={<FolderCheck className="size-4" />}
          aria-label={t("查看任务详情")}
          title={t("查看详情")}
          onClick={() => onOpenDetails(id)}
        />
      )}
      <Button
        theme="borderless"
        type="danger"
        icon={<XCircle className="size-4" />}
        loading={isCanceling}
        disabled={tableLoading || isRowMutating || !canCancel}
        aria-busy={isCanceling}
        aria-label={t("取消")}
        title={t("取消")}
        onClick={() => onCancel(id)}
      />
      <Button
        theme="borderless"
        type="tertiary"
        icon={<RotateCcw className="size-4" />}
        loading={isRetrying}
        aria-busy={isRetrying}
        disabled={tableLoading || retryDisabled || isRowMutating || !canRetry}
        aria-label={t("重试")}
        title={t("重试")}
        onClick={() => onRetry(id)}
      />
      <Popconfirm
        title={t("删除任务")}
        description={t("确定删除任务 #JOB-{{value0}}？该任务的下载索引会一并移除，磁盘上的媒体文件不受影响。", { value0: id })}
        okText={t("删除")}
        cancelText={t("取消")}
        disabled={removeDisabled}
        onConfirm={() => onRemove(id)}
      >
        <Button
          theme="borderless"
          type="danger"
          icon={<Trash2 className={cn("size-4", canRemove ? "text-danger" : "text-fg-subtle")} />}
          loading={isRemoving}
          disabled={removeDisabled}
          aria-busy={isRemoving}
          aria-label={t("删除任务")}
          title={t("删除任务")}
        />
      </Popconfirm>
    </div>
  );
});

const JobTitleCell = React.memo(function JobTitleCell({ job, pinned = false, onOpenDetails }: { job: Job; pinned?: boolean; onOpenDetails: (id: number) => void }) {
  useTranslation();
  return (
    <div className="task-title-cell">
      <Avatar color={jobKindAvatarColor(job.kind)} className="task-kind-avatar">
        <JobKindIcon kind={job.kind} className="size-4" />
      </Avatar>
      <div className="min-w-0 flex-1">
        <div className="task-title-row">
          {pinned && <Tag tone="warning" size="sm" className="shrink-0">{t("已置顶")}</Tag>}
          <Button theme="borderless" type="tertiary" className="task-title-link" onClick={() => onOpenDetails(job.id)} title={job.title || kindLabel(job.kind)}>
            {job.title || kindLabel(job.kind)}
          </Button>
        </div>
        <div className="task-title-meta" title={job.input}>
          <span className="task-title-input">{t("目标: ")}{job.input}</span>
          <span className="task-id-chip">#JOB-{job.id}</span>
        </div>
      </div>
    </div>
  );
});

const JobKindCell = React.memo(function JobKindCell({ job }: { job: Job }) {
  useTranslation();
  return (
    <Tag tone={jobKindTagTone(job.kind)} className="task-kind-tag" icon={<JobKindIcon kind={job.kind} />}>
      {kindLabel(job.kind)}
    </Tag>
  );
});

const JobUpdatedCell = React.memo(function JobUpdatedCell({ updatedAt }: { updatedAt: string }) {
  return (
    <span className="task-updated-time tabular-nums">
      {formatDateTime(updatedAt)}
    </span>
  );
});

const JobProgress = React.memo(function JobProgress({ job, compact = false }: { job: Job; compact?: boolean }) {
  useTranslation();
  const percent = clampPercent(job.progress);
  const meta = getJobStatusPresentation(job.status);
  const { displayMsg, tooltip, hasError } = getJobProgressDisplay(job);
  const active = job.status === "resolving" || job.status === "downloading";
  const accent = getJobAccentTone(job.status);
  const countOnly = job.kind === "user" && active;
  const showBar = job.kind === "following" ? active : job.kind !== "user" && job.status === "downloading";
  const archive = job.kind === "following" || job.kind === "user";
  const tag = <Tag tone={meta.tone} icon={meta.icon}>{meta.label}</Tag>;
  const ariaLabel = countOnly ? meta.label : `${meta.label} · ${percent}%`;
  const tooltipContent = (
    <div className="task-progress-tooltip">
      <div className="flex items-center justify-between gap-4 font-medium">
        <span>{meta.label}</span>{!countOnly && <span className="tabular-nums">{percent}%</span>}
      </div>
      {!countOnly && (
        <div className="task-tooltip-track" aria-hidden="true">
          <div className={cn("task-tooltip-fill", `task-tooltip-fill--${accent}`)} style={{ width: `${percent}%` }} />
        </div>
      )}
      <div className={cn("mt-2", hasError && "font-medium")}>{displayMsg}</div>
      {tooltip !== displayMsg && <div className="mt-2 whitespace-pre-wrap">{tooltip}</div>}
    </div>
  );
  if (compact) {
    return (
      <Tooltip content={tooltipContent}>
        <span className="task-progress-tag-trigger" tabIndex={0} aria-label={ariaLabel}>
          <span className="task-progress-compact-row">
            {tag}
            {active && !countOnly && (
              <span className="task-progress-compact-pct" aria-hidden="true">{percent}%</span>
            )}
          </span>
          {showBar && (
            <span className="task-progress-mini-track" aria-hidden="true">
              <span className="task-progress-mini-fill" style={{ width: `${percent}%` }} />
            </span>
          )}
        </span>
      </Tooltip>
    );
  }
  const content = (
    <div className={cn("task-progress", `task-progress--${accent}`)} aria-label={ariaLabel}>
      <div className="task-progress-head">
        {hasError ? (
          <Tooltip content={tooltipContent}>
            <span className="task-progress-tag-trigger" tabIndex={0} aria-label={meta.label}>{tag}</span>
          </Tooltip>
        ) : tag}
        {showBar && <span className="task-progress-percent">{percent}%</span>}
      </div>
      {showBar && <Progress percent={percent} showInfo={false} aria-label={job.kind === "following" ? t("执行进度") : t("下载进度")} />}
      {!hasError && <span className={cn("task-progress-message", archive && "task-archive-message")}>{displayMsg}</span>}
    </div>
  );
  return hasError ? content : <Tooltip content={tooltipContent}>{content}</Tooltip>;
});

const MobileJobCard = React.memo(function MobileJobCard({
  job,
  pinned = false,
  selected,
  selectionDisabled,
  isCanceling,
  isRemoving,
  isRetrying,
  retryDisabled,
  onSelect,
  onCancel,
  onRetry,
  onRemove,
  onOpenDetails,
}: {
  job: Job;
  pinned?: boolean;
  selected: boolean;
  selectionDisabled: boolean;
  isCanceling: boolean;
  isRemoving: boolean;
  isRetrying: boolean;
  retryDisabled: boolean;
  onSelect: (id: number, checked: boolean) => void;
  onCancel: (id: number) => void;
  onRetry: (id: number) => void;
  onRemove: (id: number) => void;
  onOpenDetails: (id: number) => void;
}) {
  useTranslation();
  const accent = getJobAccentTone(job.status);
  return (
    <li className={cn("mobile-job-card min-w-0 overflow-hidden rounded-card border border-line bg-surface", `mobile-job-card--${accent}`, selected && "is-selected")}>
      <div className="space-y-3 p-3">
        <div className="mobile-job-heading">
          <Checkbox
            aria-label={t("选择任务 #{{value0}}", { value0: job.id })}
            checked={selected}
            disabled={selectionDisabled}
            onChange={event => onSelect(job.id, event.target.checked === true)}
          />
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-1.5">
              {pinned && <Tag tone="warning" size="sm">{t("已置顶")}</Tag>}
              <h2 className="break-words text-sm font-semibold text-fg">
                <button
                  type="button"
                  className="mobile-job-title-btn"
                  onClick={() => onOpenDetails(job.id)}
                >
                  {job.title || kindLabel(job.kind)}
                </button>
              </h2>
            </div>
            <p className="mt-1 break-all text-xs text-fg-muted">{job.input}</p>
          </div>
          <JobProgress job={job} />
        </div>
        <div className="mobile-job-meta">
          <Tag tone={jobKindTagTone(job.kind)} size="sm" icon={<JobKindIcon kind={job.kind} />}>{kindLabel(job.kind)}</Tag>
          <span className="task-id-chip">#JOB-{job.id}</span>
          <time className="ml-auto text-xs tabular-nums" dateTime={job.updatedAt}>{formatDateTime(job.updatedAt)}</time>
        </div>
        <div className="mobile-job-actions">
          <JobActionCell
            id={job.id}
            status={job.status}
            includeDetails
            isCanceling={isCanceling}
            isRemoving={isRemoving}
            isRetrying={isRetrying}
            retryDisabled={retryDisabled}
            tableLoading={selectionDisabled}
            onOpenDetails={onOpenDetails}
            onCancel={onCancel}
            onRetry={onRetry}
            onRemove={onRemove}
          />
        </div>
      </div>
    </li>
  );
});

function JobErrorAlert({ job }: { job: Job }) {
  const { i18n } = useTranslation();
  const groups = useMemo(() => parseAggregatedErrors(job.error), [job.error, i18n.resolvedLanguage]);
  const [copied, setCopied] = useState(false);
  const copiedTimerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (copiedTimerRef.current !== null) window.clearTimeout(copiedTimerRef.current);
    };
  }, []);

  const handleCopy = async () => {
    const textToCopy = [
      t("任务 ID: #{{value0}}", { value0: job.id }),
      t("任务状态: {{value0}}", { value0: job.status }),
      job.message ? t("状态描述: {{value0}}", { value0: job.message }) : "",
      job.error ? t("错误详情:\n{{value0}}", { value0: job.error }) : "",
    ]
      .filter(Boolean)
      .join("\n");

    const ok = await writeClipboard(textToCopy);
    if (!mountedRef.current) return;
    if (!ok) {
      toast.warning({
        message: t("复制失败"),
        description: t("当前浏览器环境不支持自动复制，请手动复制错误信息"),
      });
      return;
    }
    setCopied(true);
    if (copiedTimerRef.current !== null) window.clearTimeout(copiedTimerRef.current);
    copiedTimerRef.current = window.setTimeout(() => {
      copiedTimerRef.current = null;
      if (mountedRef.current) setCopied(false);
    }, 2000);
  };

  const title = job.status === "failed" ? t("任务执行失败") : t("任务处理存在异常或部分失败");

  return (
    <Alert
      type="error"
      showIcon
      className="task-error-alert border-danger/30"
      message={
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span>{title}</span>
          <Button
            theme="borderless"
            type="danger"
            onClick={() => void handleCopy()}
            icon={copied ? <Check className="size-4 text-success" /> : <Copy className="size-4" />}
          >
            {copied ? t("已复制诊断信息") : t("复制错误信息")}
          </Button>
        </div>
      }
      description={
        <div className="mt-2 space-y-2.5">
          {groups.length === 0 ? (
            <div className="font-mono text-xs text-danger-strong font-medium break-all">
              {job.error || job.message || t("未知异常，任务未能成功完成")}
            </div>
          ) : (
            <div className="space-y-2">
              {groups.map((group) => {
                const visibleTargets = group.targets;
                const hiddenCount =
                  group.count > group.targets.length ? group.count - group.targets.length : 0;

                return (
                  <div
                    key={group.id}
                    className="task-error-group space-y-2"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex items-center gap-1.5 min-w-0">
                        <AlertCircle className="size-3.5 text-danger shrink-0" />
                        <span className="text-xs font-semibold text-danger-strong break-all">
                          {group.reason}
                        </span>
                      </div>
                      <div className="flex items-center gap-1.5 shrink-0">
                        {group.action && (
                          <Tag size="sm" tone="neutral">
                            {group.action}
                          </Tag>
                        )}
                        <Tag size="sm" tone="danger" className="font-semibold">
                          {group.count} {group.countUnit ? t("种异常") : t("个失败")}
                        </Tag>
                      </div>
                    </div>

                    {group.targets.length > 0 && (
                      <div className="space-y-1.5 pt-1.5 border-t border-line/50">
                        <div className="flex items-center justify-between text-xs text-fg-muted">
                          <span>{t("受影响账号 (")}{group.targets.length}):</span>
                        </div>
                        <div className="flex flex-wrap gap-1.5">
                          {visibleTargets.map((target) => (
                            <Tag
                              key={target}
                              size="sm"
                              tone="neutral"
                              className="font-mono text-fg-subtle bg-surface-muted/80 border-line/70"
                            >
                              {target}
                            </Tag>
                          ))}
                          {hiddenCount > 0 && (
                            <Tag size="sm" tone="warning" className="tabular-nums">
                              {t("另有 ")}{hiddenCount} {t(" 个账号（相同原因已聚合）")}</Tag>
                          )}
                        </div>
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}

          {job.message && (
            <div className="flex min-w-0 flex-wrap items-start gap-1.5 border-t border-danger/15 pt-1 text-xs text-fg-muted">
              <span className="shrink-0 font-semibold text-fg-subtle">{t("状态概况:")}</span>
              <span className="min-w-0 break-all">{job.message}</span>
            </div>
          )}
        </div>
      }
    />
  );
}

function ExpandedJobDetails({
  job,
  onRetry,
  retryingJobId,
  retryDisabled = false,
}: {
  job: Job;
  onRetry: () => void;
  retryingJobId?: number;
  retryDisabled?: boolean;
}) {
  useTranslation();
  const filesActive = !isJobTerminal(job.status);
  const hasJobError =
    Boolean(job.error) ||
    job.status === "failed" ||
    job.status === "completed_with_errors";

  const tracksRuns = jobTracksArchiveRuns(job);
  // 有错误时先看错误；否则用户/关注归档默认展示逐用户采集情况，便于发现首次采集为 0 的用户。
  const [activeTab, setActiveTab] = useState<string>(hasJobError ? "overview" : tracksRuns ? "users" : "files");
  const hasManualTabSelectionRef = useRef(false);
  const shouldPollFiles = filesActive && (activeTab === "files" || activeTab === "errors");

  const filesQuery = useQuery({
    queryKey: [...jobFilesQueryRoot, job.id],
    queryFn: ({ signal }) => getJobFiles(job.id, signal),
    staleTime: filesActive ? 0 : 60_000,
    refetchInterval: shouldPollFiles ? 3_000 : false,
  });

  const prevActiveRef = useRef(filesActive);
  useEffect(() => {
    const wasActive = prevActiveRef.current;
    prevActiveRef.current = filesActive;
    if (wasActive && !filesActive) {
      void filesQuery.refetch();
    }
  }, [filesActive, filesQuery.refetch]);

  const downloads = filesQuery.data?.downloads ?? [];
  const pending = filesQuery.data?.pending ?? [];
  const failed = filesQuery.data?.failed ?? [];
  const hasAccountTarget = job.kind === "user" || job.kind === "following" ||
    (job.kind === "likes" && job.input.trim() !== "" && job.input.trim().toLowerCase() !== "self");

  const handleTabChange = useCallback((tab: string) => {
    hasManualTabSelectionRef.current = true;
    setActiveTab(tab);
    if (filesActive && (tab === "files" || tab === "errors")) {
      void filesQuery.refetch();
    }
  }, [filesActive, filesQuery.refetch]);

  React.useEffect(() => {
    if (hasManualTabSelectionRef.current || tracksRuns) return;
    if (downloads.length === 0 && failed.length > 0) {
      setActiveTab("errors");
    } else if (downloads.length > 0 && failed.length === 0 && !hasJobError) {
      setActiveTab("files");
    }
  }, [downloads.length, failed.length, hasJobError, tracksRuns]);

  const renderPendingList = () => (
    <PaginatedList<PendingMedia>
      items={pending}
      getItemKey={(item) => `${item.tweetId}:${item.mediaId}:${item.position}:${item.mediaUrl}`}
      bordered={false}
      listClassName="task-detail-list task-detail-pending-list"
      pageSize={6}
      itemName={t("个待下载文件")}
      emptyDescription={t("暂无待下载文件记录")}
      renderItem={(item) => {
        const urlName = item.mediaUrl.split(/[\\/]/).pop()?.split(/[?#]/)[0] || "";
        const fileName = item.fileName || urlName || item.tweetId;
        const knownExt = fileName.includes(".") ? fileName.split(".").pop()?.toUpperCase() : "";
        const ext = knownExt && knownExt.length <= 5
          ? knownExt
          : item.type === "video" ? "VIDEO" : item.type === "gif" ? "GIF" : "IMG";
        return (
          <div className="task-detail-item flex items-center justify-between gap-3 text-xs">
            <div className="flex min-w-0 flex-1 items-start gap-2.5">
              <span className={cn("task-file-badge", `task-file-badge--${getFileBadgeTone(ext)}`)}>
                {ext}
              </span>
              <div className="min-w-0 flex-1 space-y-0.5">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="min-w-0 truncate font-semibold text-fg" title={fileName}>
                    {fileName}
                  </span>
                  <Tag tone="brand" size="sm">
                    {filesActive ? t("下载中") : t("待下载")}
                  </Tag>
                </div>
                <div className="flex flex-wrap items-center gap-1.5 font-mono text-xs text-fg-muted">
                  {item.screenName && <span className="text-fg-subtle">@{item.screenName}</span>}
                  {item.tweetId && <span className="text-fg-subtle/70 tabular-nums">#{item.tweetId}</span>}
                  <span
                    className="max-w-full truncate sm:max-w-md md:max-w-lg lg:max-w-xl text-fg-subtle/70"
                    title={item.mediaUrl}
                  >
                    {item.mediaUrl}
                  </span>
                </div>
              </div>
            </div>
            <div className="flex shrink-0 items-center gap-1">
              <CopyButton value={item.mediaUrl} label={t("复制媒体地址")} />
            </div>
          </div>
        );
      }}
    />
  );

  const renderDownloadsList = () => (
    <PaginatedList<DownloadRecord>
      items={downloads}
      getItemKey={(item) => item.id > 0 ? item.id : `${item.tweetId}:${item.filePath}`}
      bordered={false}
      listClassName="task-detail-list"
      pageSize={6}
      itemName={t("个文件")}
      emptyDescription={t("暂无下载文件记录")}
      renderItem={(item) => {
        const fileName = item.filePath.split(/[\\/]/).pop() || item.filePath;
        const lastDot = fileName.lastIndexOf(".");
        const rawExt = lastDot > 0 ? fileName.slice(lastDot + 1).toUpperCase() : "";
        const ext = rawExt && rawExt.length <= 5 ? rawExt : "FILE";
        return (
          <div className="task-detail-item flex items-center justify-between gap-3 text-xs">
            <div className="flex min-w-0 flex-1 items-start gap-2.5">
              <span className={cn("task-file-badge", `task-file-badge--${getFileBadgeTone(ext)}`)}>
                {ext}
              </span>
              <div className="min-w-0 flex-1 space-y-0.5">
                <div className="flex items-center gap-2">
                  <span className="truncate font-semibold text-fg" title={fileName}>
                    {fileName}
                  </span>
                  {item.bytes > 0 && (
                    <span className="task-file-size shrink-0 tabular-nums">
                      {formatBytes(item.bytes)}
                    </span>
                  )}
                </div>
                <div className="flex flex-wrap items-center gap-1.5 font-mono text-xs text-fg-muted">
                  <span
                    className="max-w-full truncate sm:max-w-md md:max-w-lg lg:max-w-xl text-fg-subtle"
                    title={item.filePath}
                  >
                    {item.filePath}
                  </span>
                  {item.mediaUrl && (
                    <span
                      className="max-w-full truncate sm:max-w-xs text-fg-subtle/70"
                      title={item.mediaUrl}
                    >
                      · {item.mediaUrl}
                    </span>
                  )}
                </div>
              </div>
            </div>
            <div className="flex shrink-0 items-center gap-1">
              <CopyButton value={item.filePath} label={t("复制本地路径")} />
            </div>
          </div>
        );
      }}
    />
  );

  const renderFailedList = () => (
    <PaginatedList<FailedMedia>
      items={failed}
      getItemKey={(item) => item.id > 0 ? item.id : `${item.jobId}:${item.mediaUrl}:${item.createdAt}`}
      bordered={false}
      listClassName="task-detail-list task-detail-failed-list"
      pageSize={6}
      itemName={t("条失败记录")}
      emptyDescription={t("暂无失败媒体记录")}
      renderItem={(item) => (
        <div className="task-detail-item flex items-center justify-between gap-3 text-xs">
          <div className="flex min-w-0 flex-1 items-start gap-2.5">
            <div className="task-failed-badge">
              <AlertCircle className="size-4" />
            </div>
            <div className="min-w-0 flex-1 space-y-0.5">
              <div className="font-semibold text-danger-strong break-all">
                {item.error || t("媒体下载失败")}
              </div>
              <div className="flex flex-wrap items-center gap-1.5 font-mono text-xs text-fg-muted">
                <span
                  className="max-w-full truncate sm:max-w-md md:max-w-lg lg:max-w-xl text-fg-subtle"
                  title={item.mediaUrl}
                >
                  {item.mediaUrl}
                </span>
                {item.createdAt && (
                  <span className="text-fg-subtle/70 tabular-nums">
                    · {formatDateTime(item.createdAt)}
                  </span>
                )}
              </div>
            </div>
          </div>
          <div className="flex shrink-0 items-center gap-1">
            <CopyButton value={item.mediaUrl} label={t("复制媒体地址")} />
          </div>
        </div>
      )}
    />
  );

  const renderFilesContent = () => filesQuery.isLoading ? (
    <div className="task-detail-loading">
      <Spinner className="size-5 mx-auto" />
      <p className="task-detail-loading-text">{t("正在获取已下载媒体文件清单...")}</p>
    </div>
  ) : filesQuery.isError ? (
    <Alert
      type="error"
      message={t("读取文件清单失败")}
      description={getErrorMessage(filesQuery.error)}
      action={<Button type="tertiary" onClick={() => void filesQuery.refetch()}>{t("重试")}</Button>}
    />
  ) : pending.length === 0 && downloads.length === 0 ? (
    hasJobError ? <Empty className="task-detail-empty" description={t("任务未生成已下载文件记录")} />
      : filesActive
        ? (
          <div className="task-detail-executing">
            <Spinner className="size-4 mx-auto" />
            <p className="task-detail-loading-text">{t("任务正在执行中，等待媒体拉取入库...")}</p>
          </div>
        )
        : <Empty className="task-detail-empty" description={t("暂无已归档的文件记录")} />
  ) : (
    <div className="task-detail-files space-y-4">
      {pending.length > 0 && (
        <section aria-label={t("待下载文件")}>
          <h4 className="task-detail-section-title mb-2 text-xs font-semibold text-fg">
            {filesActive
              ? t("正在下载的文件 ({{value0}})", { value0: pending.length })
              : t("待下载的文件 ({{value0}})", { value0: pending.length })}
          </h4>
          {renderPendingList()}
        </section>
      )}
      {downloads.length > 0 && (
        <section aria-label={t("已下载文件")}>
          {pending.length > 0 && (
            <h4 className="task-detail-section-title mb-2 text-xs font-semibold text-fg">
              {t("已下载文件 ({{value0}})", { value0: downloads.length })}
            </h4>
          )}
          {renderDownloadsList()}
        </section>
      )}
    </div>
  );

  const renderErrorsContent = () => (
    <div className="task-errors-content space-y-3">
      {hasJobError && <JobErrorAlert job={job} />}
      {filesQuery.isLoading ? (
        <div className="task-detail-loading">
          <Spinner className="size-5 mx-auto" />
          <p className="task-detail-loading-text">{t("正在获取已下载媒体文件清单...")}</p>
        </div>
      ) : filesQuery.isError ? (
        <Alert
          type="error"
          message={t("读取文件清单失败")}
          description={getErrorMessage(filesQuery.error)}
          action={<Button type="tertiary" onClick={() => void filesQuery.refetch()}>{t("重试")}</Button>}
        />
      ) : failed.length > 0 ? (
        renderFailedList()
      ) : !hasJobError ? (
        <Empty description={t("暂无错误与日志")} />
      ) : null}
    </div>
  );

  return (
    <div className="task-details">
      <div className="task-details-heading">
        <dl className="task-details-meta">
          <div className="task-detail-meta-item"><dt>{t("任务 ID")}</dt><dd className="tabular-nums font-mono">#{job.id}</dd></div>
          <div className="task-detail-meta-item"><dt>{t("创建时间")}</dt><dd className="tabular-nums">{formatDateTime(job.createdAt)}</dd></div>
          <div className="task-detail-meta-item"><dt>{t("更新时间")}</dt><dd className="tabular-nums">{formatDateTime(job.updatedAt)}</dd></div>
          {hasAccountTarget && (
            <div className="task-detail-meta-item">
              <dt>{t("目标账户状态")}</dt>
              <dd>
                {job.targetStatus === "suspended" ? <Tag tone="danger">{t("已封禁")}</Tag>
                  : job.targetStatus === "available" ? <Tag tone="success">{t("资料可访问")}</Tag>
                    : <Tag tone="default">{t("未知")}</Tag>}
              </dd>
            </div>
          )}
          <div className="task-detail-meta-item task-detail-meta-item--wide"><dt>{t("入库文件")}</dt><dd>
                <div className="flex flex-wrap items-center gap-1.5">
                  {filesQuery.isLoading ? (
                    <Tag tone="default">{t("加载中")}</Tag>
                  ) : filesQuery.isError ? (
                    <Tag tone="danger">{t("读取文件清单失败")}</Tag>
                  ) : (
                    <>
                      <Tag tone="success" className="tabular-nums">
                        {filesQuery.data?.truncated ? t("已加载 ") : t("成功 ")}{downloads.length}
                      </Tag>
                      {pending.length > 0 && (
                        <Tag tone="brand" className="tabular-nums">
                          {filesActive ? t("下载中 ") : t("待下载 ")}{pending.length}
                        </Tag>
                      )}
                      {failed.length > 0 && (
                        <Tag tone="danger" className="tabular-nums">
                          {t("失败 ")}{failed.length}
                        </Tag>
                      )}
                      {hasJobError && failed.length === 0 && (
                        <Tag tone="danger">
                          {t("异常")}
                        </Tag>
                      )}
                    </>
                  )}
                </div>
          </dd></div>
        </dl>
        <div className="task-details-actions">
        <Typography.Text link={{ href: `/tweets?jobId=${job.id}`, onClick: handleSPALinkClick(`/tweets?jobId=${job.id}`) }}>{t("archive.title")}</Typography.Text>
        {retryableStatuses.includes(job.status) && (
          <Button
            type="primary"
            theme="light"
            icon={<RotateCcw className="size-4" />}
            onClick={onRetry}
            loading={retryingJobId === job.id}
            aria-busy={retryingJobId === job.id}
            disabled={retryDisabled || retryingJobId !== undefined}
          >
            {t("重试此任务")}</Button>
        )}
        </div>
      </div>

      {filesQuery.data?.truncated && (
        <Alert type="warning" message={t("文件清单过长，每类仅展示最近 5000 条记录")} />
      )}
      <Tabs
        className="task-detail-tabs"
        value={activeTab}
        onChange={handleTabChange}
        items={[
          ...(tracksRuns
            ? [
                {
                  key: "users",
                  label: t("目标用户"),
                  children: (
                    <Suspense
                      fallback={
                        <div className="task-detail-loading">
                          <Spinner className="size-5 mx-auto" />
                        </div>
                      }
                    >
                      <LazyArchiveRunsPanel job={job} />
                    </Suspense>
                  ),
                },
              ]
            : []),
          { key: "overview", label: t("概览"), children: <div className="task-overview space-y-3"><p className="task-overview-message">{job.message || t("暂无状态说明")}</p>{hasJobError ? <JobErrorAlert job={job} /> : <Empty description={t("任务未报告错误")} />}</div> },
          { key: "files", label: <span className="flex items-center gap-1.5"><span>{t("文件列表")}</span>{!filesQuery.isLoading && !filesQuery.isError && <>{pending.length > 0 && <Tag tone="brand" size="sm" className="tabular-nums">{pending.length}</Tag>}<Tag tone="success" size="sm" className="tabular-nums">{downloads.length}</Tag></>}</span>, children: renderFilesContent() },
          { key: "errors", label: <span className="flex items-center gap-1.5"><span className={failed.length || hasJobError ? "text-danger" : ""}>{t("错误与日志")}</span>{(failed.length > 0 || hasJobError) && <Tag tone="danger" size="sm" className="tabular-nums">{failed.length || 1}</Tag>}</span>, children: renderErrorsContent() },
        ]}
      />
    </div>
  );
}
