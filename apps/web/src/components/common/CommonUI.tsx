import { t, useTranslation } from "../../lib/i18n";
import { Bookmark, Check, Copy, FolderSync, Heart, HelpCircle, Image as ImageIcon, Link as LinkIcon, List as ListIcon, MessageSquareText, RotateCcw, Search, User, UserPlus, type LucideIcon } from "lucide-react";
import React, { useEffect, useRef, useState } from "react";
import type { JobKind } from "../../lib/api";
import { cn } from "../../lib/cn";
import {
  clampPercent,
  copyToClipboard,
  formatDateTime,
  formatIntervalMinutes,
  getErrorMessage,
  kindLabel,
  notifyError,
  writeClipboard,
} from "../../lib/format";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Empty from "@douyinfe/semi-ui/lib/es/empty";
import List from "@douyinfe/semi-ui/lib/es/list";
import { ListSkeleton, LoadingOverlay } from "../semi/feedback";
import { Tooltip } from "../semi/overlays";
import { Pagination as UiPagination } from "../semi/data";
import { toast } from "../semi/toast";

export {
  clampPercent,
  copyToClipboard,
  formatDateTime,
  formatIntervalMinutes,
  getErrorMessage,
  kindLabel,
  notifyError,
  writeClipboard,
};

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

function useClientPagination<TItem>(items: TItem[], initialPageSize = 5) {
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
  getItemKey,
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
  getItemKey?: (item: TItem, index: number) => React.Key;
  itemName: string;
  items: TItem[];
  loading?: boolean;
  maxHeight?: number;
  pageSize?: number;
  renderItem: (item: TItem) => React.ReactNode;
  simplePagination?: boolean;
  skeletonRows?: number;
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
              <List.Item
                key={getItemKey ? getItemKey(item, (pagination.page - 1) * pagination.pageSize + index) : `${pagination.page}-${index}`}
                className="p-3 transition-colors hover:bg-surface-hover"
              >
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
};

/** 任务类型图标：与「新建任务」各归档入口保持同一套视觉语言。 */
export function JobKindIcon({ kind, className }: { kind: JobKind; className?: string }) {
  const Icon = jobKindIcons[kind] ?? HelpCircle;
  return <Icon aria-hidden="true" className={cn("size-3.5 shrink-0", className)} />;
}
