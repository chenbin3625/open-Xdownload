import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import "../styles/tweets.css";
import "../styles/tweets-timeline.css";
import { replaceEqualDeep, useInfiniteQuery, useMutation, useQuery, useQueryClient, type InfiniteData, type QueryKey } from "@tanstack/react-query";
import type { Virtualizer } from "@tanstack/react-virtual";
import {
  AlignJustify,
  ChevronLeft,
  ChevronRight,
  RefreshCw,
  Rows3,
} from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import RadioGroup from "@douyinfe/semi-ui/lib/es/radio/radioGroup";
import {
  archivedMediaQueryRoot,
  configQueryRoot,
  getConfig,
  libraryDownloadsQueryRoot,
  libraryUsersQueryRoot,
  type AppConfig,
  type DeleteResult,
  type TweetData,
} from "../lib/api";
import {
  batchDeleteTweets,
  batchDeleteTweetsByFilter,
  deleteTweet,
  getTweetAuthors,
  getTweetMonths,
  getTweets,
  getTweetThread,
  retryTweetMedia,
  setTweetStar,
  tweetAuthorsQueryKey,
  tweetsFeedQueryRoot,
  tweetsQueryKey,
  type ArchivedTweet,
  type TweetBatchDeleteFilter,
  type TweetPage,
} from "../lib/archive";
import { t, useTranslation } from "../lib/i18n";
import { handleSPALinkClick } from "../lib/navigation";
import { useDebouncedValue } from "../lib/useDebouncedValue";
import { getErrorMessage, notifyError } from "../components/common/CommonUI";
import { IconButton } from "../components/semi/button";
import { Checkbox } from "../components/semi/controls";
import { Alert } from "../components/semi/feedback";
import { MediaModal, Modal } from "../components/semi/overlays";
import { toast } from "../components/semi/toast";
import {
  scrollContainerTo,
  TweetAuthorNav,
  TweetDetailDrawer,
  TweetFilterSidebar,
  TweetThreadDrawer,
  TweetTimelineList,
} from "../components/tweets/TweetTimelineList";
import { anchorMonthOf, anchorPageParam, findMonthIndex, tweetMonthOf } from "../lib/tweetMonths";
import { mediaOfRecord, resolveTweetDisplay } from "../lib/tweetDisplay";
import { isKeyboardOwnedTarget } from "../lib/keyboard";
import { resolveSafeDownloadUrl } from "../components/tweets/mediaUrl";

const VALID_SORTS = new Set(["desc", "asc", "likes_desc", "retweets_desc", "views_desc"]);
const FEED_PAGE_SIZE = 30;

type FeedData = InfiniteData<TweetPage, string>;

// pageParam 为 "at:YYYY-MM" 时请求从该年月开始的第一页（时间导航定位），其余为普通游标。
function cursorQuery(base: URLSearchParams, cursor: string) {
  const q = new URLSearchParams(base);
  q.set("pageSize", String(FEED_PAGE_SIZE));
  const anchor = anchorMonthOf(cursor);
  q.set("cursor", anchor ? "" : cursor);
  if (anchor) q.set("at", anchor);
  return q;
}

// 在无限时间线缓存里原地改写条目；返回 null 表示删除该条。
function patchFeedItems(
  data: FeedData | undefined,
  patch: (item: ArchivedTweet) => ArchivedTweet | null,
): { data: FeedData | undefined; removed: number } {
  if (!data) return { data, removed: 0 };
  let changed = false;
  const removedIds = new Set<string>();
  const pages = data.pages.map((page) => {
    let pageChanged = false;
    const items: ArchivedTweet[] = [];
    for (const item of page.items) {
      const next = patch(item);
      if (next !== item) pageChanged = true;
      if (next === null) removedIds.add(item.id);
      else items.push(next);
    }
    if (!pageChanged) return page;
    changed = true;
    return { ...page, items };
  });
  const removed = removedIds.size;
  if (!changed) return { data, removed: 0 };
  if (removed > 0 && pages[0]) {
    pages[0] = { ...pages[0], pagination: { ...pages[0].pagination, total: Math.max(0, pages[0].pagination.total - removed) } };
  }
  return { data: { ...data, pages }, removed };
}

class PartialBatchDeleteError extends Error {
  readonly remaining: string[];
  readonly deletedRecords: number;
  readonly deletedFiles: number;
  readonly removeFiles: boolean;

  constructor(
    message: string,
    payload: { remaining: string[]; deletedRecords: number; deletedFiles: number; removeFiles: boolean },
  ) {
    super(message);
    this.name = "PartialBatchDeleteError";
    this.remaining = payload.remaining;
    this.deletedRecords = payload.deletedRecords;
    this.deletedFiles = payload.deletedFiles;
    this.removeFiles = payload.removeFiles;
  }
}

function readFilters() { return new URLSearchParams(window.location.search); }

function parseStarred(params: URLSearchParams) {
  const value = params.get("starred");
  return value ? value === "1" || value === "true" : undefined;
}

function sanitizeDateParam(value: string | null) {
  if (!value || !/^\d{4}-\d{2}-\d{2}$/.test(value)) return "";
  const date = new Date(`${value}T00:00:00Z`);
  return Number.isFinite(date.getTime()) && date.toISOString().slice(0, 10) === value ? value : "";
}

const MAX_RELATED_NORMALIZE_DEPTH = 4;

// 旧归档数据（包括嵌套的 related 引用/转推）可能缺少数组字段（后端返回 null）。
// 页面里有大量 .length/.map，一条坏数据就会让整个页面白屏，这里递归补成空数组并防环。
function normalizeTweetData(tweet: TweetData, depth = 0, seen = new Set<TweetData>()): TweetData {
  if (seen.has(tweet) || depth > MAX_RELATED_NORMALIZE_DEPTH) {
    return {
      ...tweet,
      media: Array.isArray(tweet.media) ? tweet.media : [],
      related: undefined,
    };
  }
  seen.add(tweet);
  const related = Array.isArray(tweet.related)
    ? tweet.related
        .filter((item): item is TweetData => Boolean(item && typeof item === "object"))
        .map((item) => normalizeTweetData(item, depth + 1, seen))
    : undefined;
  seen.delete(tweet);
  return {
    ...tweet,
    media: Array.isArray(tweet.media) ? tweet.media : [],
    related,
  };
}

function normalizeArchivedTweet(tweet: ArchivedTweet): ArchivedTweet {
  const normalized = normalizeTweetData(tweet);
  return {
    ...tweet,
    ...normalized,
    downloads: Array.isArray(tweet.downloads) ? tweet.downloads : [],
    jobIds: Array.isArray(tweet.jobIds) ? tweet.jobIds : [],
  };
}

function normalizeTweetPage(page: TweetPage): TweetPage {
  return { ...page, items: (Array.isArray(page.items) ? page.items : []).map(normalizeArchivedTweet) };
}

export function TweetsPage({ realtimeConnected = true }: { realtimeConnected?: boolean }) {
  const { i18n } = useTranslation();
  const client = useQueryClient();
  const [filters, setFilters] = useState(readFilters);
  const urlSearch = filters.get("search") ?? "";
  const [search, setSearch] = useState(urlSearch);
  const lastSyncedSearchRef = useRef(urlSearch);
  const [authorNavSearch, setAuthorNavSearch] = useState("");
  const debouncedAuthorNavSearch = useDebouncedValue(authorNavSearch, 300);
  const [detailId, setDetailId] = useState<string | null>(null);
  const [detailSnapshot, setDetailSnapshot] = useState<ArchivedTweet | null>(null);
  const [threadId, setThreadId] = useState<string | null>(null);
  const [filtersOpen, setFiltersOpen] = useState(true);
  const [selectedIds, setSelectedIds] = useState<Set<string>>(() => new Set());
  const [selectAllMatching, setSelectAllMatching] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<
    | { kind: "single"; tweetId: string }
    | { kind: "ids"; ids: string[] }
    | { kind: "filter"; filter: TweetBatchDeleteFilter; total: number; deleteAll: boolean; authorLabel?: string }
    | null
  >(null);
  const [deleteLocalFiles, setDeleteLocalFiles] = useState(false);
  const [preview, setPreview] = useState<{ tweet: ArchivedTweet; index: number } | null>(null);
  const [activeTweetId, setActiveTweetId] = useState<string | null>(null);
  const activeTweetIdRef = useRef<string | null>(null);
  activeTweetIdRef.current = activeTweetId;
  const [activeMonth, setActiveMonth] = useState("");
  const debounced = useDebouncedValue(search, 300);

  const configQuery = useQuery<AppConfig, Error, boolean>({
    queryKey: configQueryRoot,
    queryFn: ({ signal }) => getConfig(signal),
    enabled: false,
    select: (cfg) => Boolean(cfg?.offlineThumbnails),
  });
  const offlineThumbnails = configQuery.data ?? true;

  useEffect(() => {
    function restore() {
      const next = readFilters();
      const restoredSearch = next.get("search") ?? "";
      lastSyncedSearchRef.current = restoredSearch;
      setFilters(next);
      setSearch(restoredSearch);
    }
    window.addEventListener("popstate", restore);
    return () => window.removeEventListener("popstate", restore);
  }, []);

  const change = useCallback((patch: Record<string, string>, replace = false) => {
    const next = readFilters();
    for (const [key, value] of Object.entries(patch)) {
      if (value) next.set(key, value);
      else next.delete(key);
    }
    // 时间线改为无限滚动后不再有页码；旧链接里的 page/pageSize 在下一次改动时清掉。
    next.delete("page");
    next.delete("pageSize");
    next.delete("tagId");
    next.delete("collectionId");
    const qs = next.toString();
    window.history[replace ? "replaceState" : "pushState"](null, "", `/tweets${qs ? `?${qs}` : ""}`);
    setFilters(next);
  }, []);

  const clearAllFilters = useCallback(() => {
    lastSyncedSearchRef.current = "";
    setSearch("");
    change({ id: "", conversationId: "", jobId: "", author: "", from: "", to: "", mediaType: "", search: "", retweets: "", starred: "" });
  }, [change]);

  const externalSearchChanged = urlSearch !== lastSyncedSearchRef.current;

  useEffect(() => {
    if (urlSearch === lastSyncedSearchRef.current) return;
    lastSyncedSearchRef.current = urlSearch;
    setSearch(urlSearch);
  }, [urlSearch]);

  useEffect(() => {
    if (externalSearchChanged) return;
    if (debounced !== search) return;
    if (debounced === lastSyncedSearchRef.current) return;
    lastSyncedSearchRef.current = debounced;
    change({ search: debounced }, true);
  }, [externalSearchChanged, debounced, search, change]);

  useEffect(() => {
    if (!preview) return;
    const handleKeyDown = (event: KeyboardEvent) => {
      if (isKeyboardOwnedTarget(event.target)) return;
      if (event.key === "ArrowLeft") {
        event.preventDefault();
        setPreview((current) => (current && current.index > 0 ? { ...current, index: current.index - 1 } : current));
      } else if (event.key === "ArrowRight") {
        event.preventDefault();
        setPreview((current) => (current && current.index < current.tweet.downloads.length - 1 ? { ...current, index: current.index + 1 } : current));
      }
    };
    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  }, [preview !== null]);

  const compact = filters.get("view") !== "comfortable";
  const retweets = ["exclude", "only"].includes(filters.get("retweets") ?? "") ? filters.get("retweets")! : "";
  const fromDate = sanitizeDateParam(filters.get("from"));
  const toDate = sanitizeDateParam(filters.get("to"));
  const starredFilter = parseStarred(filters);
  const starredOnly = starredFilter === true;
  const sortValue = VALID_SORTS.has(filters.get("sort") ?? "") ? filters.get("sort")! : "desc";
  const mediaType = filters.get("mediaType") ?? "";
  const hasActiveFilters = Boolean(
    filters.get("id") ||
    filters.get("conversationId") ||
    filters.get("jobId") ||
    filters.get("author") ||
    fromDate ||
    toDate ||
    mediaType ||
    filters.get("search") ||
    retweets ||
    starredFilter !== undefined
  );
  const query = useMemo(() => {
    const q = new URLSearchParams(filters);
    q.delete("view");
    q.delete("page");
    q.delete("pageSize");
    q.delete("cursor");
    q.delete("tagId");
    q.delete("collectionId");
    if (retweets) q.set("retweets", retweets); else q.delete("retweets");
    if (fromDate) q.set("from", fromDate); else q.delete("from");
    if (toDate) q.set("to", toDate); else q.delete("to");
    q.set("sort", sortValue);
    return q;
  }, [filters, retweets, fromDate, toDate, sortValue]);

  const currentDeleteFilter = useMemo<TweetBatchDeleteFilter>(() => {
    const filter: TweetBatchDeleteFilter = {};
    for (const key of ["search", "author", "mediaType", "id", "conversationId", "retweets", "from", "to"] as const) {
      const value = query.get(key)?.trim();
      if (value) filter[key] = value;
    }
    const jobId = query.get("jobId");
    if (jobId && /^\+?\d+$/.test(jobId) && Number(jobId) > 0) filter.jobId = Number(jobId);
    if (starredFilter !== undefined) filter.starred = starredFilter;
    return filter;
  }, [query, starredFilter]);

  const queryIdentity = query.toString();
  const feedKey = useMemo<QueryKey>(() => [...tweetsFeedQueryRoot, queryIdentity], [queryIdentity]);
  const headKey = useMemo<QueryKey>(() => [...tweetsQueryKey, "head", queryIdentity], [queryIdentity]);

  const feed = useInfiniteQuery({
    queryKey: feedKey,
    queryFn: ({ pageParam, signal }) => getTweets(cursorQuery(query, pageParam), signal).then(normalizeTweetPage),
    initialPageParam: "",
    getNextPageParam: (last) => (last.hasMore && last.nextCursor ? last.nextCursor : undefined),
    staleTime: Infinity,
    placeholderData: (previous) => previous,
  });
  const feedReady = feed.isSuccess && !feed.isPlaceholderData;
  const anchoredMonth = anchorMonthOf(feed.data?.pageParams[0]);
  const monthsParams = useMemo(() => {
    const q = new URLSearchParams(query);
    q.delete("sort");
    return q;
  }, [query]);
  const monthsIdentity = monthsParams.toString();
  const monthsQuery = useQuery({
    queryKey: [...tweetsQueryKey, "months", monthsIdentity],
    queryFn: ({ signal }) => getTweetMonths(monthsParams, signal),
    enabled: !feed.isPending && (sortValue === "desc" || sortValue === "asc"),
    staleTime: 60_000,
    placeholderData: (previous) => previous,
  });
  const head = useQuery({
    queryKey: headKey,
    queryFn: ({ signal }) => getTweets(cursorQuery(query, ""), signal).then(normalizeTweetPage),
    enabled: feedReady,
    initialData: () => {
      const current = client.getQueryData<FeedData>(feedKey);
      return current && !anchorMonthOf(current.pageParams[0]) ? current.pages[0] : undefined;
    },
    initialDataUpdatedAt: () => client.getQueryState(feedKey)?.dataUpdatedAt,
    staleTime: 30_000,
    refetchInterval: realtimeConnected ? 60_000 : 30_000,
  });
  const authorPages = useInfiniteQuery({
    queryKey: [...tweetAuthorsQueryKey, "pages"],
    initialPageParam: 0,
    queryFn: ({ signal, pageParam }) => getTweetAuthors({ offset: pageParam, limit: 101, signal }),
    getNextPageParam: (page, _pages, offset) => (page.length > 100 ? offset + 100 : undefined),
    enabled: !feed.isPending,
    staleTime: 5 * 60_000,
  });
  const authors = useMemo(() => authorPages.data?.pages.flatMap((page) => page.slice(0, 100)) ?? [], [authorPages.data]);
  const activeAuthorFilter = (filters.get("author") ?? "").trim().replace(/^@/, "");
  const authorMatches = useQuery({
    queryKey: [...tweetAuthorsQueryKey, "search", { q: activeAuthorFilter }],
    queryFn: ({ signal }) => getTweetAuthors({ q: activeAuthorFilter, limit: 100, signal }),
    enabled: !feed.isPending && activeAuthorFilter.length > 0,
    staleTime: 5 * 60_000,
    placeholderData: (previous) => previous,
  });
  const normalizedAuthorNavSearch = authorNavSearch.trim().replace(/^@/, "");
  const normalizedDebouncedAuthorNavSearch = debouncedAuthorNavSearch.trim().replace(/^@/, "");
  const authorNavMatches = useQuery({
    queryKey: [...tweetAuthorsQueryKey, "nav-search", { q: normalizedDebouncedAuthorNavSearch }],
    queryFn: ({ signal }) => getTweetAuthors({ q: normalizedDebouncedAuthorNavSearch, limit: 100, signal }),
    enabled: !feed.isPending && normalizedDebouncedAuthorNavSearch.length > 0,
    staleTime: 5 * 60_000,
  });
  const localAuthorNavMatches = useMemo(() => {
    if (!normalizedAuthorNavSearch) return authors;
    const needle = normalizedAuthorNavSearch.toLowerCase();
    return authors.filter(
      (option) =>
        option.value.toLowerCase().includes(needle) ||
        option.label.toLowerCase().includes(needle),
    );
  }, [authors, normalizedAuthorNavSearch]);
  const visibleAuthors = normalizedAuthorNavSearch
    ? normalizedAuthorNavSearch === normalizedDebouncedAuthorNavSearch
      ? authorNavMatches.data ?? localAuthorNavMatches
      : localAuthorNavMatches
    : authors;
  const authorNavSearchPending =
    authorNavSearch !== debouncedAuthorNavSearch ||
    (normalizedAuthorNavSearch.length > 0 && authorNavMatches.isFetching);
  const threadQuery = useQuery({
    queryKey: ["tweet-thread", threadId],
    queryFn: ({ signal }) => getTweetThread(threadId!, signal),
    enabled: Boolean(threadId),
  });

  // 收藏/删除成功后原地改写所有已缓存的时间线与头部页，不触发整条时间线重拉。
  const patchTweetCaches = useCallback(
    (
      patch: (item: ArchivedTweet) => ArchivedTweet | null,
      predicate?: (query: { queryKey: QueryKey }) => boolean,
    ) => {
      client.setQueriesData<FeedData>(
        { queryKey: tweetsFeedQueryRoot, predicate },
        (data) => patchFeedItems(data, patch).data,
      );
      client.setQueriesData<TweetPage>(
        { queryKey: [...tweetsQueryKey, "head"], predicate },
        (page) => {
          if (!page) return page;
          return patchFeedItems({ pages: [page], pageParams: [""] }, patch).data?.pages[0] ?? page;
        },
      );
    },
    [client],
  );

  const patchExactHeadRemoved = useCallback(
    (patch: (item: ArchivedTweet) => ArchivedTweet | null, activeHeadKey: QueryKey) => {
      let headRemoved = 0;
      client.setQueryData<TweetPage>(activeHeadKey, (page) => {
        if (!page) return page;
        const result = patchFeedItems({ pages: [page], pageParams: [""] }, patch);
        headRemoved = result.removed;
        return result.data?.pages[0] ?? page;
      });
      client.setQueriesData<FeedData>(
        { queryKey: tweetsFeedQueryRoot },
        (data) => patchFeedItems(data, patch).data,
      );
      client.setQueriesData<TweetPage>(
        {
          queryKey: [...tweetsQueryKey, "head"],
          predicate: (q) => JSON.stringify(q.queryKey) !== JSON.stringify(activeHeadKey),
        },
        (page) => {
          if (!page) return page;
          return patchFeedItems({ pages: [page], pageParams: [""] }, patch).data?.pages[0] ?? page;
        },
      );
      return headRemoved;
    },
    [client],
  );

  const decrementHeadTotal = useCallback(
    (activeHeadKey: QueryKey, delta: number) => {
      if (delta <= 0) return;
      client.setQueryData<TweetPage>(activeHeadKey, (page) => {
        if (!page) return page;
        return {
          ...page,
          pagination: {
            ...page.pagination,
            total: Math.max(0, page.pagination.total - delta),
          },
        };
      });
    },
    [client],
  );

  const retry = useMutation({
    mutationFn: retryTweetMedia,
    onSuccess: () => {
      toast.success({ message: t("archive.retryQueued") });
      void client.invalidateQueries({ queryKey: tweetsQueryKey });
    },
    onError: (error) => toast.error({ message: t(error.message, { defaultValue: error.message }) }),
  });

  const toggleStarMutation = useMutation({
    mutationFn: ({ id, starred }: { id: string; starred: boolean }) => setTweetStar(id, starred),
    onSuccess: (_, { id, starred }) => {
      setDetailSnapshot((current) => (current?.id === id ? { ...current, starred } : current));
      patchTweetCaches((item) => (item.id === id && item.starred !== starred ? { ...item, starred } : item));
      patchTweetCaches(
        (item) => (item.id === id ? null : item),
        ({ queryKey }) => parseStarred(new URLSearchParams(String(queryKey.at(-1)))) === !starred,
      );
      const isStarredFilter = parseStarred(readFilters()) !== undefined;
      void client.invalidateQueries({ queryKey: tweetsQueryKey, refetchType: isStarredFilter ? "active" : "none" });
      void client.invalidateQueries({ queryKey: ["tweet-thread"] });
    },
    onError: notifyError(t("操作失败")),
  });

  const deleteMutation = useMutation({
    mutationFn: async ({ target, removeFiles, activeHeadKey }: {
      target: NonNullable<typeof deleteTarget>;
      removeFiles: boolean;
      activeHeadKey: QueryKey;
    }): Promise<{ result: DeleteResult; headRemoved: number }> => {
      if (target.kind === "single") {
        const result = await deleteTweet(target.tweetId, removeFiles);
        return { result, headRemoved: 0 };
      }
      if (target.kind === "ids") {
        if (target.ids.length === 1) {
          const result = await deleteTweet(target.ids[0], removeFiles);
          return { result, headRemoved: 0 };
        }
        const total: DeleteResult = { deletedRecords: 0, deletedFiles: 0, skippedFiles: 0 };
        let headRemoved = 0;
        for (let offset = 0; offset < target.ids.length; offset += 500) {
          const ids = target.ids.slice(offset, offset + 500);
          try {
            const result = await batchDeleteTweets(ids, removeFiles);
            total.deletedRecords += result.deletedRecords;
            total.deletedFiles += result.deletedFiles;
            total.skippedFiles += result.skippedFiles;
          } catch (error) {
            if (!offset) throw error;
            const remaining = target.ids.slice(offset);
            throw new PartialBatchDeleteError(
              t("已删除 {{count}} 条归档推文，剩余 {{remaining}} 条可重试", {
                count: total.deletedRecords,
                remaining: remaining.length,
              }) + " " + getErrorMessage(error),
              {
                remaining,
                deletedRecords: total.deletedRecords,
                deletedFiles: total.deletedFiles,
                removeFiles,
              },
            );
          }
          const removed = new Set(ids);
          headRemoved += patchExactHeadRemoved((item) => (removed.has(item.id) ? null : item), activeHeadKey);
          setDetailId((id) => (id && removed.has(id) ? null : id));
          setThreadId((id) => (id && removed.has(id) ? null : id));
          setPreview((current) => (current && removed.has(current.tweet.id) ? null : current));
        }
        return { result: total, headRemoved };
      }
      const result = await batchDeleteTweetsByFilter(target.filter, { deleteFiles: removeFiles, deleteAll: target.deleteAll });
      return { result, headRemoved: 0 };
    },
    onSuccess: ({ result: res, headRemoved }, { target, removeFiles, activeHeadKey }) => {
      setDeleteTarget(null);
      setDeleteLocalFiles(false);
      setSelectedIds(new Set());
      setSelectAllMatching(false);
      const matchesDeleted = (id: string | null) =>
        Boolean(
          id && (
            target.kind === "filter" ||
            (target.kind === "single" && target.tweetId === id) ||
            (target.kind === "ids" && target.ids.includes(id))
          ),
        );
      setDetailId((current) => (matchesDeleted(current) ? null : current));
      setThreadId((current) => (matchesDeleted(current) ? null : current));
      setPreview((current) => (current && matchesDeleted(current.tweet.id) ? null : current));
      if (target.kind === "filter") {
        void client.resetQueries({ queryKey: tweetsFeedQueryRoot });
      } else {
        let removedFromHead = headRemoved;
        if (target.kind === "single" || target.ids.length === 1) {
          const removed = new Set(target.kind === "single" ? [target.tweetId] : target.ids);
          removedFromHead = patchExactHeadRemoved((item) => (removed.has(item.id) ? null : item), activeHeadKey);
        }
        // 删除页不在第 1 页时 headKey.items 不含该条，patchFeedItems 不会扣减 head.total；
        // 这里补扣差值，避免产生假的“有 N 条新记录”横幅。
        const remainingDelta = res.deletedRecords - removedFromHead;
        if (remainingDelta > 0) {
          decrementHeadTotal(activeHeadKey, remainingDelta);
        }
      }
      void client.invalidateQueries({ queryKey: tweetsQueryKey });
      void client.invalidateQueries({ queryKey: tweetAuthorsQueryKey });
      void client.invalidateQueries({ queryKey: ["tweet-thread"] });
      void client.invalidateQueries({ queryKey: archivedMediaQueryRoot });
      void client.invalidateQueries({ queryKey: libraryUsersQueryRoot });
      if (removeFiles || res.deletedFiles > 0) {
        void client.invalidateQueries({ queryKey: libraryDownloadsQueryRoot });
      }
      toast.success({
        message: target.kind === "single"
          ? t("推文已删除")
          : t("已删除 {{count}} 条归档推文", { count: res.deletedRecords }),
        description: res.deletedFiles > 0 ? t("同时移除了 {{value0}} 个本地文件", { value0: res.deletedFiles }) : undefined,
      });
    },
    onError: (error) => {
      if (error instanceof PartialBatchDeleteError) {
        setSelectedIds(new Set(error.remaining));
        setDeleteTarget({ kind: "ids", ids: error.remaining });
        void client.invalidateQueries({ queryKey: tweetsQueryKey });
        void client.invalidateQueries({ queryKey: tweetAuthorsQueryKey });
        void client.invalidateQueries({ queryKey: ["tweet-thread"] });
        void client.invalidateQueries({ queryKey: archivedMediaQueryRoot });
        void client.invalidateQueries({ queryKey: libraryUsersQueryRoot });
        if (error.removeFiles || error.deletedFiles > 0) {
          void client.invalidateQueries({ queryKey: libraryDownloadsQueryRoot });
        }
      }
      notifyError(t("删除失败"))(error);
    },
  });

  useEffect(() => {
    setSelectedIds(new Set());
    setSelectAllMatching(false);
  }, [queryIdentity]);

  const feedItems = useMemo(() => {
    const seen = new Set<string>();
    const items: ArchivedTweet[] = [];
    for (const pageData of feed.data?.pages ?? []) {
      for (const item of pageData.items) {
        if (seen.has(item.id)) continue;
        seen.add(item.id);
        items.push(item);
      }
    }
    return items;
  }, [feed.data]);
  const pageItemsRef = useRef<ArchivedTweet[]>(feedItems);
  pageItemsRef.current = feedItems;
  const feedFirstPage = feed.data?.pages[0];
  const totalMatching = (feedReady ? head.data?.pagination.total : undefined) ?? feedFirstPage?.pagination.total ?? 0;

  const timeSorted = sortValue === "desc" || sortValue === "asc";
  useEffect(() => {
    const headPage = head.data;
    if (!headPage || !feedReady) return;
    const current = client.getQueryData<FeedData>(feedKey);
    if (!current || anchorMonthOf(current.pageParams[0])) return;
    let next: FeedData | undefined;
    if (!current.pages.some((pageData) => pageData.items.length > 0)) {
      next = headPage.items.length > 0 ? { pages: [headPage], pageParams: [""] } : current;
    } else {
      const headById = new Map(headPage.items.map((item) => [item.id, item]));
      let lastShared = -1;
      let position = 0;
      for (const pageData of current.pages) {
        for (const item of pageData.items) {
          if (headById.has(item.id)) lastShared = position;
          position += 1;
        }
      }
      const complete = headPage.hasMore === false || (headPage.hasMore === undefined && !headPage.nextCursor);
      let index = 0;
      next = patchFeedItems(current, (item) => {
        const at = index++;
        const fresh = headById.get(item.id);
        if (fresh) return replaceEqualDeep(item, fresh);
        return complete || (timeSorted && at < lastShared) ? null : item;
      }).data;
    }
    if (next && next !== current) client.setQueryData<FeedData>(feedKey, next);
  }, [head.data, feedReady, feedKey, client, timeSorted]);

  const newRecords = useMemo(() => {
    if (!feedReady || !head.data || feedItems.length === 0 || anchoredMonth) return 0;
    const known = new Set(feedItems.map((item) => item.id));
    const unknownHead = head.data.items.filter((item) => !known.has(item.id)).length;
    const totalDelta = Math.max(0, (head.data.pagination?.total ?? 0) - (feedFirstPage?.pagination?.total ?? 0));
    return Math.max(unknownHead, totalDelta);
  }, [feedReady, head.data, feedItems, feedFirstPage, anchoredMonth]);

  const detail = detailId ? feedItems.find((tweet) => tweet.id === detailId) ?? detailSnapshot : null;

  const activeAuthorProfile = useMemo(() => {
    if (!activeAuthorFilter) return null;
    const lower = activeAuthorFilter.toLowerCase();
    for (const item of feedItems) {
      const display = resolveTweetDisplay(item);
      if (display.tweet.author?.screenName?.toLowerCase() === lower) {
        return display.tweet.author;
      }
      if (item.author?.screenName?.toLowerCase() === lower) {
        return item.author;
      }
    }
    const matchedOption =
      authorMatches.data?.find((option) => option.value.toLowerCase() === lower) ??
      authors.find((option) => option.value.toLowerCase() === lower);
    return {
      id: "",
      screenName: activeAuthorFilter,
      name: matchedOption?.label || activeAuthorFilter,
      avatarUrl: undefined as string | undefined,
    };
  }, [activeAuthorFilter, authorMatches.data, authors, feedItems]);

  const rootRef = useRef<HTMLDivElement>(null);
  const virtualizerRef = useRef<Virtualizer<HTMLElement, HTMLDivElement> | null>(null);
  const scrollElementRef = useRef<HTMLElement | null>(null);

  const scrolledIdentityRef = useRef(queryIdentity);
  useEffect(() => {
    if (scrolledIdentityRef.current === queryIdentity) return;
    scrolledIdentityRef.current = queryIdentity;
    scrollContainerTo(scrollElementRef.current, 0);
  }, [queryIdentity]);

  const [jumpingMonth, setJumpingMonth] = useState("");
  const jumpSeqRef = useRef(0);
  const refreshSeqRef = useRef(0);
  const jumpAbortRef = useRef<AbortController | null>(null);
  const pendingScrollIndexRef = useRef<number | null>(null);

  const syncHeadFromRefresh = useCallback((key: QueryKey, headK: QueryKey, refreshSeq: number) => {
    if (refreshSeq !== refreshSeqRef.current) return;
    if (client.getQueryState(key)?.status !== "success") return;
    const data = client.getQueryData<FeedData>(key);
    if (!data || anchorMonthOf(data.pageParams[0])) return;
    const first = data.pages[0];
    if (first) client.setQueryData<TweetPage>(headK, first);
  }, [client]);

  const refreshFeed = useCallback(() => {
    const key = feedKey;
    const headK = headKey;
    jumpSeqRef.current += 1;
    jumpAbortRef.current?.abort();
    jumpAbortRef.current = null;
    setJumpingMonth("");
    const refreshSeq = ++refreshSeqRef.current;
    scrollContainerTo(scrollElementRef.current, 0);
    const current = client.getQueryData<FeedData>(key);
    const latest = client.getQueryData<TweetPage>(headK);
    if (current && anchorMonthOf(current.pageParams[0])) {
      if (!latest) {
        void client.resetQueries({ queryKey: key, exact: true }).then(() => {
          syncHeadFromRefresh(key, headK, refreshSeq);
        });
        return;
      }
      client.setQueryData<FeedData>(key, { pages: [latest], pageParams: [""] });
    } else {
      client.setQueryData<FeedData>(key, (data) =>
        data && data.pages.length > 1 ? { pages: data.pages.slice(0, 1), pageParams: data.pageParams.slice(0, 1) } : data,
      );
    }
    void client.refetchQueries({ queryKey: key, exact: true }).then(() => {
      syncHeadFromRefresh(key, headK, refreshSeq);
    });
  }, [client, feedKey, headKey, syncHeadFromRefresh]);

  const showNewRecords = useCallback(() => {
    jumpSeqRef.current += 1;
    refreshSeqRef.current += 1;
    jumpAbortRef.current?.abort();
    jumpAbortRef.current = null;
    setJumpingMonth("");
    const headPage = client.getQueryData<TweetPage>(headKey);
    if (headPage) client.setQueryData<FeedData>(feedKey, { pages: [headPage], pageParams: [""] });
    else void client.resetQueries({ queryKey: feedKey, exact: true });
    scrollContainerTo(scrollElementRef.current, 0);
  }, [client, feedKey, headKey]);

  const feedRefreshing = feed.isFetching && !feed.isFetchingNextPage;

  useEffect(() => {
    const index = pendingScrollIndexRef.current;
    if (index === null || feedItems.length === 0) return;
    pendingScrollIndexRef.current = null;
    const frame = requestAnimationFrame(() =>
      virtualizerRef.current?.scrollToIndex(Math.min(index, pageItemsRef.current.length - 1), { align: "start" }),
    );
    return () => cancelAnimationFrame(frame);
  }, [feedItems]);

  useEffect(() => {
    jumpSeqRef.current += 1;
    refreshSeqRef.current += 1;
    jumpAbortRef.current?.abort();
    jumpAbortRef.current = null;
    setJumpingMonth("");
  }, [queryIdentity]);

  useEffect(() => () => {
    jumpSeqRef.current += 1;
    refreshSeqRef.current += 1;
    jumpAbortRef.current?.abort();
    jumpAbortRef.current = null;
  }, []);

  const hasNextPage = feed.hasNextPage;
  const jumpToMonth = useCallback(
    (month: string) => {
      if (!timeSorted) return;
      const items = pageItemsRef.current;
      const ascending = sortValue === "asc";
      const index = findMonthIndex(items, month, ascending);
      const anchored = Boolean(anchorMonthOf(client.getQueryData<FeedData>(feedKey)?.pageParams[0]));
      const loaded = index >= 0 && (tweetMonthOf(items[index].createdAt) === month || index > 0 || !anchored);
      if (loaded || (index < 0 && !hasNextPage)) {
        jumpSeqRef.current += 1;
        jumpAbortRef.current?.abort();
        jumpAbortRef.current = null;
        setJumpingMonth("");
        virtualizerRef.current?.scrollToIndex(index >= 0 ? index : Math.max(0, items.length - 1), { align: "start" });
        return;
      }
      const seq = ++jumpSeqRef.current;
      refreshSeqRef.current += 1;
      jumpAbortRef.current?.abort();
      const controller = new AbortController();
      jumpAbortRef.current = controller;
      const pageParam = anchorPageParam(month);
      setJumpingMonth(month);
      void (async () => {
        try {
          await client.cancelQueries({ queryKey: feedKey, exact: true });
          const page = normalizeTweetPage(await getTweets(cursorQuery(query, pageParam), controller.signal));
          if (controller.signal.aborted || seq !== jumpSeqRef.current) return;
          pendingScrollIndexRef.current = 0;
          client.setQueryData<FeedData>(feedKey, { pages: [page], pageParams: [pageParam] });
        } catch (error) {
          if (controller.signal.aborted || seq !== jumpSeqRef.current) return;
          toast.error({ message: t("定位失败"), description: getErrorMessage(error) });
        } finally {
          if (seq === jumpSeqRef.current) {
            jumpAbortRef.current = null;
            setJumpingMonth("");
          }
        }
      })();
    },
    [client, feedKey, hasNextPage, query, sortValue, timeSorted],
  );

  const openTweetMedia = useCallback((tweetId: string, record: ArchivedTweet["downloads"][number]) => {
    const tweet = pageItemsRef.current.find((item) => item.id === tweetId);
    if (!tweet) return;
    setPreview({ tweet, index: Math.max(0, tweet.downloads.findIndex((item) => item.id === record.id)) });
  }, []);
  const handleOpenPreview = useCallback((tweet: ArchivedTweet, index: number) => {
    setPreview({ tweet, index });
  }, []);
  const openTweetDetail = useCallback((tweetId: string) => {
    const tweet = pageItemsRef.current.find((item) => item.id === tweetId);
    if (tweet) setDetailSnapshot(tweet);
    setDetailId(tweetId);
  }, []);
  const handleCloseDetail = useCallback(() => setDetailId(null), []);
  const handleCloseThread = useCallback(() => setThreadId(null), []);
  const handleFilterAuthor = useCallback((screenName: string) => {
    change({ author: screenName });
  }, [change]);
  const handleSelectAllAuthors = useCallback(() => change({ author: "" }), [change]);
  const handleRetweetsChange = useCallback((value: string) => change({ retweets: value }), [change]);
  const handleMediaTypeChange = useCallback((value: string) => change({ mediaType: value }), [change]);
  const handleSortChange = useCallback((value: string) => change({ sort: value }), [change]);
  const handleToggleStarred = useCallback(() => change({ starred: starredOnly ? "" : "1" }), [change, starredOnly]);
  const handleDateRangeChange = useCallback((from: string, to: string) => change({ from, to }), [change]);
  const handleToggleFiltersOpen = useCallback(() => setFiltersOpen((open) => !open), []);
  const handleRemoveFilterChip = useCallback((key: string) => {
    if (key === "search") {
      lastSyncedSearchRef.current = "";
      setSearch("");
    }
    change({ [key]: "" });
  }, [change]);
  const handleLoadMoreAuthors = useCallback(() => { void authorPages.fetchNextPage(); }, [authorPages.fetchNextPage]);
  const handleRetryAuthors = useCallback(() => { void authorPages.refetch(); }, [authorPages.refetch]);
  const handleRetryAuthorSearch = useCallback(() => { void authorNavMatches.refetch(); }, [authorNavMatches.refetch]);
  const handleRetryTweet = useCallback((id: string) => retry.mutate(id), [retry.mutate]);
  const handleToggleStar = useCallback((id: string, starred: boolean) => toggleStarMutation.mutate({ id, starred }), [toggleStarMutation.mutate]);
  const handleOpenThread = useCallback((tweetId: string) => setThreadId(tweetId), []);
  const handleRequestDelete = useCallback((tweetId: string) => {
    setDeleteLocalFiles(false);
    setDeleteTarget({ kind: "single", tweetId });
  }, []);
  const selectAllMatchingRef = useRef(selectAllMatching);
  selectAllMatchingRef.current = selectAllMatching;
  const handleToggleSelect = useCallback((tweetId: string) => {
    if (selectAllMatchingRef.current) {
      setSelectAllMatching(false);
      setSelectedIds(new Set(pageItemsRef.current.map((item) => item.id).filter((id) => id !== tweetId)));
      return;
    }
    setSelectedIds((current) => {
      const next = new Set(current);
      if (next.has(tweetId)) next.delete(tweetId);
      else next.add(tweetId);
      return next;
    });
  }, []);

  const hasOpenOverlay = Boolean(preview || detailId || threadId || deleteTarget);
  useEffect(() => {
    if (hasOpenOverlay) return;
    const handleTimelineKeyDown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.metaKey || event.ctrlKey || event.altKey || isKeyboardOwnedTarget(event.target)) return;
      if (event.target instanceof Element && event.target.closest('button, a[href], summary, [role="button"], [role="combobox"], [role="option"], [role="radio"], [role="tab"], [role="menuitem"]')) return;
      if (event.key === "/") {
        event.preventDefault();
        const searchInput = document.getElementById("archive-search");
        if (searchInput instanceof HTMLElement) searchInput.focus();
        return;
      }
      const items = pageItemsRef.current;
      if (!items.length) return;
      const lower = event.key.toLowerCase();
      if (lower === "j" || lower === "k") {
        event.preventDefault();
        const current = activeTweetIdRef.current;
        const currentIndex = current ? items.findIndex((item) => item.id === current) : -1;
        const nextIndex = lower === "j"
          ? (currentIndex < items.length - 1 ? currentIndex + 1 : items.length - 1)
          : (currentIndex > 0 ? currentIndex - 1 : 0);
        const targetId = items[nextIndex]?.id ?? null;
        setActiveTweetId(targetId);
        if (targetId) virtualizerRef.current?.scrollToIndex(nextIndex, { align: "auto" });
        return;
      }
      const currentActiveId = activeTweetIdRef.current;
      if (event.key === "Escape" && currentActiveId) {
        setActiveTweetId(null);
        return;
      }
      if (!currentActiveId) return;
      const activeItem = items.find((item) => item.id === currentActiveId);
      if (!activeItem) return;
      if (event.key === "Enter" || lower === "o") {
        event.preventDefault();
        openTweetDetail(activeItem.id);
      } else if (lower === "s") {
        event.preventDefault();
        handleToggleStar(activeItem.id, !activeItem.starred);
      } else if (lower === "t" && (activeItem.conversationId || activeItem.replyToId)) {
        event.preventDefault();
        handleOpenThread(activeItem.id);
      }
    };
    window.addEventListener("keydown", handleTimelineKeyDown);
    return () => window.removeEventListener("keydown", handleTimelineKeyDown);
  }, [hasOpenOverlay, openTweetDetail, handleToggleStar, handleOpenThread]);

  const previewRecord = preview?.tweet.downloads[preview.index];
  const previewVideo = previewRecord ? /\.(mp4|webm|mov|m4v|ogv)$/i.test(previewRecord.filePath) : false;
  const previewMediaSrc = previewRecord ? resolveSafeDownloadUrl(previewRecord) : undefined;
  const previewPosterSrc = previewRecord && previewRecord.id > 0 ? `/api/library/downloads/${previewRecord.id}/preview` : undefined;
  const previewAltText = useMemo(() => {
    if (!preview || !previewRecord) return "";
    const display = resolveTweetDisplay(preview.tweet);
    const direct = mediaOfRecord(display.tweet, previewRecord)?.altText?.trim();
    if (direct) return direct;
    for (const quote of display.quotes) {
      const quoted = mediaOfRecord(quote, previewRecord)?.altText?.trim();
      if (quoted) return quoted;
    }
    return mediaOfRecord(preview.tweet, previewRecord)?.altText?.trim() || "";
  }, [preview, previewRecord]);
  const threadItems = useMemo(() => (threadQuery.data?.items ?? []).map(normalizeArchivedTweet), [threadQuery.data]);
  const visibleSelectedIds = useMemo(
    () => (selectAllMatching ? feedItems.map((item) => item.id) : feedItems.filter((item) => selectedIds.has(item.id)).map((item) => item.id)),
    [feedItems, selectAllMatching, selectedIds],
  );
  const allPageSelected = feedItems.length > 0 && (selectAllMatching || visibleSelectedIds.length === feedItems.length);
  const somePageSelected = !allPageSelected && visibleSelectedIds.length > 0;
  const selectionMode = selectAllMatching || visibleSelectedIds.length > 0;
  const selectionDisabled = feed.isPlaceholderData || deleteMutation.isPending || search !== debounced;
  const canSelectAllMatching = allPageSelected && !selectAllMatching && totalMatching > feedItems.length;

  const activeFilterChips = useMemo(() => {
    const keys = ["id", "conversationId", "jobId", "author", "from", "to", "mediaType", "search", "retweets", "starred"] as const;
    return keys
      .map((key) => ({
        key,
        value: key === "from"
          ? fromDate
          : key === "to"
            ? toDate
            : key === "retweets"
              ? retweets
              : key === "starred"
                ? (starredFilter === undefined ? "" : starredOnly ? t("已收藏") : t("未收藏"))
                : filters.get(key) ?? "",
      }))
      .filter((entry) => Boolean(entry.value));
  }, [filters, fromDate, toDate, retweets, starredFilter, starredOnly, i18n.resolvedLanguage]);

  const handleTogglePageSelect = useCallback((checked: boolean) => {
    setSelectAllMatching(false);
    setSelectedIds(checked ? new Set(pageItemsRef.current.map((item) => item.id)) : new Set());
  }, []);
  const handleSelectAllMatching = useCallback(() => setSelectAllMatching(true), []);
  const handleClearSelection = useCallback(() => {
    setSelectedIds(new Set());
    setSelectAllMatching(false);
  }, []);
  const handleRequestDeleteSelected = useCallback(() => {
    setDeleteLocalFiles(false);
    if (selectAllMatching) {
      setDeleteTarget({
        kind: "filter",
        filter: currentDeleteFilter,
        total: totalMatching,
        deleteAll: !hasActiveFilters,
        authorLabel: activeAuthorProfile?.screenName,
      });
    } else if (visibleSelectedIds.length > 0) {
      setDeleteTarget({ kind: "ids", ids: visibleSelectedIds });
    }
  }, [selectAllMatching, currentDeleteFilter, totalMatching, hasActiveFilters, activeAuthorProfile?.screenName, visibleSelectedIds]);
  const handleRequestDeleteFilter = useCallback(() => {
    setDeleteLocalFiles(false);
    setDeleteTarget({
      kind: "filter",
      filter: currentDeleteFilter,
      total: totalMatching,
      deleteAll: false,
      authorLabel: activeAuthorProfile?.screenName,
    });
  }, [currentDeleteFilter, totalMatching, activeAuthorProfile?.screenName]);
  const handleRefetchFeed = useCallback(() => { void feed.refetch(); }, [feed.refetch]);
  const handleFetchNextPage = useCallback(() => { void feed.fetchNextPage(); }, [feed.fetchNextPage]);
  const retryingTweetId = retry.isPending ? retry.variables : undefined;

  return (
    <div ref={rootRef} className={`workspace-page tweet-archive${compact ? " tweet-archive-compact" : ""}`}>
      <div className="page-heading">
        <div className="page-actions">
          <div className="archive-layout" role="radiogroup" aria-label={t("archive.layout")}>
            <RadioGroup
              name="archive-layout"
              type="button"
              buttonSize="middle"
              value={compact ? "compact" : "comfortable"}
              onChange={(event) => change({ view: event.target.value === "comfortable" ? "comfortable" : "" })}
              options={[
                { value: "compact", label: <span className="archive-layout-option"><AlignJustify size={14} />{t("archive.compact")}</span> },
                { value: "comfortable", label: <span className="archive-layout-option"><Rows3 size={14} />{t("archive.comfortable")}</span> },
              ]}
            />
          </div>
          <Button type="tertiary" icon={<RefreshCw size={16} />} loading={feedRefreshing} disabled={feedRefreshing} aria-busy={feedRefreshing} onClick={refreshFeed}>
            {t("刷新数据")}
          </Button>
        </div>
      </div>

      <div className="tweet-workspace-grid">
        <TweetAuthorNav
          activeAuthorFilter={activeAuthorFilter}
          authorNavSearch={authorNavSearch}
          onAuthorNavSearchChange={setAuthorNavSearch}
          normalizedAuthorNavSearch={normalizedAuthorNavSearch}
          visibleAuthors={visibleAuthors}
          hasNextPage={Boolean(authorPages.hasNextPage)}
          isFetchingNextPage={authorPages.isFetchingNextPage}
          authorNavSearchPending={authorNavSearchPending}
          authorsError={authorPages.isError}
          authorSearchError={authorNavMatches.isError}
          onRetryAuthors={handleRetryAuthors}
          onRetryAuthorSearch={handleRetryAuthorSearch}
          onSelectAll={handleSelectAllAuthors}
          onSelectAuthor={handleFilterAuthor}
          onLoadMore={handleLoadMoreAuthors}
        />

        <TweetFilterSidebar
          filtersOpen={filtersOpen}
          onToggleFiltersOpen={handleToggleFiltersOpen}
          search={search}
          onSearchChange={setSearch}
          mediaType={mediaType}
          onMediaTypeChange={handleMediaTypeChange}
          sortValue={sortValue}
          onSortChange={handleSortChange}
          starredOnly={starredOnly}
          onToggleStarred={handleToggleStarred}
          fromDate={fromDate}
          toDate={toDate}
          onDateRangeChange={handleDateRangeChange}
          hasActiveFilters={hasActiveFilters}
          activeFilterChips={activeFilterChips}
          onRemoveFilterChip={handleRemoveFilterChip}
          onClearAllFilters={clearAllFilters}
          months={monthsQuery.data}
          activeMonth={jumpingMonth || activeMonth}
          ascending={sortValue === "asc"}
          monthNavDisabled={!timeSorted}
          onJumpMonth={jumpToMonth}
        />

        <TweetTimelineList
          rootRef={rootRef}
          virtualizerRef={virtualizerRef}
          scrollElementRef={scrollElementRef}
          feedItems={feedItems}
          feedPageCount={feed.data?.pages.length ?? 0}
          feedReady={feedReady}
          feedHasData={Boolean(feed.data)}
          feedIsLoading={feed.isLoading}
          feedIsSuccess={feed.isSuccess}
          feedIsError={feed.isError}
          feedErrorMessage={feed.error?.message ?? ""}
          feedIsPlaceholderData={feed.isPlaceholderData}
          hasNextPage={Boolean(feed.hasNextPage)}
          feedFetching={feed.isFetching}
          isFetchingNextPage={feed.isFetchingNextPage}
          isFetchNextPageError={feed.isFetchNextPageError}
          fetchNextPage={handleFetchNextPage}
          refetchFeed={handleRefetchFeed}
          totalMatching={totalMatching}
          hasFirstPage={Boolean(feedFirstPage)}
          compact={compact}
          highlight={debounced}
          offlineThumbnails={offlineThumbnails}
          activeTweetId={activeTweetId}
          selectedIds={selectedIds}
          selectAllMatching={selectAllMatching}
          selectionMode={selectionMode}
          selectionDisabled={selectionDisabled}
          allPageSelected={allPageSelected}
          somePageSelected={somePageSelected}
          canSelectAllMatching={canSelectAllMatching}
          visibleSelectedCount={visibleSelectedIds.length}
          hasActiveFilters={hasActiveFilters}
          activeAuthorProfile={activeAuthorProfile}
          retweets={retweets}
          sortValue={sortValue}
          anchoredMonth={anchoredMonth}
          jumpingMonth={jumpingMonth}
          newRecords={newRecords}
          filtersOpen={filtersOpen}
          searchPending={search !== debounced}
          retryingTweetId={retryingTweetId}
          onActiveMonthChange={setActiveMonth}
          onClearAuthor={handleSelectAllAuthors}
          onRetweetsChange={handleRetweetsChange}
          onRefreshFeed={refreshFeed}
          onShowNewRecords={showNewRecords}
          onTogglePageSelect={handleTogglePageSelect}
          onSelectAllMatching={handleSelectAllMatching}
          onClearSelection={handleClearSelection}
          onRequestDeleteSelected={handleRequestDeleteSelected}
          onRequestDeleteFilter={handleRequestDeleteFilter}
          onClearAllFilters={clearAllFilters}
          onFilterAuthor={handleFilterAuthor}
          onOpenDetail={openTweetDetail}
          onOpenMedia={openTweetMedia}
          onRetryTweet={handleRetryTweet}
          onToggleStar={handleToggleStar}
          onOpenThread={handleOpenThread}
          onRequestDelete={handleRequestDelete}
          onToggleSelect={handleToggleSelect}
        />
      </div>

      <TweetDetailDrawer
        detail={detail}
        highlight={debounced}
        offlineThumbnails={offlineThumbnails}
        onClose={handleCloseDetail}
        onFilterAuthor={handleFilterAuthor}
        onToggleStar={handleToggleStar}
        onOpenPreview={handleOpenPreview}
        onOpenThread={handleOpenThread}
      />

      <TweetThreadDrawer
        threadId={threadId}
        threadItems={threadItems}
        isLoading={threadQuery.isLoading}
        isError={threadQuery.isError}
        errorMessage={threadQuery.error?.message ?? ""}
        highlight={debounced}
        offlineThumbnails={offlineThumbnails}
        onClose={handleCloseThread}
        onOpenPreview={handleOpenPreview}
      />

      <Modal
        open={Boolean(deleteTarget)}
        onClose={() => { if (!deleteMutation.isPending) setDeleteTarget(null); }}
        title={deleteTarget?.kind === "single" ? t("删除归档推文") : t("批量删除归档推文")}
        footer={
          <div className="flex justify-end gap-2">
            <Button type="tertiary" disabled={deleteMutation.isPending} onClick={() => setDeleteTarget(null)}>
              {t("取消")}
            </Button>
            <Button
              theme="solid"
              type="danger"
              disabled={deleteMutation.isPending}
              loading={deleteMutation.isPending}
              onClick={() => deleteTarget && deleteMutation.mutate({ target: deleteTarget, removeFiles: deleteLocalFiles, activeHeadKey: headKey })}
            >
              {t("确认删除")}
            </Button>
          </div>
        }
      >
        <div className="space-y-3 text-sm">
          {deleteTarget?.kind === "single" && (
            <p>{t("确定删除推文 #{{value0}} 的归档记录？", { value0: deleteTarget.tweetId })}</p>
          )}
          {deleteTarget?.kind === "ids" && (
            <p>{t("确定删除已选中的 {{count}} 条归档推文？", { count: deleteTarget.ids.length })}</p>
          )}
          {deleteTarget?.kind === "filter" && (
            <>
              {deleteTarget.deleteAll ? (
                <Alert
                  type="warning"
                  message={t("当前未设置筛选条件，此操作将清空全部 {{count}} 条归档推文且无法恢复。", { count: deleteTarget.total })}
                />
              ) : deleteTarget.authorLabel ? (
                <p>
                  {t("确定删除 @{{author}} 在当前筛选条件下的全部 {{count}} 条归档推文？", {
                    author: deleteTarget.authorLabel,
                    count: deleteTarget.total,
                  })}
                </p>
              ) : (
                <p>{t("确定删除当前筛选条件下的全部 {{count}} 条归档推文？", { count: deleteTarget.total })}</p>
              )}
            </>
          )}
          <Checkbox
            checked={deleteLocalFiles}
            disabled={deleteMutation.isPending}
            onChange={setDeleteLocalFiles}
            label={t("同时删除不再被其他推文引用的本地磁盘媒体文件")}
          />
        </div>
      </Modal>

      <MediaModal
        open={Boolean(preview && previewRecord)}
        onClose={() => setPreview(null)}
        title={preview ? `@${preview.tweet.author?.screenName ?? ""} · ${preview.tweet.id}` : ""}
      >
        {preview && previewRecord && (
          <div className="tweet-lightbox">
            <div className="tweet-lightbox-stage">
              <IconButton
                theme="borderless"
                type="tertiary"
                icon={<ChevronLeft size={20} />}
                aria-label={t("上一个媒体")}
                disabled={preview.index <= 0}
                onClick={() => setPreview((current) => (current && current.index > 0 ? { ...current, index: current.index - 1 } : current))}
                className="gallery-preview-nav tweet-lightbox-nav tweet-lightbox-nav-prev"
              />
              {!previewMediaSrc ? (
                <div className="tweet-lightbox-media flex items-center justify-center text-xs text-fg-subtle">
                  {t("预览不可用")}
                </div>
              ) : previewVideo ? (
                <video
                  key={previewRecord.id}
                  className="tweet-lightbox-media"
                  src={previewMediaSrc.url}
                  poster={previewPosterSrc}
                  controls
                  autoPlay
                  playsInline
                />
              ) : (
                <img
                  decoding="async"
                  className="tweet-lightbox-media"
                  src={previewMediaSrc.url}
                  referrerPolicy={previewMediaSrc.remote ? "no-referrer" : undefined}
                  alt={`@${preview.tweet.author?.screenName ?? ""} · ${preview.tweet.id}`}
                />
              )}
              <IconButton
                theme="borderless"
                type="tertiary"
                icon={<ChevronRight size={20} />}
                aria-label={t("下一个媒体")}
                disabled={preview.index >= preview.tweet.downloads.length - 1}
                onClick={() => setPreview((current) => (current && current.index < current.tweet.downloads.length - 1 ? { ...current, index: current.index + 1 } : current))}
                className="gallery-preview-nav tweet-lightbox-nav tweet-lightbox-nav-next"
              />
            </div>
            {previewAltText && (
              <div className="tweet-lightbox-alt">
                <span className="tweet-lightbox-alt-tag">ALT</span>
                <span>{previewAltText}</span>
              </div>
            )}
            <div className="tweet-lightbox-footer">
              <span className="tweet-lightbox-counter">{preview.index + 1} / {preview.tweet.downloads.length}</span>
              {preview.tweet.downloads.length > 1 && <span className="text-fg-subtle">{t("按 ← / → 切换")}</span>}
              <div className="tweet-lightbox-links">
                {previewMediaSrc && (
                  <a className="text-brand-600" href={previewMediaSrc.url} download>{t("下载原文件")}</a>
                )}
                {(() => {
                  const galleryHref = `/gallery?q=${encodeURIComponent(previewRecord.filePath.split(/[\\/]/).pop() || "")}`;
                  return (
                    <a className="text-brand-600" href={galleryHref} onClick={handleSPALinkClick(galleryHref)}>{t("定位媒体库")}</a>
                  );
                })()}
              </div>
            </div>
          </div>
        )}
      </MediaModal>
    </div>
  );
}
