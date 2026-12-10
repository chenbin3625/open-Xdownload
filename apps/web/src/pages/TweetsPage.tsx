import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  AlignJustify,
  ArrowLeft,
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
  X,
} from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Input from "@douyinfe/semi-ui/lib/es/input";
import RadioGroup from "@douyinfe/semi-ui/lib/es/radio/radioGroup";
import Select from "@douyinfe/semi-ui/lib/es/select";
import {
  addCollectionItems,
  collectionsQueryRoot,
  configQueryRoot,
  getCollections,
  getTags,
  tagsQueryRoot,
  type AppConfig,
  type TweetData,
} from "../lib/api";
import {
  deleteTweet,
  getTweetAuthors,
  getTweets,
  getTweetThread,
  retryTweetMedia,
  setTweetStar,
  setTweetTags,
  tweetAuthorsQueryKey,
  tweetsQueryKey,
  type ArchivedTweet,
  type TweetPage,
} from "../lib/archive";
import { t, useTranslation } from "../lib/i18n";
import { useDebouncedValue } from "../lib/useDebouncedValue";
import { copyToClipboard, formatDateTime, notifyError } from "../components/common/CommonUI";
import { Checkbox, Field, Select as ControlSelect } from "../components/semi/controls";
import { Alert, Empty, ListSkeleton } from "../components/semi/feedback";
import { Drawer, MediaModal, Modal, SimplePopover } from "../components/semi/overlays";
import { Pagination, Tag } from "../components/semi/data";
import { toast } from "../components/semi/toast";
import { ArticleCard, MediaGrid, PollCard, QuoteCard, TweetAvatar, TweetCard, TweetStatsBar, TweetText } from "../components/tweets/TweetCard";
import { mediaOfRecord, resolveTweetDisplay, splitRelatedDownloads } from "../lib/tweetDisplay";
import { OrganizeManagerModal, safeCollectionList, safeTagList } from "../components/organize/OrganizeManagerModal";

const ArchiveDatePicker = lazy(() => import("../components/tweets/ArchiveDatePicker"));

const VALID_SORTS = new Set(["desc", "asc", "likes_desc", "retweets_desc", "views_desc"]);
// 限制原生 <datalist> 挂载的 <option> 数量，避免数千归档作者撑爆 DOM。
const MAX_AUTHOR_DATALIST_OPTIONS = 100;

function readFilters() { return new URLSearchParams(window.location.search); }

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

function normalizeTweetPage(page: TweetPage | undefined): TweetPage | undefined {
  return page && { ...page, items: (Array.isArray(page.items) ? page.items : []).map(normalizeArchivedTweet) };
}

export function TweetsPage({ realtimeConnected = true }: { realtimeConnected?: boolean }) {
  useTranslation(); const client = useQueryClient();
  const [filters, setFilters] = useState(readFilters);
  const [search, setSearch] = useState(filters.get("search") ?? "");
  const [author, setAuthor] = useState(filters.get("author") ?? "");
  const debouncedAuthor = useDebouncedValue(author, 300);
  const [detailId, setDetailId] = useState<string | null>(null);
  const [detailSnapshot, setDetailSnapshot] = useState<ArchivedTweet | null>(null);
  const [threadId, setThreadId] = useState<string | null>(null);
  const [filtersOpen, setFiltersOpen] = useState(false);
  const [organizeOpen, setOrganizeOpen] = useState(false);
  const [organizeLoaded, setOrganizeLoaded] = useState(false);
  const [organizingTweet, setOrganizingTweet] = useState<ArchivedTweet | null>(null);
  const [selectedTagIds, setSelectedTagIds] = useState<number[]>([]);
  const [selectedCollectionId, setSelectedCollectionId] = useState("");
  const [deletingTweetId, setDeletingTweetId] = useState<string | null>(null);
  const [deleteLocalFiles, setDeleteLocalFiles] = useState(false);
  const [snapshot, setSnapshot] = useState<{ key: string; page: TweetPage } | null>(null);
  const [preview, setPreview] = useState<{ tweet: ArchivedTweet; index: number } | null>(null);
  const [activeTweetId, setActiveTweetId] = useState<string | null>(null);
  const debounced = useDebouncedValue(search, 300);

  const offlineThumbnails = Boolean(client.getQueryData<AppConfig>(configQueryRoot)?.offlineThumbnails);

  useEffect(() => { function restore() { const next = readFilters(); setFilters(next); setSearch(next.get("search") ?? ""); setAuthor(next.get("author") ?? ""); } window.addEventListener("popstate", restore); return () => window.removeEventListener("popstate", restore); }, []);
  const change = useCallback((patch: Record<string, string>, replace = false) => {
    const next = readFilters(); for (const [key, value] of Object.entries(patch)) { if (value) next.set(key, value); else next.delete(key); }
    if (!("page" in patch)) next.delete("page");
    const qs = next.toString();
    window.history[replace ? "replaceState" : "pushState"](null, "", `/tweets${qs ? `?${qs}` : ""}`); setFilters(next);
  }, []);
  const clearAllFilters = useCallback(() => {
    setSearch("");
    setAuthor("");
    change({ id: "", jobId: "", author: "", from: "", to: "", mediaType: "", search: "", retweets: "", starred: "", tagId: "", collectionId: "" });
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
  const starredOnly = filters.get("starred") === "1";
  const tagIdFilter = filters.get("tagId") ?? "";
  const collectionIdFilter = filters.get("collectionId") ?? "";
  const sortValue = VALID_SORTS.has(filters.get("sort") ?? "") ? filters.get("sort")! : "desc";
  const requestedPage = Math.max(1, Number.parseInt(filters.get("page") ?? "1", 10) || 1);
  const hasActiveFilters = Boolean(
    filters.get("id") ||
    filters.get("jobId") ||
    filters.get("author") ||
    fromDate ||
    toDate ||
    filters.get("mediaType") ||
    filters.get("search") ||
    retweets ||
    starredOnly ||
    tagIdFilter ||
    collectionIdFilter
  );
  const query = useMemo(() => {
    const q = new URLSearchParams(filters);
    q.delete("view");
    if (retweets) q.set("retweets", retweets); else q.delete("retweets");
    if (fromDate) q.set("from", fromDate); else q.delete("from");
    if (toDate) q.set("to", toDate); else q.delete("to");
    q.set("pageSize", ["10", "20", "50", "100"].includes(filters.get("pageSize") ?? "") ? filters.get("pageSize")! : "20");
    q.set("sort", sortValue);
    return q;
  }, [filters, retweets, fromDate, toDate, sortValue]);

  const shouldLoadOrganize = organizeLoaded || organizeOpen || Boolean(organizingTweet) || Boolean(tagIdFilter) || Boolean(collectionIdFilter);
  const tagsQuery = useQuery({ queryKey: tagsQueryRoot, queryFn: ({ signal }) => getTags(signal), enabled: shouldLoadOrganize, staleTime: 60_000 });
  const collectionsQuery = useQuery({ queryKey: collectionsQueryRoot, queryFn: ({ signal }) => getCollections(signal), enabled: shouldLoadOrganize, staleTime: 60_000 });
  const tagsList = safeTagList(tagsQuery.data);
  const collectionsList = safeCollectionList(collectionsQuery.data);

  // SSE 连接正常时归档事件会推送刷新；轮询降级为低频兜底，断线时再缩短到 30s。
  const tweets = useQuery({ queryKey: [...tweetsQueryKey, query.toString()], queryFn: ({ signal }) => getTweets(query, signal), placeholderData: previous => previous, refetchInterval: realtimeConnected ? 60_000 : 30_000 });
  const authors = useQuery({ queryKey: tweetAuthorsQueryKey, queryFn: ({ signal }) => getTweetAuthors(signal), staleTime: 5 * 60_000 });
  const threadQuery = useQuery({
    queryKey: ["tweet-thread", threadId],
    queryFn: ({ signal }) => getTweetThread(threadId!, signal),
    enabled: Boolean(threadId),
  });

  const retry = useMutation({ mutationFn: retryTweetMedia, onSuccess: () => { toast.success({ message: t("archive.retryQueued") }); void client.invalidateQueries({ queryKey: tweetsQueryKey }); }, onError: error => toast.error({ message: t(error.message, { defaultValue: error.message }) }) });
  const toggleStarMutation = useMutation({
    mutationFn: ({ id, starred }: { id: string; starred: boolean }) => setTweetStar(id, starred),
    onSuccess: (_, { id, starred }) => {
      setDetailSnapshot(current => current?.id === id ? { ...current, starred } : current);
      void client.invalidateQueries({ queryKey: tweetsQueryKey });
    },
    onError: notifyError(t("操作失败")),
  });
  const saveOrganizeMutation = useMutation({
    mutationFn: async () => {
      if (!organizingTweet) return;
      await setTweetTags(organizingTweet.id, selectedTagIds);
      if (selectedCollectionId) {
        await addCollectionItems(Number(selectedCollectionId), "tweet", [organizingTweet.id]);
      }
    },
    onSuccess: () => {
      setOrganizingTweet(null);
      setSelectedCollectionId("");
      void client.invalidateQueries({ queryKey: tweetsQueryKey });
      void client.invalidateQueries({ queryKey: collectionsQueryRoot });
      toast.success({ message: t("已更新标签与合集") });
    },
    onError: notifyError(t("保存失败")),
  });
  const deleteMutation = useMutation({
    mutationFn: ({ id, removeFiles }: { id: string; removeFiles: boolean }) => deleteTweet(id, removeFiles),
    onSuccess: (res) => {
      setDeletingTweetId(null);
      setDeleteLocalFiles(false);
      void client.invalidateQueries({ queryKey: tweetsQueryKey });
      toast.success({
        message: t("推文已删除"),
        description: res.deletedFiles > 0 ? t("同时移除了 {{value0}} 个本地文件", { value0: res.deletedFiles }) : undefined,
      });
    },
    onError: notifyError(t("删除失败")),
  });

  const queryIdentity = query.toString();
  const queryIdentityRef = useRef(queryIdentity);
  queryIdentityRef.current = queryIdentity;
  useEffect(() => {
    if (!tweets.data || tweets.isPlaceholderData) return;
    const incoming = tweets.data;
    setSnapshot(current => {
      if (current?.key === queryIdentity && current.page.items.length > 0 && incoming.items.length > 0) {
        const currentIds = new Set(current.page.items.map(item => item.id));
        const addedCount = incoming.items.filter(item => !currentIds.has(item.id)).length;
        // 仅当有新增记录且总数上升时才暂存当前视口以展示"有 N 条新记录"横幅，
        // 且仅保留最新响应中仍然存在的条目，绝不滞留已删除推文。
        if (addedCount > 0 && incoming.pagination.total > current.page.pagination.total) {
          const incomingByID = new Map(incoming.items.map(item => [item.id, item]));
          const merged: ArchivedTweet[] = [];
          for (const item of current.page.items) {
            const fresh = incomingByID.get(item.id);
            if (fresh) merged.push(fresh);
          }
          if (merged.length > 0) {
            return { key: queryIdentity, page: { ...incoming, items: merged } };
          }
        }
      }
      return { key: queryIdentity, page: incoming };
    });
  }, [tweets.data, tweets.isPlaceholderData, queryIdentity]);
  // 总页数缩小时收敛页码，避免删除/筛选后停在空页。
  useEffect(() => {
    if (!tweets.data || tweets.isPlaceholderData) return;
    if (search !== debounced || author !== debouncedAuthor) return;
    const totalPages = Math.max(
      1,
      tweets.data.pagination.totalPages ||
        (tweets.data.pagination.pageSize > 0 ? Math.ceil(tweets.data.pagination.total / tweets.data.pagination.pageSize) : 1),
    );
    if (requestedPage > totalPages) {
      change({ page: totalPages > 1 ? String(totalPages) : "" }, true);
    }
  }, [tweets.data, tweets.isPlaceholderData, search, debounced, author, debouncedAuthor, requestedPage, change]);
  const page = normalizeTweetPage(snapshot?.key === queryIdentity ? snapshot.page : tweets.data);
  const authorOptions = useMemo(() => {
    const options = authors.data ?? [];
    const needle = author.trim().replace(/^@/, "").toLowerCase();
    const matched = needle
      ? options.filter(option =>
          option.value.toLowerCase().includes(needle) ||
          option.label.toLowerCase().includes(needle),
        )
      : options;
    const limited = matched.slice(0, MAX_AUTHOR_DATALIST_OPTIONS);
    if (author && !limited.some(option => option.value.toLowerCase() === author.toLowerCase())) {
      return [{ value: author, label: `@${author.replace(/^@/, "")}` }, ...limited];
    }
    return limited;
  }, [author, authors.data]);
  const newRecords = !tweets.isPlaceholderData && snapshot?.key === queryIdentity ? (tweets.data?.items ?? []).filter(item => !snapshot.page.items.some(previous => previous.id === item.id)).length : 0;
  const detail = detailId ? page?.items.find(tweet => tweet.id === detailId) ?? detailSnapshot : null;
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
    for (const item of page?.items ?? []) {
      const display = resolveTweetDisplay(item);
      if (display.tweet.author?.screenName?.toLowerCase() === lower) {
        return display.tweet.author;
      }
      if (item.author?.screenName?.toLowerCase() === lower) {
        return item.author;
      }
    }
    const matchedOption = (authors.data ?? []).find(option => option.value.toLowerCase() === lower);
    return {
      id: "",
      screenName: activeAuthorFilter,
      name: matchedOption?.label || activeAuthorFilter,
      avatarUrl: undefined as string | undefined,
    };
  }, [activeAuthorFilter, authors.data, page?.items]);

  // 卡片用稳定回调 + id 传参，配合 TweetCard 的 React.memo：未变化的卡片不会重渲染。
  const pageItemsRef = useRef<ArchivedTweet[]>([]);
  pageItemsRef.current = page?.items ?? [];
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
    setDeletingTweetId(tweetId);
  }, []);

  // X 风格时间线快捷键：J/K 切换、Enter/O 打开详情、S 收藏、T 查看对话、/ 聚焦搜索
  const hasOpenOverlay = Boolean(preview || detailId || threadId || organizeOpen || organizingTweet || deletingTweetId);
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
          if (targetId) {
            const el = document.querySelector(`[data-tweet-id="${CSS.escape ? CSS.escape(targetId) : targetId}"]`);
            if (el && typeof el.scrollIntoView === "function") {
              el.scrollIntoView({ block: "nearest", behavior: "smooth" });
            }
          }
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
    if (starredOnly) params.set("starred", "1");
    if (tagIdFilter) params.set("tagId", tagIdFilter);
    if (collectionIdFilter) params.set("collectionId", collectionIdFilter);
    const qs = params.toString();
    return `${window.location.origin}/api/rss/tweets${qs ? `?${qs}` : ""}`;
  }, [filters, starredOnly, tagIdFilter, collectionIdFilter]);

  const previewRecord = preview?.tweet.downloads[preview.index];
  const previewVideo = previewRecord ? /\.(mp4|webm|mov|m4v|ogv)$/i.test(previewRecord.filePath) : false;
  const previewAltText = preview && previewRecord ? mediaOfRecord(preview.tweet, previewRecord)?.altText?.trim() || "" : "";
  const threadItems = useMemo(() => (threadQuery.data?.items ?? []).map(normalizeArchivedTweet), [threadQuery.data]);
  const pageItems = page?.items ?? [];

  return <div className={`workspace-page tweet-archive${compact ? " tweet-archive-compact" : ""}`}>
    <div className="page-heading">
      <h1 className="page-title">{t("archive.title")}</h1>
      <div className="page-actions">
        <div className="archive-layout" role="radiogroup" aria-label={t("archive.layout")}><RadioGroup name="archive-layout" type="button" buttonSize="middle" value={compact ? "compact" : "comfortable"} onChange={event => change({ view: event.target.value === "comfortable" ? "comfortable" : "", page: filters.get("page") ?? "" })} options={[{ value: "compact", label: <span className="archive-layout-option"><AlignJustify size={14} />{t("archive.compact")}</span> }, { value: "comfortable", label: <span className="archive-layout-option"><Rows3 size={14} />{t("archive.comfortable")}</span> }]} /></div>
        <Button type="tertiary" icon={<FolderPlus size={16} />} onClick={() => { setOrganizeLoaded(true); setOrganizeOpen(true); }}>{t("标签与合集")}</Button>
        <SimplePopover
          trigger={<Button type="tertiary" icon={<Download size={16} />}>{t("导出与订阅")}</Button>}
        >
          <div className="flex min-w-48 flex-col gap-1.5 text-xs">
            <a className="semi-button semi-button-borderless semi-button-tertiary justify-start" href={exportUrlFor("markdown")} download>{t("导出 Markdown (.md)")}</a>
            <a className="semi-button semi-button-borderless semi-button-tertiary justify-start" href={exportUrlFor("html")} download>{t("导出离线 HTML (.html)")}</a>
            <a className="semi-button semi-button-borderless semi-button-tertiary justify-start" href={exportUrlFor("json")} download>{t("导出 JSON (.json)")}</a>
            <div className="my-1 border-t border-line" />
            <Button theme="borderless" type="tertiary" icon={<Rss size={14} />} className="justify-start" onClick={() => void copyToClipboard(rssUrl, t("RSS 订阅地址"))}>
              {t("复制 RSS 订阅地址")}
            </Button>
          </div>
        </SimplePopover>
        <Button type="tertiary" icon={<RefreshCw size={16} />} loading={tweets.isFetching} disabled={tweets.isFetching} aria-busy={tweets.isFetching} onClick={() => { const requestIdentity = queryIdentity; void tweets.refetch().then(result => { if (result.data && queryIdentityRef.current === requestIdentity) setSnapshot({ key: requestIdentity, page: result.data }); }); }}>{t("刷新数据")}</Button>
      </div>
    </div>

    <div className="tweet-workspace-grid">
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
              <div className="toolbar-select"><label className="sr-only" htmlFor="archive-author">{t("archive.author")}</label><Input id="archive-author" list="archive-author-options" value={author} onChange={setAuthor} placeholder={t("所有用户")} showClear /><datalist id="archive-author-options">{authorOptions.map(option => <option key={option.value} value={option.value}>{option.label}</option>)}</datalist></div>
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

        {hasActiveFilters && <div className="archive-active-filters active-filter-tags">{(["id", "jobId", "author", "from", "to", "mediaType", "search", "retweets", "starred", "tagId", "collectionId"] as const).map(key => [key, key === "from" ? fromDate : key === "to" ? toDate : key === "retweets" ? retweets : key === "starred" ? (starredOnly ? t("已收藏") : "") : key === "tagId" ? (tagsList.find(item => String(item.id) === tagIdFilter)?.name ?? tagIdFilter) : key === "collectionId" ? (collectionsList.find(item => String(item.id) === collectionIdFilter)?.name ?? collectionIdFilter) : filters.get(key) ?? ""] as const).filter(([, value]) => Boolean(value)).map(([key, value]) => <Button size="small" type="tertiary" className="filter-chip" icon={<X size={12} />} iconPosition="right" key={key} aria-label={`${t("移除筛选")} ${value}`} onClick={() => { if (key === "search") setSearch(""); if (key === "author") setAuthor(""); change({ [key]: "" }); }}>{t(({ id: "推文 ID", jobId: "来源任务", author: "archive.author", from: "开始日期", to: "结束日期", mediaType: "archive.mediaType", search: "archive.search", retweets: "archive.retweetFilter", starred: "仅收藏", tagId: "标签", collectionId: "合集" } as Record<string, string>)[key])}: {value}</Button>)}<Button size="small" theme="borderless" type="tertiary" onClick={clearAllFilters}>{t("archive.clearFilters")}</Button></div>}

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
          <div className="tweet-timeline-header">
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
                  <div className="tweet-author-banner-handle">@{activeAuthorProfile.screenName}{page ? ` · ${t("archive.total", { count: page.pagination.total })}` : ""}</div>
                </div>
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
            )}
            <div className="tweet-timeline-tabs">
              <div className="toolbar-status archive-retweets" role="radiogroup" aria-label={t("archive.retweetFilter")}><RadioGroup name="archive-retweets" type="button" buttonSize="middle" value={retweets} onChange={event => change({ retweets: String(event.target.value) })} options={[{ value: "", label: t("archive.allTweets") }, { value: "exclude", label: t("archive.hideRetweets") }, { value: "only", label: t("archive.onlyRetweets") }]} /></div>
              {page && <span className="archive-result-count" aria-live="polite">{t("archive.total", { count: page.pagination.total })}</span>}
            </div>
          </div>

          {(tweets.isPlaceholderData || search !== debounced || author !== debouncedAuthor) && <div role="status" className="archive-query-status">{t("正在应用筛选...")}</div>}
          {newRecords > 0 && (
            <button
              type="button"
              className="archive-new-records-bar"
              onClick={() => { if (tweets.data) setSnapshot({ key: queryIdentity, page: tweets.data }); }}
            >
              <RefreshCw size={14} aria-hidden="true" />
              <span>{t("有 {{count}} 条新记录", { count: newRecords })}</span>
            </button>
          )}
          {tweets.isError && <div className="p-3"><Alert type="error" message={tweets.error.message} action={<Button onClick={() => void tweets.refetch()}>{t("重试")}</Button>} /></div>}
          {!page && tweets.isLoading && <div className="p-4"><ListSkeleton /></div>}
          {page?.items.length === 0 && <div className="p-6"><Empty description={hasActiveFilters ? t("没有匹配的推文") : t("archive.empty")}>{hasActiveFilters && <Button type="tertiary" onClick={clearAllFilters}>{t("archive.clearFilters")}</Button>}</Empty></div>}

          <div className="tweet-list">{pageItems.map((tweet, index) => {
            const prev = index > 0 ? pageItems[index - 1] : undefined;
            const next = index < pageItems.length - 1 ? pageItems[index + 1] : undefined;
            const connectTop = Boolean(prev && (tweet.replyToId === prev.id || prev.replyToId === tweet.id));
            const connectBottom = Boolean(next && (next.replyToId === tweet.id || tweet.replyToId === next.id));
            return (
              <TweetCard
                key={tweet.id}
                tweet={tweet}
                compact={compact}
                highlight={debounced}
                offlineThumbnails={offlineThumbnails}
                active={activeTweetId === tweet.id}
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
                retryPending={retry.isPending && retry.variables === tweet.id}
              />
            );
          })}</div>
        </div>

        {page && <Pagination page={page.pagination.page} pageSize={page.pagination.pageSize} total={page.pagination.total} onPageChange={value => change({ page: String(value) })} onPageSizeChange={value => change({ pageSize: String(value) })} />}
      </div>
    </div>

    {/* 归档详情抽屉（X 推文详情视图风格） */}
    <Drawer open={Boolean(detail)} onClose={() => setDetailId(null)} title={detail ? `@${detail.author?.screenName ?? ""}` : t("归档详情")} width="44rem">
      {detail && detailShown && detailDisplay && (
        <div className="tweet-detail-view space-y-4">
          <div className="tweet-detail-author-row">
            <TweetAvatar name={detailShown.author?.name} screenName={detailShown.author?.screenName} avatarUrl={detailShown.author?.avatarUrl} />
            <div className="min-w-0 flex-1">
              <div className="font-semibold text-fg truncate">{detailShown.author?.name || detailShown.author?.screenName}</div>
              <button
                type="button"
                className="tweet-author"
                onClick={() => {
                  handleFilterAuthor(detailShown.author?.screenName ?? "");
                  setDetailId(null);
                }}
              >
                @{detailShown.author?.screenName ?? ""}
              </button>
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
                <button
                  key={tg.id}
                  type="button"
                  className="tweet-tag-btn"
                  onClick={() => {
                    handleFilterTag(tg.id);
                    setDetailId(null);
                  }}
                >
                  <Tag size="sm">{tg.name}</Tag>
                </button>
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
                  <button
                    type="button"
                    className="tweet-detail-file"
                    key={record.id}
                    onClick={() => setPreview({ tweet: detail, index: Math.max(0, detail.downloads.findIndex(item => item.id === record.id)) })}
                  >
                    <FileText size={16} />
                    <span>{record.filePath.split(/[\\/]/).pop()}</span>
                    <ExternalLink size={14} />
                  </button>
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
            {detail.downloads[0] && <a href={`/gallery?q=${encodeURIComponent(detail.downloads[0].filePath.split(/[\\/]/).pop() || "")}`} className="semi-button semi-button-light semi-button-tertiary semi-button-size-default"><span>{t("定位媒体库")}</span></a>}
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

    {/* 删除推文确认弹窗 */}
    <Modal
      open={Boolean(deletingTweetId)}
      onClose={() => setDeletingTweetId(null)}
      title={t("删除归档推文")}
      footer={
        <div className="flex justify-end gap-2">
          <Button type="tertiary" onClick={() => setDeletingTweetId(null)}>{t("取消")}</Button>
          <Button
            theme="solid"
            type="danger"
            loading={deleteMutation.isPending}
            onClick={() => deletingTweetId && deleteMutation.mutate({ id: deletingTweetId, removeFiles: deleteLocalFiles })}
          >
            {t("确认删除")}
          </Button>
        </div>
      }
    >
      <div className="space-y-3 text-sm">
        <p>{t("确定删除推文 #{{value0}} 的归档记录？", { value0: deletingTweetId ?? "" })}</p>
        <Checkbox
          checked={deleteLocalFiles}
          onChange={setDeleteLocalFiles}
          label={t("同时删除不再被其他推文引用的本地磁盘媒体文件")}
        />
      </div>
    </Modal>

    <OrganizeManagerModal open={organizeOpen} onClose={() => setOrganizeOpen(false)} />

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
