import { t, useTranslation } from "../lib/i18n";
import { ClearIcon } from "../components/semi/clearIcon";
import "../styles/gallery.css";
import {
  ChevronLeft,
  ChevronRight,
  Columns3,
  Copy,
  Download,
  ExternalLink,
  HardDrive,
  Image as ImageIcon,
  Link,
  List,
  Search,
  Star,
  Rows3,
  Trash2,
  Users,
  X,
  Archive,
  CalendarDays,
  LayoutGrid,
} from "lucide-react";
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import Checkbox from "@douyinfe/semi-ui/lib/es/checkbox";
import Input from "@douyinfe/semi-ui/lib/es/input";
import InputNumber from "@douyinfe/semi-ui/lib/es/inputNumber";
import RadioGroup from "@douyinfe/semi-ui/lib/es/radio/radioGroup";
import Select from "@douyinfe/semi-ui/lib/es/select";
import Slider from "@douyinfe/semi-ui/lib/es/slider";
import {
  archivedMediaQueryRoot,
  batchDeleteDownloads,
  configQueryRoot,
  deleteDownload,
  exportMediaZip,
  formatBytes,
  getConfig,
  getLibraryDownloadsPage,
  getLibraryUsers,
  libraryDownloadsQueryRoot,
  libraryUsersQueryRoot,
  setDownloadStar,
  type AppConfig,
  type DownloadRecord,
} from "../lib/api";
import { tweetAuthorsQueryKey, tweetsFeedQueryRoot, tweetsQueryKey } from "../lib/archive";
import { copyToClipboard, formatDateTime, getErrorMessage, notifyError } from "../components/common/CommonUI";
import { isKeyboardOwnedTarget } from "../lib/keyboard";
import { handleSPALinkClick } from "../lib/navigation";
import { useDebouncedValue } from "../lib/useDebouncedValue";
import {
  defaultGalleryFilter,
  galleryPageSize,
  type GalleryRouteState,
  type GallerySort,
} from "../lib/useRouteState";
import { Alert, Empty, Skeleton } from "../components/semi/feedback";
import { IconButton } from "../components/semi/button";
import { MediaModal, Modal, SimplePopover, Tooltip } from "../components/semi/overlays";
import { Pagination } from "../components/semi/data";
import { Checkbox as ControlCheckbox } from "../components/semi/controls";
import { toast } from "../components/semi/toast";
import { ArchivedMediaTable } from "../components/archive/ArchivedMediaTable";
import {
  displayFileName,
  entryKey,
  fileURL,
  GalleryGridItem,
  sourceTweetURL,
  UserCard,
} from "../components/gallery/GalleryGridItem";
import { GalleryUserNav } from "../components/gallery/GalleryUserNav";
import { resolveSafeDownloadUrl } from "../components/tweets/mediaUrl";

const VIDEO_EXTENSIONS = [".mp4", ".mov", ".m4v", ".webm", ".ogv"];
const IMAGE_EXTENSIONS = [".jpg", ".jpeg", ".png", ".webp", ".avif"];
const usersOmittedByResponse = new WeakMap<object, boolean>();

const timelineDateFormatters = new Map<string, Intl.DateTimeFormat>();
function getTimelineDateFormatter(language: string) {
  let formatter = timelineDateFormatters.get(language);
  if (!formatter) {
    formatter = new Intl.DateTimeFormat(language, {
      timeZone: "UTC",
      year: "numeric",
      month: "short",
      day: "numeric",
    });
    timelineDateFormatters.set(language, formatter);
  }
  return formatter;
}

function persistCoverSize(value: number) {
  try {
    localStorage.setItem(GALLERY_COVER_SIZE_STORAGE_KEY, String(clampCoverSize(value)));
  } catch { /* Storage may be unavailable in private browsing. */ }
}

export interface GalleryPageProps {
  /** 受控筛选（App 从 URL 还原并写回）；不传时组件内部自管，便于单独测试。 */
  filter?: GalleryRouteState;
  onFilterChange?: (
    patch: Partial<GalleryRouteState>,
    options?: { replace?: boolean },
  ) => void;
}

/** 搜索与体积输入防抖：避免每敲一个字符就打一次服务端分页查询。 */
const GALLERY_SEARCH_DEBOUNCE_MS = 300;
/** 按账号卡片视图的每页条数：避免数千归档账号一次性渲染造成主线程卡顿。 */
const LIBRARY_USERS_PAGE_SIZE = 48;
/** 导出清单的 Blob URL 延迟释放，避免浏览器尚未开始读取下载流就被提前 revoke。 */
const OBJECT_URL_REVOKE_DELAY_MS = 60_000;
/** 批量下载逐个错峰触发，避免同一 tick 内连续触发数十次 <a>.click() 被浏览器限流丢弃。 */
const BATCH_DOWNLOAD_STAGGER_MS = 150;
/** 媒体卡片封面自定义宽度范围与默认值（像素），步进 8px 保证标准/紧凑档位精确命中。 */
const GALLERY_COVER_SIZE_STORAGE_KEY = "gallery-cover-size";
const GALLERY_COVER_SIZE_MIN = 120;
const GALLERY_COVER_SIZE_MAX = 480;
const GALLERY_COVER_SIZE_STEP = 8;
const GALLERY_COVER_SIZE_DEFAULT = 224;
const GALLERY_COVER_SIZE_COMPACT = 176;

function clampCoverSize(value: number) {
  if (!Number.isFinite(value)) return GALLERY_COVER_SIZE_DEFAULT;
  return Math.min(GALLERY_COVER_SIZE_MAX, Math.max(GALLERY_COVER_SIZE_MIN, Math.round(value)));
}

function readInitialCoverSize() {
  try {
    const stored = localStorage.getItem(GALLERY_COVER_SIZE_STORAGE_KEY);
    if (stored !== null && stored.trim() !== "") {
      const parsed = Number(stored);
      if (Number.isFinite(parsed)) return clampCoverSize(parsed);
    }
    return localStorage.getItem("gallery-density") === "compact"
      ? GALLERY_COVER_SIZE_COMPACT
      : GALLERY_COVER_SIZE_DEFAULT;
  } catch {
    return GALLERY_COVER_SIZE_DEFAULT;
  }
}

export function GalleryPage({ filter: controlledFilter, onFilterChange }: GalleryPageProps) {
  const { i18n } = useTranslation();
  const queryClient = useQueryClient();
  const [localFilter, setLocalFilter] = useState<GalleryRouteState>(defaultGalleryFilter);
  // 归档库支持媒体网格、媒体完整性表格和按账号卡片。
  const [viewMode, setViewMode] = useState<"media" | "users" | "archive">("media");
  const [usersPage, setUsersPage] = useState(1);
  const [usersSearch, setUsersSearch] = useState("");
  const [archiveSearch, setArchiveSearch] = useState("");
  const [archiveStatus, setArchiveStatus] = useState<"" | "missing" | "downloaded">("");
  const debouncedUsersSearch = useDebouncedValue(usersSearch, GALLERY_SEARCH_DEBOUNCE_MS);
  const [userNavSearch, setUserNavSearch] = useState("");
  const debouncedUserNavSearch = useDebouncedValue(userNavSearch, GALLERY_SEARCH_DEBOUNCE_MS);
  const [cachedUserOptions, setCachedUserOptions] = useState<{ value: string; label: string }[]>([]);
  const cachedUserOptionsRef = useRef<{ value: string; label: string }[]>([]);
  cachedUserOptionsRef.current = cachedUserOptions;
  const mountedRef = useRef(true);
  const zipExportSeqRef = useRef(0);
  const zipExportAbortRef = useRef<AbortController | null>(null);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      zipExportSeqRef.current += 1;
      zipExportAbortRef.current?.abort();
      zipExportAbortRef.current = null;
    };
  }, []);
  const filter = controlledFilter ?? localFilter;
  const configQuery = useQuery<AppConfig, Error, boolean>({
    queryKey: configQueryRoot,
    queryFn: ({ signal }) => getConfig(signal),
    enabled: false,
    select: (cfg) => Boolean(cfg?.offlineThumbnails),
  });
  const offlineThumbnails = configQuery.data ?? true;
  const [deleteTarget, setDeleteTarget] = useState<{ item: DownloadRecord } | { items: DownloadRecord[] } | null>(null);
  const [deleteLocalFiles, setDeleteLocalFiles] = useState(false);
  const [deleteTweetChoice, setDeleteTweetChoice] = useState("");
  const singleDeleteItem = deleteTarget && "item" in deleteTarget ? deleteTarget.item : null;
  const canDeleteSourceTweet = Boolean(singleDeleteItem && singleDeleteItem.id > 0 && singleDeleteItem.tweetId);
  const updateFilter = useCallback(
    (patch: Partial<GalleryRouteState>, options?: { replace?: boolean }) => {
      if (controlledFilter !== undefined) {
        onFilterChange?.(patch, options);
        return;
      }
      setLocalFilter((current) => ({ ...current, ...patch }));
    },
    [controlledFilter, onFilterChange],
  );

  const [previewId, setPreviewId] = useState<string | null>(null);
  const [previewZoomed, setPreviewZoomed] = useState(false);
  const [view, setView] = useState<"grid" | "list" | "masonry" | "timeline">(() => {
    try {
      const stored = localStorage.getItem("gallery-view");
      return stored === "list" || stored === "masonry" || stored === "timeline" ? stored : "grid";
    } catch { return "grid"; }
  });
  const [coverSize, setCoverSize] = useState<number>(readInitialCoverSize);
  const [thumbnailFit, setThumbnailFit] = useState<"contain" | "cover">(() => { try { return localStorage.getItem("gallery-thumbnail-fit") === "cover" ? "cover" : "contain"; } catch { return "contain"; } });
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const lastSelectedKeyRef = useRef<string | null>(null);
  const shiftSelectRef = useRef(false);
  useEffect(() => { setPreviewZoomed(false); }, [previewId]);
  useEffect(() => {
    try {
      localStorage.setItem("gallery-view", view);
    } catch { /* Storage may be unavailable in private browsing. */ }
  }, [view]);
  useEffect(() => {
    try {
      localStorage.setItem("gallery-thumbnail-fit", thumbnailFit);
    } catch { /* Storage may be unavailable in private browsing. */ }
  }, [thumbnailFit]);
  const mediaStreamStyle = useMemo(
    () => ({ "--gallery-cover-size": `${coverSize}px` }) as React.CSSProperties,
    [coverSize],
  );
  useEffect(() => { setSelected(new Set()); lastSelectedKeyRef.current = null; }, [filter.page, filter.kind, filter.user, filter.search, filter.sort, filter.from, filter.to, filter.minBytes, filter.maxBytes, filter.starred]);
  const pageSize = galleryPageSize;
  // 输入框本地缓冲：即时回显且避免每次按键都触发 history.replaceState 和父组件重渲染；
  // 300ms 防抖收敛后统一写回路由筛选与服务端查询。
  const [searchInput, setSearchInput] = useState(filter.search);
  const [minBytesInput, setMinBytesInput] = useState(filter.minBytes);
  const [maxBytesInput, setMaxBytesInput] = useState(filter.maxBytes);
  const lastSyncedInputsRef = useRef({
    search: filter.search,
    minBytes: filter.minBytes,
    maxBytes: filter.maxBytes,
  });
  const externalSearchChanged = filter.search !== lastSyncedInputsRef.current.search;
  const externalMinBytesChanged = filter.minBytes !== lastSyncedInputsRef.current.minBytes;
  const externalMaxBytesChanged = filter.maxBytes !== lastSyncedInputsRef.current.maxBytes;

  useEffect(() => {
    if (filter.search !== lastSyncedInputsRef.current.search) {
      lastSyncedInputsRef.current.search = filter.search;
      setSearchInput(filter.search);
    }
    if (filter.minBytes !== lastSyncedInputsRef.current.minBytes) {
      lastSyncedInputsRef.current.minBytes = filter.minBytes;
      setMinBytesInput(filter.minBytes);
    }
    if (filter.maxBytes !== lastSyncedInputsRef.current.maxBytes) {
      lastSyncedInputsRef.current.maxBytes = filter.maxBytes;
      setMaxBytesInput(filter.maxBytes);
    }
  }, [filter.search, filter.minBytes, filter.maxBytes]);

  const debouncedSearch = useDebouncedValue(searchInput, GALLERY_SEARCH_DEBOUNCE_MS);
  const debouncedMinBytes = useDebouncedValue(minBytesInput, GALLERY_SEARCH_DEBOUNCE_MS);
  const debouncedMaxBytes = useDebouncedValue(maxBytesInput, GALLERY_SEARCH_DEBOUNCE_MS);

  useEffect(() => {
    if (externalSearchChanged || externalMinBytesChanged || externalMaxBytesChanged) return;
    const patch: Partial<GalleryRouteState> = {};
    let changed = false;
    if (debouncedSearch === searchInput && debouncedSearch !== lastSyncedInputsRef.current.search) {
      lastSyncedInputsRef.current.search = debouncedSearch;
      patch.search = debouncedSearch;
      changed = true;
    }
    const bytesRangeInvalid =
      debouncedMinBytes !== "" &&
      debouncedMaxBytes !== "" &&
      Number(debouncedMinBytes) > Number(debouncedMaxBytes);
    if (!bytesRangeInvalid) {
      if (debouncedMinBytes === minBytesInput && debouncedMinBytes !== lastSyncedInputsRef.current.minBytes) {
        lastSyncedInputsRef.current.minBytes = debouncedMinBytes;
        patch.minBytes = debouncedMinBytes;
        changed = true;
      }
      if (debouncedMaxBytes === maxBytesInput && debouncedMaxBytes !== lastSyncedInputsRef.current.maxBytes) {
        lastSyncedInputsRef.current.maxBytes = debouncedMaxBytes;
        patch.maxBytes = debouncedMaxBytes;
        changed = true;
      }
    }
    if (changed) {
      updateFilter({ ...patch, page: 1 }, { replace: true });
    }
  }, [
    externalSearchChanged,
    externalMinBytesChanged,
    externalMaxBytesChanged,
    debouncedSearch,
    searchInput,
    debouncedMinBytes,
    minBytesInput,
    debouncedMaxBytes,
    maxBytesInput,
    updateFilter,
  ]);

  const effectiveMinBytes = externalMinBytesChanged ? filter.minBytes : minBytesInput;
  const effectiveMaxBytes = externalMaxBytesChanged ? filter.maxBytes : maxBytesInput;
  const rangeError = filter.from && filter.to && filter.from > filter.to
    ? t("开始日期不能晚于结束日期")
    : effectiveMinBytes !== "" && effectiveMaxBytes !== "" && Number(effectiveMinBytes) > Number(effectiveMaxBytes)
      ? t("最小体积不能大于最大体积") : "";
  const filtersPendingDebounce =
    debouncedSearch !== searchInput ||
    debouncedMinBytes !== minBytesInput ||
    debouncedMaxBytes !== maxBytesInput ||
    (!rangeError && (
      searchInput !== filter.search ||
      minBytesInput !== filter.minBytes ||
      maxBytesInput !== filter.maxBytes
    )) ||
    externalSearchChanged ||
    externalMinBytesChanged ||
    externalMaxBytesChanged;

  // 只有切到「按账号」时才拉分页聚合数据，避免每次进归档库或展开数千张卡片卡顿。
  const trimmedUsersSearch = debouncedUsersSearch.trim();
  const usersQuery = useQuery({
    queryKey: [...libraryUsersQueryRoot, { page: usersPage, pageSize: LIBRARY_USERS_PAGE_SIZE, search: trimmedUsersSearch }],
    queryFn: ({ signal }) =>
      getLibraryUsers({
        page: usersPage,
        pageSize: LIBRARY_USERS_PAGE_SIZE,
        search: trimmedUsersSearch || undefined,
        signal,
      }),
    placeholderData: keepPreviousData,
    enabled: viewMode === "users",
    staleTime: 30_000,
  });
  const normalizedUserNavSearch = userNavSearch.trim().replace(/^@/, "");
  const normalizedDebouncedUserNavSearch = debouncedUserNavSearch.trim().replace(/^@/, "");
  const userNavQuery = useQuery({
    queryKey: [...libraryUsersQueryRoot, "nav", { search: normalizedDebouncedUserNavSearch }],
    queryFn: ({ signal }) =>
      getLibraryUsers({
        page: 1,
        pageSize: 100,
        search: normalizedDebouncedUserNavSearch,
        signal,
      }),
    enabled: normalizedDebouncedUserNavSearch.length > 0,
    staleTime: 30_000,
  });

  const isDefaultUnfilteredFirstPage =
    filter.page === 1 &&
    filter.kind === "all" &&
    filter.user === "all" &&
    filter.search === "" &&
    filter.sort === "published_desc" &&
    filter.from === "" &&
    filter.to === "" &&
    filter.minBytes === "" &&
    filter.maxBytes === "" &&
    !filter.starred;
  const [initialLibraryItems, setInitialLibraryItems] = useState<DownloadRecord[]>();

  const libraryQuery = useQuery({
    queryKey: [
      ...libraryDownloadsQueryRoot,
      {
        page: filter.page,
        kind: filter.kind,
        user: filter.user,
        search: filter.search,
        sort: filter.sort,
        from: filter.from,
        to: filter.to,
        minBytes: filter.minBytes,
        maxBytes: filter.maxBytes,
        starred: filter.starred ?? "",
      },
    ],
    queryFn: async ({ signal, queryKey }) => {
      const omitUsers = cachedUserOptionsRef.current.length > 0 && !isDefaultUnfilteredFirstPage;
      const options = {
        page: filter.page,
        pageSize,
        kind: filter.kind,
        user: filter.user,
        search: filter.search,
        sort: filter.sort,
        from: filter.from,
        to: filter.to,
        minBytes: filter.minBytes,
        maxBytes: filter.maxBytes,
        starred: filter.starred || undefined,
        omitUsers,
      };
      if (viewMode === "media" && isDefaultUnfilteredFirstPage && !queryClient.getQueryData(queryKey)) {
        // 保留完整查询的缓存契约，临时列表只在完整首页加载期间显示。
        const initial = await getLibraryDownloadsPage({ ...options, initial: true }, signal);
        if (!initial.partial) {
          usersOmittedByResponse.set(initial, omitUsers);
          return initial;
        }
        signal.throwIfAborted();
        setInitialLibraryItems(initial.items);
      }
      const result = await getLibraryDownloadsPage(options, signal);
      usersOmittedByResponse.set(result, omitUsers);
      return result;
    },
    // 翻页/切筛选时保留上一页内容，避免整块骨架闪烁与分页条消失。
    placeholderData: keepPreviousData,
    enabled: viewMode === "media" && !rangeError,
    staleTime: 10 * 60_000,
    gcTime: 30 * 60_000,
    refetchOnWindowFocus: false,
  });
  const showingInitialPage = libraryQuery.isLoading && isDefaultUnfilteredFirstPage && Boolean(initialLibraryItems?.length);
  useEffect(() => {
    if (!libraryQuery.isLoading || !isDefaultUnfilteredFirstPage) setInitialLibraryItems(undefined);
  }, [libraryQuery.isLoading, isDefaultUnfilteredFirstPage]);

  useEffect(() => {
    const data = libraryQuery.data;
    if (!data) return;
    if (usersOmittedByResponse.get(data) === true) return;
    const incomingUsers = data.users ?? [];
    cachedUserOptionsRef.current = incomingUsers;
    setCachedUserOptions(incomingUsers);
  }, [libraryQuery.data]);

  const allDownloads = libraryQuery.data?.items ?? (showingInitialPage ? initialLibraryItems : undefined) ?? [];

  const indexedDownloads = useMemo(() => {
    const seen = new Set<string>();
    const items: { item: DownloadRecord; isVideo: boolean; isImage: boolean; isGif: boolean }[] = [];
    for (const item of allDownloads) {
      const key = item.filePath || `record:${item.id}`;
      if (seen.has(key)) continue;
      seen.add(key);
      const lower = item.filePath.toLowerCase().split("?")[0];
      items.push({
        item,
        isVideo: VIDEO_EXTENSIONS.some((ext) => lower.endsWith(ext)),
        isImage: IMAGE_EXTENSIONS.some((ext) => lower.endsWith(ext)),
        isGif: lower.endsWith(".gif"),
      });
    }
    return items;
  }, [allDownloads]);

  const categoryCounts = libraryQuery.data?.counts ?? { all: 0, images: 0, videos: 0, gifs: 0 };
  const responseOmittedUsers = libraryQuery.data ? usersOmittedByResponse.get(libraryQuery.data) === true : true;
  const userOptions = responseOmittedUsers ? cachedUserOptions : (libraryQuery.data?.users ?? []);
  const [userLimit, setUserLimit] = useState(100);
  const userNavOptions = useMemo(
    () => userOptions.filter((option) => option.value && option.value !== "all"),
    [userOptions],
  );
  const localUserNavMatches = useMemo(() => {
    if (!normalizedUserNavSearch) return userNavOptions;
    const needle = normalizedUserNavSearch.toLowerCase();
    return userNavOptions.filter(
      (option) =>
        option.value.toLowerCase().includes(needle) ||
        option.label.toLowerCase().includes(needle),
    );
  }, [normalizedUserNavSearch, userNavOptions]);
  const serverUserNavOptions = useMemo<{ value: string; label: string }[]>(
    () =>
      (userNavQuery.data?.items ?? []).map((item) => ({
        value: item.screenName,
        label: item.displayName ? `${item.displayName} (@${item.screenName})` : `@${item.screenName}`,
      })),
    [userNavQuery.data],
  );
  const userNavDisplayOptions =
    normalizedUserNavSearch
      ? normalizedUserNavSearch === normalizedDebouncedUserNavSearch && userNavQuery.data
        ? serverUserNavOptions
        : localUserNavMatches
      : userNavOptions;
  const userNavSearchPending =
    userNavSearch !== debouncedUserNavSearch ||
    (normalizedUserNavSearch.length > 0 && userNavQuery.isFetching);
  const userNavCount =
    normalizedUserNavSearch &&
    normalizedUserNavSearch === normalizedDebouncedUserNavSearch &&
    userNavQuery.data
      ? userNavQuery.data.pagination?.total ?? userNavDisplayOptions.length
      : userNavDisplayOptions.length;
  const totalEntries = libraryQuery.data?.pagination.total ?? 0;
  const totalPages = Math.max(
    1,
    libraryQuery.data?.pagination.totalPages ?? Math.ceil(totalEntries / pageSize),
  );
  const usersItems = usersQuery.data?.items ?? [];
  const usersTotal = usersQuery.data?.pagination?.total ?? usersItems.length;
  const usersTotalPages = Math.max(
    1,
    usersQuery.data?.pagination?.totalPages ?? Math.ceil(usersTotal / LIBRARY_USERS_PAGE_SIZE),
  );
  useEffect(() => {
    if (!usersQuery.data || usersQuery.isPlaceholderData || usersSearch !== debouncedUsersSearch) return;
    if (usersPage > usersTotalPages) {
      setUsersPage(usersTotalPages);
    }
  }, [usersQuery.data, usersQuery.isPlaceholderData, usersSearch, debouncedUsersSearch, usersPage, usersTotalPages]);

  // 数据变少（删除/筛选后总数下降）时把页码收敛到最后一页，避免停在空页。
  useEffect(() => {
    if (!libraryQuery.data || libraryQuery.isPlaceholderData || filtersPendingDebounce) return;
    if (filter.page > totalPages) {
      updateFilter({ page: totalPages }, { replace: true });
    }
  }, [libraryQuery.data, libraryQuery.isPlaceholderData, filtersPendingDebounce, filter.page, totalPages, updateFilter]);

  const visibleEntries = indexedDownloads;
  const selectedEntries = useMemo(
    () => visibleEntries.filter(({ item }) => selected.has(entryKey(item))),
    [selected, visibleEntries],
  );
  const selectionDisabled = showingInitialPage || libraryQuery.isPlaceholderData || Boolean(rangeError) || filtersPendingDebounce;
  const hasActiveFilter =
    filter.kind !== "all" || filter.user !== "all" || searchInput.trim() !== "" ||
    filter.from !== "" || filter.to !== "" || minBytesInput !== "" || maxBytesInput !== "" ||
    Boolean(filter.starred);

  const starMutation = useMutation({
    mutationFn: ({ id, starred }: { id: number; starred: boolean }) => setDownloadStar(id, starred),
    onSuccess: () => { void queryClient.invalidateQueries({ queryKey: libraryDownloadsQueryRoot }); },
    onError: notifyError(t("操作失败")),
  });

  const deleteMutation = useMutation({
    mutationFn: ({ target, removeFiles, removeTweet }: {
      target: NonNullable<typeof deleteTarget>;
      removeFiles: boolean;
      removeTweet: boolean;
    }) => {
      if ("item" in target && target.item.id > 0) {
        return deleteDownload(target.item.id, removeFiles, removeTweet);
      }
      const items = "items" in target ? target.items : [target.item];
      const ids = items.filter(item => item.id > 0).map(item => item.id);
      const orphanPaths = items.filter(item => item.id === 0).map(item => item.filePath);
      return batchDeleteDownloads(ids, removeFiles, { orphanPaths });
    },
    onSuccess: (res) => {
      setDeleteTarget(null);
      setDeleteLocalFiles(false);
      setSelected(new Set());
      setPendingPreviewEdge(null);
      setPreviewId(null);
      cachedUserOptionsRef.current = [];
      setCachedUserOptions([]);
      void queryClient.invalidateQueries({ queryKey: libraryDownloadsQueryRoot });
      void queryClient.invalidateQueries({ queryKey: libraryUsersQueryRoot });
      void queryClient.invalidateQueries({ queryKey: archivedMediaQueryRoot });
      if (res.deletedRecords > 0) {
        void queryClient.invalidateQueries({ queryKey: tweetsQueryKey });
        void queryClient.invalidateQueries({ queryKey: ["tweet-thread"] });
        if (res.deletedTweetId) {
          void queryClient.resetQueries({ queryKey: tweetsFeedQueryRoot });
          void queryClient.invalidateQueries({ queryKey: tweetAuthorsQueryKey });
        } else {
          void queryClient.invalidateQueries({ queryKey: tweetsFeedQueryRoot });
        }
      }
      const description = [
        res.deletedTweetId ? t("推文已删除") : "",
        res.deletedFiles > 0 ? t("已删除 {{value0}} 个本地文件", { value0: res.deletedFiles }) : "",
      ].filter(Boolean).join(" · ") || undefined;
      if (res.skippedFiles > 0) {
        toast.warning({ message: t("有 {{value0}} 个本地文件未删除", { value0: res.skippedFiles }), description });
      } else {
        toast.success({ message: t("已从媒体库移除所选媒体"), description });
      }
    },
    onError: notifyError(t("删除失败")),
  });

  const zipExportMutation = useMutation({
    mutationFn: async () => {
      const ids = selectedEntries.map(({ item }) => item.id).filter((id) => id > 0);
      if (ids.length === 0) throw new Error(t("所选文件尚未登记，无法打包"));
      const skippedCount = selectedEntries.length - ids.length;
      zipExportAbortRef.current?.abort();
      const controller = new AbortController();
      zipExportAbortRef.current = controller;
      const seq = ++zipExportSeqRef.current;
      try {
        const blob = await exportMediaZip({ ids }, controller.signal);
        return { blob, seq, skippedCount };
      } finally {
        if (zipExportAbortRef.current === controller) {
          zipExportAbortRef.current = null;
        }
      }
    },
    onSuccess: ({ blob, seq, skippedCount }) => {
      if (!mountedRef.current || seq !== zipExportSeqRef.current) return;
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement("a");
      anchor.href = url;
      anchor.download = `open-xdownload-media-${new Date().toISOString().slice(0, 10)}.zip`;
      document.body.appendChild(anchor);
      anchor.click();
      anchor.remove();
      window.setTimeout(() => URL.revokeObjectURL(url), OBJECT_URL_REVOKE_DELAY_MS);
      if (skippedCount > 0) {
        toast.warning({
          message: t("已忽略 {{value0}} 个未登记文件，其余文件已开始打包下载", { value0: skippedCount }),
        });
      }
    },
    onError: (error) => {
      if (
        !mountedRef.current ||
        (error instanceof Error && error.name === "AbortError") ||
        (typeof DOMException !== "undefined" && error instanceof DOMException && error.name === "AbortError")
      ) {
        return;
      }
      notifyError(t("打包下载失败"))(error);
    },
  });

  const handleToggleDownloadStar = useCallback((item: DownloadRecord) => {
    if (item.id <= 0) return;
    starMutation.mutate({ id: item.id, starred: !item.starred });
  }, [starMutation.mutate]);

  const handleRequestDeleteDownload = useCallback((item: DownloadRecord) => {
    setDeleteLocalFiles(false);
    setDeleteTweetChoice("");
    setDeleteTarget({ item });
  }, []);

  const downloadTimersRef = useRef<number[]>([]);
  useEffect(() => () => {
    downloadTimersRef.current.forEach((timerId) => window.clearTimeout(timerId));
    downloadTimersRef.current = [];
  }, []);

  const downloadSelected = useCallback(() => {
    downloadTimersRef.current.forEach((timerId) => window.clearTimeout(timerId));
    downloadTimersRef.current = [];
    const downloadable = selectedEntries
      .map(({ item }) => ({ item, url: fileURL(item) }))
      .filter((entry) => Boolean(entry.url));
    const triggerDownload = (item: DownloadRecord, url: string) => {
      const anchor = document.createElement("a");
      anchor.href = url;
      anchor.download = displayFileName(item);
      anchor.rel = "noreferrer";
      document.body.appendChild(anchor);
      anchor.click();
      anchor.remove();
    };
    downloadable.forEach(({ item, url }, index) => {
      if (index === 0) {
        triggerDownload(item, url);
        return;
      }
      const timerId = window.setTimeout(() => {
        downloadTimersRef.current = downloadTimersRef.current.filter((id) => id !== timerId);
        triggerDownload(item, url);
      }, index * BATCH_DOWNLOAD_STAGGER_MS);
      downloadTimersRef.current.push(timerId);
    });
  }, [selectedEntries]);

  const exportSelected = useCallback(() => {
    const payload = selectedEntries.map(({ item }) => ({
      id: item.id,
      filePath: item.filePath,
      fileUrl: fileURL(item),
      mediaUrl: item.mediaUrl,
      tweetId: item.tweetId,
      createdAt: item.createdAt,
    }));
    const url = URL.createObjectURL(new Blob([JSON.stringify(payload, null, 2)], { type: "application/json" }));
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = `open-xdownload-media-${new Date().toISOString().slice(0, 10)}.json`;
    document.body.appendChild(anchor);
    anchor.click();
    anchor.remove();
    window.setTimeout(() => URL.revokeObjectURL(url), OBJECT_URL_REVOKE_DELAY_MS);
  }, [selectedEntries]);

  // 跨页切图：走到当前页边界时翻一页，等新页数据落地后再把灯箱定位到首/末项。
  const [pendingPreviewEdge, setPendingPreviewEdge] = useState<"first" | "last" | null>(null);
  const lastPreviewEntryRef = useRef<(typeof visibleEntries)[number] | undefined>(undefined);

  const previewIndex = useMemo(() => {
    if (previewId === null) return -1;
    const direct = visibleEntries.findIndex((entry) => entryKey(entry.item) === previewId);
    if (direct >= 0) return direct;
    // 新页刚落地但 effect 尚未提交新 previewId 时，渲染期直接解析首/末项，避免灯箱闪烁卸载。
    if (pendingPreviewEdge && !libraryQuery.isError && !libraryQuery.isPlaceholderData && visibleEntries.length > 0) {
      return pendingPreviewEdge === "first" ? 0 : visibleEntries.length - 1;
    }
    return -1;
  }, [previewId, visibleEntries, pendingPreviewEdge, libraryQuery.isError, libraryQuery.isPlaceholderData]);

  const previewEntry =
    previewIndex >= 0
      ? visibleEntries[previewIndex]
      : pendingPreviewEdge && !libraryQuery.isError
        ? lastPreviewEntryRef.current
        : undefined;

  useEffect(() => {
    if (previewIndex >= 0) {
      lastPreviewEntryRef.current = visibleEntries[previewIndex];
    } else if (previewId === null || libraryQuery.isError) {
      lastPreviewEntryRef.current = undefined;
    }
  }, [previewIndex, visibleEntries, previewId, libraryQuery.isError]);

  const openPreview = useCallback((nextId: string) => setPreviewId(nextId), []);
  const openUserMedia = useCallback((screenName: string) => {
    setViewMode("media");
    updateFilter({ user: screenName, page: 1 });
  }, [updateFilter]);
  const handleLoadMoreUsers = useCallback(() => setUserLimit((limit) => limit + 100), []);
  const handleViewAccounts = useCallback(() => {
    if (normalizedUserNavSearch) setUsersSearch(normalizedUserNavSearch);
    setUsersPage(1);
    setViewMode("users");
  }, [normalizedUserNavSearch]);
  const handleShiftCapture = useCallback((shiftKey: boolean) => {
    shiftSelectRef.current = shiftKey;
  }, []);
  const visibleEntriesRef = useRef(visibleEntries);
  visibleEntriesRef.current = visibleEntries;
  const handleToggleSelectEntry = useCallback((key: string, index: number, checked: boolean, nativeShiftKey: boolean) => {
    const useRange = nativeShiftKey || shiftSelectRef.current;
    shiftSelectRef.current = false;
    setSelected((current) => {
      const next = new Set(current);
      const entries = visibleEntriesRef.current;
      const anchorKey = lastSelectedKeyRef.current;
      const anchorIndex = useRange && anchorKey
        ? entries.findIndex((entry) => entryKey(entry.item) === anchorKey)
        : -1;
      if (anchorIndex >= 0) {
        const [start, end] = anchorIndex < index ? [anchorIndex, index] : [index, anchorIndex];
        for (let i = start; i <= end; i += 1) {
          const rangeKey = entryKey(entries[i].item);
          if (checked) next.add(rangeKey);
          else next.delete(rangeKey);
        }
      } else if (checked) {
        next.add(key);
      } else {
        next.delete(key);
      }
      return next;
    });
    lastSelectedKeyRef.current = key;
  }, []);

  const stepPreview = useCallback(
    (delta: number) => {
      if (visibleEntries.length === 0 || previewIndex === -1 || pendingPreviewEdge || libraryQuery.isPlaceholderData) return;
      const nextIndex = previewIndex + delta;
      if (nextIndex >= visibleEntries.length) {
        if (filter.page < totalPages) {
          setPendingPreviewEdge("first");
          updateFilter({ page: filter.page + 1 });
        }
        return;
      }
      if (nextIndex < 0) {
        if (filter.page > 1) {
          setPendingPreviewEdge("last");
          updateFilter({ page: filter.page - 1 });
        }
        return;
      }
      setPreviewId(entryKey(visibleEntries[nextIndex].item));
    },
    [filter.page, previewIndex, totalPages, updateFilter, visibleEntries, pendingPreviewEdge, libraryQuery.isPlaceholderData],
  );

  useEffect(() => {
    if (!pendingPreviewEdge) return;
    if (libraryQuery.isError) {
      setPendingPreviewEdge(null);
      return;
    }
    if (!libraryQuery.data || libraryQuery.isPlaceholderData) return;
    if (visibleEntries.length === 0) {
      setPendingPreviewEdge(null);
      return;
    }
    const target =
      pendingPreviewEdge === "first"
        ? visibleEntries[0]
        : visibleEntries[visibleEntries.length - 1];
    setPreviewId(entryKey(target.item));
    setPendingPreviewEdge(null);
  }, [pendingPreviewEdge, libraryQuery.data, libraryQuery.isPlaceholderData, libraryQuery.isError, visibleEntries]);

  useEffect(() => {
    if (deleteTarget) return;
    // 正在跨页续开时不要因为"当前页找不到旧 previewId"就关掉灯箱。
    if (previewId !== null && previewIndex === -1 && !pendingPreviewEdge) {
      setPreviewId(null);
      return;
    }
    if (previewIndex === -1) return;
    const handleKeyDown = (event: KeyboardEvent) => {
      if (isKeyboardOwnedTarget(event.target)) return;
      if (event.key === "ArrowLeft" || event.key === "ArrowRight") {
        event.preventDefault();
        stepPreview(event.key === "ArrowRight" ? 1 : -1);
      }
    };
    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  }, [deleteTarget, pendingPreviewEdge, previewId, previewIndex, stepPreview]);

  const goToPage = useCallback(
    (nextPage: number) => {
      setPendingPreviewEdge(null);
      setPreviewId(null);
      updateFilter({ page: Math.min(Math.max(1, nextPage), totalPages) });
    },
    [totalPages, updateFilter],
  );

  const timelineDate = useMemo(
    () => (view === "timeline" ? getTimelineDateFormatter(i18n.language) : null),
    [view, i18n.language],
  );

  const clearAllFilters = useCallback(() => {
    lastSyncedInputsRef.current = { search: "", minBytes: "", maxBytes: "" };
    setSearchInput("");
    setMinBytesInput("");
    setMaxBytesInput("");
    updateFilter({ kind: "all", user: "all", search: "", from: "", to: "", minBytes: "", maxBytes: "", ...(filter.starred ? { starred: "" } : {}), page: 1 });
  }, [filter.starred, updateFilter]);

  return (
    <div className="workspace-page gallery-page">
      <div className="page-toolbar gallery-toolbar gallery-top-toolbar">
        <div className="toolbar-row gallery-heading">
          <div className="gallery-heading-primary" role="radiogroup" aria-label={t("浏览方式")}>
            <RadioGroup
              name="gallery-scope"
              type="button"
              buttonSize="middle"
              className="gallery-scope-switch"
              value={viewMode}
              onChange={(event) => setViewMode(String(event.target.value) as "media" | "users" | "archive")}
              options={[
                { label: t("媒体"), value: "media" },
                { label: t("媒体完整性"), value: "archive" },
                { label: t("按账号"), value: "users" },
              ]}
            />
          </div>
          {viewMode === "media" && (
            <div className="page-actions gallery-heading-actions">
              <div role="radiogroup" aria-label={t("媒体视图")}>
                <RadioGroup name="gallery-view" type="button" buttonSize="middle" className="gallery-view-switch" value={view} onChange={event => setView(event.target.value as typeof view)} options={[{ value: "grid", label: <span title={t("网格视图")} aria-label={t("网格视图")}><LayoutGrid size={16} /></span> }, { value: "masonry", label: <span title={t("瀑布流视图")} aria-label={t("瀑布流视图")}><Columns3 size={16} /></span> }, { value: "timeline", label: <span title={t("时间线视图")} aria-label={t("时间线视图")}><Rows3 size={16} /></span> }, { value: "list", label: <span title={t("列表视图")} aria-label={t("列表视图")}><List size={16} /></span> }]} />
              </div>
              <div className="gallery-cover-size-control" title={t("封面大小")}>
                <ImageIcon size={14} className="gallery-cover-size-icon shrink-0 text-fg-muted" aria-hidden="true" />
                <Slider
                  className="gallery-cover-size-slider"
                  min={GALLERY_COVER_SIZE_MIN}
                  max={GALLERY_COVER_SIZE_MAX}
                  step={GALLERY_COVER_SIZE_STEP}
                  value={coverSize}
                  tipFormatter={(value) => `${value}px`}
                  getAriaValueText={(value) => `${value}px`}
                  aria-label={t("封面大小")}
                  onChange={(value) => {
                    if (typeof value === "number" && Number.isFinite(value)) {
                      setCoverSize(clampCoverSize(value));
                    }
                  }}
                  onAfterChange={(value) => {
                    if (typeof value === "number" && Number.isFinite(value)) {
                      persistCoverSize(value);
                    }
                  }}
                />
                {coverSize !== GALLERY_COVER_SIZE_DEFAULT ? (
                  <Tooltip title={t("恢复默认封面大小")}>
                    <button
                      type="button"
                      className="gallery-cover-size-value gallery-cover-size-reset tabular-nums"
                      onClick={() => {
                        setCoverSize(GALLERY_COVER_SIZE_DEFAULT);
                        persistCoverSize(GALLERY_COVER_SIZE_DEFAULT);
                      }}
                      aria-label={t("恢复默认封面大小")}
                    >
                      {coverSize}px
                    </button>
                  </Tooltip>
                ) : (
                  <span className="gallery-cover-size-value tabular-nums">{coverSize}px</span>
                )}
              </div>
              {(view === "grid" || view === "masonry") && <><label id="gallery-fit-label" className="sr-only">{t("缩略图显示方式")}</label><Select className="gallery-fit-select" value={thumbnailFit} aria-labelledby="gallery-fit-label" onChange={value => setThumbnailFit(value as "contain" | "cover")} optionList={[{ value: "contain", label: t("完整显示") }, { value: "cover", label: t("填充裁剪") }]} /></>}
            </div>
          )}
        </div>
        {viewMode === "media" && <div className="gallery-toolbar-media-controls">
        <div className="toolbar-status" role="radiogroup" aria-label={t("类型")}>
          <RadioGroup
            name="gallery-kind"
            type="button"
            buttonSize="middle"
            value={filter.kind}
            onChange={(event) => updateFilter({ kind: String(event.target.value), page: 1 })}
            options={[
              { label: showingInitialPage ? t("全部") : t("全部 ({{value0}})", { value0: categoryCounts.all }), value: "all" },
              { label: showingInitialPage ? t("图片") : t("图片 ({{value0}})", { value0: categoryCounts.images }), value: "images" },
              { label: showingInitialPage ? t("视频") : t("视频 ({{value0}})", { value0: categoryCounts.videos }), value: "videos" },
              { label: showingInitialPage ? t("动图") : t("动图 ({{value0}})", { value0: categoryCounts.gifs }), value: "gifs" },
            ]}
          />
        </div>

        <div className="toolbar-filters">
          <Input
            prefix={<Search size={16} />}
            aria-label={t("搜索文件名、推文 ID...")}
            placeholder={t("搜索文件名、推文 ID...")}
            value={searchInput}
            onChange={setSearchInput}
            showClear
            clearIcon={<ClearIcon />}
            className="toolbar-search"
          />

          <label id="gallery-sort-label" className="sr-only">{t("排序顺序")}</label>
          <Select
            aria-labelledby="gallery-sort-label"
            value={filter.sort}
            onChange={value => updateFilter({ sort: value as GallerySort, page: 1 })}
            className="toolbar-select gallery-sort"
            optionList={[
              { value: "published_desc", label: t("最新发布优先") },
              { value: "published_asc", label: t("最早发布优先") },
              { value: "date_desc", label: t("最新归档优先") },
              { value: "date_asc", label: t("最早归档优先") },
              { value: "size_desc", label: t("体积从大到小") },
              { value: "size_asc", label: t("体积从小到大") },
            ]}
          />
        <div className="toolbar-options">
        <Tooltip title={t("仅显示已收藏")}>
          <Button
            icon={<Star size={16} fill={filter.starred === "1" ? "currentColor" : "none"} />}
            theme="light"
            type={filter.starred === "1" ? "warning" : "tertiary"}
            aria-label={t("仅显示已收藏")}
            aria-pressed={filter.starred === "1"}
            onClick={() => updateFilter({ starred: filter.starred === "1" ? "" : "1", page: 1 })}
          />
        </Tooltip>
        <SimplePopover trigger={<Button
          icon={<CalendarDays size={16} />}
          theme="light"
          type={filter.from || filter.to ? "primary" : "tertiary"}
          aria-label={t("归档日期（UTC）")}
          aria-pressed={Boolean(filter.from || filter.to)}
          title={`${t("归档日期（UTC）")}: ${filter.from || t("不限")} ~ ${filter.to || t("不限")}`}
        />}>
        <div className="toolbar-field gallery-range-panel">
          <label id="gallery-date-label">{t("归档日期（UTC）")}</label>
          <div className="gallery-range-inputs" role="group" aria-labelledby="gallery-date-label">
            <Input type="date" aria-label={t("开始日期")} value={filter.from} max={filter.to || undefined} onChange={value => updateFilter({ from: value, page: 1 })} showClear clearIcon={<ClearIcon label={t("清空开始日期")} />} />
            <span className="text-fg-subtle">~</span>
            <Input type="date" aria-label={t("结束日期")} value={filter.to} min={filter.from || undefined} onChange={value => updateFilter({ to: value, page: 1 })} showClear clearIcon={<ClearIcon label={t("清空结束日期")} />} />
          </div>
        </div>
        </SimplePopover>
        <SimplePopover trigger={<Button
          icon={<HardDrive size={16} />}
          theme="light"
          type={minBytesInput !== "" || maxBytesInput !== "" ? "primary" : "tertiary"}
          aria-label={t("文件体积（MiB）")}
          aria-pressed={minBytesInput !== "" || maxBytesInput !== ""}
          title={`${t("文件体积（MiB）")}: ${minBytesInput === "" ? t("不限") : formatBytes(Number(minBytesInput))} ~ ${maxBytesInput === "" ? t("不限") : formatBytes(Number(maxBytesInput))}`}
        />}>
        <div className="toolbar-field gallery-range-panel">
          <label id="gallery-size-label">{t("文件体积（MiB）")}</label>
          <div className="gallery-range-inputs" role="group" aria-labelledby="gallery-size-label">
            {(["minBytes", "maxBytes"] as const).map((key, index) => {
              const rawValue = key === "minBytes" ? minBytesInput : maxBytesInput;
              const setRawValue = key === "minBytes" ? setMinBytesInput : setMaxBytesInput;
              return <React.Fragment key={key}>
                {index > 0 && <span className="text-fg-subtle">~</span>}
                <InputNumber
                  aria-label={t(index === 0 ? "最小体积" : "最大体积")}
                  placeholder={t("不限")}
                  min={0} max={Number.MAX_SAFE_INTEGER / 1048576}
                  value={rawValue === "" ? "" : Number((Number(rawValue) / 1048576).toFixed(6))}
                  onChange={value => {
                    if (value !== "" && (!Number.isFinite(Number(value)) || Number(value) < 0)) return;
                    setRawValue(value === "" ? "" : String(Math.round(Number(value) * 1048576)));
                  }}
                />
              </React.Fragment>;
            })}
          </div>
        </div>
        </SimplePopover>
        {hasActiveFilter && <Tooltip title={t("清除筛选")}><Button theme="borderless" type="tertiary" icon={<X size={16} />} aria-label={t("清除筛选")} onClick={clearAllFilters} /></Tooltip>}
        </div>
        </div>
        </div>}
        {viewMode === "users" && (
          <div className="gallery-users-toolbar">
            <div className="toolbar-filters">
              <Input
                  prefix={<Search size={16} />}
                  aria-label={t("搜索账号或昵称...")}
                  placeholder={t("搜索账号或昵称...")}
                  value={usersSearch}
                  onChange={(value) => {
                    setUsersSearch(value);
                    setUsersPage(1);
                  }}
                  showClear
                  clearIcon={<ClearIcon />}
                  className="toolbar-search"
                />
              <span className="gallery-users-count text-xs text-fg-muted" aria-live="polite">
                {t("共 {{value0}} 个账号", { value0: usersTotal })}
              </span>
            </div>
          </div>
        )}
        {viewMode === "archive" && (
          <div className="toolbar-filters">
            <Input
              prefix={<Search size={16} />}
              aria-label={t("搜索推文 ID、作者或媒体地址")}
              placeholder={t("搜索推文 ID、作者或媒体地址")}
              value={archiveSearch}
              onChange={value => setArchiveSearch(String(value))}
              showClear
              clearIcon={<ClearIcon />}
              className="toolbar-search"
            />
            <Select
              aria-label={t("状态")}
              className="toolbar-select"
              value={archiveStatus}
              onChange={value => setArchiveStatus(String(value) as "" | "missing" | "downloaded")}
              optionList={[
                { value: "", label: t("全部媒体") },
                { value: "missing", label: t("未下载") },
                { value: "downloaded", label: t("已下载") },
              ]}
            />
          </div>
        )}
      </div>
      <div className="gallery-workspace">
        <GalleryUserNav
          activeUser={filter.user}
          search={userNavSearch}
          onSearchChange={setUserNavSearch}
          normalizedSearch={normalizedUserNavSearch}
          options={userNavDisplayOptions}
          totalCount={userNavCount}
          userLimit={userLimit}
          onLoadMore={handleLoadMoreUsers}
          searchPending={userNavSearchPending}
          isError={userNavQuery.isError}
          hasMoreUsers={userNavOptions.length > userLimit}
          onSelectUser={openUserMedia}
          onViewAccounts={handleViewAccounts}
        />
        <div className="gallery-main">
      {viewMode === "media" && <>
      {hasActiveFilter && <div className="active-filter-tags">
        {[
          { key: "search", label: searchInput, patch: { search: "" } },
          { key: "kind", label: filter.kind !== "all" ? filter.kind === "images" ? t("图片") : filter.kind === "videos" ? t("视频") : t("动图") : "", patch: { kind: "all" as const } },
          { key: "user", label: filter.user !== "all" ? filter.user : "", patch: { user: "all" } },
          { key: "dates", label: filter.from || filter.to ? `${filter.from || t("不限")} ~ ${filter.to || t("不限")}` : "", patch: { from: "", to: "" } },
          { key: "bytes", label: minBytesInput || maxBytesInput ? `${minBytesInput ? formatBytes(Number(minBytesInput)) : t("不限")} ~ ${maxBytesInput ? formatBytes(Number(maxBytesInput)) : t("不限")}` : "", patch: { minBytes: "", maxBytes: "" } },
          { key: "starred", label: filter.starred === "1" ? t("已收藏") : "", patch: { starred: "" } },
        ].filter(item => item.label).map(item => <Button className="filter-chip" size="small" type="tertiary" icon={<X size={12} />} iconPosition="right" key={item.key} onClick={() => {
          if (item.key === "search") { lastSyncedInputsRef.current.search = ""; setSearchInput(""); }
          if (item.key === "bytes") { lastSyncedInputsRef.current.minBytes = ""; lastSyncedInputsRef.current.maxBytes = ""; setMinBytesInput(""); setMaxBytesInput(""); }
          updateFilter({ ...item.patch, page: 1 });
        }} aria-label={`${t("移除筛选")} ${item.label}`}>{item.label}</Button>)}
      </div>}
      <div className={`gallery-result-bar${selectedEntries.length > 0 ? " gallery-result-bar-active" : ""}`}>
        <Checkbox checked={Boolean(visibleEntries.length) && selectedEntries.length === visibleEntries.length} indeterminate={selectedEntries.length > 0 && selectedEntries.length < visibleEntries.length} disabled={selectionDisabled || !visibleEntries.length} onChange={event => setSelected(event.target.checked ? new Set(visibleEntries.map(({ item }) => entryKey(item))) : new Set())}>{t("选择本页")}</Checkbox>
        <span className="gallery-result-count text-xs text-fg-muted" aria-live="polite">{rangeError ? `${t("筛选结果")} —` : showingInitialPage ? t("加载中...") : libraryQuery.isPlaceholderData && libraryQuery.isFetching ? t("正在应用筛选...") : `${t("筛选结果")} ${totalEntries} ${t("项")}`}</span>
        {selectedEntries.length > 0 && (
          <div className="gallery-batch-actions">
            <span className="gallery-selected-label text-xs">{t("已选")} <span className="gallery-selected-count">{selectedEntries.length}</span></span>
            <Button size="small" type="tertiary" icon={<Copy size={14} />} disabled={selectionDisabled} onClick={() => void copyToClipboard(selectedEntries.map(({ item }) => item.filePath).join("\n"), t("所选文件路径"))}>{t("复制路径")}</Button>
            <Button size="small" type="tertiary" icon={<Download size={14} />} disabled={selectionDisabled} onClick={downloadSelected}>{t("批量下载")}</Button>
            <Button size="small" type="tertiary" icon={<Archive size={14} />} disabled={selectionDisabled || zipExportMutation.isPending} loading={zipExportMutation.isPending} onClick={() => zipExportMutation.mutate()}>{t("打包 ZIP")}</Button>
            <Button size="small" type="tertiary" icon={<ExternalLink size={14} />} disabled={selectionDisabled} onClick={exportSelected}>{t("导出清单")}</Button>
            <span className="gallery-batch-divider" aria-hidden="true" />
            <Button size="small" type="danger" icon={<Trash2 size={14} />} disabled={selectionDisabled} onClick={() => {
              setDeleteLocalFiles(false);
              setDeleteTarget({ items: selectedEntries.map(({ item }) => item) });
            }}>{t("批量删除")}</Button>
            <IconButton size="small" theme="borderless" type="tertiary" icon={<X size={14} />} aria-label={t("取消选择")} onClick={() => setSelected(new Set())} />
          </div>
        )}
      </div>
      {rangeError && <Alert type="warning" message={rangeError} />}
      {libraryQuery.isError && libraryQuery.data && <Alert type="error" message={getErrorMessage(libraryQuery.error)} />}

      {libraryQuery.data?.truncated && (
        <Alert type="warning" message={t("媒体库索引已达上限，当前仅显示最近的记录")} />
      )}
      </>}

      {/* 按账号浏览：头像 + 名字的分页卡片网格，点卡片回到该账号的媒体列表 */}
      {viewMode === "archive" ? (
        <ArchivedMediaTable searchValue={archiveSearch} status={archiveStatus} hideToolbar />
      ) : viewMode === "users" ? (
        <>
          {usersQuery.isLoading ? (
            <div className="gallery-grid">
              {Array.from({ length: 8 }, (_, index) => (
                <Card key={index} className="gallery-card gallery-skeleton-card">
                  <div className="flex items-center gap-3">
                    <Skeleton className="size-12 rounded-full" />
                    <div className="flex-1 space-y-2">
                      <Skeleton className="h-3 w-3/5" />
                      <Skeleton className="h-2.5 w-2/5" />
                    </div>
                  </div>
                </Card>
              ))}
            </div>
          ) : usersQuery.isError ? (
            <Alert
              type="error"
              showIcon
              message={t("加载账号列表失败")}
              description={getErrorMessage(usersQuery.error)}
              action={
                <Button
                  type="tertiary"
                  loading={usersQuery.isFetching}
                  disabled={usersQuery.isFetching}
                  aria-busy={usersQuery.isFetching}
                  onClick={() => void usersQuery.refetch()}
                >
                  {t("重试")}
                </Button>
              }
            />
          ) : usersItems.length === 0 ? (
            <div className="gallery-empty-state">
              <div className="gallery-empty-art" aria-hidden="true"><Users size={26} /></div>
              <Empty description={trimmedUsersSearch ? t("没有匹配的账号") : t("还没有可浏览的账号")} />
            </div>
          ) : (
            <>
              <div
                className={`gallery-grid${usersQuery.isFetching ? " opacity-60 transition-opacity" : ""}`}
                aria-busy={usersQuery.isFetching}
              >
                {usersItems.map((summary) => (
                  <UserCard key={summary.screenName} summary={summary} offlineThumbnails={offlineThumbnails} onOpen={openUserMedia} />
                ))}
              </div>
              {usersTotalPages > 1 && (
                <div className="gallery-pagination">
                  <Pagination
                    page={usersPage}
                    pageSize={LIBRARY_USERS_PAGE_SIZE}
                    total={usersTotal}
                    totalLabel={(total) => t("共 {{value0}} 个账号", { value0: total })}
                    onPageChange={(nextPage) => setUsersPage(Math.min(Math.max(1, nextPage), usersTotalPages))}
                  />
                </div>
              )}
            </>
          )}
        </>
      ) : (
        <>
      {/* 媒体内容流展示 */}
      {libraryQuery.isLoading && !showingInitialPage ? (
        <div
          className={`gallery-media-stream gallery-grid${coverSize <= GALLERY_COVER_SIZE_COMPACT ? " gallery-size-compact" : ""}`}
          style={mediaStreamStyle}
        >
          {Array.from({ length: 12 }, (_, index) => (
            <Card
              key={index}
              className="gallery-card gallery-skeleton-card"
              cover={<Skeleton className="aspect-[4/3] w-full rounded-none" />}
            >
              <div className="space-y-2.5">
                <Skeleton className="h-3.5 w-4/5 rounded" />
                <Skeleton className="h-2.5 w-1/2 rounded" />
                <div className="flex items-center justify-between pt-1">
                  <Skeleton className="h-2.5 w-1/3 rounded" />
                  <Skeleton className="h-2.5 w-1/4 rounded" />
                </div>
              </div>
            </Card>
          ))}
        </div>
      ) : libraryQuery.isError && !libraryQuery.data ? (
          <Alert
            type="error"
            showIcon
            message={t("媒体库加载失败")}
            description={getErrorMessage(libraryQuery.error)}
            action={
              <Button
                type="tertiary"
                loading={libraryQuery.isFetching}
                disabled={libraryQuery.isFetching}
                aria-busy={libraryQuery.isFetching}
                onClick={() => void libraryQuery.refetch()}
              >
                {t("重试")}</Button>
            }
          />
      ) : visibleEntries.length === 0 ? (
          <div className="gallery-empty-state">
            <div className="gallery-empty-art" aria-hidden="true">{hasActiveFilter ? <Search size={26} /> : <ImageIcon size={26} />}</div>
            <Empty
              description={
                hasActiveFilter
                  ? t("没有匹配的媒体文件，试试调整筛选或搜索关键词。")
                  : t("暂无归档文件记录。完成下载任务后，媒体文件将自动在此呈现。")
              }
            />
            {hasActiveFilter && (
              <Button theme="light" type="primary" size="small" className="mt-2" onClick={clearAllFilters}>
                {t("清除筛选")}
              </Button>
            )}
          </div>
      ) : (
        <div
          className={`gallery-media-stream gallery-${view}${coverSize <= GALLERY_COVER_SIZE_COMPACT ? " gallery-size-compact" : ""}${selectedEntries.length > 0 ? " gallery-selecting" : ""}${libraryQuery.isFetching ? " opacity-60 transition-opacity" : ""}`}
          style={mediaStreamStyle}
          aria-busy={libraryQuery.isFetching}
        >
          {visibleEntries.map(({ item, isVideo, isImage, isGif }, index) => {
            const key = entryKey(item);
            const date = view === "timeline"
              ? (filter.sort.startsWith("published") && item.publishedAt ? item.publishedAt : item.createdAt)
              : undefined;
            const timestamp = date !== undefined ? Date.parse(date) : NaN;
            return (
              <GalleryGridItem
                key={key}
                item={item}
                entryKeyValue={key}
                index={index}
                isVideo={isVideo}
                isPreviewableImage={isImage || isGif}
                selected={selected.has(key)}
                selectionDisabled={selectionDisabled}
                thumbnailFit={thumbnailFit}
                offlineThumbnails={offlineThumbnails}
                timelineDateAttr={date}
                timelineDateLabel={
                  date !== undefined && timelineDate
                    ? (Number.isFinite(timestamp) ? timelineDate.format(timestamp) : date)
                    : undefined
                }
                onShiftCapture={handleShiftCapture}
                onToggleSelect={handleToggleSelectEntry}
                onOpen={openPreview}
                onToggleStar={handleToggleDownloadStar}
                onRequestDelete={handleRequestDeleteDownload}
              />
            );
          })}
        </div>
      )}

      {/* 底部分页（服务端分页，页码写回 URL） */}
      {totalPages > 1 && (
        <div className="gallery-pagination">
          <Pagination
            page={filter.page}
            pageSize={pageSize}
            total={totalEntries}
            totalLabel={(total) => t("共 {{value0}} 项", { value0: total })}
            onPageChange={goToPage}
          />
        </div>
      )}
        </>
      )}
        </div>
      </div>

      {/* 沉浸式多媒体灯箱预览弹窗 */}
      <MediaModal
        className="gallery-preview-modal"
        open={previewEntry !== undefined && !deleteTarget}
        onClose={() => {
          setPendingPreviewEdge(null);
          setPreviewId(null);
          setPreviewZoomed(false);
        }}
        title={
          previewEntry
            ? [previewEntry.item.userName, previewEntry.item.userScreenName ? `@${previewEntry.item.userScreenName}` : ""].filter(Boolean).join("  ") || t("未识别用户")
            : ""
        }
      >
        {previewEntry && (() => {
          const { item, isVideo } = previewEntry;
          const fileName = displayFileName(item);
          const safePreview = resolveSafeDownloadUrl(item);
          const previewURL = safePreview?.url ?? "";
          const jobHref = item.jobId > 0 ? `/tasks?q=${item.jobId}` : "";
          const tweetHref = item.tweetId ? `/tweets?id=${encodeURIComponent(item.tweetId)}` : "";

          return (
            <div className="gallery-preview-shell flex flex-col">
              <div className={`gallery-preview-frame relative flex items-center justify-center p-2${!isVideo && previewZoomed ? " gallery-preview-frame-zoomed" : " overflow-hidden"}`}>
                {!previewURL ? (
                  <div className="gallery-card-fallback flex h-full flex-col items-center justify-center gap-1.5 text-fg-subtle">
                    <ImageIcon className="size-8 opacity-70" />
                    <span className="text-xs">{t("预览不可用")}</span>
                  </div>
                ) : isVideo ? (
                  <video
                    key={entryKey(item)}
                    src={previewURL}
                    controls
                    autoPlay
                    playsInline
                    className="h-full w-full min-h-0 min-w-0 object-contain"
                  />
                ) : (
                  <img
                    src={previewURL}
                    alt={fileName}
                    decoding="async"
                    referrerPolicy={safePreview?.remote ? "no-referrer" : undefined}
                    onClick={() => setPreviewZoomed(z => !z)}
                    className={previewZoomed ? "cursor-zoom-out" : "h-full w-full min-h-0 min-w-0 object-contain cursor-zoom-in"}
                  />
                )}

                {/* 左右切图浮动按钮（当前服务端分页内循环） */}
                <IconButton
                  theme="borderless"
                  type="tertiary"
                  icon={<ChevronLeft className="size-5" />}
                  aria-label={t("上一个媒体文件")}
                  disabled={(filter.page === 1 && previewIndex === 0) || Boolean(pendingPreviewEdge) || libraryQuery.isPlaceholderData}
                  onClick={() => stepPreview(-1)}
                  className="gallery-preview-nav gallery-preview-nav-prev absolute left-3 top-1/2 -translate-y-1/2"
                />
                <IconButton
                  theme="borderless"
                  type="tertiary"
                  icon={<ChevronRight className="size-5" />}
                  aria-label={t("下一个媒体文件")}
                  disabled={(filter.page === totalPages && previewIndex === visibleEntries.length - 1) || Boolean(pendingPreviewEdge) || libraryQuery.isPlaceholderData}
                  onClick={() => stepPreview(1)}
                  className="gallery-preview-nav gallery-preview-nav-next absolute right-3 top-1/2 -translate-y-1/2"
                />
              </div>
              <div className="gallery-preview-details">
                <span className="gallery-preview-counter tabular-nums">{showingInitialPage || pendingPreviewEdge || libraryQuery.isPlaceholderData ? t("加载中...") : `${((libraryQuery.data?.pagination.page ?? filter.page) - 1) * pageSize + previewIndex + 1} / ${totalEntries}`}</span>
                <span className="gallery-preview-hint text-fg-subtle">{isVideo ? t("按 ← / → 切换") : t("按 ← / → 切换，点击图片缩放")}</span>
                {jobHref && <a href={jobHref} onClick={handleSPALinkClick(jobHref)}>{t("来源任务")} #{item.jobId}</a>}
                {tweetHref && <a href={tweetHref} onClick={handleSPALinkClick(tweetHref)}>{t("archive.title")} <ExternalLink size={12} /></a>}
                <code title={item.filePath}>{item.filePath}</code>
              </div>

              {/* 弹窗底部操作与详情栏 */}
              <div className="gallery-preview-bar flex flex-wrap items-center justify-between gap-3 border-t border-line bg-surface px-4 py-3 text-xs">
                <div className="w-full min-w-0 sm:w-auto sm:max-w-md">
                  <div className="font-semibold text-fg truncate" title={fileName}>
                    {fileName}
                  </div>
                  <div className="text-xs text-fg-muted tabular-nums truncate" title={`${formatBytes(item.bytes)} · ${formatDateTime(item.createdAt)}`}>
                    {formatBytes(item.bytes)} · {formatDateTime(item.createdAt)}
                  </div>
                </div>

                <div className="gallery-preview-actions flex items-center gap-1.5">
                  {item.id > 0 && (
                    <Tooltip title={item.starred ? t("取消收藏") : t("收藏媒体")}>
                      <Button
                        theme="borderless"
                        type={item.starred ? "warning" : "tertiary"}
                        icon={<Star size={16} fill={item.starred ? "currentColor" : "none"} />}
                        aria-label={item.starred ? t("取消收藏") : t("收藏媒体")}
                        onClick={() => handleToggleDownloadStar(item)}
                      />
                    </Tooltip>
                  )}
                  {previewURL && (
                    <Tooltip title={t("下载原文件")}>
                      <a
                        className="gallery-download semi-button semi-button-borderless semi-button-tertiary semi-button-size-default semi-button-with-icon-only"
                        href={previewURL}
                        download={fileName}
                        aria-label={t("下载原文件")}
                      >
                        <Download size={16} />
                      </a>
                    </Tooltip>
                  )}
                  <Tooltip title={t("复制本地路径")}>
                    <Button
                      theme="borderless"
                      type="tertiary"
                      icon={<Copy size={16} />}
                      aria-label={t("复制本地路径")}
                      onClick={() => void copyToClipboard(item.filePath, t("本地路径"))}
                    />
                  </Tooltip>
                  <Tooltip title={t("复制直链")}>
                    <Button
                      theme="borderless"
                      type="tertiary"
                      icon={<Link size={16} />}
                      aria-label={t("复制直链")}
                      onClick={() => void copyToClipboard(item.mediaUrl, t("原始下载直链"))}
                    />
                  </Tooltip>
                  {sourceTweetURL(item) && (
                    <Tooltip title={t("打开来源推文")}>
                      <a
                        className="gallery-source-link semi-button semi-button-borderless semi-button-tertiary semi-button-size-default semi-button-with-icon-only"
                        href={sourceTweetURL(item)}
                        target="_blank"
                        rel="noreferrer"
                        aria-label={t("打开来源推文")}
                      >
                        <ExternalLink size={16} />
                      </a>
                    </Tooltip>
                  )}
                  <span className="gallery-batch-divider" aria-hidden="true" />
                  <Tooltip title={t("删除媒体")}>
                    <Button
                      theme="borderless"
                      type="danger"
                      icon={<Trash2 size={16} />}
                      aria-label={t("删除媒体")}
                      onClick={() => handleRequestDeleteDownload(item)}
                    />
                  </Tooltip>
                </div>
              </div>
            </div>
          );
        })()}
      </MediaModal>
      {/* 删除媒体确认弹窗 */}
      <Modal
        open={Boolean(deleteTarget)}
        onClose={() => { if (!deleteMutation.isPending) setDeleteTarget(null); }}
        title={t("删除媒体")}
        footer={
          <div className="flex justify-end gap-2">
            <Button type="tertiary" disabled={deleteMutation.isPending} onClick={() => setDeleteTarget(null)}>{t("取消")}</Button>
            <Button
              theme="solid"
              type="danger"
              disabled={deleteMutation.isPending || (canDeleteSourceTweet && !deleteTweetChoice)}
              loading={deleteMutation.isPending}
              onClick={() => deleteTarget && deleteMutation.mutate({
                target: deleteTarget,
                removeFiles: deleteLocalFiles,
                removeTweet: canDeleteSourceTweet && deleteTweetChoice === "delete",
              })}
            >
              {t("确认删除")}
            </Button>
          </div>
        }
      >
        <div className="gallery-dialog-body space-y-3 text-sm">
          <p className="gallery-dialog-lead break-all">{singleDeleteItem
            ? t("确定删除媒体记录 {{value0}}？", { value0: displayFileName(singleDeleteItem) })
            : t("确定从媒体库移除选中的 {{value0}} 项媒体？", { value0: deleteTarget && "items" in deleteTarget ? deleteTarget.items.length : 0 })}</p>
          {canDeleteSourceTweet && (
            <fieldset className="gallery-dialog-option">
              <legend className="sr-only">{t("关联推文的本地归档")}</legend>
              <RadioGroup
                name="gallery-delete-tweet"
                disabled={deleteMutation.isPending}
                direction="vertical"
                value={deleteTweetChoice}
                onChange={event => setDeleteTweetChoice(event.target.value)}
                options={[
                  { value: "keep", label: t("保留关联推文的本地归档") },
                  { value: "delete", label: t("同时删除关联推文的本地归档（如有）") },
                ]}
              />
            </fieldset>
          )}
          <div className="gallery-dialog-option">
            <ControlCheckbox
              checked={deleteLocalFiles}
              disabled={deleteMutation.isPending}
              onChange={setDeleteLocalFiles}
              label={t("同时删除本地磁盘上的对应文件（仅当无其他记录引用时）")}
            />
          </div>
        </div>
      </Modal>
    </div>
  );
}
