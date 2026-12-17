import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import React, { useState } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Checkbox from "@douyinfe/semi-ui/lib/es/checkbox";
import Input from "@douyinfe/semi-ui/lib/es/input";
import Select from "@douyinfe/semi-ui/lib/es/select";
import { Search } from "lucide-react";
import { downloadArchivedMedia, getArchivedMediaPage, type ArchivedMediaEntry } from "../../lib/api";
import { t, useTranslation } from "../../lib/i18n";
import { getErrorMessage, notifyError } from "../common/CommonUI";
import { Alert } from "../semi/feedback";
import { Pagination, Tag } from "../semi/data";
import { toast } from "../semi/toast";

export interface ArchivedMediaTableProps {
  author?: string;
  search?: string;
  tweetId?: string;
  jobId?: string;
  status?: "" | "missing" | "downloaded";
  onStatusChange?: (status: "" | "missing" | "downloaded") => void;
}

export function ArchivedMediaTable({ author = "", search: initialSearch = "", tweetId = "", jobId = "", status: controlledStatus, onStatusChange }: ArchivedMediaTableProps) {
  useTranslation();
  const client = useQueryClient();
  const [localStatus, setLocalStatus] = useState<"" | "missing" | "downloaded">(controlledStatus ?? "");
  const [search, setSearch] = useState(initialSearch);
  const [page, setPage] = useState(1);
  const [selected, setSelected] = useState<Set<string>>(() => new Set());
  const status = controlledStatus ?? localStatus;
  const query = useQuery({
    queryKey: ["archived-media", page, status, search, author, tweetId, jobId],
    queryFn: ({ signal }) => getArchivedMediaPage({ page, pageSize: 50, status, search, author, tweetId, jobId }, signal),
    refetchInterval: query => query.state.data?.hasActiveDownloads ? 5000 : 60000,
  });
  const download = useMutation({
    mutationFn: (items: Array<{ tweetId: string; mediaId: string }>) => downloadArchivedMedia(items),
    onSuccess: result => {
      setSelected(new Set());
      void client.invalidateQueries({ queryKey: ["archived-media"] });
      toast.success({ message: t("已加入 {{value0}} 个媒体下载任务", { value0: result.jobs.length }) });
    },
    onError: notifyError(t("媒体下载失败")),
  });
  const items = query.data?.items ?? [];
  const canDownload = (item: ArchivedMediaEntry) => item.status === "missing" && Boolean(item.sourceUrl.trim());
  const keyOf = (item: Pick<ArchivedMediaEntry, "tweetId" | "mediaId">) => item.tweetId + "\\x00" + item.mediaId;
  const setFilterStatus = (next: "" | "missing" | "downloaded") => {
    setPage(1);
    setSelected(new Set());
    setLocalStatus(next);
    onStatusChange?.(next);
  };
  const toggle = (item: ArchivedMediaEntry) => {
    const key = keyOf(item);
    setSelected(current => {
      const next = new Set(current);
      if (next.has(key)) next.delete(key); else next.add(key);
      return next;
    });
  };
  const selectedItems = items.filter(item => selected.has(keyOf(item)) && canDownload(item)).map(item => ({ tweetId: item.tweetId, mediaId: item.mediaId }));
  return (
    <section className="space-y-3" aria-label={t("媒体完整性")}>
      <div className="page-toolbar gallery-toolbar">
        <div className="toolbar-filters">
          <Input prefix={<Search size={16} />} value={search} placeholder={t("搜索推文 ID、作者或媒体地址")} onChange={value => { setSearch(String(value)); setPage(1); }} />
          <Select value={status} onChange={value => setFilterStatus(String(value) as "" | "missing" | "downloaded")} optionList={[{ value: "", label: t("全部媒体") }, { value: "missing", label: t("未下载") }, { value: "downloaded", label: t("已下载") }]} />
        </div>
        <div className="flex items-center gap-2 text-xs text-fg-muted">
          <span>{t("媒体 {{value0}} · 已下载 {{value1}} · 未下载 {{value2}}", { value0: query.data?.counts.total ?? 0, value1: query.data?.counts.downloaded ?? 0, value2: query.data?.counts.missing ?? 0 })}</span>
          <Button size="small" type="primary" disabled={selectedItems.length === 0 || download.isPending} loading={download.isPending} onClick={() => download.mutate(selectedItems)}>{t("下载选中媒体")}</Button>
        </div>
      </div>
      {query.isError && <Alert type="error" message={getErrorMessage(query.error)} />}
      <div className="overflow-x-auto rounded-card border border-line bg-surface">
        <table className="w-full text-sm"><thead><tr className="border-b border-line text-left text-xs text-fg-muted"><th className="w-10 p-3" /><th className="p-3">{t("推文")}</th><th className="p-3">{t("作者")}</th><th className="p-3">{t("类型")}</th><th className="p-3">{t("状态")}</th><th className="p-3">{t("媒体地址")}</th></tr></thead><tbody>
          {items.map(item => { const key = keyOf(item); return <tr key={key} className="border-b border-line last:border-0"><td className="p-3"><Checkbox checked={canDownload(item) && selected.has(key)} disabled={!canDownload(item)} onChange={() => toggle(item)} aria-label={t("选择媒体 {{value0}}", { value0: item.mediaId })} /></td><td className="p-3"><a className="text-brand-600 hover:underline" href={"/tweets?id=" + encodeURIComponent(item.tweetId)}>{item.tweetId}</a></td><td className="p-3">@{item.screenName || "—"}</td><td className="p-3">{item.type}</td><td className="p-3"><Tag tone={item.status === "downloaded" ? "success" : "warning"}>{item.status === "downloaded" ? t("已下载") : t("未下载")}</Tag></td><td className="max-w-xs truncate p-3 text-xs text-fg-muted" title={item.sourceUrl}>{item.sourceUrl || "—"}</td></tr>; })}
          {items.length === 0 && <tr><td colSpan={6} className="p-8 text-center text-fg-muted">{query.isLoading ? t("加载中...") : t("没有匹配的媒体")}</td></tr>}
        </tbody></table>
      </div>
      {(query.data?.pagination.totalPages ?? 1) > 1 && <Pagination page={page} pageSize={query.data?.pagination.pageSize ?? 50} total={query.data?.pagination.total ?? 0} onPageChange={setPage} />}
    </section>
  );
}
