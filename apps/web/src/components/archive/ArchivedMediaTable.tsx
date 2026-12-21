import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Checkbox from "@douyinfe/semi-ui/lib/es/checkbox";
import Input from "@douyinfe/semi-ui/lib/es/input";
import Select from "@douyinfe/semi-ui/lib/es/select";
import { Download, Search, X } from "lucide-react";
import {
  archivedMediaQueryRoot,
  downloadArchivedMedia,
  downloadArchivedMediaByFilter,
  getArchivedMediaPage,
  type ArchivedMediaEntry,
  type ArchivedMediaFilter,
} from "../../lib/api";
import { getErrorMessage, notifyError } from "../../lib/format";
import { t, useTranslation } from "../../lib/i18n";
import { handleSPALinkClick } from "../../lib/navigation";
import { useDebouncedValue } from "../../lib/useDebouncedValue";
import { IconButton } from "../semi/button";
import { Alert } from "../semi/feedback";
import { Pagination, Tag } from "../semi/data";
import { Table, type TableColumn } from "../semi/table";
import { toast } from "../semi/toast";

export interface ArchivedMediaTableProps {
  author?: string;
  search?: string;
  tweetId?: string;
  jobId?: string;
  status?: "" | "missing" | "downloaded";
  onStatusChange?: (status: "" | "missing" | "downloaded") => void;
  searchValue?: string;
  onSearchChange?: (search: string) => void;
  hideToolbar?: boolean;
}

const EMPTY_SELECTION = new Set<string>();

export function ArchivedMediaTable({ author = "", search: initialSearch = "", tweetId = "", jobId = "", status: controlledStatus, onStatusChange, searchValue, onSearchChange, hideToolbar = false }: ArchivedMediaTableProps) {
  useTranslation();
  const client = useQueryClient();
  const [localStatus, setLocalStatus] = useState<"" | "missing" | "downloaded">(controlledStatus ?? "");
  const [localSearch, setLocalSearch] = useState(initialSearch);
  const search = searchValue ?? localSearch;
  const debouncedSearch = useDebouncedValue(search, 300);
  const searchSettling = search !== debouncedSearch;
  const status = controlledStatus ?? localStatus;
  const filterKey = `${status}\0${search}\0${author}\0${tweetId}\0${jobId}`;
  const [pageState, setPageState] = useState<{ key: string; value: number }>({ key: filterKey, value: 1 });
  const page = pageState.key === filterKey ? pageState.value : 1;
  const setPage = (next: number) => setPageState({ key: filterKey, value: next });
  const [selectionState, setSelectionState] = useState<{ key: string; selected: Set<string>; selectAllMatching: boolean }>({
    key: filterKey,
    selected: EMPTY_SELECTION,
    selectAllMatching: false,
  });
  const selected = selectionState.key === filterKey ? selectionState.selected : EMPTY_SELECTION;
  const selectAllMatching = selectionState.key === filterKey ? selectionState.selectAllMatching : false;
  const query = useQuery({
    queryKey: [...archivedMediaQueryRoot, page, status, debouncedSearch, author, tweetId, jobId],
    queryFn: ({ signal }) => getArchivedMediaPage({ page, pageSize: 50, status, search: debouncedSearch, author, tweetId, jobId }, signal),
    enabled: !searchSettling,
    placeholderData: keepPreviousData,
    refetchInterval: query => query.state.data?.hasActiveDownloads ? 5000 : 60000,
  });
  const clearSelection = () => {
    setSelectionState({ key: filterKey, selected: EMPTY_SELECTION, selectAllMatching: false });
  };
  const updateSearch = (value: string) => {
    setPage(1);
    clearSelection();
    if (onSearchChange) onSearchChange(value);
    else setLocalSearch(value);
  };
  const download = useMutation({
    mutationFn: (input: { items: Array<{ tweetId: string; mediaId: string }> } | { filter: ArchivedMediaFilter }) =>
      "items" in input ? downloadArchivedMedia(input.items) : downloadArchivedMediaByFilter(input.filter),
    onSuccess: result => {
      clearSelection();
      void client.invalidateQueries({ queryKey: archivedMediaQueryRoot });
      if (result.jobs.length === 0 && !(result.remaining ?? 0)) {
        toast.info({ message: t("所选媒体已在下载队列中") });
      } else if ((result.remaining ?? 0) > 0) {
        toast.warning({ message: t("已加入 {{value0}} 个媒体下载任务，剩余 {{value1}} 个未下载媒体待队列空闲后继续", { value0: result.jobs.length, value1: result.remaining }) });
      } else {
        toast.success({ message: t("已加入 {{value0}} 个媒体下载任务", { value0: result.jobs.length }) });
      }
    },
    onError: notifyError(t("媒体下载失败")),
  });
  const items = query.data?.items ?? [];
  const totalPages = Math.max(1, query.data?.pagination.totalPages ?? 1);
  useEffect(() => {
    if (!query.data || query.isPlaceholderData || searchSettling) return;
    if (page > totalPages) {
      setPageState({ key: filterKey, value: totalPages });
    }
  }, [query.data, query.isPlaceholderData, searchSettling, page, totalPages, filterKey]);
  const selectionDisabled = searchSettling || query.isPlaceholderData || download.isPending;
  const canDownload = (item: ArchivedMediaEntry) => item.status === "missing" && Boolean(item.sourceUrl.trim());
  const keyOf = (item: Pick<ArchivedMediaEntry, "tweetId" | "mediaId">) => item.tweetId + "\0" + item.mediaId;
  const selectableItems = items.filter(canDownload);
  const selectedItems = selectableItems.filter(item => selected.has(keyOf(item)));
  const totalMissing = query.data?.counts.missing ?? 0;
  const selectedCount = selectAllMatching ? totalMissing : selectedItems.length;
  const allPageSelected = selectableItems.length > 0 && (selectAllMatching || selectedItems.length === selectableItems.length);
  const somePageSelected = !allPageSelected && selectedItems.length > 0;
  const selectionMode = selectAllMatching || selectedItems.length > 0;
  const canSelectAllMatching = status !== "downloaded" && !selectAllMatching && totalMissing > selectedItems.length;
  const setFilterStatus = (next: "" | "missing" | "downloaded") => {
    setPage(1);
    clearSelection();
    setLocalStatus(next);
    onStatusChange?.(next);
  };
  const toggle = (item: ArchivedMediaEntry) => {
    const key = keyOf(item);
    setSelectionState(current => {
      const base = current.key === filterKey ? current.selected : EMPTY_SELECTION;
      const next = new Set(base);
      if (next.has(key)) next.delete(key); else next.add(key);
      return { key: filterKey, selected: next, selectAllMatching: false };
    });
  };
  const handleDownload = () => {
    if (selectionDisabled) return;
    if (selectAllMatching) {
      const numericJobID = Number(jobId);
      download.mutate({
        filter: {
          search: debouncedSearch.trim() || undefined,
          author: author.trim() || undefined,
          tweetId: tweetId.trim() || undefined,
          jobId: jobId.trim() && Number.isFinite(numericJobID) && numericJobID > 0 ? numericJobID : undefined,
        },
      });
      return;
    }
    if (selectedItems.length === 0) return;
    download.mutate({ items: selectedItems.map(({ tweetId: id, mediaId }) => ({ tweetId: id, mediaId })) });
  };
  const columns: TableColumn<ArchivedMediaEntry>[] = [
    {
      key: "select",
      title: "",
      width: 44,
      render: item => (
        <Checkbox
          checked={canDownload(item) && (selectAllMatching || selected.has(keyOf(item)))}
          disabled={!canDownload(item) || selectAllMatching || selectionDisabled}
          onChange={() => toggle(item)}
          aria-label={t("选择媒体 {{value0}}", { value0: item.mediaId })}
        />
      ),
    },
    {
      key: "tweet",
      title: t("推文"),
      render: item => {
        const href = "/tweets?id=" + encodeURIComponent(item.tweetId);
        return <a className="font-mono text-xs text-brand-600 tabular-nums hover:underline" href={href} onClick={handleSPALinkClick(href)}>{item.tweetId}</a>;
      },
    },
    { key: "author", title: t("作者"), render: item => <span className="text-xs font-medium text-fg-body">@{item.screenName || "—"}</span> },
    { key: "type", title: t("类型"), render: item => <span className="gallery-archive-type-pill">{item.type}</span> },
    {
      key: "status",
      title: t("状态"),
      render: item => <Tag tone={item.status === "downloaded" ? "success" : "warning"}>{item.status === "downloaded" ? t("已下载") : t("未下载")}</Tag>,
    },
    {
      key: "source",
      title: t("媒体地址"),
      render: item => <span className="block max-w-xs truncate font-mono text-xs text-fg-muted" title={item.sourceUrl}>{item.sourceUrl || "—"}</span>,
    },
  ];
  const summaryText = t("媒体 {{value0}} · 已下载 {{value1}} · 未下载 {{value2}}", {
    value0: query.data?.counts.total ?? 0,
    value1: query.data?.counts.downloaded ?? 0,
    value2: query.data?.counts.missing ?? 0,
  });
  return (
    <section className="gallery-archive-section space-y-3" aria-label={t("媒体完整性")}>
      {!hideToolbar ? (
        <div className="page-toolbar gallery-toolbar">
          <div className="toolbar-filters">
            <Input prefix={<Search size={16} />} value={search} placeholder={t("搜索推文 ID、作者或媒体地址")} onChange={value => updateSearch(String(value))} />
            <Select value={status} onChange={value => setFilterStatus(String(value) as "" | "missing" | "downloaded")} optionList={[{ value: "", label: t("全部媒体") }, { value: "missing", label: t("未下载") }, { value: "downloaded", label: t("已下载") }]} />
          </div>
          <span className="gallery-archive-summary text-xs text-fg-muted tabular-nums">{summaryText}</span>
        </div>
      ) : (
        <div className="gallery-archive-summary-row">
          <span className="gallery-archive-summary text-xs text-fg-muted tabular-nums">{summaryText}</span>
        </div>
      )}
      <div className={`gallery-result-bar${selectionMode ? " gallery-result-bar-active" : ""}`}>
        <Checkbox
          checked={allPageSelected}
          indeterminate={somePageSelected}
          disabled={!selectableItems.length || selectionDisabled}
          onChange={event => {
            if (event.target.checked) {
              setSelectionState({ key: filterKey, selected: new Set(selectableItems.map(keyOf)), selectAllMatching: false });
            } else {
              clearSelection();
            }
          }}
        >
          {t("选择本页")}
        </Checkbox>
        {selectionMode && (
          <span className="gallery-selected-label text-xs">
            {selectAllMatching
              ? t("已全选当前筛选的全部 {{count}} 个未下载媒体", { count: totalMissing })
              : t("已选 {{count}} 个未下载媒体", { count: selectedItems.length })}
          </span>
        )}
        <div className="gallery-batch-actions">
          {canSelectAllMatching && (
            <Button
              size="small"
              theme="borderless"
              type="primary"
              disabled={selectionDisabled}
              onClick={() => {
                setSelectionState({ key: filterKey, selected: EMPTY_SELECTION, selectAllMatching: true });
              }}
            >
              {t("全选当前筛选的全部 {{count}} 个未下载媒体", { count: totalMissing })}
            </Button>
          )}
          {selectionMode && (
            <>
              <Button size="small" type="primary" icon={<Download size={14} />} disabled={selectedCount === 0 || selectionDisabled} loading={download.isPending} onClick={handleDownload}>{t("下载选中媒体")}</Button>
              <IconButton size="small" theme="borderless" type="tertiary" icon={<X size={14} />} aria-label={t("取消选择")} onClick={clearSelection} />
            </>
          )}
        </div>
      </div>
      {query.isError && <Alert type="error" message={getErrorMessage(query.error)} />}
      <Table<ArchivedMediaEntry>
        columns={columns}
        data={items}
        rowKey={keyOf}
        loading={query.isLoading}
        className="gallery-archive-table rounded-card border border-line bg-surface"
        emptyText={query.isLoading ? t("加载中...") : t("没有匹配的媒体")}
      />
      {(query.data?.pagination.totalPages ?? 1) > 1 && <div className="gallery-pagination"><Pagination page={page} pageSize={query.data?.pagination.pageSize ?? 50} total={query.data?.pagination.total ?? 0} onPageChange={nextPage => { setPage(nextPage); clearSelection(); }} /></div>}
    </section>
  );
}
