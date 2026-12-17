import i18n, { t, useTranslation } from "../../lib/i18n";
import { Bookmark, Check, Copy, FolderSync, Heart, HelpCircle, Image as ImageIcon, Link as LinkIcon, List as ListIcon, MessageSquareText, RotateCcw, ScanSearch, Search, User, UserPlus, type LucideIcon } from "lucide-react";
import React, { useEffect, useRef, useState } from "react";
import type { JobKind } from "../../lib/api";
import { cn } from "../../lib/cn";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Empty from "@douyinfe/semi-ui/lib/es/empty";
import List from "@douyinfe/semi-ui/lib/es/list";
import { ListSkeleton as UiListSkeleton, LoadingOverlay } from "../semi/feedback";
import { Tooltip } from "../semi/overlays";
import { Pagination as UiPagination } from "../semi/data";
import { toast } from "../semi/toast";

export const fullWidthStyle: React.CSSProperties = { width: "100%" };

export const defaultListPageSizeOptions = [5, 10, 20, 50];
export const tablePageSizeOptions = [10, 20, 50, 100];
export const failedTweetPageSizeOptions = [10, 20, 50];

export function ListSkeleton({ rows = 4, avatar = true }: { rows?: number; avatar?: boolean }) {
  useTranslation();
  return <UiListSkeleton rows={rows} avatar={avatar} />;
}

export function LoadingSurface({
  children,
  loading,
  tip = t("加载中"),
}: {
  children: React.ReactNode;
  loading?: boolean;
  tip?: string;
}) {
  useTranslation();
  return (
    <LoadingOverlay loading={!!loading} tip={tip}>
      <div className="min-w-0">{children}</div>
    </LoadingOverlay>
  );
}

export function useClientPagination<TItem>(items: TItem[], initialPageSize = 5) {
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(initialPageSize);
  const total = items.length;
  const maxPage = Math.max(1, Math.ceil(total / pageSize));
  const currentPage = Math.min(page, maxPage);

  useEffect(() => {
    setPage((current) => Math.min(current, maxPage));
  }, [maxPage]);

  const start = (currentPage - 1) * pageSize;
  const pagedItems = items.slice(start, start + pageSize);

  function handleChange(nextPage: number, nextPageSize?: number) {
    if (nextPageSize && nextPageSize !== pageSize) {
      setPageSize(nextPageSize);
      setPage(1);
      return;
    }
    setPage(nextPage);
  }

  return {
    items: pagedItems,
    page: currentPage,
    pageSize,
    total,
    onChange: handleChange,
  };
}

export function AppPagination({
  current,
  itemName,
  onChange,
  pageSize,
  pageSizeOptions,
  simple,
  total,
}: {
  current: number;
  itemName: string;
  onChange: (page: number, pageSize: number) => void;
  pageSize: number;
  pageSizeOptions?: number[];
  simple?: boolean;
  total: number;
}) {
  useTranslation();
  return (
    <div className="flex w-full justify-end">
      <UiPagination
        page={current}
        pageSize={pageSize}
        pageSizeOptions={pageSizeOptions}
        total={total}
        totalLabel={(count) => (simple ? undefined : t("共 {{value0}} {{value1}}", { value0: count, value1: itemName }))}
        onPageChange={(p) => onChange(p, pageSize)}
        onPageSizeChange={(ps) => onChange(1, ps)}
      />
    </div>
  );
}

export function PaginatedList<TItem>({
  bordered = true,
  emptyDescription,
  itemName,
  items,
  loading,
  maxHeight,
  pageSize = 5,
  renderItem,
  simplePagination = false,
  skeletonRows = pageSize,
  listClassName,
}: {
  bordered?: boolean;
  emptyDescription: string;
  itemName: string;
  items: TItem[];
  loading?: boolean;
  maxHeight?: number;
  pageSize?: number;
  renderItem: (item: TItem) => React.ReactNode;
  simplePagination?: boolean;
  skeletonRows?: number;
  size?: "small" | "default" | "large";
  listClassName?: string;
}) {
  useTranslation();
  const pagination = useClientPagination(items, pageSize);

  if (loading && items.length === 0) {
    return <ListSkeleton rows={skeletonRows} />;
  }

  if (items.length === 0) {
    return (
      <div className="flex w-full flex-col gap-2">
        <Empty description={emptyDescription} className="my-2" />
        <AppPagination
          current={pagination.page}
          itemName={itemName}
          pageSize={pagination.pageSize}
          simple={simplePagination}
          total={pagination.total}
          onChange={pagination.onChange}
        />
      </div>
    );
  }

  return (
    <LoadingSurface loading={loading}>
      <div className="flex w-full flex-col gap-2">
        <div style={maxHeight ? { maxHeight, overflow: "auto" } : undefined}>
          <List
            bordered={bordered}
            split
            className={cn("w-full", listClassName)}
            dataSource={pagination.items}
            renderItem={(item, index) => (
              <List.Item key={`${pagination.page}-${index}`} className="p-3 transition-colors hover:bg-surface-hover">
                {renderItem(item)}
              </List.Item>
            )}
          />
        </div>
        <AppPagination
          current={pagination.page}
          itemName={itemName}
          pageSize={pagination.pageSize}
          simple={simplePagination}
          total={pagination.total}
          onChange={pagination.onChange}
        />
      </div>
    </LoadingSurface>
  );
}

// 明文 HTTP（局域网部署的常态）下 navigator.clipboard 是 undefined，
// 直接调用会在事件处理里抛 TypeError。这里逐级降级到 execCommand，
// 返回真实结果交给调用方提示，不再无条件报“已复制”。
export async function writeClipboard(text: string) {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // 权限被拒时继续走 execCommand 兜底
  }
  try {
    const textarea = document.createElement("textarea");
    textarea.value = text;
    textarea.style.position = "fixed";
    textarea.style.opacity = "0";
    document.body.appendChild(textarea);
    textarea.select();
    const copied = document.execCommand("copy");
    textarea.remove();
    return copied;
  } catch {
    return false;
  }
}

export async function copyToClipboard(text: string, label = t("路径")) {
  const copied = await writeClipboard(text);
  if (copied) {
    toast.success({
      message: t("复制成功"),
      description: t("已复制{{value0}}到剪贴板", { value0: label }),
    });
  } else {
    toast.warning({
      message: t("复制失败"),
      description: t("当前浏览器环境不支持自动复制，请手动复制{{value0}}", { value0: label }),
    });
  }
  return copied;
}

export function CopyButton({ value, label }: { value: string; label: string }) {
  useTranslation();
  const [copied, setCopied] = useState(false);
  const copiedTimer = useRef<number | undefined>(undefined);

  useEffect(() => () => window.clearTimeout(copiedTimer.current), []);

  async function handleCopy() {
    if (await writeClipboard(value)) {
      setCopied(true);
      window.clearTimeout(copiedTimer.current);
      copiedTimer.current = window.setTimeout(() => setCopied(false), 1200);
      return;
    }
    setCopied(false);
    toast.warning({
      message: t("复制失败"),
      description: t("当前浏览器环境不支持自动复制，请手动复制{{value0}}", { value0: label }),
    });
  }

  return (
    <Tooltip content={copied ? t("已复制") : label}>
      <Button
        theme="borderless"
        type={copied ? "primary" : "tertiary"}
        icon={copied ? <Check className="size-4 text-success" /> : <Copy className="size-4" />}
        onClick={handleCopy}
        aria-label={label}
      />
    </Tooltip>
  );
}

export function formatIntervalMinutes(minutes: number) {
  if (!Number.isFinite(minutes) || minutes <= 0) {
    return t("未设置");
  }
  if (minutes % 1440 === 0) {
    const days = minutes / 1440;
    return t("每 {{value0}} 天", { value0: days, count: days });
  }
  if (minutes % 60 === 0) {
    const hours = minutes / 60;
    return t("每 {{value0}} 小时", { value0: hours, count: hours });
  }
  return t("每 {{value0}} 分钟", { value0: minutes, count: minutes });
}

// Reuse formatters across table rows and media cards in each language.
const dateTimeOptions: Intl.DateTimeFormatOptions = {
  year: "numeric",
  month: "2-digit",
  day: "2-digit",
  hour: "2-digit",
  minute: "2-digit",
};
const dateTimeFormatters = {
  "zh-CN": new Intl.DateTimeFormat("zh-CN", dateTimeOptions),
  en: new Intl.DateTimeFormat("en", dateTimeOptions),
};

export function formatDateTime(value: string) {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    return value;
  }
  return dateTimeFormatters[i18n.resolvedLanguage === "en" ? "en" : "zh-CN"].format(date);
}

export function clampPercent(value: number) {
  if (!Number.isFinite(value)) {
    return 0;
  }
  return Math.min(100, Math.max(0, Math.round(value * 100)));
}

const jobKindIcons: Record<string, LucideIcon> = {
  tweet_link: LinkIcon,
  media_url: ImageIcon,
  user: User,
  list: ListIcon,
  following: UserPlus,
  bookmarks: Bookmark,
  likes: Heart,
  thread: MessageSquareText,
  search: Search,
  failed_retry: RotateCcw,
  asset_migration: FolderSync,
  media_dedup: ScanSearch,
};

/** 任务类型图标：与「新建任务」各归档入口保持同一套视觉语言。 */
export function JobKindIcon({ kind, className }: { kind: JobKind; className?: string }) {
  const Icon = jobKindIcons[kind] ?? HelpCircle;
  return <Icon aria-hidden="true" className={cn("size-3.5 shrink-0", className)} />;
}

export function kindLabel(kind: JobKind) {
  const labels: Record<string, string> = {
    tweet_link: t("单条推文"),
    media_url: t("媒体地址"),
    user: t("用户归档"),
    list: t("列表归档"),
    following: t("关注归档"),
    bookmarks: t("书签归档"),
    likes: t("点赞归档"),
    thread: t("长串归档"),
    search: t("搜索归档"),
    failed_retry: t("失败重试"),
    asset_migration: t("storage.migrationJob"),
    media_dedup: t("媒体去重"),
  };
  return labels[kind] ?? t("未知类型");
}

export function mediaTypeLabel(type: "photo" | "video" | "animated_gif" | "file") {
  return {
    photo: t("图片"),
    video: t("视频"),
    animated_gif: "GIF",
    file: t("文件"),
  }[type];
}

export function getErrorMessage(error: unknown) {
  if (error instanceof Error) {
    return error.message;
  }
  if (typeof error === "string") {
    return error;
  }
  return t("未知错误");
}

export function notifyError(title: string) {
  return (error: unknown) => {
    toast.error({
      message: title,
      description: getErrorMessage(error),
    });
  };
}
