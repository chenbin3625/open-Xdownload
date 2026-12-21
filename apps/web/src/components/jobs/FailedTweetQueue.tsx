import { t, useTranslation } from "../../lib/i18n";
import { AlertCircle, RotateCcw, Trash2 } from "lucide-react";
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import {
  deleteFailedTweet,
  getFailedTweets,
  retryFailedTweets,
  dashboardMetaQueryRoot,
  failedTweetQueryRoot,
  jobsQueryRoot,
  type DashboardPagination,
} from "../../lib/api";
import { formatDateTime, notifyError } from "../../lib/format";
import {
  AppPagination,
  CopyButton,
  LoadingSurface,
} from "../common/CommonUI";

const failedTweetPageSizeOptions = [10, 20, 50];
import Button from "@douyinfe/semi-ui/lib/es/button";
import Typography from "@douyinfe/semi-ui/lib/es/typography";
import { IconButton } from "../semi/button";
import { Popconfirm } from "../semi/overlays";
import { Tag } from "../semi/data";
import { Alert, Empty, ListSkeleton } from "../semi/feedback";
import { toast } from "../semi/toast";

export function FailedTweetQueue({ total }: { total: number }) {
  useTranslation();
  const queryClient = useQueryClient();
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(10);
  const [deletingIds, setDeletingIds] = useState<Set<number>>(() => new Set());
  const deletingIdsRef = useRef<Set<number>>(new Set());
  const retryAllPendingRef = useRef(false);

  const failedTweetsQuery = useQuery({
    queryKey: [...failedTweetQueryRoot, page, pageSize],
    queryFn: ({ signal }) => getFailedTweets({ page, pageSize, signal }),
    placeholderData: keepPreviousData,
  });

  const fallbackPagination: DashboardPagination = {
    page,
    pageSize,
    total,
    totalPages: total > 0 ? Math.ceil(total / pageSize) : 0,
  };

  const pageItems = failedTweetsQuery.data?.items ?? [];
  const pagination = failedTweetsQuery.data?.pagination ?? fallbackPagination;

  useEffect(() => {
    if (!failedTweetsQuery.data || failedTweetsQuery.isPlaceholderData) return;
    const maxPage = Math.max(1, pagination.totalPages);
    if (page > maxPage) {
      setPage(maxPage);
    } else if (failedTweetsQuery.isSuccess && !failedTweetsQuery.isFetching && page > 1 && pageItems.length === 0) {
      setPage((current) => Math.max(1, current - 1));
    }
  }, [page, pagination.totalPages, failedTweetsQuery.data, failedTweetsQuery.isPlaceholderData, failedTweetsQuery.isSuccess, failedTweetsQuery.isFetching, pageItems.length]);

  const refreshFailedTweets = (includeJobs = false) => {
    queryClient.invalidateQueries({ queryKey: failedTweetQueryRoot });
    queryClient.invalidateQueries({ queryKey: dashboardMetaQueryRoot });
    if (includeJobs) {
      queryClient.invalidateQueries({ queryKey: jobsQueryRoot });
    }
  };

  const retryAll = useMutation({
    mutationFn: retryFailedTweets,
    onSuccess: (job) => {
      refreshFailedTweets(true);
      toast.success({
        message: t("失败推文已加入重试"),
        description: job.title || t("已创建重试任务"),
      });
    },
    onError: notifyError(t("重试失败")),
    onSettled: () => {
      retryAllPendingRef.current = false;
    },
  });

  const removeOne = useMutation({
    mutationFn: deleteFailedTweet,
    onSettled: (_data, _error, id) => {
      if (deletingIdsRef.current.delete(id)) {
        setDeletingIds(new Set(deletingIdsRef.current));
      }
    },
    onSuccess: () => {
      refreshFailedTweets();
      toast.success({ message: t("失败记录已删除") });
    },
    onError: notifyError(t("删除失败")),
  });

  const handleRetryAll = () => {
    if (pagination.total === 0 || retryAllPendingRef.current) return;
    retryAllPendingRef.current = true;
    retryAll.mutate();
  };

  const handleDeleteOne = (id: number) => {
    if (deletingIdsRef.current.has(id)) return;
    deletingIdsRef.current.add(id);
    setDeletingIds(new Set(deletingIdsRef.current));
    removeOne.mutate(id);
  };

  return (
    <div className="failed-tweet-queue flex w-full flex-col gap-3">
      <div className="failed-tweet-toolbar">
        <div className="failed-tweet-toolbar-info">
          <span className="failed-tweet-toolbar-dot" data-empty={pagination.total === 0 ? "true" : undefined} aria-hidden="true" />
          <span className="failed-tweet-summary">
            {pagination.total > 0 ? t("共 {{value0}} 条失败记录", { value0: pagination.total }) : t("暂无失败记录")}
          </span>
        </div>
        <div className="flex items-center gap-2">
          <Button
            type={pagination.total > 0 ? "primary" : "tertiary"}
            theme={pagination.total > 0 ? "light" : "borderless"}
            icon={<RotateCcw className="size-4" />}
            loading={retryAll.isPending}
            disabled={pagination.total === 0 || retryAll.isPending}
            aria-busy={retryAll.isPending}
            onClick={handleRetryAll}
          >
            {t("全部重试")}</Button>
        </div>
      </div>

      {failedTweetsQuery.isError ? (
        <Alert
          type="error"
          showIcon
          message={t("失败队列加载失败")}
          description={failedTweetsQuery.error.message}
          action={
            <Button
              type="tertiary"
              loading={failedTweetsQuery.isFetching}
              disabled={failedTweetsQuery.isFetching}
              aria-busy={failedTweetsQuery.isFetching}
              onClick={() => void failedTweetsQuery.refetch()}
            >
              {t("重试")}</Button>
          }
        />
      ) : failedTweetsQuery.isLoading && pageItems.length === 0 ? (
        <ListSkeleton rows={pageSize} />
      ) : pageItems.length === 0 ? (
        <Empty description={t("暂无失败推文")} className="failed-tweet-empty py-8" />
      ) : (
        <LoadingSurface loading={failedTweetsQuery.isFetching}>
          <div className="failed-tweet-list">
            {pageItems.map((item) => (
              <div key={item.id} className="failed-tweet-row">
                <div className="flex min-w-0 flex-1 items-start gap-3">
                  <div className="failed-tweet-icon" aria-hidden="true">
                    <AlertCircle className="size-4" />
                  </div>
                  <div className="min-w-0 flex-1 space-y-1.5">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-sm font-semibold text-fg truncate" title={item.jobTitle || item.tweetId}>
                        {item.jobTitle || item.tweetId}
                      </span>
                      <Tag tone="neutral" size="sm">
                        {item.userScreenName ? `@${item.userScreenName}` : item.userId || t("未知用户")}
                      </Tag>
                    </div>
                    <div className="failed-tweet-error">
                      <Typography.Text
                        type="danger"
                        title={item.error}
                        className="block max-w-full truncate text-xs"
                      >
                        {item.error || t("未知错误")}
                      </Typography.Text>
                    </div>
                    <div className="failed-tweet-meta">
                      <span className="failed-tweet-id tabular-nums">{t("推文 ")}{item.tweetId}</span>
                      <span className="tabular-nums">{formatDateTime(item.updatedAt || item.createdAt)}</span>
                      {item.entityName && <span className="truncate">{item.entityName}</span>}
                    </div>
                  </div>
                </div>

                <div className="failed-tweet-actions">
                  <CopyButton value={item.tweetId} label={t("复制推文 ID")} />
                  <Popconfirm
                    title={t("删除失败记录")}
                    description={t("确认删除这条失败记录？")}
                    okText={t("删除")}
                    cancelText={t("取消")}
                    disabled={deletingIds.has(item.id)}
                    onConfirm={() => handleDeleteOne(item.id)}
                  >
                    <IconButton
                      theme="borderless"
                      type="danger"
                      icon={<Trash2 className="size-4 text-danger" />}
                      loading={deletingIds.has(item.id)}
                      disabled={deletingIds.has(item.id)}
                      aria-busy={deletingIds.has(item.id)}
                      aria-label={t("删除此条记录")}
                    />
                  </Popconfirm>
                </div>
              </div>
            ))}
          </div>
        </LoadingSurface>
      )}

      <AppPagination
        current={pagination.page}
        itemName={t("条记录")}
        pageSize={pagination.pageSize}
        pageSizeOptions={failedTweetPageSizeOptions}
        total={pagination.total}
        onChange={(nextPage, nextPageSize) => {
          setPage(nextPageSize === pageSize ? nextPage : 1);
          setPageSize(nextPageSize);
        }}
      />
    </div>
  );
}
