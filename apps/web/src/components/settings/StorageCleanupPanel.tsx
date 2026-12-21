import { useEffect, useMemo, useRef, useState } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import { Play, RefreshCw, ScanSearch, Trash2 } from "lucide-react";
import { cn } from "../../lib/cn";
import {
  cleanupOptionsQueryRoot,
  executeStorageCleanup,
  formatBytes,
  getCleanupOptions,
  previewStorageCleanup,
  type CleanupMode,
  type CleanupPreview,
  type CleanupRequest,
  type CleanupResult,
  type LibraryUserSummary,
} from "../../lib/api";
import { t, useTranslation } from "../../lib/i18n";
import { notifyError } from "../common/CommonUI";
import { Checkbox, Field, Input, NumberInput, SearchSelect, Select, Switch, Tabs, type NumberInputProps } from "../semi/controls";
import { Tag } from "../semi/data";
import { Alert } from "../semi/feedback";
import { Modal } from "../semi/overlays";
import { toast } from "../semi/toast";

export interface CleanupPreset {
  mode: CleanupMode;
  kinds?: string[];
  users?: string[];
  targetIds?: string[];
  dateField?: "created_at" | "published_at";
  olderThanDays?: number;
  beforeDate?: string;
  afterDate?: string;
  minBytes?: number;
  maxBytes?: number;
  excludeStarred?: boolean;
  deleteTweets?: boolean;
  keepStrategy?: "oldest" | "newest";
  cacheTargets?: string[];
}

interface StorageCleanupPanelProps {
  enabled?: boolean;
  preset?: CleanupPreset | null;
  onCleaned?: () => void;
}

interface MediaState {
  kinds: string[];
  user: string;
  targets: string[];
  dateField: "created_at" | "published_at";
  olderDays: number | null;
  beforeDate: string;
  afterDate: string;
  minMB: number | null;
  maxMB: number | null;
  excludeStarred: boolean;
  deleteTweets: boolean;
}

interface DuplicateState {
  keepStrategy: "oldest" | "newest";
  kinds: string[];
  minMB: number | null;
}

interface OrphanState {
  kinds: string[];
  olderDays: number | null;
  minMB: number | null;
}

const mediaKindValues = ["images", "videos", "gifs", "other"] as const;
const integerNumberInputProps = { precision: 0 } as unknown as Partial<NumberInputProps>;

function hasMediaFilterCondition(media: MediaState): boolean {
  return (
    media.kinds.length > 0 ||
    media.user !== "" ||
    media.targets.length > 0 ||
    (media.olderDays !== null && media.olderDays > 0) ||
    media.beforeDate !== "" ||
    media.afterDate !== "" ||
    media.minMB !== null ||
    media.maxMB !== null
  );
}

const initialMedia: MediaState = {
  kinds: [],
  user: "",
  targets: [],
  dateField: "created_at",
  olderDays: null,
  beforeDate: "",
  afterDate: "",
  minMB: null,
  maxMB: null,
  excludeStarred: true,
  deleteTweets: false,
};

function mediaMBToBytes(value: number | null): number | undefined {
  if (value === null || !Number.isFinite(value) || value < 0) return undefined;
  return Math.round(value * 1024 * 1024);
}

function bytesToMB(value: number | undefined): number | null {
  if (value === undefined || !Number.isFinite(value) || value <= 0) return null;
  return value / (1024 * 1024);
}

function toggleValue(list: string[], value: string, next: boolean): string[] {
  if (next) return list.includes(value) ? list : [...list, value];
  return list.filter((item) => item !== value);
}

function kindLabel(kind: string): string {
  switch (kind) {
    case "images":
      return t("图片");
    case "videos":
      return t("视频");
    case "gifs":
      return "GIF";
    case "other":
      return t("其他");
    case "thumbnails":
      return t("缩略图缓存");
    case "avatars":
      return t("头像缓存");
    case "vacuum":
      return t("SQLite 数据库压缩");
    default:
      return kind;
  }
}

function targetTypeLabel(type: string): string {
  if (type === "s3") return "S3";
  if (type === "nas") return "NAS";
  return t("本地");
}

function targetTone(type: string): "brand" | "info" | "warning" | "default" {
  if (type === "s3") return "warning";
  if (type === "nas") return "info";
  return "brand";
}

function modeLabel(mode: CleanupMode): string {
  switch (mode) {
    case "media":
      return t("按条件清理");
    case "duplicates":
      return t("重复文件");
    case "orphans":
      return t("孤儿文件");
    case "cache":
      return t("缓存与数据库");
  }
}

function buildRequest(
  mode: CleanupMode,
  media: MediaState,
  duplicates: DuplicateState,
  orphans: OrphanState,
  cacheTargets: string[],
): CleanupRequest {
  if (mode === "media") {
    const req: CleanupRequest = {
      mode,
      excludeStarred: media.excludeStarred,
      deleteTweets: media.deleteTweets,
    };
    if (media.kinds.length > 0) req.kinds = media.kinds;
    if (media.user) req.users = [media.user];
    if (media.targets.length > 0) req.targetIds = media.targets;
    req.dateField = media.dateField;
    if (media.olderDays !== null && media.olderDays > 0) req.olderThanDays = media.olderDays;
    if (media.beforeDate) req.beforeDate = media.beforeDate;
    if (media.afterDate) req.afterDate = media.afterDate;
    const minBytes = mediaMBToBytes(media.minMB);
    const maxBytes = mediaMBToBytes(media.maxMB);
    if (minBytes !== undefined) req.minBytes = minBytes;
    if (maxBytes !== undefined) req.maxBytes = maxBytes;
    return req;
  }
  if (mode === "duplicates") {
    const req: CleanupRequest = { mode, keepStrategy: duplicates.keepStrategy };
    if (duplicates.kinds.length > 0) req.kinds = duplicates.kinds;
    const minBytes = mediaMBToBytes(duplicates.minMB);
    if (minBytes !== undefined) req.minBytes = minBytes;
    return req;
  }
  if (mode === "orphans") {
    const req: CleanupRequest = { mode };
    if (orphans.kinds.length > 0) req.kinds = orphans.kinds;
    if (orphans.olderDays !== null && orphans.olderDays > 0) req.olderThanDays = orphans.olderDays;
    const minBytes = mediaMBToBytes(orphans.minMB);
    if (minBytes !== undefined) req.minBytes = minBytes;
    return req;
  }
  return { mode: "cache", cacheTargets };
}

function KindsPicker({
  value,
  onChange,
  label,
}: {
  value: string[];
  onChange: (next: string[]) => void;
  label: string;
}) {
  return (
    <Field label={label}>
      <div className="flex flex-wrap items-center gap-3 pt-1">
        {mediaKindValues.map((kind) => (
          <Checkbox
            key={kind}
            checked={value.includes(kind)}
            onChange={(checked) => onChange(toggleValue(value, kind, checked))}
            label={kindLabel(kind)}
          />
        ))}
      </div>
    </Field>
  );
}

export function StorageCleanupPanel({ enabled = true, preset = null, onCleaned }: StorageCleanupPanelProps) {
  const { t } = useTranslation();
  const rootRef = useRef<HTMLDivElement>(null);
  const previewSeqRef = useRef(0);
  const previewAbortRef = useRef<AbortController | null>(null);
  const executePendingRef = useRef(false);
  const [mode, setMode] = useState<CleanupMode>("media");
  const [media, setMedia] = useState<MediaState>(initialMedia);
  const [duplicates, setDuplicates] = useState<DuplicateState>({ keepStrategy: "oldest", kinds: [], minMB: null });
  const [orphans, setOrphans] = useState<OrphanState>({ kinds: [], olderDays: null, minMB: null });
  const [cacheTargets, setCacheTargets] = useState<string[]>(["thumbnails", "avatars"]);
  const [previewState, setPreviewState] = useState<{ preview: CleanupPreview; request: CleanupRequest; signature: string } | null>(null);
  const [isPreviewing, setIsPreviewing] = useState(false);
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [result, setResult] = useState<CleanupResult | null>(null);

  useEffect(() => {
    return () => {
      previewAbortRef.current?.abort();
    };
  }, []);

  const optionsQuery = useQuery({
    queryKey: cleanupOptionsQueryRoot,
    queryFn: ({ signal }) => getCleanupOptions(signal),
    enabled,
    retry: false,
    staleTime: 60_000,
  });
  const options = optionsQuery.data;

  useEffect(() => {
    if (!preset || executePendingRef.current) return;
    setMode(preset.mode);
    if (preset.mode === "media") {
      setMedia({
        ...initialMedia,
        kinds: preset.kinds ?? [],
        user: preset.users?.[0] ?? "",
        targets: preset.targetIds ?? [],
        dateField: preset.dateField ?? "created_at",
        olderDays: preset.olderThanDays ?? null,
        beforeDate: preset.beforeDate ?? "",
        afterDate: preset.afterDate ?? "",
        minMB: bytesToMB(preset.minBytes),
        maxMB: bytesToMB(preset.maxBytes),
        excludeStarred: preset.excludeStarred ?? true,
        deleteTweets: preset.deleteTweets ?? false,
      });
    } else if (preset.mode === "duplicates") {
      setDuplicates({
        keepStrategy: preset.keepStrategy ?? "oldest",
        kinds: preset.kinds ?? [],
        minMB: bytesToMB(preset.minBytes),
      });
    } else if (preset.mode === "orphans") {
      setOrphans({
        kinds: preset.kinds ?? [],
        olderDays: preset.olderThanDays ?? null,
        minMB: bytesToMB(preset.minBytes),
      });
    } else if (preset.mode === "cache") {
      setCacheTargets(preset.cacheTargets && preset.cacheTargets.length > 0 ? [...preset.cacheTargets] : ["thumbnails", "avatars"]);
    }
    previewAbortRef.current?.abort();
    previewAbortRef.current = null;
    previewSeqRef.current += 1;
    setIsPreviewing(false);
    setConfirmOpen(false);
    setPreviewState(null);
    setResult(null);
    rootRef.current?.scrollIntoView?.({ behavior: "smooth", block: "center" });
    rootRef.current?.focus?.({ preventScroll: true });
  }, [preset]);

  const currentRequest = useMemo(
    () => buildRequest(mode, media, duplicates, orphans, cacheTargets),
    [mode, media, duplicates, orphans, cacheTargets],
  );
  const signature = useMemo(() => JSON.stringify(currentRequest), [currentRequest]);
  const prevSignatureRef = useRef(signature);
  useEffect(() => {
    if (prevSignatureRef.current === signature) return;
    prevSignatureRef.current = signature;
    if (previewAbortRef.current) {
      previewAbortRef.current.abort();
      previewAbortRef.current = null;
      previewSeqRef.current += 1;
      setIsPreviewing(false);
    }
  }, [signature]);

  const mediaMissingCondition = mode === "media" && !hasMediaFilterCondition(media);
  const numericValidationError = useMemo(() => {
    if (mode === "media") {
      if (
        (media.olderDays !== null && media.olderDays <= 0) ||
        (media.minMB !== null && media.minMB < 0) ||
        (media.maxMB !== null && media.maxMB < 0)
      ) {
        return t("早于天数需大于 0，文件大小不能为负数");
      }
      if (media.olderDays !== null && !Number.isInteger(media.olderDays)) {
        return t("早于天数必须为正整数");
      }
      if (media.minMB !== null && media.maxMB !== null && media.minMB > media.maxMB) {
        return t("最小大小不能大于最大大小");
      }
      if (media.afterDate && media.beforeDate && media.afterDate > media.beforeDate) {
        return t("起始日期不能晚于截止日期");
      }
    } else if (mode === "duplicates") {
      if (duplicates.minMB !== null && duplicates.minMB < 0) {
        return t("早于天数需大于 0，文件大小不能为负数");
      }
    } else if (mode === "orphans") {
      if (
        (orphans.olderDays !== null && orphans.olderDays <= 0) ||
        (orphans.minMB !== null && orphans.minMB < 0)
      ) {
        return t("早于天数需大于 0，文件大小不能为负数");
      }
      if (orphans.olderDays !== null && !Number.isInteger(orphans.olderDays)) {
        return t("早于天数必须为正整数");
      }
    } else if (mode === "cache" && cacheTargets.length === 0) {
      return t("请至少选择一项缓存或数据库维护项");
    }
    return null;
  }, [
    t,
    mode,
    media.olderDays,
    media.minMB,
    media.maxMB,
    media.afterDate,
    media.beforeDate,
    duplicates.minMB,
    orphans.olderDays,
    orphans.minMB,
    cacheTargets.length,
  ]);
  const previewStale = previewState !== null && previewState.signature !== signature;
  const activePreview = previewState && !previewStale ? previewState.preview : null;
  const showDeletedTweetCount = currentRequest.mode === "media" && Boolean(currentRequest.deleteTweets);
  const hasActionableItems = Boolean(
    activePreview &&
      (activePreview.fileCount > 0 ||
        activePreview.recordCount > 0 ||
        (showDeletedTweetCount && activePreview.deletedTweetCount > 0) ||
        (currentRequest.mode === "cache" && (currentRequest.cacheTargets ?? []).includes("vacuum"))),
  );

  const previewMutation = useMutation({
    mutationFn: ({ req, signal }: { req: CleanupRequest; seq: number; signature: string; signal: AbortSignal }) =>
      previewStorageCleanup(req, signal),
    onSuccess: (preview, vars) => {
      if (vars.seq !== previewSeqRef.current) return;
      previewAbortRef.current = null;
      setIsPreviewing(false);
      setPreviewState({ preview, request: vars.req, signature: vars.signature });
    },
    onError: (error, vars) => {
      if (vars.seq !== previewSeqRef.current) return;
      previewAbortRef.current = null;
      setIsPreviewing(false);
      if (vars.signal.aborted) return;
      notifyError(t("扫描预览失败"))(error);
    },
  });

  const cancelPreview = () => {
    if (previewAbortRef.current) {
      previewAbortRef.current.abort();
      previewAbortRef.current = null;
    }
    previewSeqRef.current += 1;
    setIsPreviewing(false);
  };

  const startPreview = () => {
    if (numericValidationError || mediaMissingCondition || executePendingRef.current) return;
    previewAbortRef.current?.abort();
    const controller = new AbortController();
    previewAbortRef.current = controller;
    const seq = ++previewSeqRef.current;
    setIsPreviewing(true);
    previewMutation.mutate({ req: currentRequest, seq, signature, signal: controller.signal });
  };

  const executeMutation = useMutation({
    mutationFn: (req: CleanupRequest) => executeStorageCleanup(req),
    onSuccess: (res) => {
      setConfirmOpen(false);
      setResult(res);
      setPreviewState(null);
      toast.success({
        message: t("清理完成"),
        description: t("已释放 {{value0}}，删除 {{value1}} 个文件", {
          value0: formatBytes(res.reclaimedBytes),
          value1: res.deletedFiles,
        }),
      });
      onCleaned?.();
    },
    onError: notifyError(t("清理失败")),
  });
  executePendingRef.current = executeMutation.isPending;

  const updateMedia = (patch: Partial<MediaState>) => setMedia((prev) => ({ ...prev, ...patch }));
  const userOptions = useMemo(() => {
    const users: LibraryUserSummary[] = options?.users ?? [];
    return [
      { value: "", label: t("全部作者") },
      { value: "unknown", label: t("未识别用户") },
      ...users.map((user) => ({
        value: user.screenName,
        label: `@${user.screenName} (${user.mediaCount} · ${formatBytes(user.totalBytes)})`,
      })),
    ];
  }, [options, t]);
  const targetNameByID = useMemo(() => {
    const map: Record<string, string> = {};
    for (const target of options?.targets ?? []) map[target.id] = target.name || target.id;
    return map;
  }, [options]);

  const renderMediaForm = () => (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-xs text-fg-muted">{t("快捷预设")}</span>
        <Button
          type="tertiary"
          size="small"
          onClick={() =>
            updateMedia({ kinds: ["videos"], olderDays: 90, beforeDate: "", afterDate: "", minMB: null, maxMB: null, user: "", targets: [] })
          }
        >
          {t("90天前视频")}
        </Button>
        <Button
          type="tertiary"
          size="small"
          onClick={() =>
            updateMedia({ kinds: [], olderDays: null, beforeDate: "", afterDate: "", minMB: 50, maxMB: null, user: "", targets: [] })
          }
        >
          {t("大于 50 MB 文件")}
        </Button>
        <Button
          type="tertiary"
          size="small"
          onClick={() =>
            updateMedia({ kinds: [], olderDays: 365, beforeDate: "", afterDate: "", minMB: null, maxMB: null, user: "", targets: [] })
          }
        >
          {t("1年前媒体")}
        </Button>
      </div>
      <div className="grid gap-4 md:grid-cols-2">
        <KindsPicker label={t("媒体类型")} value={media.kinds} onChange={(kinds) => updateMedia({ kinds })} />
        <Field label={t("作者")}>
          <SearchSelect
            ariaLabel={t("作者")}
            value={media.user}
            onChange={(user) => updateMedia({ user })}
            options={userOptions}
            placeholder={t("全部作者")}
            searchPlaceholder={t("搜索作者")}
          />
        </Field>
      </div>
      <Field label={t("存储目标")}>
        <div className="flex flex-col gap-2 pt-1">
          {(options?.targets ?? []).length === 0 ? (
            <span className="text-xs text-fg-muted">{optionsQuery.isLoading ? t("加载中") : t("暂无存储目标统计")}</span>
          ) : (
            (options?.targets ?? []).map((target) => (
              <Checkbox
                key={target.id}
                checked={media.targets.includes(target.id)}
                onChange={(checked) => updateMedia({ targets: toggleValue(media.targets, target.id, checked) })}
                label={
                  <span className="flex flex-wrap items-center gap-2">
                    <span>{target.name || target.id}</span>
                    <Tag size="sm" tone={targetTone(target.type)}>
                      {targetTypeLabel(target.type)}
                    </Tag>
                    <span className="font-mono text-xs text-fg-muted tabular-nums">
                      {target.count} · {formatBytes(target.bytes)}
                    </span>
                  </span>
                }
              />
            ))
          )}
        </div>
      </Field>
      <div className="grid gap-4 md:grid-cols-2">
        <Field label={t("时间依据")}>
          <Select
            ariaLabel={t("时间依据")}
            value={media.dateField}
            options={[
              { value: "created_at", label: t("下载时间") },
              { value: "published_at", label: t("发布时间") },
            ]}
            onChange={(value) => updateMedia({ dateField: value === "published_at" ? "published_at" : "created_at" })}
          />
        </Field>
        <Field label={t("早于天数")}>
          <div className="flex flex-wrap items-center gap-2">
            <NumberInput
              {...integerNumberInputProps}
              aria-label={t("早于天数")}
              min={1}
              step={1}
              value={media.olderDays}
              onChange={(olderDays) => updateMedia({ olderDays })}
              addonAfter={t("天")}
              className="w-32"
            />
            {[30, 90, 180, 365].map((days) => (
              <Button key={days} type="tertiary" size="small" onClick={() => updateMedia({ olderDays: days })}>
                {`${days} ${t("天")}`}
              </Button>
            ))}
          </div>
        </Field>
      </div>
      <div className="grid gap-4 md:grid-cols-2">
        <Field label={t("起始日期")}>
          <Input
            type="date"
            aria-label={t("起始日期")}
            value={media.afterDate}
            onChange={(event) => updateMedia({ afterDate: event.target.value })}
          />
        </Field>
        <Field label={t("截止日期")}>
          <Input
            type="date"
            aria-label={t("截止日期")}
            value={media.beforeDate}
            onChange={(event) => updateMedia({ beforeDate: event.target.value })}
          />
        </Field>
      </div>
      <div className="grid gap-4 md:grid-cols-2">
        <Field label={t("最小大小 (MB)")}>
          <NumberInput
            aria-label={t("最小大小 (MB)")}
            min={0}
            value={media.minMB}
            onChange={(minMB) => updateMedia({ minMB })}
            addonAfter="MB"
          />
        </Field>
        <Field label={t("最大大小 (MB)")}>
          <NumberInput
            aria-label={t("最大大小 (MB)")}
            min={0}
            value={media.maxMB}
            onChange={(maxMB) => updateMedia({ maxMB })}
            addonAfter="MB"
          />
        </Field>
      </div>
      <div className="flex flex-col gap-3 rounded-card border border-line bg-surface-muted/35 p-3.5">
        <div className="flex items-center justify-between gap-3">
          <span className="text-sm font-medium text-fg">{t("排除已星标内容")}</span>
          <Switch
            ariaLabel={t("排除已星标内容")}
            checked={media.excludeStarred}
            onChange={(excludeStarred) => updateMedia({ excludeStarred })}
          />
        </div>
        <div className="flex items-center justify-between gap-3 border-t border-line pt-3">
          <span className="text-sm font-medium text-fg">{t("同时删除关联推文归档")}</span>
          <Switch
            ariaLabel={t("同时删除关联推文归档")}
            checked={media.deleteTweets}
            onChange={(deleteTweets) => updateMedia({ deleteTweets })}
          />
        </div>
        {media.deleteTweets && (
          <Alert
            type="warning"
            message={
              media.excludeStarred
                ? t("仅删除所有关联媒体均被清理且未星标的推文归档。")
                : t("已关闭星标保护：所有关联媒体均被清理的推文归档（含已星标）也会一并删除。")
            }
          />
        )}
      </div>
    </div>
  );

  const renderDuplicatesForm = () => (
    <div className="flex flex-col gap-4">
      <div className="grid gap-4 md:grid-cols-2">
        <Field label={t("保留策略")}>
          <Select
            ariaLabel={t("保留策略")}
            value={duplicates.keepStrategy}
            options={[
              { value: "oldest", label: t("最早归档优先（星标优先）") },
              { value: "newest", label: t("最新归档优先（星标优先）") },
            ]}
            onChange={(value) =>
              setDuplicates((prev) => ({ ...prev, keepStrategy: value === "newest" ? "newest" : "oldest" }))
            }
          />
        </Field>
        <Field label={t("最小大小 (MB)")}>
          <NumberInput
            aria-label={t("重复文件最小大小 (MB)")}
            min={0}
            value={duplicates.minMB}
            onChange={(minMB) => setDuplicates((prev) => ({ ...prev, minMB }))}
            addonAfter="MB"
          />
        </Field>
      </div>
      <KindsPicker
        label={t("媒体类型")}
        value={duplicates.kinds}
        onChange={(kinds) => setDuplicates((prev) => ({ ...prev, kinds }))}
      />
      <p className="text-xs text-fg-muted">
        {t("合并重复副本时保留全部下载与推文记录，仅将重复记录指向保留文件并释放冗余物理副本。")}
      </p>
    </div>
  );

  const renderOrphansForm = () => (
    <div className="flex flex-col gap-4">
      <KindsPicker label={t("媒体类型")} value={orphans.kinds} onChange={(kinds) => setOrphans((prev) => ({ ...prev, kinds }))} />
      <div className="grid gap-4 md:grid-cols-2">
        <Field label={t("早于天数（按修改时间）")}>
          <NumberInput
            {...integerNumberInputProps}
            aria-label={t("早于天数（按修改时间）")}
            min={1}
            step={1}
            value={orphans.olderDays}
            onChange={(olderDays) => setOrphans((prev) => ({ ...prev, olderDays }))}
            addonAfter={t("天")}
          />
        </Field>
        <Field label={t("最小大小 (MB)")}>
          <NumberInput
            aria-label={t("孤儿文件最小大小 (MB)")}
            min={0}
            value={orphans.minMB}
            onChange={(minMB) => setOrphans((prev) => ({ ...prev, minMB }))}
            addonAfter="MB"
          />
        </Field>
      </div>
      <p className="text-xs text-fg-muted">
        {t("仅扫描本地/NAS 存储根中未在数据库登记的残留媒体文件，自动跳过临时文件与隐藏目录。")}
      </p>
    </div>
  );

  const renderCacheForm = () => {
    const cards = [
      {
        key: "thumbnails",
        title: t("缩略图缓存"),
        description: t("离线缩略图与视频预览缓存"),
        stat: `${options?.cache?.thumbnailsCount ?? 0} · ${formatBytes(options?.cache?.thumbnailsBytes ?? 0)}`,
      },
      {
        key: "avatars",
        title: t("头像缓存"),
        description: t("作者头像本地缓存及索引记录"),
        stat: `${options?.cache?.avatarsCount ?? 0} · ${formatBytes(options?.cache?.avatarsBytes ?? 0)}`,
      },
      {
        key: "vacuum",
        title: t("SQLite 数据库压缩"),
        description: t("执行 WAL 检查点与 VACUUM 回收空闲页"),
        stat: `${formatBytes(options?.cache?.databaseBytes ?? 0)} · ${t("可回收")} ${formatBytes(options?.cache?.reclaimableDatabaseBytes ?? 0)}`,
      },
    ] as const;
    return (
      <div className="grid gap-3 md:grid-cols-3">
        {cards.map((item) => {
          const selected = cacheTargets.includes(item.key);
          return (
            <div key={item.key} className={cn("settings-check-card", selected && "is-selected")}>
              <Checkbox
                checked={selected}
                onChange={(checked) => setCacheTargets((prev) => toggleValue(prev, item.key, checked))}
                label={
                  <span className="flex flex-col gap-1">
                    <span className="text-sm font-semibold text-fg">{item.title}</span>
                    <span className="text-xs leading-4 text-fg-muted">{item.description}</span>
                    <span className="font-mono text-xs text-fg-muted tabular-nums">{item.stat}</span>
                  </span>
                }
              />
            </div>
          );
        })}
      </div>
    );
  };

  const renderBreakdown = (preview: CleanupPreview) => {
    const kindEntries = Object.entries(preview.byKind ?? {}).filter(([, item]) => item && item.count > 0);
    const targetEntries = Object.entries(preview.byTarget ?? {}).filter(([, item]) => item && (item.count > 0 || item.bytes > 0));
    return (
      <div className="grid gap-3 md:grid-cols-2">
        {kindEntries.length > 0 && (
          <div className="rounded-md border border-line p-3">
            <div className="mb-2 text-xs font-medium text-fg-muted">{t("按媒体类型释放分布")}</div>
            <div className="flex flex-col gap-1 text-sm">
              {kindEntries.map(([kind, item]) => (
                <div key={kind} className="flex items-center justify-between gap-3">
                  <span className="text-fg">{kindLabel(kind)}</span>
                  <span className="font-mono text-xs text-fg-muted tabular-nums">
                    {item.count} · {formatBytes(item.bytes)}
                  </span>
                </div>
              ))}
            </div>
          </div>
        )}
        {targetEntries.length > 0 && (
          <div className="rounded-md border border-line p-3">
            <div className="mb-2 text-xs font-medium text-fg-muted">{t("按存储目标释放分布")}</div>
            <div className="flex flex-col gap-1 text-sm">
              {targetEntries.map(([targetID, item]) => (
                <div key={targetID} className="flex items-center justify-between gap-3">
                  <span className="break-all text-fg">{targetNameByID[targetID] ?? targetID}</span>
                  <span className="font-mono text-xs text-fg-muted tabular-nums">
                    {item.count} · {formatBytes(item.bytes)}
                  </span>
                </div>
              ))}
            </div>
          </div>
        )}
      </div>
    );
  };

  const renderPreview = () => {
    if (!previewState) return null;
    if (previewStale) {
      return <Alert type="warning" message={t("筛选条件已变更，请重新扫描预览后再执行清理。")} />;
    }
    const preview = activePreview;
    if (!preview) return null;
    return (
      <div className="flex flex-col gap-3">
        <div className={`grid gap-3 sm:grid-cols-2 ${showDeletedTweetCount ? "lg:grid-cols-4" : "lg:grid-cols-3"}`}>
          <div className="settings-danger-callout p-3">
            <div className="text-xs font-medium text-fg-muted">{t("预计释放空间")}</div>
            <div className="mt-1 font-mono text-lg font-semibold text-danger tabular-nums">{formatBytes(preview.reclaimableBytes)}</div>
          </div>
          <div className="rounded-card border border-line bg-surface p-3">
            <div className="text-xs font-medium text-fg-muted">{t("命中文件数")}</div>
            <div className="mt-1 font-mono text-lg font-semibold text-fg tabular-nums">{preview.fileCount}</div>
          </div>
          <div className="rounded-card border border-line bg-surface p-3">
            <div className="text-xs font-medium text-fg-muted">{t("影响记录数")}</div>
            <div className="mt-1 font-mono text-lg font-semibold text-fg tabular-nums">{preview.recordCount}</div>
          </div>
          {showDeletedTweetCount && (
            <div className="rounded-card border border-line bg-surface p-3">
              <div className="text-xs font-medium text-fg-muted">{t("同时删除推文数")}</div>
              <div className="mt-1 font-mono text-lg font-semibold text-warning tabular-nums">{preview.deletedTweetCount}</div>
            </div>
          )}
        </div>
        {renderBreakdown(preview)}
        {(preview.warnings ?? []).map((warning) => (
          <Alert key={warning} type="warning" message={warning} />
        ))}
        {preview.samples && preview.samples.length > 0 && (
          <details className="rounded-md border border-line p-3">
            <summary className="cursor-pointer text-sm font-medium text-fg">
              {t("查看样本明细 ({{value0}})", { value0: preview.samples.length })}
            </summary>
            <div className="mt-2 overflow-x-auto">
              <table className="w-full min-w-[32rem] text-left text-xs">
                <thead>
                  <tr className="text-fg-muted">
                    <th className="py-1 pr-2 font-medium">{t("路径")}</th>
                    <th className="py-1 pr-2 font-medium">{t("媒体类型")}</th>
                    <th className="py-1 pr-2 font-medium">{t("作者")}</th>
                    <th className="py-1 pr-2 font-medium">{t("存储目标")}</th>
                    <th className="py-1 pr-2 text-right font-medium">{t("大小")}</th>
                  </tr>
                </thead>
                <tbody>
                  {preview.samples.map((sample, index) => (
                    <tr key={`${sample.path}-${index}`} className="border-t border-line">
                      <td className="max-w-[18rem] break-all py-1 pr-2 text-fg">{sample.path}</td>
                      <td className="py-1 pr-2 text-fg">{kindLabel(sample.kind)}</td>
                      <td className="py-1 pr-2 text-fg">{sample.user ? `@${sample.user}` : "—"}</td>
                      <td className="py-1 pr-2 text-fg">
                        {sample.targetName ?? targetNameByID[sample.targetId ?? ""] ?? sample.targetId ?? "—"}
                      </td>
                      <td className="py-1 pr-2 text-right font-mono tabular-nums text-fg-muted">
                        {formatBytes(sample.bytes)}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            {preview.truncated && (
              <div className="mt-2 text-xs text-fg-muted">{t("仅显示前 {{value0}} 条样本", { value0: 50 })}</div>
            )}
          </details>
        )}
      </div>
    );
  };

  const confirmSummary = activePreview
    ? t("将清理 {{value0}} 个文件，预计释放 {{value1}}。", {
        value0: activePreview.fileCount,
        value1: formatBytes(activePreview.reclaimableBytes),
      })
    : "";

  return (
    <div ref={rootRef} id="storage-cleanup-panel" tabIndex={-1} className="min-w-0">
      <Card
        className="settings-subcard"
        header={
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 className="m-0 flex items-center gap-2 text-sm font-semibold leading-5 text-fg">
                <Trash2 size={15} className="shrink-0 text-danger" aria-hidden="true" />
                <span>{t("存储空间清理")}</span>
              </h3>
              <p className="m-0 mt-1 text-xs text-fg-muted">
                {t("支持按条件清理媒体、合并重复文件、清理孤儿文件以及缓存与数据库压缩。")}
              </p>
            </div>
            {options && (
              <div className="flex flex-wrap items-center gap-2 text-xs text-fg-muted">
                <Tag size="sm" tone={(options.duplicateGroups ?? 0) > 0 ? "warning" : "neutral"} className="tabular-nums">
                  {t("重复文件组")}: {options.duplicateGroups ?? 0} · {formatBytes(options.duplicateBytes ?? 0)}
                </Tag>
              </div>
            )}
          </div>
        }
      >
        <div className="flex flex-col gap-4">
          {optionsQuery.isError && (
            <Alert
              type="error"
              message={optionsQuery.error.message}
              action={
                <Button type="tertiary" size="small" icon={<RefreshCw size={14} />} onClick={() => void optionsQuery.refetch()}>
                  {t("重试")}
                </Button>
              }
            />
          )}
          <Tabs
            value={mode}
            onChange={(value) => setMode(value as CleanupMode)}
            type="line"
            items={[
              { key: "media", label: t("按条件清理"), children: mode === "media" ? renderMediaForm() : null },
              { key: "duplicates", label: t("重复文件"), children: mode === "duplicates" ? renderDuplicatesForm() : null },
              { key: "orphans", label: t("孤儿文件"), children: mode === "orphans" ? renderOrphansForm() : null },
              { key: "cache", label: t("缓存与数据库"), children: mode === "cache" ? renderCacheForm() : null },
            ]}
          />
          {numericValidationError && <Alert type="error" message={numericValidationError} />}
          {!numericValidationError && mediaMissingCondition && (
            <Alert type="info" message={t("请至少选择一项筛选条件后再扫描预览")} />
          )}
          <div className="settings-cleanup-toolbar">
            <div className="flex flex-wrap items-center gap-2">
              <Button
                type="tertiary"
                icon={<ScanSearch size={16} />}
                loading={isPreviewing}
                disabled={Boolean(numericValidationError) || mediaMissingCondition || executeMutation.isPending}
                onClick={startPreview}
              >
                {t("扫描预览")}
              </Button>
              {isPreviewing && (
                <Button type="tertiary" size="small" onClick={cancelPreview}>
                  {t("取消扫描")}
                </Button>
              )}
              {previewStale && <span className="text-xs font-medium text-warning">{t("条件已变更，需重新扫描预览")}</span>}
            </div>
            <Button
              type="danger"
              theme={hasActionableItems && !previewStale ? "solid" : "light"}
              icon={<Play size={16} />}
              disabled={Boolean(numericValidationError) || mediaMissingCondition || !hasActionableItems || previewStale || executeMutation.isPending}
              onClick={() => {
                if (numericValidationError || mediaMissingCondition || !activePreview || previewStale || executeMutation.isPending) return;
                setConfirmOpen(true);
              }}
            >
              {t("执行清理")}
            </Button>
          </div>
          {renderPreview()}
          {result && (
            <div className="flex flex-col gap-2">
              <Alert
                type="success"
                message={t("清理完成")}
                description={t("已释放 {{value0}}，删除 {{value1}} 个文件", {
                  value0: formatBytes(result.reclaimedBytes),
                  value1: result.deletedFiles,
                })}
              />
              {result.warnings?.map((warning) => (
                <Alert key={warning} type="warning" message={warning} />
              ))}
            </div>
          )}
        </div>
      </Card>
      <Modal
        open={confirmOpen}
        onClose={() => {
          if (!executeMutation.isPending) setConfirmOpen(false);
        }}
        title={t("确认执行存储清理")}
        description={t("清理操作不可恢复，请确认已核对预览结果。")}
        footer={
          <div className="flex justify-end gap-2">
            <Button
              type="tertiary"
              disabled={executeMutation.isPending}
              onClick={() => setConfirmOpen(false)}
            >
              {t("取消")}
            </Button>
            <Button
              type="danger"
              loading={executeMutation.isPending}
              disabled={Boolean(numericValidationError) || !activePreview || previewStale || executeMutation.isPending}
              onClick={() => {
                if (numericValidationError || !activePreview || previewStale || executeMutation.isPending) return;
                executeMutation.mutate(currentRequest);
              }}
            >
              {t("确认执行")}
            </Button>
          </div>
        }
      >
        {activePreview && (
          <div className="flex flex-col gap-3 text-sm text-fg">
            <div>{confirmSummary}</div>
            <div className="flex flex-wrap items-center gap-2 text-xs text-fg-muted">
              <Tag size="sm" tone="brand">
                {modeLabel(currentRequest.mode)}
              </Tag>
              <span>{t("影响记录数")}: {activePreview.recordCount}</span>
              {showDeletedTweetCount && activePreview.deletedTweetCount > 0 && (
                <span>{t("同时删除推文数")}: {activePreview.deletedTweetCount}</span>
              )}
              {showDeletedTweetCount && (
                <span>
                  {t("同时删除关联推文归档")}:{" "}
                  {currentRequest.excludeStarred !== false
                    ? t("仅删除所有关联媒体均被清理且未星标的推文归档。")
                    : t("已关闭星标保护：所有关联媒体均被清理的推文归档（含已星标）也会一并删除。")}
                </span>
              )}
            </div>
            {(activePreview.warnings ?? []).length > 0 && (
              <div className="flex flex-col gap-2">
                {activePreview.warnings.map((warning) => (
                  <Alert key={warning} type="warning" message={warning} />
                ))}
              </div>
            )}
          </div>
        )}
      </Modal>
    </div>
  );
}
