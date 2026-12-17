import { lazy, Suspense, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import "../styles/tweets.css";
import "../styles/tweets-timeline.css";
import { replaceEqualDeep, useInfiniteQuery, useMutation, useQuery, useQueryClient, type InfiniteData, type QueryKey } from "@tanstack/react-query";
import { useVirtualizer, type Virtualizer } from "@tanstack/react-virtual";
import {
  AlignJustify,
  ArrowLeft,
  ArrowUp,
  CalendarDays,
  ChevronLeft,
  ChevronRight,
  Copy,
  Download,
  ExternalLink,
  FileText,
  FolderPlus,
  MessageCircle,
  RefreshCw,
  Rows3,
  Rss,
  Search,
  SlidersHorizontal,
  Star,
  Tag as TagIcon,
  Trash2,
  X,
} from "lucide-react";
import AutoComplete from "@douyinfe/semi-ui/lib/es/autoComplete";
import Button from "@douyinfe/semi-ui/lib/es/button";
import SemiCheckbox from "@douyinfe/semi-ui/lib/es/checkbox";
import Input from "@douyinfe/semi-ui/lib/es/input";
import RadioGroup from "@douyinfe/semi-ui/lib/es/radio/radioGroup";
import Select from "@douyinfe/semi-ui/lib/es/select";
import {
  addCollectionItems,
  collectionsQueryRoot,
  configQueryRoot,
  getCollections,
  getConfig,
  getTags,
  libraryDownloadsQueryRoot,
  tagsQueryRoot,
  type AppConfig,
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
  setTweetTags,
  tweetAuthorsQueryKey,
  tweetsFeedQueryRoot,
  tweetsQueryKey,
  type ArchivedTweet,
  type TweetBatchDeleteFilter,
  type TweetPage,
} from "../lib/archive";
import { t, useTranslation } from "../lib/i18n";
import { useDebouncedValue } from "../lib/useDebouncedValue";
import { copyToClipboard, formatDateTime, getErrorMessage, notifyError } from "../components/common/CommonUI";
import { Checkbox, Field, Select as ControlSelect } from "../components/semi/controls";
import { Alert, Empty, ListSkeleton } from "../components/semi/feedback";
import { Drawer, MediaModal, Modal, SimplePopover } from "../components/semi/overlays";
import { Tag } from "../components/semi/data";
import { toast } from "../components/semi/toast";
import { ArticleCard, MediaGrid, PollCard, QuoteCard, TweetAvatar, TweetCard, TweetStatsBar, TweetText } from "../components/tweets/TweetCard";
import { TweetMonthNav } from "../components/tweets/TweetMonthNav";
import { anchorMonthOf, anchorPageParam, findMonthIndex, formatTweetMonth, tweetMonthOf } from "../lib/tweetMonths";
import { mediaOfRecord, resolveTweetDisplay, splitRelatedDownloads } from "../lib/tweetDisplay";
import { safeCollectionList, safeTagList } from "../components/organize/organizeUtils";
import { ArchivedMediaTable } from "../components/archive/ArchivedMediaTable";

const ArchiveDatePicker = lazy(() => import("../components/tweets/ArchiveDatePicker"));
const OrganizeManagerModal = lazy(() =>
  import("../components/organize/OrganizeManagerModal").then((module) => ({ default: module.OrganizeManagerModal })),
);

const VALID_SORTS = new Set(["desc", "asc", "likes_desc", "retweets_desc", "views_desc"]);
// 限制作者候选数量，避免数千归档作者一次性撑爆下拉列表 DOM。
const MAX_AUTHOR_SUGGESTION_OPTIONS = 100;
// 无限时间线：每页 30 条；最后一个已渲染项距末尾不足 8 条时预取下一页。
const FEED_PAGE_SIZE = 30;
const FEED_PREFETCH_THRESHOLD = 8;
const FEED_ESTIMATED_ROW_HEIGHT = 160;
const FEED_OVERSCAN = 6;
// 滚动超过约 1.5 屏后显示"回到顶部"。
const BACK_TO_TOP_SCREENS = 1.5;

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

function isDocumentScroller(element: Element) {
  return element === element.ownerDocument.scrollingElement || element === element.ownerDocument.documentElement;
}

// 文档根节点滚动时 scroll 事件派发在 window 上；偏移统一读滚动容器自身的 scrollTop。
function scrollEventTarget(element: Element): EventTarget {
  return isDocumentScroller(element) ? element.ownerDocument.defaultView ?? element : element;
}

const observeTimelineOffset = (instance: Virtualizer<HTMLElement, HTMLDivElement>, cb: (offset: number, isScrolling: boolean) => void) => {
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

function scrollContainerTo(element: HTMLElement | null, top: number, behavior: ScrollBehavior = "auto") {
  if (!element) return;
  if (typeof element.scrollTo === "function") element.scrollTo({ top, behavior });
  else element.scrollTop = top;
}

// 在无限时间线缓存里原地改写条目；返回 null 表示删除该条。
function patchFeedItems(data: FeedData | undefined, patch: (item: ArchivedTweet) => ArchivedTweet | null): FeedData | undefined {
  if (!data) return data;
  let changed = false;
  let removed = 0;
  const pages = data.pages.map(page => {
    let pageChanged = false;
    const items: ArchivedTweet[] = [];
    for (const item of page.items) {
      const next = patch(item);
      if (next !== item) pageChanged = true;
      if (next === null) removed += 1;
      else items.push(next);
    }
    if (!pageChanged) return page;
    changed = true;
    return { ...page, items };
  });
  if (!changed) return data;
  if (removed > 0 && pages[0]) {
    pages[0] = { ...pages[0], pagination: { ...pages[0].pagination, total: Math.max(0, pages[0].pagination.total - removed) } };
  }
  return { ...data, pages };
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

function isKeyboardOwnedTarget(target: EventTarget | null) {
  if (!(target instanceof Element)) return false;
  if (target instanceof HTMLMediaElement) return true;
  if (target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement || target instanceof HTMLSelectElement) {
    return true;
  }
  const editable = target.closest("[contenteditable]");
  return editable !== null && editable.getAttribute("contenteditable") !== "false";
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
        .map(item => normalizeTweetData(item, depth + 1, seen))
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
    tags: Array.isArray(tweet.tags) ? tweet.tags : [],
  };
}

function normalizeTweetPage(page: TweetPage): TweetPage {
  return { ...page, items: (Array.isArray(page.items) ? page.items : []).map(normalizeArchivedTweet) };
}

export function TweetsPage({ realtimeConnected = true }: { realtimeConnected?: boolean }) {
  const { i18n } = useTranslation(); const client = useQueryClient();
  const [filters, setFilters] = useState(readFilters);
  const [search, setSearch] = useState(filters.get("search") ?? "");
  const [author, setAuthor] = useState(filters.get("author") ?? "");
  const debouncedAuthor = useDebouncedValue(author, 300);
  const [authorNavSearch, setAuthorNavSearch] = useState("");
  const debouncedAuthorNavSearch = useDebouncedValue(authorNavSearch, 300);
  const [detailId, setDetailId] = useState<string | null>(null);
  const [detailSnapshot, setDetailSnapshot] = useState<ArchivedTweet | null>(null);
  const [threadId, setThreadId] = useState<string | null>(null);
  const [filtersOpen, setFiltersOpen] = useState(true);
  const [mediaTableOpen, setMediaTableOpen] = useState(false);
  const [organizeOpen, setOrganizeOpen] = useState(false);
  const [organizeLoaded, setOrganizeLoaded] = useState(false);
  const [organizingTweet, setOrganizingTweet] = useState<ArchivedTweet | null>(null);
  const [selectedTagIds, setSelectedTagIds] = useState<number[]>([]);
  const [selectedCollectionId, setSelectedCollectionId] = useState("");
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
  const debounced = useDebouncedValue(search, 300);

  const configQuery = useQuery<AppConfig, Error, boolean>({
    queryKey: configQueryRoot,
    queryFn: ({ signal }) => getConfig(signal),
    enabled: false,
    select: (cfg) => Boolean(cfg?.offlineThumbnails),
  });
  const offlineThumbnails = configQuery.data ?? (configQuery.isLoading || configQuery.isError);

  useEffect(() => { function restore() { const next = readFilters(); setFilters(next); setSearch(next.get("search") ?? ""); setAuthor(next.get("author") ?? ""); } window.addEventListener("popstate", restore); return () => window.removeEventListener("popstate", restore); }, []);
  const change = useCallback((patch: Record<string, string>, replace = false) => {
    const next = readFilters(); for (const [key, value] of Object.entries(patch)) { if (value) next.set(key, value); else next.delete(key); }
    // 时间线改为无限滚动后不再有页码；旧链接里的 page/pageSize 在下一次改动时清掉。
    next.delete("page"); next.delete("pageSize");
    const qs = next.toString();
    window.history[replace ? "replaceState" : "pushState"](null, "", `/tweets${qs ? `?${qs}` : ""}`); setFilters(next);
  }, []);
  const clearAllFilters = useCallback(() => {
    setSearch("");
    setAuthor("");
    change({ id: "", conversationId: "", jobId: "", author: "", from: "", to: "", mediaType: "", search: "", retweets: "", starred: "", tagId: "", collectionId: "" });
  }, [change]);
  useEffect(() => { if (debounced !== (readFilters().get("search") ?? "")) change({ search: debounced }, true); }, [debounced]);
  useEffect(() => { if (debouncedAuthor !== (readFilters().get("author") ?? "")) change({ author: debouncedAuthor }, true); }, [debouncedAuthor]);
  useEffect(() => {
    if (!preview) return;
    const handleKeyDown = (event: KeyboardEvent) => {
      if (isKeyboardOwnedTarget(event.target)) return;
      if (event.key === "ArrowLeft") {
        event.preventDefault();
        setPreview(current => current && current.index > 0 ? { ...current, index: current.index - 1 } : current);
      } else if (event.key === "ArrowRight") {
        event.preventDefault();
        setPreview(current => current && current.index < current.tweet.downloads.length - 1 ? { ...current, index: current.index + 1 } : current);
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
  const tagIdFilter = filters.get("tagId") ?? "";
  const collectionIdFilter = filters.get("collectionId") ?? "";
  const sortValue = VALID_SORTS.has(filters.get("sort") ?? "") ? filters.get("sort")! : "desc";
  const hasActiveFilters = Boolean(
    filters.get("id") ||
    filters.get("conversationId") ||
    filters.get("jobId") ||
    filters.get("author") ||
    fromDate ||
    toDate ||
    filters.get("mediaType") ||
    filters.get("search") ||
    retweets ||
    starredFilter !== undefined ||
    tagIdFilter ||
    collectionIdFilter
  );
  const query = useMemo(() => {
    const q = new URLSearchParams(filters);
    q.delete("view");
    q.delete("page");
    q.delete("pageSize");
    q.delete("cursor");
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
    for (const key of ["jobId", "tagId", "collectionId"] as const) {
      const raw = query.get(key);
      if (raw && /^\+?\d+$/.test(raw) && Number(raw) > 0) filter[key] = Number(raw);
    }
    if (starredFilter !== undefined) filter.starred = starredFilter;
    return filter;
  }, [query, starredFilter]);

  const shouldLoadOrganize = organizeLoaded || organizeOpen || Boolean(organizingTweet) || Boolean(tagIdFilter) || Boolean(collectionIdFilter);
  const tagsQuery = useQuery({ queryKey: tagsQueryRoot, queryFn: ({ signal }) => getTags(signal), enabled: shouldLoadOrganize, staleTime: 60_000 });
  const collectionsQuery = useQuery({ queryKey: collectionsQueryRoot, queryFn: ({ signal }) => getCollections(signal), enabled: shouldLoadOrganize, staleTime: 60_000 });
  const tagsList = safeTagList(tagsQuery.data);
  const collectionsList = safeCollectionList(collectionsQuery.data);

  // 筛选身份：不含 page/pageSize/view/cursor，决定时间线缓存与头部查询的键。
  const queryIdentity = query.toString();
  const feedKey = useMemo<QueryKey>(() => [...tweetsFeedQueryRoot, queryIdentity], [queryIdentity]);
  const headKey = useMemo<QueryKey>(() => [...tweetsQueryKey, "head", queryIdentity], [queryIdentity]);
  // 无限时间线：只在首次进入/手动刷新/点击新记录横幅时重建，SSE 与轮询都只驱动下面的头部查询。
  const feed = useInfiniteQuery({
    queryKey: feedKey,
    queryFn: ({ pageParam, signal }) => getTweets(cursorQuery(query, pageParam), signal).then(normalizeTweetPage),
    initialPageParam: "",
    getNextPageParam: last => (last.hasMore && last.nextCursor ? last.nextCursor : undefined),
    staleTime: Infinity,
    placeholderData: previous => previous,
  });
  const feedReady = feed.isSuccess && !feed.isPlaceholderData;
  // 时间导航跳转后，时间线从某个年月开始（第一页的 pageParam 为 "at:YYYY-MM"），不再从最新一条开始。
  const anchoredMonth = anchorMonthOf(feed.data?.pageParams[0]);
  // 时间导航：与列表相同的筛选条件（排序无关），按年月统计推文数；在 tweetsQueryKey 下随 SSE 失效刷新。
  const monthsParams = useMemo(() => {
    const q = new URLSearchParams(query);
    q.delete("sort");
    return q;
  }, [query]);
  const monthsIdentity = monthsParams.toString();
  const monthsQuery = useQuery({
    queryKey: [...tweetsQueryKey, "months", monthsIdentity],
    queryFn: ({ signal }) => getTweetMonths(monthsParams, signal),
    // 按点赞等指标排序时导航不可用，不必统计。
    enabled: !feed.isPending && (sortValue === "desc" || sortValue === "asc"),
    staleTime: 60_000,
    placeholderData: previous => previous,
  });
  // 头部查询：在 tweetsQueryKey 前缀下，承接 SSE 失效与轮询，只拉第一页用来发现新记录、原地刷新已加载条目。
  // SSE 连接正常时归档事件会推送刷新；轮询降级为低频兜底，断线时再缩短到 30s。
  const head = useQuery({
    queryKey: headKey,
    queryFn: ({ signal }) => getTweets(cursorQuery(query, ""), signal).then(normalizeTweetPage),
    enabled: feedReady,
    initialData: () => {
      const current = client.getQueryData<FeedData>(feedKey);
      return current && !anchorMonthOf(current.pageParams[0]) ? current.pages[0] : undefined;
    },
    initialDataUpdatedAt: () => client.getQueryState(feedKey)?.dataUpdatedAt,
    // 以时间线首页作初始数据时不立即重拉；失效（SSE）与 refetchInterval 不受 staleTime 影响。
    staleTime: 30_000,
    refetchInterval: realtimeConnected ? 60_000 : 30_000,
  });
  const authorPages = useInfiniteQuery({
    queryKey: [...tweetAuthorsQueryKey, "pages"],
    initialPageParam: 0,
    queryFn: ({ signal, pageParam }) => getTweetAuthors({ offset: pageParam, limit: 101, signal }),
    getNextPageParam: (page, _pages, offset) => page.length > 100 ? offset + 100 : undefined,
    enabled: !feed.isPending,
    staleTime: 5 * 60_000,
  });
  const authors = useMemo(() => authorPages.data?.pages.flatMap(page => page.slice(0, 100)) ?? [], [authorPages.data]);
  const authorMatches = useQuery({
    queryKey: [...tweetAuthorsQueryKey, "search", { q: debouncedAuthor.trim().replace(/^@/, "") }],
    queryFn: ({ signal }) => getTweetAuthors({ q: debouncedAuthor.trim().replace(/^@/, ""), limit: 100, signal }),
    enabled: !feed.isPending && debouncedAuthor.trim().length > 0,
    staleTime: 5 * 60_000,
    placeholderData: previous => previous,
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
      option =>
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

  // 收藏/标签/删除成功后原地改写所有已缓存的时间线与头部页，不触发整条时间线重拉。
  const patchTweetCaches = useCallback((patch: (item: ArchivedTweet) => ArchivedTweet | null, predicate?: (query: { queryKey: QueryKey }) => boolean) => {
    client.setQueriesData<FeedData>({ queryKey: tweetsFeedQueryRoot, predicate }, data => patchFeedItems(data, patch));
    client.setQueriesData<TweetPage>({ queryKey: [...tweetsQueryKey, "head"], predicate }, page => {
      if (!page) return page;
      return patchFeedItems({ pages: [page], pageParams: [""] }, patch)?.pages[0] ?? page;
    });
  }, [client]);
  const retry = useMutation({ mutationFn: retryTweetMedia, onSuccess: () => { toast.success({ message: t("archive.retryQueued") }); void client.invalidateQueries({ queryKey: tweetsQueryKey }); }, onError: error => toast.error({ message: t(error.message, { defaultValue: error.message }) }) });
  const toggleStarMutation = useMutation({
    mutationFn: ({ id, starred }: { id: string; starred: boolean }) => setTweetStar(id, starred),
    onSuccess: (_, { id, starred }) => {
      setDetailSnapshot(current => current?.id === id ? { ...current, starred } : current);
      patchTweetCaches(item => (item.id === id && item.starred !== starred ? { ...item, starred } : item));
      patchTweetCaches(item => item.id === id ? null : item, ({ queryKey }) =>
        parseStarred(new URLSearchParams(String(queryKey.at(-1)))) === !starred);
      const isStarredFilter = parseStarred(readFilters()) !== undefined;
      void client.invalidateQueries({ queryKey: tweetsQueryKey, refetchType: isStarredFilter ? "active" : "none" });
    },
    onError: notifyError(t("操作失败")),
  });
  const saveOrganizeMutation = useMutation({
    mutationFn: async () => {
      if (!organizingTweet) return null;
      const saved = await setTweetTags(organizingTweet.id, selectedTagIds);
      if (selectedCollectionId) {
        await addCollectionItems(Number(selectedCollectionId), "tweet", [organizingTweet.id]);
      }
      return { id: organizingTweet.id, tags: Array.isArray(saved?.tags) ? saved.tags : null };
    },
    onSuccess: result => {
      if (result?.tags) {
        const { id, tags } = result;
        patchTweetCaches(item => (item.id === id ? { ...item, tags } : item));
        setDetailSnapshot(current => current?.id === id ? { ...current, tags } : current);
      }
      setOrganizingTweet(null);
      setSelectedCollectionId("");
      const activeFilters = readFilters();
      const organizeFiltered = Boolean(activeFilters.get("tagId") || activeFilters.get("collectionId"));
      void client.invalidateQueries({ queryKey: tweetsQueryKey, refetchType: organizeFiltered ? "active" : "none" });
      void client.invalidateQueries({ queryKey: collectionsQueryRoot });
      toast.success({ message: t("已更新标签与合集") });
    },
    onError: notifyError(t("保存失败")),
  });
  const deleteMutation = useMutation({
    mutationFn: async ({ target, removeFiles }: {
      target: NonNullable<typeof deleteTarget>;
      removeFiles: boolean;
    }) => {
      if (target.kind === "single") {
        return deleteTweet(target.tweetId, removeFiles);
      }
      if (target.kind === "ids") {
        if (target.ids.length === 1) return deleteTweet(target.ids[0], removeFiles);
        const total = { deletedRecords: 0, deletedFiles: 0, skippedFiles: 0 };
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
            setSelectedIds(new Set(remaining));
            setDeleteTarget({ kind: "ids", ids: remaining });
            void client.invalidateQueries({ queryKey: tweetsQueryKey });
            void client.invalidateQueries({ queryKey: tweetAuthorsQueryKey });
            void client.invalidateQueries({ queryKey: collectionsQueryRoot });
            if (removeFiles || total.deletedFiles) void client.invalidateQueries({ queryKey: libraryDownloadsQueryRoot });
            throw new Error(t("已删除 {{count}} 条归档推文，剩余 {{remaining}} 条可重试", {
              count: total.deletedRecords, remaining: remaining.length,
            }) + " " + getErrorMessage(error));
          }
          const removed = new Set(ids);
          patchTweetCaches(item => removed.has(item.id) ? null : item);
          setDetailId(id => id && removed.has(id) ? null : id);
        }
        return total;
      }
      return batchDeleteTweetsByFilter(target.filter, { deleteFiles: removeFiles, deleteAll: target.deleteAll });
    },
    onSuccess: (res, { target, removeFiles }) => {
      setDeleteTarget(null);
      setDeleteLocalFiles(false);
      setSelectedIds(new Set());
      setSelectAllMatching(false);
      if (detailId) {
        if (target.kind === "filter" || (target.kind === "single" && target.tweetId === detailId) || (target.kind === "ids" && target.ids.includes(detailId))) {
          setDetailId(null);
        }
      }
      if (target.kind === "filter") {
        // 按筛选批量删除影响范围未知，直接让所有时间线从第一页重建。
        void client.resetQueries({ queryKey: tweetsFeedQueryRoot });
      } else if (target.kind === "single" || target.ids.length === 1) {
        const removed = new Set(target.kind === "single" ? [target.tweetId] : target.ids);
        patchTweetCaches(item => (removed.has(item.id) ? null : item));
      }
      void client.invalidateQueries({ queryKey: tweetsQueryKey });
      void client.invalidateQueries({ queryKey: tweetAuthorsQueryKey });
      void client.invalidateQueries({ queryKey: collectionsQueryRoot });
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
    onError: notifyError(t("删除失败")),
  });

  useEffect(() => {
    setSelectedIds(new Set());
    setSelectAllMatching(false);
  }, [queryIdentity]);
  // 拼接所有已加载页并按 id 去重（游标翻页期间有新归档插入时，保险起见不重复展示）。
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
  const feedFirstPage = feed.data?.pages[0];
  // 只有第一页的 total 有效（后续游标页为 0）；头部查询更新更及时，优先用它。
  const totalMatching = (feedReady ? head.data?.pagination.total : undefined) ?? feedFirstPage?.pagination.total ?? 0;

  // 头部数据变化：同 id 条目原地替换为新版本（媒体状态、收藏、标签等）；头部覆盖范围内已消失的条目移除。
  // 时间线为空时直接采用头部数据，不需要横幅。
  const timeSorted = sortValue === "desc" || sortValue === "asc";
  useEffect(() => {
    const headPage = head.data;
    if (!headPage || !feedReady) return;
    const current = client.getQueryData<FeedData>(feedKey);
    // 从某个年月开始的时间线与头部（最新一页）不连续，不能据此判断删除。
    if (!current || anchorMonthOf(current.pageParams[0])) return;
    let next: FeedData | undefined;
    if (!current.pages.some(pageData => pageData.items.length > 0)) {
      next = headPage.items.length > 0 ? { pages: [headPage], pageParams: [""] } : current;
    } else {
      const headById = new Map(headPage.items.map(item => [item.id, item]));
      let lastShared = -1;
      let position = 0;
      for (const pageData of current.pages) {
        for (const item of pageData.items) {
          if (headById.has(item.id)) lastShared = position;
          position += 1;
        }
      }
      // 头部已是全部结果时，不在其中的条目都已删除或不再匹配。按时间排序时顺序稳定，
      // 夹在两条共有条目之间却不在头部里的也已删除；按点赞等指标排序时名次会变，不据此删除。
      const complete = headPage.hasMore === false || (headPage.hasMore === undefined && !headPage.nextCursor);
      let index = 0;
      next = patchFeedItems(current, item => {
        const at = index++;
        const fresh = headById.get(item.id);
        if (fresh) return replaceEqualDeep(item, fresh);
        return complete || (timeSorted && at < lastShared) ? null : item;
      });
    }
    if (next && next !== current) client.setQueryData<FeedData>(feedKey, next);
  }, [head.data, feedReady, feedKey, client, timeSorted]);
  const newRecords = useMemo(() => {
    if (!feedReady || !head.data || feedItems.length === 0 || anchoredMonth) return 0;
    const known = new Set(feedItems.map(item => item.id));
    // 头部首页里未出现在已加载时间线中的记录都可能是新补档（包括比最旧条目更早的），
    // 总数增加但记录落在已加载范围外时也提示刷新。
    const unknownHead = head.data.items.filter(item => !known.has(item.id)).length;
    const totalDelta = Math.max(0, (head.data.pagination?.total ?? 0) - (feedFirstPage?.pagination?.total ?? 0));
    return Math.max(unknownHead, totalDelta);
  }, [feedReady, head.data, feedItems, feedFirstPage, anchoredMonth]);
  const authorOptions = useMemo(() => {
    const needle = author.trim().replace(/^@/, "").toLowerCase();
    const options = (needle ? authorMatches.data : authors) ?? [];
    const matched = needle
      ? options.filter(option =>
          option.value.toLowerCase().includes(needle) ||
          option.label.toLowerCase().includes(needle),
        )
      : options;
    const limited = matched.slice(0, MAX_AUTHOR_SUGGESTION_OPTIONS);
    if (author && !limited.some(option => option.value.toLowerCase() === author.toLowerCase())) {
      return [{ value: author, label: `@${author.replace(/^@/, "")}` }, ...limited];
    }
    return limited;
  }, [author, authors, authorMatches.data]);
  const detail = detailId ? feedItems.find(tweet => tweet.id === detailId) ?? detailSnapshot : null;
  const detailDisplay = useMemo(() => (detail ? resolveTweetDisplay(detail) : null), [detail]);
  const detailShown = detailDisplay?.tweet ?? null;
  const detailMediaSplit = useMemo(
    () => (detail && detailDisplay ? splitRelatedDownloads(detail.downloads, detailDisplay.quotes) : { main: [], byRelated: new Map<string, ArchivedTweet["downloads"]>() }),
    [detail, detailDisplay],
  );
  const detailReposted = detail?.related?.find(related => related.id === detail.retweetedTweetId && Boolean(related.text || related.media?.length || related.author?.screenName));

  const activeAuthorFilter = (filters.get("author") ?? "").trim().replace(/^@/, "");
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
    const matchedOption = authorMatches.data?.find(option => option.value.toLowerCase() === lower) ?? authors.find(option => option.value.toLowerCase() === lower);
    return {
      id: "",
      screenName: activeAuthorFilter,
      name: matchedOption?.label || activeAuthorFilter,
      avatarUrl: undefined as string | undefined,
    };
  }, [activeAuthorFilter, authorMatches.data, authors, feedItems]);

  // ---------------- 虚拟时间线 ----------------
  // 滚动容器是 App 外壳的 <main className="app-main">；单独渲染（测试、嵌入）时回退到文档滚动。
  const rootRef = useRef<HTMLDivElement>(null);
  const headerRef = useRef<HTMLDivElement>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const [scrollElement, setScrollElement] = useState<HTMLElement | null>(null);
  useLayoutEffect(() => {
    const list = listRef.current;
    if (!list) return;
    setScrollElement(list.closest<HTMLElement>(".app-main") ?? (document.scrollingElement as HTMLElement | null) ?? document.documentElement);
  }, []);
  // scrollMargin：列表顶部相对滚动容器内容顶部的偏移（页头、作者横幅、批量栏等都在列表上方）。
  // scrollPaddingStart：吸顶时间线头部的高度，J/K 定位时不让卡片被它挡住。
  const [listOffsets, setListOffsets] = useState({ margin: 0, stickyHeader: 0 });
  const measureListOffsets = useCallback(() => {
    const list = listRef.current;
    if (!list || !scrollElement) return;
    const listTop = list.getBoundingClientRect().top;
    const containerTop = isDocumentScroller(scrollElement) ? 0 : scrollElement.getBoundingClientRect().top + scrollElement.clientTop;
    const margin = Math.max(0, Math.round(listTop - containerTop + scrollElement.scrollTop));
    const stickyHeader = Math.round(headerRef.current?.getBoundingClientRect().height ?? 0);
    setListOffsets(current => (current.margin === margin && current.stickyHeader === stickyHeader ? current : { margin, stickyHeader }));
  }, [scrollElement]);
  // 列表上方这些块出现/消失时立即重算偏移；尺寸变化再由下面的 ResizeObserver 兜底。
  const headerShapeKey = [newRecords > 0, Boolean(anchoredMonth), feed.isPlaceholderData, feed.isError && !feed.isFetchNextPageError, !feed.data, feedItems.length === 0, compact, Boolean(activeAuthorFilter), filtersOpen, hasActiveFilters].join("|");
  useLayoutEffect(() => { measureListOffsets(); }, [measureListOffsets, headerShapeKey]);
  useEffect(() => {
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(() => measureListOffsets());
    if (headerRef.current) observer.observe(headerRef.current);
    // 页头，以及移动端折叠在时间线上方的筛选栏。
    for (const selector of [".page-heading", ".tweet-sidebar-col"]) {
      const element = rootRef.current?.querySelector(selector);
      if (element) observer.observe(element);
    }
    if (scrollElement && !isDocumentScroller(scrollElement)) observer.observe(scrollElement);
    return () => observer.disconnect();
  }, [measureListOffsets, scrollElement]);

  // 键函数保持稳定引用：虚拟器的测量缓存按它失效，每次渲染换新函数会让几千条全部重算。
  const pageItemsRef = useRef<ArchivedTweet[]>([]);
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
  const virtualizerRef = useRef(virtualizer);
  virtualizerRef.current = virtualizer;
  const virtualRows = virtualizer.getVirtualItems();
  const totalVirtualSize = virtualizer.getTotalSize();
  // spacer 写法：只渲染可视区附近的行，上下 padding 撑出完整高度，相邻行之间保持普通文档流。
  const listPaddingTop = virtualRows.length > 0 ? Math.max(0, virtualRows[0].start - listOffsets.margin) : 0;
  const listPaddingBottom = virtualRows.length > 0 ? Math.max(0, totalVirtualSize - (virtualRows[virtualRows.length - 1].end - listOffsets.margin)) : 0;
  const lastVirtualIndex = virtualRows.length > 0 ? virtualRows[virtualRows.length - 1].index : -1;

  // 渲染到距末尾 FEED_PREFETCH_THRESHOLD 条以内时加载下一页；整条刷新进行中不追加，避免取消刷新。
  const { hasNextPage, isFetchingNextPage, isFetchNextPageError, isFetching: feedFetching, fetchNextPage } = feed;
  useEffect(() => {
    if (!feedReady || !hasNextPage || feedFetching || isFetchingNextPage || isFetchNextPageError) return;
    if (lastVirtualIndex < 0 || lastVirtualIndex < feedItems.length - FEED_PREFETCH_THRESHOLD) return;
    void fetchNextPage();
  }, [feedReady, hasNextPage, feedFetching, isFetchingNextPage, isFetchNextPageError, lastVirtualIndex, feedItems.length, fetchNextPage]);

  // "回到顶部"：只在跨过阈值时更新状态，不随每次滚动重渲染。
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

  // 筛选条件变化时回到顶部。
  const scrolledIdentityRef = useRef(queryIdentity);
  useEffect(() => {
    if (scrolledIdentityRef.current === queryIdentity) return;
    scrolledIdentityRef.current = queryIdentity;
    scrollContainerTo(scrollElement, 0);
  }, [queryIdentity, scrollElement]);

  // 手动刷新：时间线收敛为第一页再重拉（不清空，避免闪骨架屏），完成后同步给头部查询。
  const refreshFeed = useCallback(() => {
    const key = feedKey;
    const head = headKey;
    scrollContainerTo(scrollElement, 0);
    const current = client.getQueryData<FeedData>(key);
    const latest = client.getQueryData<TweetPage>(head);
    if (current && anchorMonthOf(current.pageParams[0])) {
      // 刷新回到最新：从某个年月开始的时间线没有可复用的第一页。
      if (!latest) {
        void client.resetQueries({ queryKey: key, exact: true });
        return;
      }
      client.setQueryData<FeedData>(key, { pages: [latest], pageParams: [""] });
    } else {
      client.setQueryData<FeedData>(key, data => data && data.pages.length > 1 ? { pages: data.pages.slice(0, 1), pageParams: data.pageParams.slice(0, 1) } : data);
    }
    void client.refetchQueries({ queryKey: key, exact: true }).then(() => {
      const first = client.getQueryData<FeedData>(key)?.pages[0];
      if (first) client.setQueryData<TweetPage>(head, first);
    });
  }, [client, feedKey, headKey, scrollElement]);
  // 点击"有 N 条新记录"：头部数据就是最新第一页，直接用它重置时间线并回到顶部。
  const showNewRecords = useCallback(() => {
    const headPage = client.getQueryData<TweetPage>(headKey);
    if (headPage) client.setQueryData<FeedData>(feedKey, { pages: [headPage], pageParams: [""] });
    else void client.resetQueries({ queryKey: feedKey, exact: true });
    scrollContainerTo(scrollElement, 0);
  }, [client, feedKey, headKey, scrollElement]);
  const feedRefreshing = feed.isFetching && !feed.isFetchingNextPage;

  // ---------------- 时间导航 ----------------
  // 当前所在年月：滚动容器顶部（让出吸顶头部）对应的那条推文。虚拟器只在可视范围变化时重渲染，开销是一次二分查找。
  const timelineAnchorRow = feedItems.length > 0 ? virtualizer.getVirtualItemForOffset((virtualizer.scrollOffset ?? 0) + listOffsets.stickyHeader + 1) : undefined;
  const activeMonth = tweetMonthOf(feedItems[timelineAnchorRow?.index ?? 0]?.createdAt);
  const [jumpingMonth, setJumpingMonth] = useState("");
  const jumpSeqRef = useRef(0);
  const pendingScrollIndexRef = useRef<number | null>(null);
  // 跳转后新数据提交时，吸顶头部会多出定位提示条；等这一帧里偏移重新测量后再滚动，避免首条被头部挡住。
  useEffect(() => {
    const index = pendingScrollIndexRef.current;
    if (index === null || feedItems.length === 0) return;
    pendingScrollIndexRef.current = null;
    const frame = requestAnimationFrame(() => virtualizerRef.current.scrollToIndex(Math.min(index, pageItemsRef.current.length - 1), { align: "start" }));
    return () => cancelAnimationFrame(frame);
  }, [feedItems]);
  useEffect(() => {
    jumpSeqRef.current += 1;
    setJumpingMonth("");
  }, [queryIdentity]);
  // 点击年月只定位时间线、不改筛选：已加载范围内直接滚动；否则从该年月重新加载第一页，后续照常按游标向后翻页。
  const jumpToMonth = useCallback((month: string) => {
    if (!timeSorted) return;
    const items = pageItemsRef.current;
    const ascending = sortValue === "asc";
    const index = findMonthIndex(items, month, ascending);
    const anchored = Boolean(anchorMonthOf(client.getQueryData<FeedData>(feedKey)?.pageParams[0]));
    const loaded = index >= 0 && (tweetMonthOf(items[index].createdAt) === month || index > 0 || !anchored);
    // 目标比已加载的都早/晚且没有更多页：该月已无推文，滚到末尾即可。
    if (loaded || (index < 0 && !hasNextPage)) {
      jumpSeqRef.current += 1;
      setJumpingMonth("");
      virtualizerRef.current.scrollToIndex(index >= 0 ? index : Math.max(0, items.length - 1), { align: "start" });
      return;
    }
    const seq = ++jumpSeqRef.current;
    const pageParam = anchorPageParam(month);
    setJumpingMonth(month);
    void (async () => {
      try {
        await client.cancelQueries({ queryKey: feedKey, exact: true });
        const page = normalizeTweetPage(await getTweets(cursorQuery(query, pageParam)));
        if (seq !== jumpSeqRef.current) return;
        pendingScrollIndexRef.current = 0;
        client.setQueryData<FeedData>(feedKey, { pages: [page], pageParams: [pageParam] });
      } catch (error) {
        if (seq === jumpSeqRef.current) toast.error({ message: t("定位失败"), description: getErrorMessage(error) });
      } finally {
        if (seq === jumpSeqRef.current) setJumpingMonth("");
      }
    })();
  }, [client, feedKey, hasNextPage, query, sortValue, timeSorted]);

  // 卡片用稳定回调 + id 传参，配合 TweetCard 的 React.memo：未变化的卡片不会重渲染。
  const openTweetMedia = useCallback((tweetId: string, record: ArchivedTweet["downloads"][number]) => {
    const tweet = pageItemsRef.current.find(item => item.id === tweetId);
    if (!tweet) return;
    setPreview({ tweet, index: Math.max(0, tweet.downloads.findIndex(item => item.id === record.id)) });
  }, []);
  const openTweetDetail = useCallback((tweetId: string) => {
    const tweet = pageItemsRef.current.find(item => item.id === tweetId);
    if (tweet) setDetailSnapshot(tweet);
    setDetailId(tweetId);
  }, []);
  const handleFilterAuthor = useCallback((screenName: string) => {
    setAuthor(screenName);
    change({ author: screenName });
  }, [change]);
  const handleFilterTag = useCallback((tagId: number) => {
    setOrganizeLoaded(true);
    change({ tagId: String(tagId) });
  }, [change]);
  const handleRetryTweet = useCallback((id: string) => retry.mutate(id), [retry.mutate]);
  const handleToggleStar = useCallback((id: string, starred: boolean) => toggleStarMutation.mutate({ id, starred }), [toggleStarMutation.mutate]);
  const handleOpenOrganize = useCallback((tweetId: string) => {
    const tweet = pageItemsRef.current.find(item => item.id === tweetId);
    if (!tweet) return;
    setOrganizeLoaded(true);
    setOrganizingTweet(tweet);
    setSelectedTagIds((tweet.tags ?? []).map(tg => tg.id));
    setSelectedCollectionId("");
  }, []);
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
      setSelectedIds(new Set(pageItemsRef.current.map(item => item.id).filter(id => id !== tweetId)));
      return;
    }
    setSelectedIds(current => {
      const next = new Set(current);
      if (next.has(tweetId)) next.delete(tweetId);
      else next.add(tweetId);
      return next;
    });
  }, []);

  // X 风格时间线快捷键：J/K 切换、Enter/O 打开详情、S 收藏、T 查看对话、/ 聚焦搜索
  const hasOpenOverlay = Boolean(preview || detailId || threadId || organizeOpen || organizingTweet || deleteTarget);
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
        setActiveTweetId(current => {
          const currentIndex = current ? items.findIndex(item => item.id === current) : -1;
          const nextIndex = lower === "j"
            ? (currentIndex < items.length - 1 ? currentIndex + 1 : items.length - 1)
            : (currentIndex > 0 ? currentIndex - 1 : 0);
          const targetId = items[nextIndex]?.id ?? null;
          // 目标卡片可能尚未渲染（虚拟列表），由虚拟器按索引滚动到可视区。
          if (targetId) virtualizerRef.current?.scrollToIndex(nextIndex, { align: "auto" });
          return targetId;
        });
        return;
      }
      if (event.key === "Escape" && activeTweetId) {
        setActiveTweetId(null);
        return;
      }
      if (!activeTweetId) return;
      const activeItem = items.find(item => item.id === activeTweetId);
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
  }, [hasOpenOverlay, activeTweetId, openTweetDetail, handleToggleStar, handleOpenThread]);

  const exportUrlFor = (format: "markdown" | "html" | "json") => {
    const params = new URLSearchParams(query);
    params.delete("page");
    params.delete("pageSize");
    params.set("format", format);
    return `/api/export/tweets?${params.toString()}`;
  };
  const rssUrl = useMemo(() => {
    const params = new URLSearchParams();
    if (filters.get("author")) params.set("author", filters.get("author")!);
    if (starredFilter !== undefined) params.set("starred", starredFilter ? "1" : "0");
    if (tagIdFilter) params.set("tagId", tagIdFilter);
    if (collectionIdFilter) params.set("collectionId", collectionIdFilter);
    const qs = params.toString();
    return `${window.location.origin}/api/rss/tweets${qs ? `?${qs}` : ""}`;
  }, [filters, starredFilter, tagIdFilter, collectionIdFilter]);

  const previewRecord = preview?.tweet.downloads[preview.index];
  const previewVideo = previewRecord ? /\.(mp4|webm|mov|m4v|ogv)$/i.test(previewRecord.filePath) : false;
  const previewAltText = preview && previewRecord ? mediaOfRecord(preview.tweet, previewRecord)?.altText?.trim() || "" : "";
  const threadItems = useMemo(() => (threadQuery.data?.items ?? []).map(normalizeArchivedTweet), [threadQuery.data]);
  const pageItems = feedItems;
  const visibleSelectedIds = useMemo(
    () => (selectAllMatching ? pageItems.map(item => item.id) : pageItems.filter(item => selectedIds.has(item.id)).map(item => item.id)),
    [pageItems, selectAllMatching, selectedIds],
  );
  const allPageSelected = pageItems.length > 0 && (selectAllMatching || visibleSelectedIds.length === pageItems.length);
  const somePageSelected = !allPageSelected && visibleSelectedIds.length > 0;
  const selectionMode = selectAllMatching || visibleSelectedIds.length > 0;
  const selectionDisabled = feed.isPlaceholderData || deleteMutation.isPending || search !== debounced || author !== debouncedAuthor;
  const canSelectAllMatching = allPageSelected && !selectAllMatching && totalMatching > pageItems.length;

  return <div ref={rootRef} className={`workspace-page tweet-archive${compact ? " tweet-archive-compact" : ""}`}>
    <div className="page-heading">
      <h1 className="page-title">{t("archive.title")}</h1>
      <div className="page-actions">
        <div className="archive-layout" role="radiogroup" aria-label={t("archive.layout")}><RadioGroup name="archive-layout" type="button" buttonSize="middle" value={compact ? "compact" : "comfortable"} onChange={event => change({ view: event.target.value === "comfortable" ? "comfortable" : "" })} options={[{ value: "compact", label: <span className="archive-layout-option"><AlignJustify size={14} />{t("archive.compact")}</span> }, { value: "comfortable", label: <span className="archive-layout-option"><Rows3 size={14} />{t("archive.comfortable")}</span> }]} /></div>
        <Button type="tertiary" icon={<FolderPlus size={16} />} onClick={() => { setOrganizeLoaded(true); setOrganizeOpen(true); }}>{t("标签与合集")}</Button>
        <SimplePopover
          trigger={<Button type="tertiary" icon={<Download size={16} />}>{t("导出与订阅")}</Button>}
        >
          <div className="flex min-w-48 flex-col gap-1.5 text-xs">
            {(["markdown", "html", "json"] as const).map((format) => (
              <Button
                key={format}
                theme="borderless"
                type="tertiary"
                icon={<FileText size={14} />}
                className="justify-start"
                onClick={() => {
                  const anchor = document.createElement("a");
                  anchor.href = exportUrlFor(format);
                  anchor.download = "";
                  document.body.appendChild(anchor);
                  anchor.click();
                  anchor.remove();
                }}
              >
                {format === "markdown" ? t("导出 Markdown (.md)") : format === "html" ? t("导出离线 HTML (.html)") : t("导出 JSON (.json)")}
              </Button>
            ))}
            <div className="my-1 border-t border-line" />
            <Button theme="borderless" type="tertiary" icon={<Rss size={14} />} className="justify-start" onClick={() => void copyToClipboard(rssUrl, t("RSS 订阅地址"))}>
              {t("复制 RSS 订阅地址")}
            </Button>
          </div>
        </SimplePopover>
        <Button type="tertiary" icon={<RefreshCw size={16} />} loading={feedRefreshing} disabled={feedRefreshing} aria-busy={feedRefreshing} onClick={refreshFeed}>{t("刷新数据")}</Button>
      </div>
    </div>

    <div className="tweet-workspace-grid">
      <aside className="tweet-author-nav" aria-label={t("推文库用户导航")}>
        <div className="tweet-author-nav-heading">
          <span>{t("按用户浏览")}</span>
          <span className="text-xs text-fg-muted">
            {visibleAuthors.length}
            {!normalizedAuthorNavSearch && authorPages.hasNextPage ? "+" : ""}
          </span>
        </div>
        <div className="tweet-author-nav-search">
          <Input
            size="small"
            prefix={<Search size={14} />}
            aria-label={t("搜索用户...")}
            placeholder={t("搜索用户...")}
            value={authorNavSearch}
            onChange={setAuthorNavSearch}
            showClear
          />
        </div>
        <div className="tweet-author-nav-controls">
          <Button
            type={!activeAuthorFilter ? "primary" : "tertiary"}
            theme={!activeAuthorFilter ? "light" : "borderless"}
            className="tweet-author-nav-item"
            onClick={() => { setAuthor(""); change({ author: "" }); }}
          >
            {t("全部用户")}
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
                  className="tweet-author-nav-item"
                  onClick={() => handleFilterAuthor(option.value)}
                  title={option.label}
                >
                  <span className="truncate">{option.label || `@${option.value}`}</span>
                </Button>
              );
            })}
            {normalizedAuthorNavSearch && !authorNavSearchPending && visibleAuthors.length === 0 && (
              <div className="tweet-author-nav-empty">{t("没有匹配的用户")}</div>
            )}
          </div>
          {!normalizedAuthorNavSearch && authorPages.hasNextPage && (
            <Button loading={authorPages.isFetchingNextPage} onClick={() => void authorPages.fetchNextPage()}>
              {t("更多用户")}
            </Button>
          )}
        </div>
      </aside>
      {/* 右侧粘性筛选与搜索栏（移动端折叠至时间线上方） */}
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
                onChange={setSearch}
                showClear
              />
            </div>
            <Button className="archive-filter-toggle" type="tertiary" icon={<SlidersHorizontal size={16} />} aria-controls="archive-filter-fields" aria-expanded={filtersOpen} onClick={() => setFiltersOpen(!filtersOpen)}>{t("筛选")}</Button>
            <div className="archive-filter-fields" id="archive-filter-fields">
              <div className="toolbar-select"><AutoComplete aria-label={t("archive.author")} value={author} data={authorOptions} onChange={value => setAuthor(String(value))} onClear={() => setAuthor("")} placeholder={t("所有用户")} showClear /></div>
              <label className="sr-only" id="archive-media-label" htmlFor="archive-media">{t("archive.mediaType")}</label><Select className="toolbar-select" id="archive-media" aria-labelledby="archive-media-label" value={filters.get("mediaType") ?? ""} onChange={value => change({ mediaType: String(value) })} optionList={[{ value: "", label: t("全部") }, { value: "text", label: t("archive.textOnly") }, { value: "photo", label: t("图片") }, { value: "video", label: t("视频") }, { value: "animated_gif", label: "GIF" }]} />
              <label className="sr-only" id="archive-sort-label" htmlFor="archive-sort">{t("排序顺序")}</label><Select className="toolbar-select" id="archive-sort" aria-labelledby="archive-sort-label" value={sortValue} onChange={value => change({ sort: String(value) })} optionList={[{ value: "desc", label: t("最新发布优先"), showTick: false }, { value: "asc", label: t("最早发布优先"), showTick: false }, { value: "likes_desc", label: t("最多点赞优先"), showTick: false }, { value: "retweets_desc", label: t("最多转发优先"), showTick: false }, { value: "views_desc", label: t("最多浏览优先"), showTick: false }]} />
              <div className="archive-quick-toggles">
                <Button
                  type={starredOnly ? "warning" : "tertiary"}
                  icon={<Star size={16} fill={starredOnly ? "currentColor" : "none"} />}
                  aria-pressed={starredOnly}
                  onClick={() => change({ starred: starredOnly ? "" : "1" })}
                >
                  {t("仅收藏")}
                </Button>
                <SimplePopover
                  trigger={
                    <Button
                      type={tagIdFilter || collectionIdFilter ? "primary" : "tertiary"}
                      icon={<TagIcon size={16} />}
                      onClick={() => setOrganizeLoaded(true)}
                    >
                      {t("标签/合集")}
                    </Button>
                  }
                >
                  <div className="space-y-3 min-w-56">
                    <Field label={t("按标签筛选")}>
                      <ControlSelect
                        ariaLabel={t("按标签筛选")}
                        value={tagIdFilter}
                        onChange={(val) => change({ tagId: val })}
                        options={[{ value: "", label: t("全部标签") }, ...tagsList.map((item) => ({ value: String(item.id), label: item.name }))]}
                      />
                    </Field>
                    <Field label={t("按合集筛选")}>
                      <ControlSelect
                        ariaLabel={t("按合集筛选")}
                        value={collectionIdFilter}
                        onChange={(val) => change({ collectionId: val })}
                        options={[{ value: "", label: t("全部合集") }, ...collectionsList.map((item) => ({ value: String(item.id), label: item.name }))]}
                      />
                    </Field>
                  </div>
                </SimplePopover>
              </div>
              <div className="archive-date">
                <Suspense fallback={<Button type="tertiary" aria-label={t("发布时间")} icon={<CalendarDays size={16} />}>{t("全部时间")}</Button>}><ArchiveDatePicker type="dateRange" format="yyyy-MM-dd" onChangeWithDateFirst={false} dropdownClassName="archive-date-picker"
                  value={fromDate && toDate ? [fromDate, toDate] : []}
                  onChange={value => { const dates = Array.isArray(value) ? value : []; change({ from: String(dates[0] ?? ""), to: String(dates[1] ?? "") }); }}
                  triggerRender={() => <Button id="archive-date" type={fromDate || toDate ? "primary" : "tertiary"} aria-label={t("发布时间")} aria-pressed={Boolean(fromDate || toDate)} icon={<CalendarDays size={16} />}>{fromDate || toDate ? `${fromDate || t("不限")} ~ ${toDate || t("不限")}` : t("全部时间")}</Button>}
                  showClear /></Suspense>
              </div>
            </div>
          </div>
        </div>

        {hasActiveFilters && <div className="archive-active-filters active-filter-tags">{(["id", "conversationId", "jobId", "author", "from", "to", "mediaType", "search", "retweets", "starred", "tagId", "collectionId"] as const).map(key => [key, key === "from" ? fromDate : key === "to" ? toDate : key === "retweets" ? retweets : key === "starred" ? (starredFilter === undefined ? "" : starredOnly ? t("已收藏") : t("未收藏")) : key === "tagId" ? (tagsList.find(item => String(item.id) === tagIdFilter)?.name ?? tagIdFilter) : key === "collectionId" ? (collectionsList.find(item => String(item.id) === collectionIdFilter)?.name ?? collectionIdFilter) : filters.get(key) ?? ""] as const).filter(([, value]) => Boolean(value)).map(([key, value]) => <Button size="small" type="tertiary" className="filter-chip" icon={<X size={12} />} iconPosition="right" key={key} aria-label={`${t("移除筛选")} ${value}`} onClick={() => { if (key === "search") setSearch(""); if (key === "author") setAuthor(""); change({ [key]: "" }); }}>{t(({ id: "推文 ID", conversationId: "对话 ID", jobId: "来源任务", author: "archive.author", from: "开始日期", to: "结束日期", mediaType: "archive.mediaType", search: "archive.search", retweets: "archive.retweetFilter", starred: "收藏状态", tagId: "标签", collectionId: "合集" } as Record<string, string>)[key])}: {value}</Button>)}<Button size="small" theme="borderless" type="tertiary" onClick={clearAllFilters}>{t("archive.clearFilters")}</Button></div>}

        <TweetMonthNav
          months={monthsQuery.data ?? []}
          activeMonth={jumpingMonth || activeMonth}
          ascending={sortValue === "asc"}
          disabled={!timeSorted}
          onJump={jumpToMonth}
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

      {/* 主时间线列 */}
      <div className="tweet-timeline-col">
        <div className="tweet-timeline-shell">
          <div ref={headerRef} className="tweet-timeline-header">
            {activeAuthorProfile && (
              <div className="tweet-author-banner">
                <Button
                  theme="borderless"
                  type="tertiary"
                  icon={<ArrowLeft size={16} />}
                  aria-label={t("返回全部时间线")}
                  onClick={() => { setAuthor(""); change({ author: "" }); }}
                />
                <TweetAvatar name={activeAuthorProfile.name} screenName={activeAuthorProfile.screenName} avatarUrl={activeAuthorProfile.avatarUrl} />
                <div className="tweet-author-banner-info">
                  <div className="tweet-author-banner-name">{activeAuthorProfile.name || activeAuthorProfile.screenName}</div>
                  <div className="tweet-author-banner-handle">@{activeAuthorProfile.screenName}{feedFirstPage ? ` · ${t("archive.total", { count: totalMatching })}` : ""}</div>
                </div>
                <div className="tweet-author-banner-actions">
                  {totalMatching > 0 && (
                    <Button
                      size="small"
                      type="danger"
                      icon={<Trash2 size={13} />}
                      disabled={selectionDisabled}
                      onClick={() => {
                        setDeleteLocalFiles(false);
                        setDeleteTarget({
                          kind: "filter",
                          filter: currentDeleteFilter,
                          total: totalMatching,
                          deleteAll: false,
                          authorLabel: activeAuthorProfile.screenName,
                        });
                      }}
                    >
                      {t("删除该用户全部")}
                    </Button>
                  )}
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
              <div className="toolbar-status archive-retweets" role="radiogroup" aria-label={t("archive.retweetFilter")}><RadioGroup name="archive-retweets" type="button" buttonSize="middle" value={retweets} onChange={event => change({ retweets: String(event.target.value) })} options={[{ value: "", label: t("archive.allTweets") }, { value: "exclude", label: t("archive.hideRetweets") }, { value: "only", label: t("archive.onlyRetweets") }]} /></div>
              {feedFirstPage && <span className="archive-result-count" aria-live="polite">{t("archive.total", { count: totalMatching })}</span>}
              <Button size="small" type={mediaTableOpen ? "primary" : "tertiary"} onClick={() => setMediaTableOpen(current => !current)} aria-expanded={mediaTableOpen}>{t("媒体状态表格")}</Button>
            </div>
            {anchoredMonth && (
              <div className="tweet-month-anchor-bar" role="status">
                <span>{t(sortValue === "asc" ? "正在查看 {{month}} 及之后的推文" : "正在查看 {{month}} 及之前的推文", { month: formatTweetMonth(anchoredMonth, i18n.language, "long") })}</span>
                <Button size="small" theme="borderless" type="primary" icon={<ArrowUp size={14} />} onClick={refreshFeed}>{t(sortValue === "asc" ? "回到最早" : "回到最新")}</Button>
              </div>
            )}
            {pageItems.length > 0 && (
              <div className={`tweet-batch-bar${selectionMode ? " tweet-batch-bar-active" : ""}`}>
                <SemiCheckbox
                  checked={allPageSelected}
                  indeterminate={somePageSelected}
                  disabled={selectionDisabled}
                  onChange={event => {
                    if (event.target.checked) {
                      setSelectAllMatching(false);
                      setSelectedIds(new Set(pageItems.map(item => item.id)));
                    } else {
                      setSelectAllMatching(false);
                      setSelectedIds(new Set());
                    }
                  }}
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
                        : t("已选 {{count}} 条", { count: visibleSelectedIds.length })}
                    </span>
                    {canSelectAllMatching && (
                      <Button
                        size="small"
                        theme="borderless"
                        type="primary"
                        disabled={selectionDisabled}
                        onClick={() => setSelectAllMatching(true)}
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
                      onClick={() => {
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
                      }}
                    >
                      {t("批量删除")}
                    </Button>
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<X size={14} />}
                      aria-label={t("取消选择")}
                      onClick={() => {
                        setSelectedIds(new Set());
                        setSelectAllMatching(false);
                      }}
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
                        onClick={() => {
                          setDeleteLocalFiles(false);
                          setDeleteTarget({
                            kind: "filter",
                            filter: currentDeleteFilter,
                            total: totalMatching,
                            deleteAll: false,
                            authorLabel: activeAuthorProfile?.screenName,
                          });
                        }}
                      >
                        {t("删除当前筛选全部 ({{count}})", { count: totalMatching })}
                      </Button>
                    </div>
                  )
                )}
              </div>
            )}
          </div>
          {mediaTableOpen && <div className="px-3 pb-3"><ArchivedMediaTable author={author} tweetId={filters.get("id") ?? ""} jobId={filters.get("jobId") ?? ""} /></div>}

          {(feed.isPlaceholderData || search !== debounced || author !== debouncedAuthor) && <div role="status" className="archive-query-status">{t("正在应用筛选...")}</div>}
          {newRecords > 0 && (
            <Button
              theme="borderless"
              type="primary"
              className="archive-new-records-bar"
              onClick={showNewRecords}
            >
              <RefreshCw size={14} aria-hidden="true" />
              <span>{t("有 {{count}} 条新记录", { count: newRecords })}</span>
            </Button>
          )}
          {feed.isError && !feed.isFetchNextPageError && <div className="tweet-archive-inline-state"><Alert type="error" message={feed.error.message} action={<Button onClick={() => void feed.refetch()}>{t("重试")}</Button>} /></div>}
          {!feed.data && feed.isLoading && <div className="tweet-archive-inline-state"><ListSkeleton /></div>}
          {feed.isSuccess && feedItems.length === 0 && <div className="tweet-archive-state"><Empty description={hasActiveFilters ? t("没有匹配的推文") : t("archive.empty")}>{hasActiveFilters && <Button type="tertiary" onClick={clearAllFilters}>{t("archive.clearFilters")}</Button>}</Empty></div>}

          {/* 虚拟时间线：只挂载可视区附近的卡片，上下用 padding 占位撑出完整滚动高度。 */}
          <div ref={listRef} className="tweet-list tweet-virtual-list" style={{ paddingTop: listPaddingTop, paddingBottom: listPaddingBottom }}>{virtualRows.map(row => {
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
                  highlight={debounced}
                  offlineThumbnails={offlineThumbnails}
                  active={activeTweetId === tweet.id}
                  selected={selectAllMatching || selectedIds.has(tweet.id)}
                  selectionMode={selectionMode}
                  connectTop={connectTop}
                  connectBottom={connectBottom}
                  onFilterAuthor={handleFilterAuthor}
                  onFilterTag={handleFilterTag}
                  onOpenDetail={openTweetDetail}
                  onOpenMedia={openTweetMedia}
                  onMoreMedia={openTweetDetail}
                  onRetry={handleRetryTweet}
                  onToggleStar={handleToggleStar}
                  onOpenOrganize={handleOpenOrganize}
                  onOpenThread={handleOpenThread}
                  onRequestDelete={handleRequestDelete}
                  onToggleSelect={handleToggleSelect}
                  retryPending={retry.isPending && retry.variables === tweet.id}
                />
              </div>
            );
          })}</div>

          {feedItems.length > 0 && (
            <div className="tweet-feed-footer">
              {feed.isFetchingNextPage ? (
                <ListSkeleton rows={2} />
              ) : feed.isFetchNextPageError ? (
                <div className="tweet-feed-footer-error" role="alert">
                  <span>{t("加载更多失败")}{feed.error?.message ? `：${feed.error.message}` : ""}</span>
                  <Button size="small" type="tertiary" onClick={() => void feed.fetchNextPage()}>{t("重试")}</Button>
                </div>
              ) : !feed.hasNextPage && feedReady ? (
                <div className="tweet-feed-footer-end">{t("已经到底了")}</div>
              ) : null}
            </div>
          )}
        </div>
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

    {/* 归档详情抽屉（X 推文详情视图风格） */}
    <Drawer open={Boolean(detail)} onClose={() => setDetailId(null)} title={detail ? `@${detail.author?.screenName ?? ""}` : t("归档详情")} width="44rem">
      {detail && detailShown && detailDisplay && (
        <div className="tweet-detail-view space-y-4">
          <div className="tweet-detail-author-row">
            <TweetAvatar name={detailShown.author?.name} screenName={detailShown.author?.screenName} avatarUrl={detailShown.author?.avatarUrl} />
            <div className="min-w-0 flex-1">
              <div className="font-semibold text-fg truncate">{detailShown.author?.name || detailShown.author?.screenName}</div>
              <Button
                theme="borderless"
                type="tertiary"
                className="tweet-author"
                onClick={() => {
                  handleFilterAuthor(detailShown.author?.screenName ?? "");
                  setDetailId(null);
                }}
              >
                @{detailShown.author?.screenName ?? ""}
              </Button>
            </div>
            <Button
              theme="borderless"
              type={detail.starred ? "warning" : "tertiary"}
              icon={<Star size={16} fill={detail.starred ? "currentColor" : "none"} />}
              aria-label={detail.starred ? t("取消收藏") : t("收藏推文")}
              onClick={() => handleToggleStar(detail.id, !detail.starred)}
            />
          </div>

          <div className="tweet-detail-body">
            <TweetText text={detailReposted?.text ?? detail.text} compact={false} highlight={debounced} />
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
              onOpen={(record) => setPreview({ tweet: detail, index: Math.max(0, detail.downloads.findIndex(item => item.id === record.id)) })}
              onMore={() => {}}
            />
          )}

          {detail.related?.filter(related => related.id !== detailReposted?.id).map(related => {
            const downloads = detailMediaSplit.byRelated.get(related.id);
            return downloads?.length ? (
              <QuoteCard key={related.id} quote={related} quoteDownloads={downloads} compact={false}
                highlight={debounced} offlineThumbnails={offlineThumbnails}
                onOpen={record => setPreview({ tweet: detail, index: detail.downloads.findIndex(item => item.id === record.id) })}
              />
            ) : (
              <blockquote className="tweet-related" key={related.id}>
                <a href={`/tweets?id=${encodeURIComponent(related.id)}`}>@{related.author?.screenName ?? ""}</a>
                <TweetText text={related.text} compact={false} highlight={debounced} />
              </blockquote>
            );
          })}

          <div className="text-xs text-fg-muted">
            {formatDateTime(detail.createdAt)} · {t("推文 ID")}: {detail.id}
          </div>

          {detailShown.metrics && <TweetStatsBar metrics={detailShown.metrics} />}

          {detail.tags && detail.tags.length > 0 && (
            <div className="flex flex-wrap gap-1.5">
              {detail.tags.map(tg => (
                <Button
                  key={tg.id}
                  theme="borderless"
                  type="tertiary"
                  className="tweet-tag-btn"
                  onClick={() => {
                    handleFilterTag(tg.id);
                    setDetailId(null);
                  }}
                >
                  <Tag size="sm">{tg.name}</Tag>
                </Button>
              ))}
            </div>
          )}

          <div className="tweet-archive-meta">
            {t("归档于")} {formatDateTime(detail.archivedAt)}
            <span>{t("来源任务")}: {detail.jobIds.map(id => `#${id}`).join(", ") || "—"}</span>
          </div>

          {detail.downloads.length > 0 && (
            <div className="space-y-2">
              <div className="text-xs font-semibold text-fg-muted">{t("本地归档文件")} ({detail.downloads.length})</div>
              <div className="tweet-detail-files">
                {detail.downloads.map(record => (
                  <Button
                    theme="borderless"
                    type="tertiary"
                    className="tweet-detail-file"
                    key={record.id}
                    onClick={() => setPreview({ tweet: detail, index: Math.max(0, detail.downloads.findIndex(item => item.id === record.id)) })}
                  >
                    <FileText size={16} />
                    <span>{record.filePath.split(/[\\/]/).pop()}</span>
                    <ExternalLink size={14} />
                  </Button>
                ))}
              </div>
            </div>
          )}

          <div className="tweet-detail-footer">
            <Button icon={<Copy size={16} />} onClick={() => void copyToClipboard(detail.url, t("推文链接"))}>{t("复制链接")}</Button>
            {(detail.conversationId || detail.replyToId) && (
              <Button type="tertiary" icon={<MessageCircle size={16} />} onClick={() => { setDetailId(null); handleOpenThread(detail.id); }}>
                {t("查看长串对话")}
              </Button>
            )}
            {/^https?:\/\//i.test(detail.url) && <a href={detail.url} target="_blank" rel="noreferrer" className="semi-button semi-button-light semi-button-tertiary semi-button-size-default"><ExternalLink size={14} /><span>{t("archive.original")}</span></a>}
            {detail.downloads[0] && <a href={`/gallery?q=${encodeURIComponent(detail.downloads[0].filePath.split(/[\\/]/).pop() || "")}`} className="semi-button semi-button-light semi-button-tertiary semi-button-size-default"><FolderPlus size={14} /><span>{t("定位媒体库")}</span></a>}
          </div>
        </div>
      )}
    </Drawer>

    {/* 长串对话视图抽屉（X 风格连接线线程） */}
    <Drawer open={Boolean(threadId)} onClose={() => setThreadId(null)} title={t("长串对话视图")} width="48rem">
      {threadQuery.isLoading ? (
        <ListSkeleton rows={4} />
      ) : threadQuery.isError ? (
        <Alert type="error" message={threadQuery.error.message} />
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
                  <TweetAvatar name={itemShown.author?.name} screenName={itemShown.author?.screenName} avatarUrl={itemShown.author?.avatarUrl} />
                  {hasBottom && <span className="tweet-thread-line tweet-thread-line-bottom" aria-hidden="true" />}
                </div>
                <div className="tweet-main space-y-2 pb-4">
                  <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-muted">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="font-semibold text-fg">{itemShown.author?.name || itemShown.author?.screenName}</span>
                      <span>@{itemShown.author?.screenName}</span>
                      <span>·</span>
                      <time>{formatDateTime(itemShown.createdAt)}</time>
                    </div>
                    <div className="flex items-center gap-1.5">
                      {isFocal && <Tag tone="brand" size="sm">{t("当前推文")}</Tag>}
                      <span className="tabular-nums text-fg-subtle">#{idx + 1}</span>
                    </div>
                  </div>
                  <TweetText text={itemShown.text} compact={false} />
                  {itemShown.article && <ArticleCard article={itemShown.article} compact={false} />}
                  {itemShown.poll && <PollCard poll={itemShown.poll} />}
                  {itemMedia.main.length > 0 && (
                    <MediaGrid
                      tweet={itemShown}
                      owner={{ screenName: itemShown.author?.screenName ?? "", id: itemShown.id }}
                      records={itemMedia.main}
                      compact={false}
                      offlineThumbnails={offlineThumbnails}
                      onOpen={(dl) => setPreview({ tweet: item, index: Math.max(0, item.downloads.findIndex(d => d.id === dl.id)) })}
                      onMore={() => {}}
                    />
                  )}
                  {itemDisplay.quotes.map(quote => (
                    <QuoteCard key={quote.id} quote={quote} quoteDownloads={itemMedia.byRelated.get(quote.id) ?? []}
                      compact={false} highlight={debounced} offlineThumbnails={offlineThumbnails}
                      onOpen={record => setPreview({ tweet: item, index: item.downloads.findIndex(dl => dl.id === record.id) })}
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

    {/* 单条推文打标签与加入合集 */}
    <Modal
      open={Boolean(organizingTweet)}
      onClose={() => setOrganizingTweet(null)}
      title={t("设置标签与合集")}
      footer={
        <div className="flex justify-end gap-2">
          <Button type="tertiary" onClick={() => setOrganizingTweet(null)}>{t("取消")}</Button>
          <Button theme="solid" loading={saveOrganizeMutation.isPending} onClick={() => saveOrganizeMutation.mutate()}>{t("保存设置")}</Button>
        </div>
      }
    >
      <div className="space-y-4">
        <div>
          <div className="mb-2 text-xs font-semibold text-fg-muted">{t("选择标签")}</div>
          {tagsList.length === 0 ? (
            <p className="text-xs text-fg-subtle">{t("暂无自定义标签，请先点击“标签与合集”创建。")}</p>
          ) : (
            <div className="flex flex-wrap gap-3">
              {tagsList.map((tg) => (
                <Checkbox
                  key={tg.id}
                  checked={selectedTagIds.includes(tg.id)}
                  onChange={(checked) =>
                    setSelectedTagIds((current) =>
                      checked ? Array.from(new Set([...current, tg.id])) : current.filter((id) => id !== tg.id),
                    )
                  }
                  label={tg.name}
                />
              ))}
            </div>
          )}
        </div>
        <Field label={t("加入合集 (可选)")}>
          <ControlSelect
            ariaLabel={t("加入合集")}
            value={selectedCollectionId}
            onChange={setSelectedCollectionId}
            options={[{ value: "", label: t("不加入合集") }, ...collectionsList.map((col) => ({ value: String(col.id), label: col.name }))]}
          />
        </Field>
      </div>
    </Modal>

    {/* 删除推文确认弹窗（支持单条、批量多选、按筛选条件删除） */}
    <Modal
      open={Boolean(deleteTarget)}
      onClose={() => setDeleteTarget(null)}
      title={deleteTarget?.kind === "single" ? t("删除归档推文") : t("批量删除归档推文")}
      footer={
        <div className="flex justify-end gap-2">
          <Button type="tertiary" onClick={() => setDeleteTarget(null)}>{t("取消")}</Button>
          <Button
            theme="solid"
            type="danger"
            loading={deleteMutation.isPending}
            onClick={() => deleteTarget && deleteMutation.mutate({ target: deleteTarget, removeFiles: deleteLocalFiles })}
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
          onChange={setDeleteLocalFiles}
          label={t("同时删除不再被其他推文引用的本地磁盘媒体文件")}
        />
      </div>
    </Modal>

    {organizeOpen && (
      <Suspense fallback={null}>
        <OrganizeManagerModal open={organizeOpen} onClose={() => setOrganizeOpen(false)} />
      </Suspense>
    )}

    <MediaModal open={preview !== null} onClose={() => setPreview(null)} title={preview ? `@${preview.tweet.author?.screenName ?? ""} · ${preview.tweet.id}` : ""}>
      {preview && previewRecord && (
        <div className="space-y-3">
          <div className="relative flex min-h-[18rem] items-center justify-center bg-black/95 p-2">
            <Button theme="borderless" type="tertiary" icon={<ChevronLeft size={20} />} aria-label={t("上一个媒体")} disabled={preview.index <= 0} onClick={() => setPreview(current => current && current.index > 0 ? { ...current, index: current.index - 1 } : current)} className="gallery-preview-nav absolute left-2 z-10 text-white disabled:opacity-30" />
            {previewVideo ? (
              <video key={previewRecord.id} className="max-h-[75dvh] max-w-full mx-auto" src={previewRecord.fileUrl ?? `/api/library/downloads/${previewRecord.id}/file`} poster={`/api/library/downloads/${previewRecord.id}/preview`} controls autoPlay playsInline />
            ) : (
              <img className="max-h-[75dvh] max-w-full mx-auto object-contain" src={previewRecord.fileUrl ?? `/api/library/downloads/${previewRecord.id}/file`} alt={`@${preview.tweet.author?.screenName ?? ""} · ${preview.tweet.id}`} />
            )}
            <Button theme="borderless" type="tertiary" icon={<ChevronRight size={20} />} aria-label={t("下一个媒体")} disabled={preview.index >= preview.tweet.downloads.length - 1} onClick={() => setPreview(current => current && current.index < current.tweet.downloads.length - 1 ? { ...current, index: current.index + 1 } : current)} className="gallery-preview-nav absolute right-2 z-10 text-white disabled:opacity-30" />
          </div>
          {previewAltText && (
            <div className="rounded-sm bg-surface-muted px-3 py-2 text-xs text-fg-body">
              <span className="font-semibold text-fg mr-1.5">ALT</span>
              <span>{previewAltText}</span>
            </div>
          )}
          <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-muted">
            <span className="tabular-nums">{preview.index + 1} / {preview.tweet.downloads.length}</span>
            {preview.tweet.downloads.length > 1 && <span className="text-fg-subtle">{t("按 ← / → 切换")}</span>}
            <div className="flex items-center gap-3">
              <a className="text-brand-600" href={previewRecord.fileUrl ?? `/api/library/downloads/${previewRecord.id}/file`} download>{t("下载原文件")}</a>
              <a className="text-brand-600" href={`/gallery?q=${encodeURIComponent(previewRecord.filePath.split(/[\\/]/).pop() || "")}`}>{t("定位媒体库")}</a>
            </div>
          </div>
        </div>
      )}
    </MediaModal>
  </div>;
}
