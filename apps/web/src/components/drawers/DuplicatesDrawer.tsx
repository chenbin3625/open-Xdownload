import { t, useTranslation } from "../../lib/i18n";
import "../../styles/dedup.css";
import React, { useEffect, useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Select from "@douyinfe/semi-ui/lib/es/select";
import { CheckCircle2, ChevronLeft, ChevronRight, Film, Image as ImageIcon, ScanSearch, Sparkles, Trash2 } from "lucide-react";
import {
  cleanDuplicates,
  duplicateListQueryRoot,
  formatBytes,
  getDuplicates,
  libraryDownloadsQueryRoot,
  startDuplicateScan,
  type DedupStrategy,
  type DuplicateFile,
  type DuplicateGroup,
  type DuplicateList,
} from "../../lib/api";
import { Alert, Empty, Skeleton } from "../semi/feedback";
import { Drawer, Popconfirm, Tooltip } from "../semi/overlays";
import { Tag } from "../semi/data";
import { toast } from "../semi/toast";
import { getErrorMessage } from "../common/CommonUI";

const PAGE_SIZE = 20;
const VIDEO_FILE_RE = /\.(mp4|webm|mov|m4v|ogv)$/i;

function fileScore(file: DuplicateFile, strategy: DedupStrategy) {
  switch (strategy) {
    case "oldest":
      return -file.modNs;
    case "newest":
      return file.modNs;
    case "shortest":
      return -file.path.length;
    default:
      return file.downloadRefs * 2 + file.assetRefs;
  }
}

/** 与后端 ChooseDedupKeeper 保持同样的排序：界面展示的"将保留"就是任务实际会保留的文件。 */
function chooseKeeper(group: DuplicateGroup, strategy: DedupStrategy, manual?: string) {
  const files = group.files.filter(file => file.status === "present" || file.status === "kept");
  if (!files.length) return "";
  if (manual && files.some(file => file.path === manual)) return manual;
  return [...files].sort((a, b) => {
    const diff = fileScore(b, strategy) - fileScore(a, strategy);
    if (diff !== 0) return diff;
    if (a.downloadRefs !== b.downloadRefs) return b.downloadRefs - a.downloadRefs;
    if (a.assetRefs !== b.assetRefs) return b.assetRefs - a.assetRefs;
    if (a.modNs !== b.modNs) return a.modNs - b.modNs;
    if (a.path.length !== b.path.length) return a.path.length - b.path.length;
    return a.path < b.path ? -1 : 1;
  })[0].path;
}

function groupKindLabel(kind: DuplicateGroup["kind"]) {
  if (kind === "video") return t("视频");
  if (kind === "gif") return t("动图");
  return t("图片");
}

function statusLabel(status: DuplicateGroup["status"]) {
  switch (status) {
    case "planned": return t("等待清理");
    case "resolved": return t("已处理");
    case "skipped": return t("已跳过");
    case "failed": return t("清理失败");
    default: return t("待清理");
  }
}

function statusTone(status: DuplicateGroup["status"]) {
  if (status === "resolved") return "success" as const;
  if (status === "failed") return "danger" as const;
  if (status === "planned") return "warning" as const;
  return "neutral" as const;
}

function Thumbnail({ file, kind }: { file: DuplicateFile; kind: DuplicateGroup["kind"] }) {
  const sources = useMemo(() => {
    const list: string[] = [];
    const push = (url?: string) => {
      if (url && !list.includes(url)) list.push(url);
    };
    const isVideo = kind === "video" || VIDEO_FILE_RE.test(file.path);
    if (isVideo) {
      if (file.sampleDownloadId && file.sampleDownloadId > 0) {
        push(`/api/library/downloads/${file.sampleDownloadId}/preview`);
      }
      if (file.previewUrl && !VIDEO_FILE_RE.test(file.previewUrl.split(/[?#]/)[0])) {
        push(file.previewUrl);
      }
    } else {
      if (file.sampleDownloadId && file.sampleDownloadId > 0) {
        push(`/api/library/downloads/${file.sampleDownloadId}/thumbnail`);
      }
      push(file.previewUrl);
      push(file.fileUrl);
    }
    return list;
  }, [file.fileUrl, file.path, file.previewUrl, file.sampleDownloadId, kind]);
  const [srcIndex, setSrcIndex] = useState(0);
  useEffect(() => { setSrcIndex(0); }, [sources]);
  const currentSrc = srcIndex < sources.length ? sources[srcIndex] : undefined;
  return (
    <button type="button" className="dedup-thumb" onClick={() => window.open(file.fileUrl, "_blank", "noopener")} title={t("打开文件")} aria-label={t("打开文件")}>
      {!currentSrc ? (kind === "image" || kind === "gif" ? <ImageIcon size={18} /> : <Film size={18} />) : (
        <img src={currentSrc} alt="" loading="lazy" decoding="async" onError={() => setSrcIndex(current => current + 1)} />
      )}
    </button>
  );
}

interface DuplicatesDrawerProps {
  open: boolean;
  onClose: () => void;
}

export function DuplicatesDrawer({ open, onClose }: DuplicatesDrawerProps) {
  const { i18n } = useTranslation();
  const strategyOptions = useMemo<{ value: DedupStrategy; label: string }[]>(() => [
    { value: "referenced", label: t("引用最多优先") },
    { value: "oldest", label: t("保留最早的文件") },
    { value: "newest", label: t("保留最新文件") },
    { value: "shortest", label: t("保留路径最短的文件") },
    { value: "manual", label: t("手动选择保留文件") },
  ], [i18n.resolvedLanguage]);
  const queryClient = useQueryClient();
  const [page, setPage] = useState(1);
  const [strategy, setStrategy] = useState<DedupStrategy>("referenced");
  const [showResolved, setShowResolved] = useState(false);
  const [excluded, setExcluded] = useState<Set<number>>(new Set());
  const [manualKeep, setManualKeep] = useState<Record<number, string>>({});
  const [starting, setStarting] = useState(false);
  const [cleaning, setCleaning] = useState(false);

  const query = useQuery({
    queryKey: [...duplicateListQueryRoot, page, showResolved ? "all" : "open"],
    queryFn: ({ signal }) => getDuplicates({ page, pageSize: PAGE_SIZE, status: showResolved ? "all" : "open" }, signal),
    enabled: open,
    refetchInterval: queryState => {
      const data = queryState.state.data as DuplicateList | undefined;
      if (!data) return false;
      if (data.scan?.status === "running") return 2000;
      if (data.groups.some(group => group.status === "planned")) return 2000;
      return false;
    },
  });
  const data = query.data;
  const groups = data?.groups ?? [];
  const totalPages = Math.max(1, Math.ceil((data?.total ?? 0) / PAGE_SIZE));
  const pendingGroups = useMemo(() => groups.filter(group => group.status === "pending"), [groups]);
  const selectedGroups = useMemo(() => pendingGroups.filter(group => !excluded.has(group.id)), [pendingGroups, excluded]);
  const selectedBytes = selectedGroups.reduce((sum, group) => sum + group.reclaimableBytes, 0);

  useEffect(() => {
    if (page > totalPages) setPage(totalPages);
  }, [page, totalPages]);

  useEffect(() => {
    if (open) return;
    setPage(1);
  }, [open]);

  function toggleGroup(id: number, checked: boolean) {
    setExcluded(current => {
      const next = new Set(current);
      if (checked) next.delete(id); else next.add(id);
      return next;
    });
  }

  async function handleScan() {
    setStarting(true);
    try {
      await startDuplicateScan();
      setExcluded(new Set());
      toast.success({ message: t("扫描任务已创建"), description: t("扫描会在后台进行，可在任务中心查看进度") });
      await queryClient.invalidateQueries({ queryKey: duplicateListQueryRoot });
    } catch (error) {
      toast.error({ message: t("无法开始扫描"), description: getErrorMessage(error) });
    } finally {
      setStarting(false);
    }
  }

  async function handleClean() {
    if (!data?.scan || selectedGroups.length === 0) return;
    setCleaning(true);
    try {
      const keep: Record<string, string> = {};
      if (strategy === "manual") {
        for (const group of selectedGroups) {
          const path = manualKeep[group.id];
          if (path) keep[String(group.id)] = path;
        }
      }
      const result = await cleanDuplicates({
        scanId: data.scan.jobId,
        strategy,
        groupIds: selectedGroups.map(group => group.id),
        keep: Object.keys(keep).length ? keep : undefined,
      });
      setExcluded(current => new Set([...current, ...selectedGroups.map(group => group.id)]));
      toast.success({
        message: t("清理任务已创建"),
        description: t("计划清理 {{value0}} 组，预计释放 {{value1}}", { value0: result.groups, value1: formatBytes(result.reclaimableBytes) }),
      });
      await queryClient.invalidateQueries({ queryKey: duplicateListQueryRoot });
      await queryClient.invalidateQueries({ queryKey: libraryDownloadsQueryRoot });
    } catch (error) {
      toast.error({ message: t("无法开始清理"), description: getErrorMessage(error) });
    } finally {
      setCleaning(false);
    }
  }

  const scan = data?.scan;
  const scanning = scan?.status === "running";

  return (
    <Drawer
      open={open}
      onClose={onClose}
      width="64rem"
      title={
        <div className="flex items-center gap-2">
          <ScanSearch className="size-4 text-brand shrink-0" />
          <span className="font-semibold text-fg">{t("重复媒体")}</span>
          {scan && <Tag tone={scan.status === "completed" ? "success" : scan.status === "running" ? "brand" : "danger"} size="sm">{scan.status === "running" ? t("扫描中") : scan.status === "completed" ? t("扫描完成") : t("扫描未完成")}</Tag>}
        </div>
      }
    >
      <div className="dedup-panel">
        <div className="dedup-toolbar">
          <div className="dedup-toolbar-actions">
            <Button icon={<Sparkles size={16} />} theme="solid" type="primary" loading={starting} disabled={scanning} onClick={() => void handleScan()}>
              {scan ? t("重新扫描") : t("扫描重复媒体")}
            </Button>
            <label id="dedup-strategy-label" className="sr-only">{t("保留策略")}</label>
            <Select aria-labelledby="dedup-strategy-label" value={strategy} onChange={value => setStrategy(value as DedupStrategy)} optionList={strategyOptions} className="dedup-strategy" />
          </div>
          <Button theme="borderless" type="tertiary" size="small" onClick={() => { setShowResolved(value => !value); setPage(1); }} aria-pressed={showResolved}>
            {showResolved ? t("隐藏已处理") : t("显示已处理")}
          </Button>
        </div>

        {scan ? (
          <div className="dedup-summary">
            <div className="dedup-stat"><span>{t("媒体文件")}</span><strong>{scan.files}</strong></div>
            <div className="dedup-stat"><span>{t("重复分组")}</span><strong>{scan.groups}</strong></div>
            <div className="dedup-stat"><span>{t("可释放空间")}</span><strong>{formatBytes(scan.reclaimableBytes)}</strong></div>
            <div className="dedup-stat"><span>{t("已释放空间")}</span><strong>{formatBytes(scan.freedBytes)}</strong></div>
            <div className="dedup-scan-meta">
              <span>{scan.status === "running" ? t("正在扫描媒体库…") : t("最近扫描")}</span>
              {scan.roots.length > 0 && <Tooltip title={scan.roots.join("\n")}><span className="dedup-roots">{t("扫描范围")}：{scan.roots.join("、")}</span></Tooltip>}
            </div>
            {scan.status === "failed" && <Alert type="error" message={t("扫描失败")} description={scan.error} />}
            {scan.status === "running" && <div className="dedup-scan-progress" role="status"><span className="dedup-pulse" />{scan.phase === "hashing" ? t("正在计算文件内容哈希…") : scan.phase === "grouping" ? t("正在整理重复分组…") : t("正在枚举媒体文件…")}</div>}
          </div>
        ) : (
          <Alert type="info" message={t("尚未扫描媒体库")} description={t("扫描完成后，这里会列出内容完全相同、但保存了多份的图片和视频。")} />
        )}

        <Alert type="warning" message={t("删除操作不可撤销")} description={t("清理前会逐字节校验文件内容，并先把所有引用改到保留文件，再删除多余副本。")} />

        {query.isLoading && <Skeleton className="h-40" />}
        {query.isError && <Alert type="error" message={t("无法读取去重结果")} description={getErrorMessage(query.error)} />}

        {!query.isLoading && !query.isError && groups.length === 0 && scan && (
          <Empty description={scan.status === "running" ? t("扫描完成后显示重复媒体") : t("没有发现重复媒体")} />
        )}

        <div className="dedup-groups">
          {groups.map(group => {
            const keeper = chooseKeeper(group, strategy, manualKeep[group.id]);
            const checked = group.status === "pending" && !excluded.has(group.id);
            return (
              <section className={`dedup-group${group.status !== "pending" ? " is-settled" : ""}`} key={group.id} aria-label={`${t("重复分组")} ${group.id}`}>
                <header className="dedup-group-head">
                  {group.status === "pending" ? (
                    <input type="checkbox" checked={checked} onChange={event => toggleGroup(group.id, event.target.checked)} aria-label={t("选择该分组")} />
                  ) : group.status === "resolved" ? <CheckCircle2 className="size-4 text-success" /> : <span className="dedup-dot" />}
                  <Tag tone={group.kind === "video" ? "info" : "neutral"} size="sm">{groupKindLabel(group.kind)}</Tag>
                  <span className="dedup-group-title">{t("{{value0}} 个相同文件", { value0: group.fileCount })}</span>
                  <span className="dedup-group-size">{formatBytes(group.size)}</span>
                  <span className="dedup-group-reclaim">{group.status === "resolved" ? t("已释放 {{value0}}", { value0: formatBytes(group.freedBytes) }) : t("可释放 {{value0}}", { value0: formatBytes(group.reclaimableBytes) })}</span>
                  <Tag tone={statusTone(group.status)} size="sm">{statusLabel(group.status)}</Tag>
                </header>
                {group.error && <p className="dedup-group-error">{group.error}</p>}
                <ul className="dedup-files">
                  {group.files.map(file => {
                    const isKeeper = file.path === keeper;
                    return (
                      <li className={`dedup-file${isKeeper ? " is-keeper" : ""}${file.status === "deleted" ? " is-deleted" : ""}`} key={file.id}>
                        <Thumbnail file={file} kind={group.kind} />
                        <div className="dedup-file-info">
                          <p className="dedup-file-path" title={file.path}>{file.path}</p>
                          <p className="dedup-file-meta">
                            <span>{t("{{value0}} 条下载记录引用", { value0: file.downloadRefs })}</span>
                            <span>{t("{{value0}} 个资产引用", { value0: file.assetRefs })}</span>
                            {file.sampleUsername && <span>@{file.sampleUsername}</span>}
                            {file.sampleTweetId && <span>{t("推文编号")} {file.sampleTweetId}</span>}
                          </p>
                        </div>
                        {group.status === "pending" || group.status === "planned" ? (
                          <label className={`dedup-keep${strategy !== "manual" ? " is-static" : ""}`}>
                            <input
                              type="radio"
                              name={`dedup-keep-${group.id}`}
                              checked={isKeeper}
                              disabled={strategy !== "manual"}
                              onChange={() => setManualKeep(current => ({ ...current, [group.id]: file.path }))}
                            />
                            {isKeeper ? t("将保留") : strategy === "manual" ? t("改为保留") : t("将删除")}
                          </label>
                        ) : <span className="dedup-file-status">{file.status === "kept" ? t("已保留") : file.status === "deleted" ? t("已删除") : t("跳过")}</span>}
                      </li>
                    );
                  })}
                </ul>
              </section>
            );
          })}
        </div>

        {(data?.total ?? 0) > PAGE_SIZE && (
          <div className="dedup-pagination">
            <Button icon={<ChevronLeft size={14} />} size="small" theme="borderless" type="tertiary" disabled={page <= 1} onClick={() => setPage(value => Math.max(1, value - 1))} aria-label={t("上一页")} />
            <span>{t("第 {{value0}} / {{value1}} 页", { value0: page, value1: totalPages })}</span>
            <Button icon={<ChevronRight size={14} />} size="small" theme="borderless" type="tertiary" disabled={page >= totalPages} onClick={() => setPage(value => Math.min(totalPages, value + 1))} aria-label={t("下一页")} />
          </div>
        )}

        {pendingGroups.length > 0 && (
          <div className="dedup-footer">
            <label className="dedup-select-all">
              <input
                type="checkbox"
                checked={selectedGroups.length === pendingGroups.length}
                onChange={event => setExcluded(event.target.checked ? new Set() : new Set(pendingGroups.filter(group => !excluded.has(group.id)).map(group => group.id)))}
              />
              {t("全选本页")}
            </label>
            <span className="text-xs text-fg-muted">{t("已选 {{value0}} 组，可释放 {{value1}}", { value0: selectedGroups.length, value1: formatBytes(selectedBytes) })}</span>
            <Popconfirm
              title={t("删除选中的重复文件？")}
              description={t("将删除 {{value0}} 个副本，释放 {{value1}}；删除后不可恢复。", { value0: selectedGroups.reduce((sum, group) => sum + group.fileCount - 1, 0), value1: formatBytes(selectedBytes) })}
              okText={t("确认清理")}
              cancelText={t("取消")}
              danger
              disabled={selectedGroups.length === 0 || cleaning}
              onConfirm={() => void handleClean()}
            >
              <Button icon={<Trash2 size={16} />} theme="solid" type="danger" loading={cleaning} disabled={selectedGroups.length === 0}>{t("清理选中分组")}</Button>
            </Popconfirm>
          </div>
        )}
      </div>
    </Drawer>
  );
}
