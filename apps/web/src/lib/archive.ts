import { api, LONG_TIMEOUT_MS, type AssetKind, type DeleteResult, type DownloadRecord, type Job, type TagRecord, type TweetData } from "./api";

export interface ArchivedTweet extends TweetData {
  jobIds: number[]; bodyStatus: string; mediaStatus: string; mediaError?: string;
  downloads: DownloadRecord[]; archivedAt: string;
  starred?: boolean;
  tags?: TagRecord[];
}
export interface TweetAuthor { value: string; label: string }
// 游标模式（请求带 cursor 参数）额外返回 nextCursor/hasMore；后续页的 pagination.total 为 0，只有第一页的 total 有效。
export interface TweetPage { items: ArchivedTweet[]; pagination: { page: number; pageSize: number; total: number; totalPages: number }; nextCursor?: string; hasMore?: boolean }
export interface TweetSync { userId: string; lastId: string; cursor: string; headId: string; status: string; error: string; count: number; updatedAt: string }
export interface StorageTarget { id: string; name: string; type: "local" | "nas" | "s3"; version: number; root?: string; endpoint?: string; region?: string; bucket?: string; accessKey?: string; secretKey?: string; sessionToken?: string; accessKeyEnv?: string; secretKeyEnv?: string }
export interface AssetRule { targetId: string; prefix: string; directoryTemplate: string; filenameTemplate: string; directoryTemplateSet?: boolean; separateFolder?: boolean }
export interface StorageDocument { version: number; enabled: boolean; targets: StorageTarget[]; default: AssetRule; rules: Partial<Record<AssetKind, AssetRule>>; thumbnail?: { width: number; height: number; format: string; quality: number } }
export const storageQueryKey = ["storage-document"];
export const tweetsQueryKey = ["tweet-archive"];
// 推文页无限时间线的缓存根键。刻意不放在 tweetsQueryKey 前缀下：SSE 事件会按该前缀
// invalidate/refetch，若时间线在其下，每次事件都会顺序重拉全部已加载页。
export const tweetsFeedQueryRoot = ["tweet-archive-feed"];
export const tweetAuthorsQueryKey = ["tweet-authors"];
export const getStorage = async (signal?: AbortSignal) => {
  const document = await api<StorageDocument>("/api/storage", { signal });
  if (!document.default || !Array.isArray(document.targets) || !document.rules) throw new Error("Invalid storage configuration response");
  return document;
};
export const saveStorage = (document: StorageDocument) => api<StorageDocument>("/api/storage", { method: "PUT", body: JSON.stringify(document) });
export const getTweets = (query: URLSearchParams, signal?: AbortSignal) => api<TweetPage>(`/api/archive/tweets?${query}`, { signal });
export interface TweetAuthorQuery {
  q?: string;
  limit?: number;
  offset?: number;
  signal?: AbortSignal;
}
export const getTweetAuthors = (options: TweetAuthorQuery = {}) => {
  const params = new URLSearchParams();
  if (options.q?.trim()) params.set("q", options.q.trim());
  if (options.limit && options.limit > 0) params.set("limit", String(options.limit));
  if (options.offset && options.offset > 0) params.set("offset", String(options.offset));
  const query = params.toString();
  return api<TweetAuthor[] | null>(`/api/archive/authors${query ? `?${query}` : ""}`, { signal: options.signal })
    .then(data => (Array.isArray(data) ? data : []));
};
// 时间导航：与列表相同筛选条件下每个发布年月（UTC，YYYY-MM）的推文数，按年月倒序。
export interface TweetMonth { month: string; count: number }
export const getTweetMonths = async (query: URLSearchParams, signal?: AbortSignal) => {
  const data = await api<{ items?: TweetMonth[] }>(`/api/archive/tweets/months?${query}`, { signal });
  return Array.isArray(data?.items) ? data.items : [];
};
export const getTweetProgress = (signal?: AbortSignal) => api<{ items: TweetSync[] }>("/api/archive/progress", { signal });
export const retryTweetMedia = (id: string) => api<Job>(`/api/archive/tweets/${encodeURIComponent(id)}/retry-media`, { method: "POST" });
export const migrateStorage = () => api<Job>("/api/storage/migrate", { method: "POST" });
export const getTweetThread = (tweetId: string, signal?: AbortSignal) =>
  api<{ items: ArchivedTweet[] }>(`/api/archive/tweets/${encodeURIComponent(tweetId)}/thread`, { signal });
export const setTweetStar = (tweetId: string, starred: boolean) =>
  api<{ starred: boolean }>(`/api/archive/tweets/${encodeURIComponent(tweetId)}/star`, { method: "POST", body: JSON.stringify({ starred }) });
export const setTweetTags = (tweetId: string, tagIds: number[]) =>
  api<{ tags: TagRecord[] }>(`/api/archive/tweets/${encodeURIComponent(tweetId)}/tags`, { method: "PUT", body: JSON.stringify({ tagIds }) });
export interface TweetBatchDeleteFilter {
  search?: string;
  author?: string;
  mediaType?: string;
  id?: string;
  conversationId?: string;
  retweets?: string;
  from?: string;
  to?: string;
  jobId?: number;
  starred?: boolean;
  tagId?: number;
  collectionId?: number;
}
export const deleteTweet = (tweetId: string, deleteFiles = false) =>
  api<DeleteResult>(`/api/archive/tweets/${encodeURIComponent(tweetId)}${deleteFiles ? "?deleteFiles=1" : ""}`, { method: "DELETE" });
export const batchDeleteTweets = (ids: string[], deleteFiles = false) =>
  api<DeleteResult>("/api/archive/tweets/batch-delete", { method: "POST", body: JSON.stringify({ ids, deleteFiles }) });
export const batchDeleteTweetsByFilter = (
  filter: TweetBatchDeleteFilter,
  options?: { deleteFiles?: boolean; deleteAll?: boolean },
) =>
  api<DeleteResult>("/api/archive/tweets/batch-delete", {
    method: "POST",
    body: JSON.stringify({
      filter,
      deleteFiles: Boolean(options?.deleteFiles),
      deleteAll: Boolean(options?.deleteAll),
    }),
  });

/** 合并推文/媒体归档的用户摘要，用于“按用户清理”的检索列表。 */
export interface ArchivedUserSummary {
  userId?: string;
  screenName: string;
  displayName: string;
  avatarUrl?: string;
  tweetCount: number;
  mediaCount: number;
  totalBytes: number;
  latestAt: string;
}

export interface ArchivedUsersPagination {
  page: number;
  pageSize: number;
  total: number;
  totalPages: number;
}

export interface ArchivedUsersPage {
  items: ArchivedUserSummary[];
  pagination: ArchivedUsersPagination;
}

export interface ArchivedUsersQuery {
  q?: string;
  page?: number;
  pageSize?: number;
  sort?: "latest_desc" | "bytes_desc" | "tweets_desc";
  signal?: AbortSignal;
}

export interface UserCleanupJobRef {
  id: number;
  kind: string;
  status: string;
  title: string;
}

export interface UserCleanupScheduleRef {
  id: number;
  name: string;
  enabled: boolean;
}

export interface UserCleanupPreview {
  userId: string;
  screenName: string;
  displayName: string;
  avatarUrl?: string;
  tweetCount: number;
  downloadCount: number;
  downloadRecords: number;
  orphanFileCount: number;
  localFileCount: number;
  sharedFileCount: number;
  remoteAssetCount: number;
  estimatedBytes: number;
  failedTweetCount: number;
  hasSyncState: boolean;
  activeJobs: UserCleanupJobRef[];
  matchedSchedules: UserCleanupScheduleRef[];
}

export interface UserCleanupPayload {
  user: string;
  userId?: string;
  deleteFiles: boolean;
  resetSync: boolean;
}

export interface UserCleanupResult {
  userId: string;
  screenName: string;
  deletedTweets: number;
  deletedDownloads: number;
  deletedLocalFiles: number;
  deletedOrphanFiles: number;
  deletedRemoteAssets: number;
  skippedFiles: number;
  failedRemoteAssets: number;
  reclaimedBytes: number;
  deletedFailedTweets: number;
  removedEmptyDirs: number;
  resetSync: boolean;
}

export const archivedUsersQueryRoot = ["archived-users"];

export const getArchivedUsers = (options: ArchivedUsersQuery = {}) => {
  const params = new URLSearchParams();
  if (options.q?.trim()) params.set("q", options.q.trim());
  if (options.page !== undefined) params.set("page", String(options.page));
  if (options.pageSize !== undefined) params.set("pageSize", String(options.pageSize));
  if (options.sort) params.set("sort", options.sort);
  const query = params.toString();
  return api<ArchivedUsersPage>(`/api/archive/users${query ? `?${query}` : ""}`, {
    signal: options.signal,
    timeoutMs: LONG_TIMEOUT_MS,
  });
};

export const getUserCleanupPreview = (user: string, userId?: string, signal?: AbortSignal) => {
  const params = new URLSearchParams({ user });
  if (userId?.trim()) params.set("userId", userId.trim());
  return api<UserCleanupPreview>(`/api/archive/users/cleanup-preview?${params.toString()}`, {
    signal,
    timeoutMs: LONG_TIMEOUT_MS,
  });
};

export const cleanupUserData = (payload: UserCleanupPayload) =>
  api<UserCleanupResult>("/api/archive/users/cleanup", {
    method: "POST",
    body: JSON.stringify(payload),
    timeoutMs: LONG_TIMEOUT_MS,
  });
