import React, { lazy, Suspense, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useVirtualizer, type Virtualizer } from "@tanstack/react-virtual";
import {
  ArrowLeft,
  ArrowUp,
  CalendarDays,
  Copy,
  ExternalLink,
  FileText,
  FolderPlus,
  MessageCircle,
  RefreshCw,
  Search,
  SlidersHorizontal,
  Star,
  Trash2,
  X,
} from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import SemiCheckbox from "@douyinfe/semi-ui/lib/es/checkbox";
import Input from "@douyinfe/semi-ui/lib/es/input";
import RadioGroup from "@douyinfe/semi-ui/lib/es/radio/radioGroup";
import Select from "@douyinfe/semi-ui/lib/es/select";
import type { DownloadRecord, TweetData } from "../../lib/api";
import type { ArchivedTweet, TweetAuthor, TweetMonth } from "../../lib/archive";
import { t, useTranslation } from "../../lib/i18n";
import { handleSPALinkClick } from "../../lib/navigation";
import { formatTweetMonth, tweetMonthOf } from "../../lib/tweetMonths";
import { resolveTweetDisplay, splitRelatedDownloads } from "../../lib/tweetDisplay";
import { copyToClipboard, formatDateTime } from "../common/CommonUI";
import { ClearIcon } from "../semi/clearIcon";
import { IconButton } from "../semi/button";
import { Tag } from "../semi/data";
import { Alert, Empty, ListSkeleton } from "../semi/feedback";
import { Drawer } from "../semi/overlays";
import { isSafeHttpUrl } from "./mediaUrl";
import {
  ArticleCard,
  MediaGrid,
  PollCard,
  QuoteCard,
  TweetAvatar,
  TweetCard,
  TweetStatsBar,
  TweetText,
} from "./TweetCard";
import { TweetMonthNav } from "./TweetMonthNav";

const ArchiveDatePicker = lazy(() => import("./ArchiveDatePicker"));

const FEED_ESTIMATED_ROW_HEIGHT = 160;
const FEED_OVERSCAN = 6;
const FEED_PREFETCH_THRESHOLD = 8;
const BACK_TO_TOP_SCREENS = 1.5;

const EMPTY_MONTHS: TweetMonth[] = [];

function isDocumentScroller(element: Element) {
  return element === element.ownerDocument.scrollingElement || element === element.ownerDocument.documentElement;
}

// 文档根节点滚动时 scroll 事件派发在 window 上；偏移统一读滚动容器自身的 scrollTop。
function scrollEventTarget(element: Element): EventTarget {
  return isDocumentScroller(element) ? element.ownerDocument.defaultView ?? element : element;
}

const observeTimelineOffset = (
  instance: Virtualizer<HTMLElement, HTMLDivElement>,
  cb: (offset: number, isScrolling: boolean) => void,
) => {
  const element = instance.scrollElement;
  if (!element) return;
  const target = scrollEventTarget(element);
  let idleTimer: ReturnType<typeof setTimeout> | undefined;
  const handleScroll = () => {
    cb(element.scrollTop, true);
    clearTimeout(idleTimer);
    idleTimer = setTimeout(() => cb(element.scrollTop, false), instance.options.isScrollingResetDelay);
  };
  target.addEventListener("scroll", handleScroll, { passive: true });
  return () => {
    target.removeEventListener("scroll", handleScroll);
    clearTimeout(idleTimer);
  };
};

export function scrollContainerTo(element: HTMLElement | null, top: number, behavior: ScrollBehavior = "auto") {
  if (!element) return;
  if (typeof element.scrollTo === "function") element.scrollTo({ top, behavior });
  else element.scrollTop = top;
}

export interface TweetAuthorNavProps {
  activeAuthorFilter: string;
  authorNavSearch: string;
  onAuthorNavSearchChange: (value: string) => void;
  normalizedAuthorNavSearch: string;
  visibleAuthors: TweetAuthor[];
  hasNextPage: boolean;
  isFetchingNextPage: boolean;
  authorNavSearchPending: boolean;
  authorsError: boolean;
  authorSearchError: boolean;
  onRetryAuthors: () => void;
  onRetryAuthorSearch: () => void;
  onSelectAll: () => void;
  onSelectAuthor: (screenName: string) => void;
  onLoadMore: () => void;
}

export const TweetAuthorNav = React.memo(function TweetAuthorNav({
  activeAuthorFilter,
  authorNavSearch,
  onAuthorNavSearchChange,
  normalizedAuthorNavSearch,
  visibleAuthors,
  hasNextPage,
  isFetchingNextPage,
  authorNavSearchPending,
  authorsError,
  authorSearchError,
  onRetryAuthors,
  onRetryAuthorSearch,
  onSelectAll,
  onSelectAuthor,
  onLoadMore,
}: TweetAuthorNavProps) {
  useTranslation();
  return (
    <aside className="tweet-author-nav" aria-label={t("推文库用户导航")}>
      <div className="tweet-author-nav-heading">
        <span>{t("按用户浏览")}</span>
        <span className="text-xs text-fg-muted">
          {visibleAuthors.length}
          {!normalizedAuthorNavSearch && hasNextPage ? "+" : ""}
        </span>
      </div>
      <div className="tweet-author-nav-search">
        <Input
          size="small"
          prefix={<Search size={14} />}
          aria-label={t("搜索用户...")}
          placeholder={t("搜索用户...")}
          value={authorNavSearch}
          onChange={onAuthorNavSearchChange}
          showClear
          clearIcon={<ClearIcon />}
        />
      </div>
      <div className="tweet-author-nav-controls">
        <Button
          type={!activeAuthorFilter ? "primary" : "tertiary"}
          theme={!activeAuthorFilter ? "light" : "borderless"}
          className={`tweet-author-nav-item${!activeAuthorFilter ? " tweet-author-nav-item-active" : ""}`}
          onClick={onSelectAll}
        >
          <span className="truncate">{t("全部用户")}</span>
        </Button>
        <div
          className={`tweet-author-nav-list${authorNavSearchPending ? " opacity-60 transition-opacity" : ""}`}
          aria-busy={authorNavSearchPending}
        >
          {visibleAuthors.map((option) => {
            const selected = activeAuthorFilter.toLowerCase() === option.value.toLowerCase();
            return (
              <Button
                key={option.value}
                type={selected ? "primary" : "tertiary"}
                theme={selected ? "light" : "borderless"}
                className={`tweet-author-nav-item${selected ? " tweet-author-nav-item-active" : ""}`}
                onClick={() => onSelectAuthor(option.value)}
                title={option.label}
              >
                <span className="truncate">{option.label || `@${option.value}`}</span>
              </Button>
            );
          })}
          {!normalizedAuthorNavSearch && authorsError && visibleAuthors.length === 0 && (
            <div className="tweet-author-nav-empty space-y-1">
              <div>{t("加载账号列表失败")}</div>
              <Button size="small" theme="borderless" type="primary" onClick={onRetryAuthors}>
                {t("重试")}
              </Button>
            </div>
          )}
          {normalizedAuthorNavSearch && !authorNavSearchPending && authorSearchError && visibleAuthors.length === 0 && (
            <div className="tweet-author-nav-empty space-y-1">
              <div>{t("加载账号列表失败")}</div>
              <Button size="small" theme="borderless" type="primary" onClick={onRetryAuthorSearch}>
                {t("重试")}
              </Button>
            </div>
          )}
          {normalizedAuthorNavSearch && !authorNavSearchPending && !authorSearchError && visibleAuthors.length === 0 && (
            <div className="tweet-author-nav-empty">{t("没有匹配的用户")}</div>
          )}
        </div>
        {!normalizedAuthorNavSearch && hasNextPage && (
          <Button className="tweet-author-nav-more" size="small" theme="light" type="tertiary" loading={isFetchingNextPage} onClick={onLoadMore}>
            {t("更多用户")}
          </Button>
        )}
      </div>
    </aside>
  );
});

const FILTER_CHIP_LABELS: Record<string, string> = {
  id: "推文 ID",
  conversationId: "对话 ID",
  jobId: "来源任务",
  author: "archive.author",
  from: "开始日期",
  to: "结束日期",
  mediaType: "archive.mediaType",
  search: "archive.search",
  retweets: "archive.retweetFilter",
  starred: "收藏状态",
};

export interface TweetFilterSidebarProps {
  filtersOpen: boolean;
  onToggleFiltersOpen: () => void;
  search: string;
  onSearchChange: (value: string) => void;
  mediaType: string;
  onMediaTypeChange: (value: string) => void;
  sortValue: string;
  onSortChange: (value: string) => void;
  starredOnly: boolean;
  onToggleStarred: () => void;
  fromDate: string;
  toDate: string;
  onDateRangeChange: (from: string, to: string) => void;
  hasActiveFilters: boolean;
  activeFilterChips: Array<{ key: string; value: string }>;
  onRemoveFilterChip: (key: string) => void;
  onClearAllFilters: () => void;
  months: TweetMonth[] | undefined;
  activeMonth: string;
  ascending: boolean;
  monthNavDisabled: boolean;
  onJumpMonth: (month: string) => void;
}

export const TweetFilterSidebar = React.memo(function TweetFilterSidebar({
  filtersOpen,
  onToggleFiltersOpen,
  search,
  onSearchChange,
  mediaType,
  onMediaTypeChange,
  sortValue,
  onSortChange,
  starredOnly,
  onToggleStarred,
  fromDate,
  toDate,
  onDateRangeChange,
  hasActiveFilters,
  activeFilterChips,
  onRemoveFilterChip,
  onClearAllFilters,
  months,
  activeMonth,
  ascending,
  monthNavDisabled,
  onJumpMonth,
}: TweetFilterSidebarProps) {
  useTranslation();
  const datePickerValue = useMemo<string[]>(() => {
    if (fromDate && toDate) return [fromDate, toDate];
    if (fromDate) return [fromDate];
    if (toDate) return [toDate];
    return [];
  }, [fromDate, toDate]);

  return (
    <aside className="tweet-sidebar-col" aria-label={t("筛选条件")}>
      <div className={`page-toolbar archive-filters${filtersOpen ? " archive-filters-expanded" : ""}`}>
        <div className="toolbar-filters">
          <div className="toolbar-search archive-search">
            <label className="sr-only" htmlFor="archive-search">{t("archive.search")}</label>
            <Input
              id="archive-search"
              prefix={<Search size={16} />}
              suffix={<kbd className="archive-kbd-hint" aria-hidden="true">/</kbd>}
              placeholder={t("archive.search")}
              value={search}
              onChange={onSearchChange}
              showClear
              clearIcon={<ClearIcon />}
            />
          </div>
          <Button
            className="archive-filter-toggle"
            type="tertiary"
            icon={<SlidersHorizontal size={16} />}
            aria-controls="archive-filter-fields"
            aria-expanded={filtersOpen}
            onClick={onToggleFiltersOpen}
          >
            {t("筛选")}
          </Button>
          <div className="archive-filter-fields" id="archive-filter-fields">
            <label className="sr-only" id="archive-media-label" htmlFor="archive-media">{t("archive.mediaType")}</label>
            <Select
              className="toolbar-select"
              id="archive-media"
              aria-labelledby="archive-media-label"
              value={mediaType}
              onChange={(value) => onMediaTypeChange(String(value))}
              optionList={[
                { value: "", label: t("全部") },
                { value: "text", label: t("archive.textOnly") },
                { value: "photo", label: t("图片") },
                { value: "video", label: t("视频") },
                { value: "animated_gif", label: "GIF" },
              ]}
            />
            <label className="sr-only" id="archive-sort-label" htmlFor="archive-sort">{t("排序顺序")}</label>
            <Select
              className="toolbar-select"
              id="archive-sort"
              aria-labelledby="archive-sort-label"
              value={sortValue}
              onChange={(value) => onSortChange(String(value))}
              optionList={[
                { value: "desc", label: t("最新发布优先"), showTick: false },
                { value: "asc", label: t("最早发布优先"), showTick: false },
                { value: "likes_desc", label: t("最多点赞优先"), showTick: false },
                { value: "retweets_desc", label: t("最多转发优先"), showTick: false },
                { value: "views_desc", label: t("最多浏览优先"), showTick: false },
              ]}
            />
            <div className="archive-quick-toggles">
              <Button
                type={starredOnly ? "warning" : "tertiary"}
                icon={<Star size={16} fill={starredOnly ? "currentColor" : "none"} />}
                aria-pressed={starredOnly}
                onClick={onToggleStarred}
              >
                {t("仅收藏")}
              </Button>
            </div>
            <div className="archive-date">
              <Suspense fallback={<Button type="tertiary" aria-label={t("发布时间")} icon={<CalendarDays size={16} />}>{t("全部时间")}</Button>}>
                <ArchiveDatePicker
                  type="dateRange"
                  format="yyyy-MM-dd"
                  onChangeWithDateFirst={false}
                  dropdownClassName="archive-date-picker"
                  value={datePickerValue}
                  onChange={(value) => {
                    const dates = Array.isArray(value) ? value : [];
                    onDateRangeChange(
                      dates[0] ? String(dates[0]) : "",
                      dates[1] ? String(dates[1]) : "",
                    );
                  }}
                  triggerRender={() => (
                    <Button
                      id="archive-date"
                      type={fromDate || toDate ? "primary" : "tertiary"}
                      aria-label={t("发布时间")}
                      aria-pressed={Boolean(fromDate || toDate)}
                      icon={<CalendarDays size={16} />}
                    >
                      {fromDate || toDate ? `${fromDate || t("不限")} ~ ${toDate || t("不限")}` : t("全部时间")}
                    </Button>
                  )}
                  showClear
                  clearIcon={<ClearIcon label={t("清空日期范围")} />}
                />
              </Suspense>
            </div>
          </div>
        </div>
      </div>

      {hasActiveFilters && (
        <div className="archive-active-filters active-filter-tags">
          {activeFilterChips.map(({ key, value }) => (
            <Button
              size="small"
              type="tertiary"
              className="filter-chip"
              icon={<X size={12} />}
              iconPosition="right"
              key={key}
              aria-label={`${t("移除筛选")} ${value}`}
              onClick={() => onRemoveFilterChip(key)}
            >
              {t(FILTER_CHIP_LABELS[key])}: {value}
            </Button>
          ))}
          <Button size="small" theme="borderless" type="tertiary" onClick={onClearAllFilters}>
            {t("archive.clearFilters")}
          </Button>
        </div>
      )}

      <TweetMonthNav
        months={months ?? EMPTY_MONTHS}
        activeMonth={activeMonth}
        ascending={ascending}
        disabled={monthNavDisabled}
        onJump={onJumpMonth}
      />

      <div className="tweet-shortcuts-card" aria-label={t("快捷键")}>
        <div className="tweet-shortcuts-title">{t("快捷键")}</div>
        <div className="tweet-shortcuts-list">
          <span><kbd>J</kbd> / <kbd>K</kbd> {t("上下切换")}</span>
          <span><kbd>Enter</kbd> {t("打开详情")}</span>
          <span><kbd>S</kbd> {t("收藏")}</span>
          <span><kbd>T</kbd> {t("查看对话")}</span>
          <span><kbd>/</kbd> {t("聚焦搜索")}</span>
        </div>
      </div>
    </aside>
  );
});

export interface TweetTimelineListProps {
  rootRef: React.RefObject<HTMLDivElement | null>;
  virtualizerRef: React.MutableRefObject<Virtualizer<HTMLElement, HTMLDivElement> | null>;
  scrollElementRef: React.MutableRefObject<HTMLElement | null>;
  feedItems: ArchivedTweet[];
  feedPageCount?: number;
  feedReady: boolean;
  feedHasData: boolean;
  feedIsLoading: boolean;
  feedIsSuccess: boolean;
  feedIsError: boolean;
  feedErrorMessage: string;
  feedIsPlaceholderData: boolean;
  hasNextPage: boolean;
  feedFetching: boolean;
  isFetchingNextPage: boolean;
  isFetchNextPageError: boolean;
  fetchNextPage: () => void;
  refetchFeed: () => void;
  totalMatching: number;
  hasFirstPage: boolean;
  compact: boolean;
  highlight: string;
  offlineThumbnails: boolean;
  activeTweetId: string | null;
  selectedIds: Set<string>;
  selectAllMatching: boolean;
  selectionMode: boolean;
  selectionDisabled: boolean;
  allPageSelected: boolean;
  somePageSelected: boolean;
  canSelectAllMatching: boolean;
  visibleSelectedCount: number;
  hasActiveFilters: boolean;
  activeAuthorProfile: TweetData["author"] | null;
  retweets: string;
  sortValue: string;
  anchoredMonth: string;
  jumpingMonth: string;
  newRecords: number;
  filtersOpen: boolean;
  searchPending: boolean;
  retryingTweetId?: string;
  onActiveMonthChange: (month: string) => void;
  onClearAuthor: () => void;
  onRetweetsChange: (value: string) => void;
  onRefreshFeed: () => void;
  onShowNewRecords: () => void;
  onTogglePageSelect: (checked: boolean) => void;
  onSelectAllMatching: () => void;
  onClearSelection: () => void;
  onRequestDeleteSelected: () => void;
  onRequestDeleteFilter: () => void;
  onClearAllFilters: () => void;
  onFilterAuthor: (screenName: string) => void;
  onOpenDetail: (tweetId: string) => void;
  onOpenMedia: (tweetId: string, record: DownloadRecord) => void;
  onRetryTweet: (tweetId: string) => void;
  onToggleStar: (tweetId: string, starred: boolean) => void;
  onOpenThread: (tweetId: string) => void;
  onRequestDelete: (tweetId: string) => void;
  onToggleSelect: (tweetId: string) => void;
}

export const TweetTimelineList = React.memo(function TweetTimelineList({
  rootRef,
  virtualizerRef,
  scrollElementRef,
  feedItems,
  feedPageCount = 0,
  feedReady,
  feedHasData,
  feedIsLoading,
  feedIsSuccess,
  feedIsError,
  feedErrorMessage,
  feedIsPlaceholderData,
  hasNextPage,
  feedFetching,
  isFetchingNextPage,
  isFetchNextPageError,
  fetchNextPage,
  refetchFeed,
  totalMatching,
  hasFirstPage,
  compact,
  highlight,
  offlineThumbnails,
  activeTweetId,
  selectedIds,
  selectAllMatching,
  selectionMode,
  selectionDisabled,
  allPageSelected,
  somePageSelected,
  canSelectAllMatching,
  visibleSelectedCount,
  hasActiveFilters,
  activeAuthorProfile,
  retweets,
  sortValue,
  anchoredMonth,
  jumpingMonth,
  newRecords,
  filtersOpen,
  searchPending,
  retryingTweetId,
  onActiveMonthChange,
  onClearAuthor,
  onRetweetsChange,
  onRefreshFeed,
  onShowNewRecords,
  onTogglePageSelect,
  onSelectAllMatching,
  onClearSelection,
  onRequestDeleteSelected,
  onRequestDeleteFilter,
  onClearAllFilters,
  onFilterAuthor,
  onOpenDetail,
  onOpenMedia,
  onRetryTweet,
  onToggleStar,
  onOpenThread,
  onRequestDelete,
  onToggleSelect,
}: TweetTimelineListProps) {
  const { i18n } = useTranslation();
  const headerRef = useRef<HTMLDivElement>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const [scrollElement, setScrollElement] = useState<HTMLElement | null>(null);
  useLayoutEffect(() => {
    const list = listRef.current;
    if (!list) return;
    const element = list.closest<HTMLElement>(".app-main") ?? (document.scrollingElement as HTMLElement | null) ?? document.documentElement;
    scrollElementRef.current = element;
    setScrollElement(element);
  }, [scrollElementRef]);

  const [listOffsets, setListOffsets] = useState({ margin: 0, stickyHeader: 0 });
  const measureListOffsets = useCallback(() => {
    const list = listRef.current;
    if (!list || !scrollElement) return;
    const listTop = list.getBoundingClientRect().top;
    const containerTop = isDocumentScroller(scrollElement) ? 0 : scrollElement.getBoundingClientRect().top + scrollElement.clientTop;
    const margin = Math.max(0, Math.round(listTop - containerTop + scrollElement.scrollTop));
    const stickyHeader = Math.round(headerRef.current?.getBoundingClientRect().height ?? 0);
    setListOffsets((current) => (current.margin === margin && current.stickyHeader === stickyHeader ? current : { margin, stickyHeader }));
  }, [scrollElement]);

  const headerShapeKey = [
    newRecords > 0,
    Boolean(anchoredMonth),
    feedIsPlaceholderData,
    feedIsError && !isFetchNextPageError,
    !feedHasData,
    feedItems.length === 0,
    compact,
    Boolean(activeAuthorProfile),
    filtersOpen,
    hasActiveFilters,
  ].join("|");
  useLayoutEffect(() => { measureListOffsets(); }, [measureListOffsets, headerShapeKey]);
  useEffect(() => {
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(() => measureListOffsets());
    if (headerRef.current) observer.observe(headerRef.current);
    for (const selector of [".page-heading", ".tweet-sidebar-col"]) {
      const element = rootRef.current?.querySelector(selector);
      if (element) observer.observe(element);
    }
    if (scrollElement && !isDocumentScroller(scrollElement)) observer.observe(scrollElement);
    return () => observer.disconnect();
  }, [measureListOffsets, rootRef, scrollElement]);

  const pageItemsRef = useRef<ArchivedTweet[]>(feedItems);
  pageItemsRef.current = feedItems;
  const feedItemKey = useCallback((index: number) => pageItemsRef.current[index]?.id ?? index, []);
  const virtualizer = useVirtualizer<HTMLElement, HTMLDivElement>({
    count: feedItems.length,
    getScrollElement: () => scrollElement,
    estimateSize: () => FEED_ESTIMATED_ROW_HEIGHT,
    overscan: FEED_OVERSCAN,
    scrollMargin: listOffsets.margin,
    scrollPaddingStart: listOffsets.stickyHeader,
    getItemKey: feedItemKey,
    observeElementOffset: observeTimelineOffset,
    initialOffset: () => scrollElement?.scrollTop ?? 0,
  });
  virtualizerRef.current = virtualizer;
  const virtualRows = virtualizer.getVirtualItems();
  const totalVirtualSize = virtualizer.getTotalSize();
  const listPaddingTop = virtualRows.length > 0 ? Math.max(0, virtualRows[0].start - listOffsets.margin) : 0;
  const listPaddingBottom = virtualRows.length > 0 ? Math.max(0, totalVirtualSize - (virtualRows[virtualRows.length - 1].end - listOffsets.margin)) : 0;
  const lastVirtualIndex = virtualRows.length > 0 ? virtualRows[virtualRows.length - 1].index : -1;

  const prefetchStartRef = useRef<{ items: number; pages: number } | null>(null);
  const wasFetchingNextPageRef = useRef(false);
  const lastSeenPageCountRef = useRef(feedPageCount);
  const [autoPrefetchStalled, setAutoPrefetchStalled] = useState(false);
  const autoPrefetchStalledRef = useRef(false);

  // 整条刷新、切筛选、月份跳转或页数回落时清除零增长保护状态。
  useEffect(() => {
    const pagesReset = feedPageCount < lastSeenPageCountRef.current;
    lastSeenPageCountRef.current = feedPageCount;
    if (!hasNextPage || jumpingMonth || (feedFetching && !isFetchingNextPage) || feedIsPlaceholderData || pagesReset) {
      autoPrefetchStalledRef.current = false;
      prefetchStartRef.current = null;
      setAutoPrefetchStalled(false);
    }
  }, [hasNextPage, jumpingMonth, feedFetching, isFetchingNextPage, feedIsPlaceholderData, feedPageCount]);

  // 渲染到距末尾 FEED_PREFETCH_THRESHOLD 条以内时加载下一页；跳转月份、整条刷新或零增长时停止自动追加。
  useEffect(() => {
    const finishedNextPage = wasFetchingNextPageRef.current && !isFetchingNextPage;
    wasFetchingNextPageRef.current = isFetchingNextPage;
    const start = prefetchStartRef.current;
    if (start !== null && !isFetchingNextPage && (finishedNextPage || feedPageCount > start.pages)) {
      prefetchStartRef.current = null;
      if (!isFetchNextPageError) {
        if (feedItems.length <= start.items) {
          autoPrefetchStalledRef.current = true;
          setAutoPrefetchStalled(true);
          return;
        }
        autoPrefetchStalledRef.current = false;
        setAutoPrefetchStalled(false);
      }
    }
    if (jumpingMonth || autoPrefetchStalledRef.current) return;
    if (!feedReady || !hasNextPage || feedFetching || isFetchingNextPage || isFetchNextPageError) return;
    if (lastVirtualIndex < 0 || lastVirtualIndex < feedItems.length - FEED_PREFETCH_THRESHOLD) return;
    prefetchStartRef.current = { items: feedItems.length, pages: feedPageCount };
    void fetchNextPage();
  }, [jumpingMonth, feedReady, hasNextPage, feedFetching, isFetchingNextPage, isFetchNextPageError, lastVirtualIndex, feedItems.length, feedPageCount, fetchNextPage]);

  const timelineAnchorRow = feedItems.length > 0
    ? virtualizer.getVirtualItemForOffset((virtualizer.scrollOffset ?? 0) + listOffsets.stickyHeader + 1)
    : undefined;
  const activeMonth = tweetMonthOf(feedItems[timelineAnchorRow?.index ?? 0]?.createdAt);
  useEffect(() => {
    onActiveMonthChange(activeMonth);
  }, [activeMonth, onActiveMonthChange]);

  const [showBackToTop, setShowBackToTop] = useState(false);
  useEffect(() => {
    if (!scrollElement) return;
    const target = scrollEventTarget(scrollElement);
    const update = () => {
      const viewport = scrollElement.clientHeight || window.innerHeight || 0;
      setShowBackToTop(viewport > 0 && scrollElement.scrollTop > viewport * BACK_TO_TOP_SCREENS);
    };
    update();
    target.addEventListener("scroll", update, { passive: true });
    return () => target.removeEventListener("scroll", update);
  }, [scrollElement]);

  return (
    <>
      <div className="tweet-timeline-col">
        <div className="tweet-timeline-shell">
          <div ref={headerRef} className="tweet-timeline-header">
            {activeAuthorProfile && (
              <div className="tweet-author-banner">
                <IconButton
                  theme="borderless"
                  type="tertiary"
                  icon={<ArrowLeft size={16} />}
                  aria-label={t("返回全部时间线")}
                  onClick={onClearAuthor}
                />
                <TweetAvatar
                  name={activeAuthorProfile.name}
                  screenName={activeAuthorProfile.screenName}
                  avatarUrl={activeAuthorProfile.avatarUrl}
                  offlineThumbnails={offlineThumbnails}
                />
                <div className="tweet-author-banner-info">
                  <div className="tweet-author-banner-name">{activeAuthorProfile.name || activeAuthorProfile.screenName}</div>
                  <div className="tweet-author-banner-handle">
                    @{activeAuthorProfile.screenName}
                    {hasFirstPage ? ` · ${t("archive.total", { count: totalMatching })}` : ""}
                  </div>
                </div>
                <div className="tweet-author-banner-actions">
                  <a
                    className="semi-button semi-button-size-small semi-button-light semi-button-tertiary"
                    href={`https://x.com/${encodeURIComponent(activeAuthorProfile.screenName)}`}
                    target="_blank"
                    rel="noreferrer"
                  >
                    <ExternalLink size={13} />
                    <span>{t("在 X 上查看")}</span>
                  </a>
                </div>
              </div>
            )}
            <div className="tweet-timeline-tabs">
              <div className="toolbar-status archive-retweets" role="radiogroup" aria-label={t("archive.retweetFilter")}>
                <RadioGroup
                  name="archive-retweets"
                  type="button"
                  buttonSize="middle"
                  value={retweets}
                  onChange={(event) => onRetweetsChange(String(event.target.value))}
                  options={[
                    { value: "", label: t("archive.allTweets") },
                    { value: "exclude", label: t("archive.hideRetweets") },
                    { value: "only", label: t("archive.onlyRetweets") },
                  ]}
                />
              </div>
              {hasFirstPage && <span className="archive-result-count" aria-live="polite">{t("archive.total", { count: totalMatching })}</span>}
            </div>
            {anchoredMonth && (
              <div className="tweet-month-anchor-bar" role="status">
                <span>
                  {t(sortValue === "asc" ? "正在查看 {{month}} 及之后的推文" : "正在查看 {{month}} 及之前的推文", {
                    month: formatTweetMonth(anchoredMonth, i18n.language, "long"),
                  })}
                </span>
                <Button size="small" theme="borderless" type="primary" icon={<ArrowUp size={14} />} onClick={onRefreshFeed}>
                  {t(sortValue === "asc" ? "回到最早" : "回到最新")}
                </Button>
              </div>
            )}
            {feedItems.length > 0 && (
              <div className={`tweet-batch-bar${selectionMode ? " tweet-batch-bar-active" : ""}`}>
                <SemiCheckbox
                  checked={allPageSelected}
                  indeterminate={somePageSelected}
                  disabled={selectionDisabled}
                  onChange={(event) => onTogglePageSelect(Boolean(event.target.checked))}
                >
                  {t("选择本页")}
                </SemiCheckbox>
                {selectionMode ? (
                  <div className="tweet-batch-actions">
                    <span className="tweet-batch-count">
                      {selectAllMatching
                        ? (hasActiveFilters
                            ? t("已全选当前筛选的全部 {{count}} 条", { count: totalMatching })
                            : t("已全选全部 {{count}} 条归档推文", { count: totalMatching }))
                        : t("已选 {{count}} 条", { count: visibleSelectedCount })}
                    </span>
                    {canSelectAllMatching && (
                      <Button
                        size="small"
                        theme="borderless"
                        type="primary"
                        disabled={selectionDisabled}
                        onClick={onSelectAllMatching}
                      >
                        {hasActiveFilters
                          ? t("全选当前筛选的全部 {{count}} 条", { count: totalMatching })
                          : t("全选全部 {{count}} 条", { count: totalMatching })}
                      </Button>
                    )}
                    <Button
                      size="small"
                      type="danger"
                      icon={<Trash2 size={14} />}
                      disabled={selectionDisabled}
                      onClick={onRequestDeleteSelected}
                    >
                      {t("批量删除")}
                    </Button>
                    <IconButton
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<X size={14} />}
                      aria-label={t("取消选择")}
                      onClick={onClearSelection}
                    />
                  </div>
                ) : (
                  hasActiveFilters && totalMatching > 0 && (
                    <div className="tweet-batch-actions">
                      <Button
                        size="small"
                        type="danger"
                        theme="light"
                        icon={<Trash2 size={14} />}
                        disabled={selectionDisabled}
                        onClick={onRequestDeleteFilter}
                      >
                        {t("删除当前筛选全部 ({{count}})", { count: totalMatching })}
                      </Button>
                    </div>
                  )
                )}
              </div>
            )}
          </div>

          {(feedIsPlaceholderData || searchPending) && <div role="status" className="archive-query-status">{t("正在应用筛选...")}</div>}
          {newRecords > 0 && (
            <Button
              theme="borderless"
              type="primary"
              className="archive-new-records-bar"
              onClick={onShowNewRecords}
            >
              <RefreshCw size={14} aria-hidden="true" />
              <span>{t("有 {{count}} 条新记录", { count: newRecords })}</span>
            </Button>
          )}
          {feedIsError && !isFetchNextPageError && (
            <div className="tweet-archive-inline-state">
              <Alert type="error" message={feedErrorMessage} action={<Button onClick={refetchFeed}>{t("重试")}</Button>} />
            </div>
          )}
          {!feedHasData && feedIsLoading && <div className="tweet-archive-inline-state"><ListSkeleton /></div>}
          {feedIsSuccess && feedItems.length === 0 && (
            <div className="tweet-archive-state">
              <Empty description={hasActiveFilters ? t("没有匹配的推文") : t("archive.empty")}>
                {hasActiveFilters && <Button type="tertiary" onClick={onClearAllFilters}>{t("archive.clearFilters")}</Button>}
              </Empty>
            </div>
          )}

          {/* 虚拟时间线：只挂载可视区附近的卡片，上下用 padding 占位撑出完整滚动高度。 */}
          <div ref={listRef} className="tweet-list tweet-virtual-list" style={{ paddingTop: listPaddingTop, paddingBottom: listPaddingBottom }}>
            {virtualRows.map((row) => {
              const index = row.index;
              const tweet = feedItems[index];
              if (!tweet) return null;
              const prev = index > 0 ? feedItems[index - 1] : undefined;
              const next = index < feedItems.length - 1 ? feedItems[index + 1] : undefined;
              const connectTop = Boolean(prev && (tweet.replyToId === prev.id || prev.replyToId === tweet.id));
              const connectBottom = Boolean(next && (next.replyToId === tweet.id || tweet.replyToId === next.id));
              return (
                <div
                  key={tweet.id}
                  ref={virtualizer.measureElement}
                  data-index={index}
                  className={`tweet-virtual-row${index > 0 ? (connectTop ? " tweet-virtual-row-connect-top" : " tweet-virtual-row-divider") : ""}`}
                >
                  <TweetCard
                    tweet={tweet}
                    compact={compact}
                    highlight={highlight}
                    offlineThumbnails={offlineThumbnails}
                    active={activeTweetId === tweet.id}
                    selected={selectAllMatching || selectedIds.has(tweet.id)}
                    selectionMode={selectionMode}
                    connectTop={connectTop}
                    connectBottom={connectBottom}
                    onFilterAuthor={onFilterAuthor}
                    onOpenDetail={onOpenDetail}
                    onOpenMedia={onOpenMedia}
                    onMoreMedia={onOpenDetail}
                    onRetry={onRetryTweet}
                    onToggleStar={onToggleStar}
                    onOpenThread={onOpenThread}
                    onRequestDelete={onRequestDelete}
                    onToggleSelect={onToggleSelect}
                    retryPending={retryingTweetId === tweet.id}
                  />
                </div>
              );
            })}
          </div>

          {feedItems.length > 0 && (
            <div className="tweet-feed-footer">
              {isFetchingNextPage ? (
                <ListSkeleton rows={2} />
              ) : isFetchNextPageError ? (
                <div className="tweet-feed-footer-error" role="alert">
                  <span>{t("加载更多失败")}{feedErrorMessage ? `：${feedErrorMessage}` : ""}</span>
                  <Button size="small" type="tertiary" onClick={fetchNextPage}>{t("重试")}</Button>
                </div>
              ) : autoPrefetchStalled && hasNextPage && feedReady ? (
                <div className="tweet-feed-footer-more">
                  <Button
                    size="small"
                    type="tertiary"
                    onClick={() => {
                      autoPrefetchStalledRef.current = false;
                      prefetchStartRef.current = { items: feedItems.length, pages: feedPageCount };
                      setAutoPrefetchStalled(false);
                      void fetchNextPage();
                    }}
                  >
                    {t("加载更多")}
                  </Button>
                </div>
              ) : !hasNextPage && feedReady ? (
                <div className="tweet-feed-footer-end">{t("已经到底了")}</div>
              ) : null}
            </div>
          )}
        </div>
      </div>

      {showBackToTop && (
        <Button
          className="tweet-back-to-top"
          theme="solid"
          type="primary"
          icon={<ArrowUp size={18} />}
          aria-label={t("回到顶部")}
          title={t("回到顶部")}
          onClick={() => scrollContainerTo(scrollElement, 0, "smooth")}
        />
      )}
    </>
  );
});

export interface TweetDetailDrawerProps {
  detail: ArchivedTweet | null;
  highlight: string;
  offlineThumbnails: boolean;
  onClose: () => void;
  onFilterAuthor: (screenName: string) => void;
  onToggleStar: (tweetId: string, starred: boolean) => void;
  onOpenPreview: (tweet: ArchivedTweet, index: number) => void;
  onOpenThread: (tweetId: string) => void;
}

export const TweetDetailDrawer = React.memo(function TweetDetailDrawer({
  detail,
  highlight,
  offlineThumbnails,
  onClose,
  onFilterAuthor,
  onToggleStar,
  onOpenPreview,
  onOpenThread,
}: TweetDetailDrawerProps) {
  useTranslation();
  const detailDisplay = useMemo(() => (detail ? resolveTweetDisplay(detail) : null), [detail]);
  const detailShown = detailDisplay?.tweet ?? null;
  const detailMediaSplit = useMemo(
    () => (detail && detailDisplay
      ? splitRelatedDownloads(detail.downloads, detailDisplay.quotes)
      : { main: [], byRelated: new Map<string, ArchivedTweet["downloads"]>() }),
    [detail, detailDisplay],
  );

  return (
    <Drawer open={Boolean(detail)} onClose={onClose} title={detail ? `@${detail.author?.screenName ?? ""}` : t("归档详情")} width="44rem">
      {detail && detailShown && detailDisplay && (
        <div className="tweet-detail-view space-y-4">
          <div className="tweet-detail-author-row">
            <TweetAvatar name={detailShown.author?.name} screenName={detailShown.author?.screenName} avatarUrl={detailShown.author?.avatarUrl} offlineThumbnails={offlineThumbnails} />
            <div className="min-w-0 flex-1">
              <div className="font-semibold text-fg truncate" title={detailShown.author?.name || detailShown.author?.screenName}>
                {detailShown.author?.name || detailShown.author?.screenName}
              </div>
              <Button
                theme="borderless"
                type="tertiary"
                className="tweet-author"
                onClick={() => {
                  onFilterAuthor(detailShown.author?.screenName ?? "");
                  onClose();
                }}
              >
                @{detailShown.author?.screenName ?? ""}
              </Button>
            </div>
            <IconButton
              theme="borderless"
              type={detail.starred ? "warning" : "tertiary"}
              icon={<Star size={16} fill={detail.starred ? "currentColor" : "none"} />}
              aria-label={detail.starred ? t("取消收藏") : t("收藏推文")}
              onClick={() => onToggleStar(detail.id, !detail.starred)}
            />
          </div>

          {detailDisplay.replyTo && (() => {
            const replyHref = `/tweets?id=${encodeURIComponent(detailDisplay.replyTo.id)}`;
            return (
              <blockquote className="tweet-related">
                <a href={replyHref} onClick={handleSPALinkClick(replyHref)}>
                  @{detailDisplay.replyTo.author?.screenName ?? ""}
                </a>
                <TweetText text={detailDisplay.replyTo.text} compact={false} highlight={highlight} />
              </blockquote>
            );
          })()}

          <div className="tweet-detail-body">
            <TweetText text={detailShown.text} compact={false} highlight={highlight} />
            {detailShown.article && <ArticleCard article={detailShown.article} compact={false} />}
            {detailShown.poll && <PollCard poll={detailShown.poll} />}
          </div>

          {detailMediaSplit.main.length > 0 && (
            <MediaGrid
              tweet={detailShown}
              owner={{ screenName: detailShown.author?.screenName ?? "", id: detailShown.id }}
              records={detailMediaSplit.main}
              compact={false}
              offlineThumbnails={offlineThumbnails}
              onOpen={(record) => {
                const idx = detail.downloads.findIndex((item) => item.id === record.id);
                if (idx >= 0) onOpenPreview(detail, idx);
              }}
              onMore={() => {}}
            />
          )}

          {detailDisplay.quotes.map((related) => {
            const downloads = detailMediaSplit.byRelated.get(related.id);
            return downloads?.length ? (
              <QuoteCard
                key={related.id}
                quote={related}
                quoteDownloads={downloads}
                compact={false}
                highlight={highlight}
                offlineThumbnails={offlineThumbnails}
                onOpen={(record) => {
                  const idx = detail.downloads.findIndex((item) => item.id === record.id);
                  if (idx >= 0) onOpenPreview(detail, idx);
                }}
              />
            ) : (() => {
              const relatedHref = `/tweets?id=${encodeURIComponent(related.id)}`;
              return (
                <blockquote className="tweet-related" key={related.id}>
                  <a href={relatedHref} onClick={handleSPALinkClick(relatedHref)}>@{related.author?.screenName ?? ""}</a>
                  <TweetText text={related.text} compact={false} highlight={highlight} />
                </blockquote>
              );
            })();
          })}

          <div className="tweet-detail-meta-bar">
            <time dateTime={detail.createdAt}>{formatDateTime(detail.createdAt)}</time>
            <span aria-hidden="true">·</span>
            <span>{t("推文 ID")}: {detail.id}</span>
          </div>

          {detailShown.metrics && <TweetStatsBar metrics={detailShown.metrics} />}

          <div className="tweet-detail-archive-box">
            <span>{t("归档于")} {formatDateTime(detail.archivedAt)}</span>
            <span>{t("来源任务")}: {detail.jobIds.map((id) => `#${id}`).join(", ") || "—"}</span>
          </div>

          {detail.downloads.length > 0 && (
            <div className="tweet-detail-files-section">
              <div className="tweet-detail-section-title">{t("本地归档文件")} ({detail.downloads.length})</div>
              <div className="tweet-detail-files">
                {detail.downloads.map((record) => (
                  <Button
                    theme="borderless"
                    type="tertiary"
                    className="tweet-detail-file"
                    key={record.id}
                    onClick={() => {
                      const idx = detail.downloads.findIndex((item) => item.id === record.id);
                      if (idx >= 0) onOpenPreview(detail, idx);
                    }}
                  >
                    <FileText size={15} />
                    <span className="tweet-detail-file-name">{record.filePath.split(/[\\/]/).pop()}</span>
                    <ExternalLink size={13} />
                  </Button>
                ))}
              </div>
            </div>
          )}

          <div className="tweet-detail-footer">
            <Button icon={<Copy size={16} />} onClick={() => void copyToClipboard(detail.url, t("推文链接"))}>
              {t("复制链接")}
            </Button>
            {(detail.conversationId || detail.replyToId) && (
              <Button
                type="tertiary"
                icon={<MessageCircle size={16} />}
                onClick={() => {
                  onClose();
                  onOpenThread(detail.id);
                }}
              >
                {t("查看长串对话")}
              </Button>
            )}
            {isSafeHttpUrl(detail.url) && (
              <a
                href={detail.url}
                target="_blank"
                rel="noreferrer"
                className="semi-button semi-button-light semi-button-tertiary semi-button-size-default"
              >
                <ExternalLink size={14} />
                <span>{t("archive.original")}</span>
              </a>
            )}
            {detail.downloads[0] && (() => {
              const galleryHref = `/gallery?q=${encodeURIComponent(detail.downloads[0].filePath.split(/[\\/]/).pop() || "")}`;
              return (
                <a
                  href={galleryHref}
                  onClick={handleSPALinkClick(galleryHref)}
                  className="semi-button semi-button-light semi-button-tertiary semi-button-size-default"
                >
                  <FolderPlus size={14} />
                  <span>{t("定位媒体库")}</span>
                </a>
              );
            })()}
          </div>
        </div>
      )}
    </Drawer>
  );
});

export interface TweetThreadDrawerProps {
  threadId: string | null;
  threadItems: ArchivedTweet[];
  isLoading: boolean;
  isError: boolean;
  errorMessage: string;
  highlight: string;
  offlineThumbnails: boolean;
  onClose: () => void;
  onOpenPreview: (tweet: ArchivedTweet, index: number) => void;
}

export const TweetThreadDrawer = React.memo(function TweetThreadDrawer({
  threadId,
  threadItems,
  isLoading,
  isError,
  errorMessage,
  highlight,
  offlineThumbnails,
  onClose,
  onOpenPreview,
}: TweetThreadDrawerProps) {
  useTranslation();
  return (
    <Drawer open={Boolean(threadId)} onClose={onClose} title={t("长串对话视图")} width="48rem">
      {isLoading ? (
        <ListSkeleton rows={4} />
      ) : isError ? (
        <Alert type="error" message={errorMessage} />
      ) : threadItems.length === 0 ? (
        <Empty description={t("暂未找到同对话中的其他归档推文")} />
      ) : (
        <div className="tweet-thread-stream">
          {threadItems.map((item, idx) => {
            const isFocal = item.id === threadId;
            const hasTop = idx > 0;
            const hasBottom = idx < threadItems.length - 1;
            const itemDisplay = resolveTweetDisplay(item);
            const itemShown = itemDisplay.tweet;
            const itemMedia = splitRelatedDownloads(item.downloads, itemDisplay.quotes);
            return (
              <div key={item.id} className={`tweet-thread-node${isFocal ? " tweet-thread-node-focal" : ""}`}>
                <div className="tweet-avatar-col">
                  {hasTop && <span className="tweet-thread-line tweet-thread-line-top" aria-hidden="true" />}
                  <TweetAvatar name={itemShown.author?.name} screenName={itemShown.author?.screenName} avatarUrl={itemShown.author?.avatarUrl} offlineThumbnails={offlineThumbnails} />
                  {hasBottom && <span className="tweet-thread-line tweet-thread-line-bottom" aria-hidden="true" />}
                </div>
                <div className="tweet-main tweet-thread-body">
                  <div className="tweet-thread-header">
                    <div className="tweet-thread-author">
                      <span className="tweet-thread-name">{itemShown.author?.name || itemShown.author?.screenName}</span>
                      <span className="tweet-thread-handle">@{itemShown.author?.screenName}</span>
                      <span aria-hidden="true">·</span>
                      <time dateTime={itemShown.createdAt}>{formatDateTime(itemShown.createdAt)}</time>
                    </div>
                    <div className="tweet-thread-meta">
                      {isFocal && <Tag tone="brand" size="sm">{t("当前推文")}</Tag>}
                      <span className="tweet-thread-index">#{idx + 1}</span>
                    </div>
                  </div>
                  <TweetText text={itemShown.text} compact={false} highlight={highlight} />
                  {itemShown.article && <ArticleCard article={itemShown.article} compact={false} />}
                  {itemShown.poll && <PollCard poll={itemShown.poll} />}
                  {itemMedia.main.length > 0 && (
                    <MediaGrid
                      tweet={itemShown}
                      owner={{ screenName: itemShown.author?.screenName ?? "", id: itemShown.id }}
                      records={itemMedia.main}
                      compact={false}
                      offlineThumbnails={offlineThumbnails}
                      onOpen={(dl) => {
                        const dlIdx = item.downloads.findIndex((d) => d.id === dl.id);
                        if (dlIdx >= 0) onOpenPreview(item, dlIdx);
                      }}
                      onMore={() => {}}
                    />
                  )}
                  {itemDisplay.quotes.map((quote) => (
                    <QuoteCard
                      key={quote.id}
                      quote={quote}
                      quoteDownloads={itemMedia.byRelated.get(quote.id) ?? []}
                      compact={false}
                      highlight={highlight}
                      offlineThumbnails={offlineThumbnails}
                      onOpen={(record) => {
                        const dlIdx = item.downloads.findIndex((dl) => dl.id === record.id);
                        if (dlIdx >= 0) onOpenPreview(item, dlIdx);
                      }}
                    />
                  ))}
                  {itemShown.metrics && <TweetStatsBar metrics={itemShown.metrics} />}
                </div>
              </div>
            );
          })}
        </div>
      )}
    </Drawer>
  );
});
