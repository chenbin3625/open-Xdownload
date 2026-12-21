import React, { useEffect, useRef, useState } from "react";
import { AlertCircle, Pin, Plus, RotateCcw, Search } from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Input from "@douyinfe/semi-ui/lib/es/input";
import RadioGroup from "@douyinfe/semi-ui/lib/es/radio/radioGroup";
import Select from "@douyinfe/semi-ui/lib/es/select";
import { kindLabel } from "../common/CommonUI";
import { ClearIcon } from "../semi/clearIcon";
import { Tooltip } from "../semi/overlays";
import { t, useTranslation } from "../../lib/i18n";
import { useDebouncedValue } from "../../lib/useDebouncedValue";
import type { Job } from "../../lib/api";

export type TaskStatusFilterType = "all" | "active" | "completed" | "failed" | "with_errors";

const jobKindFilterValues = [
  "tweet_link",
  "thread",
  "user",
  "list",
  "following",
  "bookmarks",
  "likes",
  "search",
  "failed_retry",
  "media_url",
  "asset_migration",
] as const;

export interface TaskFilterToolbarProps {
  statusFilter: TaskStatusFilterType;
  onStatusFilterChange: (status: TaskStatusFilterType) => void;
  kindFilter: string;
  onKindFilterChange: (kind: string) => void;
  searchKeyword: string;
  isSearchControlled: boolean;
  onSearchCommit: (keyword: string) => void;
  onSearchImmediate?: (keyword: string) => void;
  resetSearchRef: React.MutableRefObject<((keyword: string) => void) | null>;
  serverFiltering: boolean;
  isMobile: boolean;
  page: number;
  onPageChange: (page: number) => void;
  globalFilterCounts: {
    all: number;
    active: number;
    completed: number;
    failed: number;
    withErrors: number;
  };
  failedTweetCount: number;
  retryAllFailedPending: boolean;
  onRetryAllFailed: () => void;
  onOpenFailedDrawer: () => void;
  onOpenCreateModal: () => void;
  pinFailedRetry: boolean;
  onTogglePinFailedRetry: () => void;
}

export const TaskFilterToolbar = React.memo(function TaskFilterToolbar({
  statusFilter,
  onStatusFilterChange,
  kindFilter,
  onKindFilterChange,
  searchKeyword,
  isSearchControlled,
  onSearchCommit,
  onSearchImmediate,
  resetSearchRef,
  serverFiltering,
  isMobile,
  page,
  onPageChange,
  globalFilterCounts,
  failedTweetCount,
  retryAllFailedPending,
  onRetryAllFailed,
  onOpenFailedDrawer,
  onOpenCreateModal,
  pinFailedRetry,
  onTogglePinFailedRetry,
}: TaskFilterToolbarProps) {
  useTranslation();
  // 输入框即时回显；300ms 防抖后才把关键词交给父组件（URL / 服务端查询）。
  const [searchInput, setSearchInput] = useState(searchKeyword);
  const debouncedSearchInput = useDebouncedValue(searchInput, 300);
  const lastSyncedSearchRef = useRef(searchKeyword);
  const pageRef = useRef(page);
  pageRef.current = page;
  const onPageChangeRef = useRef(onPageChange);
  onPageChangeRef.current = onPageChange;

  useEffect(() => {
    resetSearchRef.current = (nextKeyword: string) => {
      lastSyncedSearchRef.current = nextKeyword;
      setSearchInput(nextKeyword);
    };
    return () => {
      resetSearchRef.current = null;
    };
  }, [resetSearchRef]);

  const externalSearchChanged = searchKeyword !== lastSyncedSearchRef.current;

  // 外部值（URL 回退、清除筛选）变化时同步回输入框；自己防抖发出的值不回灌，
  // 避免 flush 时覆盖用户已经继续输入的新内容。
  useEffect(() => {
    if (searchKeyword === lastSyncedSearchRef.current) return;
    lastSyncedSearchRef.current = searchKeyword;
    setSearchInput(searchKeyword);
  }, [searchKeyword]);

  useEffect(() => {
    if (externalSearchChanged) return;
    if (debouncedSearchInput !== searchInput) return;
    if (debouncedSearchInput === lastSyncedSearchRef.current) return;
    lastSyncedSearchRef.current = debouncedSearchInput;
    onSearchCommit(debouncedSearchInput);
    if (pageRef.current > 1) onPageChangeRef.current(1);
  }, [externalSearchChanged, debouncedSearchInput, searchInput, onSearchCommit]);

  const handleSearchChange = (value: string) => {
    setSearchInput(value);
    if (!isSearchControlled) {
      lastSyncedSearchRef.current = value;
      onSearchImmediate?.(value);
      if (pageRef.current > 1) onPageChangeRef.current(1);
    }
  };

  const commitSearchNow = () => {
    if (searchInput === lastSyncedSearchRef.current) return;
    lastSyncedSearchRef.current = searchInput;
    onSearchCommit(searchInput);
    if (pageRef.current > 1) onPageChangeRef.current(1);
  };

  return (
    <div className="page-toolbar task-toolbar">
      <div className="toolbar-row">
        <div className="task-toolbar-status">
          <Tooltip title={serverFiltering ? t("计数来自全部任务，分页只影响当前列表") : t("括号内为当前页的任务计数")}>
            <div className="toolbar-status" role="radiogroup" aria-label={t("当前状态")}>
              <RadioGroup
                name="task-status-filter"
                type="button"
                buttonSize="middle"
                value={statusFilter}
                onChange={(event) => onStatusFilterChange(event.target.value as TaskStatusFilterType)}
                options={[
                  {
                    label: isMobile ? (
                      <span className="task-status-option">
                        <span>{t("全部")}</span>
                        <span className="task-status-count">{globalFilterCounts.all}</span>
                      </span>
                    ) : (
                      <span className="task-status-option">
                        <span>{t("全部 ({{value0}})", { value0: globalFilterCounts.all })}</span>
                      </span>
                    ),
                    value: "all",
                  },
                  {
                    label: isMobile ? (
                      <span className="task-status-option">
                        {globalFilterCounts.active > 0 && <span className="task-status-dot task-status-dot--active" aria-hidden="true" />}
                        <span>{t("下载中")}</span>
                        <span className="task-status-count">{globalFilterCounts.active}</span>
                      </span>
                    ) : (
                      <span className="task-status-option">
                        {globalFilterCounts.active > 0 && <span className="task-status-dot task-status-dot--active" aria-hidden="true" />}
                        <span>{t("下载中 (")}{globalFilterCounts.active})</span>
                      </span>
                    ),
                    value: "active",
                  },
                  {
                    label: isMobile ? (
                      <span className="task-status-option">
                        <span>{t("已完成")}</span>
                        <span className="task-status-count">{globalFilterCounts.completed}</span>
                      </span>
                    ) : (
                      <span className="task-status-option">
                        <span>{t("已完成 ({{value0}})", { value0: globalFilterCounts.completed })}</span>
                      </span>
                    ),
                    value: "completed",
                  },
                  {
                    label: isMobile ? (
                      <span className="task-status-option">
                        {globalFilterCounts.withErrors > 0 && <span className="task-status-dot task-status-dot--warning" aria-hidden="true" />}
                        <span>{t("部分失败")}</span>
                        <span className="task-status-count">{globalFilterCounts.withErrors}</span>
                      </span>
                    ) : (
                      <span className="task-status-option">
                        {globalFilterCounts.withErrors > 0 && <span className="task-status-dot task-status-dot--warning" aria-hidden="true" />}
                        <span>{t("部分失败 (")}{globalFilterCounts.withErrors})</span>
                      </span>
                    ),
                    value: "with_errors",
                  },
                  {
                    label: isMobile ? (
                      <span className="task-status-option">
                        {globalFilterCounts.failed > 0 && <span className="task-status-dot task-status-dot--danger" aria-hidden="true" />}
                        <span>{t("失败")}</span>
                        <span className="task-status-count">{globalFilterCounts.failed}</span>
                      </span>
                    ) : (
                      <span className="task-status-option">
                        {globalFilterCounts.failed > 0 && <span className="task-status-dot task-status-dot--danger" aria-hidden="true" />}
                        <span>{t("失败 (")}{globalFilterCounts.failed})</span>
                      </span>
                    ),
                    value: "failed",
                  },
                ]}
              />
            </div>
          </Tooltip>
          <span className="toolbar-summary">{serverFiltering ? t("全量筛选") : t("本页筛选")}</span>
        </div>
        <div className="page-actions">
          {failedTweetCount > 0 && (
            <Button
              type="danger"
              theme="light"
              icon={<AlertCircle className="size-4" />}
              aria-label={`${t("待重试推文")} (${failedTweetCount})`}
              title={`${t("待重试推文")} (${failedTweetCount})`}
              onClick={onOpenFailedDrawer}
            >
              <span className="task-failure-label">{t("待重试推文")} ({failedTweetCount})</span>
              <span className="task-failure-count" aria-hidden="true">{failedTweetCount}</span>
            </Button>
          )}
          {failedTweetCount > 0 && (
            <Button
              type="tertiary"
              icon={<RotateCcw className="size-4" />}
              loading={retryAllFailedPending}
              disabled={retryAllFailedPending}
              aria-busy={retryAllFailedPending}
              onClick={onRetryAllFailed}
            >
              {t("重试失败推文")}
            </Button>
          )}
          <Button
            theme="solid"
            icon={<Plus className="size-4" />}
            onClick={onOpenCreateModal}
          >
            {t("新建任务")}
          </Button>
        </div>
      </div>

      <div className="toolbar-filters task-toolbar-filters">
        <Input
          prefix={<Search size={16} />}
          aria-label={t("按标题、用户名、错误信息或 ID 搜索...")}
          placeholder={serverFiltering ? t("按标题、用户名、错误信息或 ID 搜索...") : t("搜索本页任务、用户名或错误...")}
          value={searchInput}
          onChange={handleSearchChange}
          onEnterPress={(event) => {
            if (!event.nativeEvent.isComposing) commitSearchNow();
          }}
          onKeyDown={(event) => {
            if (event.key === "Escape" && !event.nativeEvent.isComposing) {
              if (searchInput) {
                event.stopPropagation();
                handleSearchChange("");
                if (isSearchControlled && lastSyncedSearchRef.current !== "") {
                  lastSyncedSearchRef.current = "";
                  onSearchCommit("");
                  if (pageRef.current > 1) onPageChangeRef.current(1);
                }
              } else {
                event.currentTarget.blur();
              }
            }
          }}
          enterKeyHint="search"
          showClear
          clearIcon={<ClearIcon />}
          className="toolbar-search"
        />

        <Select
          value={kindFilter}
          onChange={(value) => onKindFilterChange(String(value))}
          className="toolbar-select"
          aria-label={t("任务类型")}
          optionList={[
            { value: "all", label: t("全部任务类型") },
            ...jobKindFilterValues.map((kind) => ({ value: kind, label: kindLabel(kind as Job["kind"]) })),
          ]}
        />

        <Button
          type={pinFailedRetry ? "primary" : "tertiary"}
          theme={pinFailedRetry ? "light" : "borderless"}
          className={pinFailedRetry ? "task-pin-toggle is-pinned" : "task-pin-toggle"}
          icon={<Pin size={15} />}
          aria-pressed={pinFailedRetry}
          onClick={onTogglePinFailedRetry}
        >
          {t("置顶失败重试")}
        </Button>
      </div>
    </div>
  );
});
