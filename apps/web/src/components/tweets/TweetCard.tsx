import React, { useEffect, useId, useMemo, useRef, useState } from "react";
import {
  BarChart2,
  Bookmark,
  BookOpen,
  Check,
  ChevronDown,
  ChevronUp,
  Copy,
  CornerUpLeft,
  ExternalLink,
  FileText,
  Heart,
  MessageCircle,
  Play,
  RefreshCw,
  Repeat2,
  Star,
  Trash2,
} from "lucide-react";
import type { DownloadRecord, Media, TweetArticle, TweetData, TweetMetrics, TweetPoll } from "../../lib/api";
import type { ArchivedTweet } from "../../lib/archive";
import { copyToClipboard, formatDateTime } from "../../lib/format";
import { t, useTranslation } from "../../lib/i18n";
import { handleSPALinkClick } from "../../lib/navigation";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Checkbox from "@douyinfe/semi-ui/lib/es/checkbox";
import Popover from "@douyinfe/semi-ui/lib/es/popover";
import { Avatar, Tag } from "../semi/data";
import {
  buildMediaIndex,
  compileHighlightRegex,
  formatTweetTime,
  highlightToken,
  mediaKey,
  mediaOfRecord,
  resolveTweetDisplay,
  smallTwimgUrl,
  splitRelatedDownloads,
  tokenizeTweetText,
} from "../../lib/tweetDisplay";

import {
  isSafeHttpUrl,
  resolveSafeDownloadUrl,
  sanitizeMediaSrc,
  type MediaSourceCandidate,
} from "./mediaUrl";

export { isSafeHttpUrl, sanitizeMediaSrc };

const avatarColors = ["blue", "cyan", "green", "indigo", "orange", "pink", "purple", "teal", "violet", "amber"] as const;
function avatarColor(seed: string) {
  let hash = 0;
  for (const char of seed) hash = (hash * 31 + (char.codePointAt(0) ?? 0)) >>> 0;
  return avatarColors[hash % avatarColors.length];
}

export function TweetAvatar({
  name,
  screenName,
  avatarUrl,
  size = "default",
  offlineThumbnails = false,
}: {
  name?: string;
  screenName?: string;
  avatarUrl?: string;
  size?: "small" | "default";
  offlineThumbnails?: boolean;
}) {
  const initial = (name || screenName || "X").trim().slice(0, 1).toUpperCase() || "X";
  const candidates = useMemo(() => {
    const list: MediaSourceCandidate[] = [];
    const safeAvatar = sanitizeMediaSrc(avatarUrl);
    if (screenName && safeAvatar) {
      list.push({ url: `/api/avatars/${encodeURIComponent(screenName)}`, remote: false });
    }
    if (safeAvatar && (!offlineThumbnails || !safeAvatar.remote)) {
      if (!list.some((item) => item.url === safeAvatar.url)) {
        list.push(safeAvatar);
      }
    }
    return list;
  }, [screenName, avatarUrl, offlineThumbnails]);
  const sourceKey = `${screenName ?? ""}\0${avatarUrl ?? ""}\0${offlineThumbnails}`;
  const [srcState, setSrcState] = useState<{ key: string; index: number }>({ key: sourceKey, index: 0 });
  const srcIndex = srcState.key === sourceKey ? srcState.index : 0;

  if (srcIndex < candidates.length) {
    const current = candidates[srcIndex];
    const sizeClass = size === "small" ? "size-5" : "size-10";
    return (
      <img
        src={current.url}
        alt=""
        loading="lazy"
        decoding="async"
        referrerPolicy={current.remote ? "no-referrer" : undefined}
        onError={() => setSrcState((prev) => ({ key: sourceKey, index: (prev.key === sourceKey ? prev.index : 0) + 1 }))}
        className={`${sizeClass} shrink-0 rounded-full border border-line object-cover`}
      />
    );
  }
  return <Avatar size={size} color={avatarColor(screenName || name || "x")}>{initial}</Avatar>;
}

function Highlighted({ value, highlight }: { value: string; highlight: string | RegExp | null }) {
  const parts = highlightToken(value, highlight);
  return <>{parts.map((part, index) => (index % 2 === 1 && part ? <mark key={index}>{part}</mark> : part))}</>;
}

const SHORT_TWEET_TEXT_THRESHOLD = 60;
const SHORT_QUOTE_TEXT_THRESHOLD = 40;
const tweetTextResizeCallbacks = new WeakMap<Element, () => void>();
let sharedTweetTextResizeObserver: ResizeObserver | null = null;

function getSharedTweetTextResizeObserver(): ResizeObserver | null {
  if (typeof ResizeObserver === "undefined") return null;
  if (!sharedTweetTextResizeObserver) {
    sharedTweetTextResizeObserver = new ResizeObserver((entries) => {
      for (const entry of entries) {
        tweetTextResizeCallbacks.get(entry.target)?.();
      }
    });
  }
  return sharedTweetTextResizeObserver;
}

/** 正文：@、#、链接按 X 的方式成为实体，其余文本原样保留。 */
export function TweetText({
  text,
  compact,
  highlight = "",
  highlightRegex,
  isQuote = false,
}: {
  text: string;
  compact: boolean;
  highlight?: string;
  highlightRegex?: RegExp | null;
  isQuote?: boolean;
}) {
  const body = useRef<HTMLParagraphElement>(null);
  const id = useId();
  const [expanded, setExpanded] = useState(false);
  const [clipped, setClipped] = useState(false);
  useEffect(() => { setExpanded(false); }, [text, compact]);
  const threshold = isQuote ? SHORT_QUOTE_TEXT_THRESHOLD : SHORT_TWEET_TEXT_THRESHOLD;
  const mayClip = compact && !expanded && (text.length >= threshold || text.includes("\n"));
  useEffect(() => {
    const node = body.current;
    if (!node || !mayClip) {
      setClipped(false);
      return;
    }
    const measure = () => {
      const next = node.scrollHeight > node.clientHeight + 1;
      setClipped(current => (current === next ? current : next));
    };
    const rafId = typeof window !== "undefined" && typeof window.requestAnimationFrame === "function"
      ? window.requestAnimationFrame(measure)
      : null;
    if (rafId === null) {
      measure();
    }
    const observer = getSharedTweetTextResizeObserver();
    if (observer) {
      tweetTextResizeCallbacks.set(node, measure);
      observer.observe(node);
    }
    return () => {
      if (rafId !== null) window.cancelAnimationFrame(rafId);
      if (observer) {
        tweetTextResizeCallbacks.delete(node);
        observer.unobserve(node);
      }
    };
  }, [text, mayClip]);
  const tokens = useMemo(() => tokenizeTweetText(text), [text]);
  const resolvedHighlight = useMemo(
    () => (highlightRegex !== undefined ? highlightRegex : compileHighlightRegex(highlight)),
    [highlight, highlightRegex],
  );
  return <div className="tweet-text">
    <p id={id} ref={body} className={`tweet-body${compact && !expanded ? " tweet-body-clamped" : ""}`}>
      {tokens.map((token, index) => token.type === "text"
        ? <React.Fragment key={index}><Highlighted value={token.value} highlight={resolvedHighlight} /></React.Fragment>
        : <a key={index} className={`tweet-entity tweet-entity-${token.type}`} href={token.href} target="_blank" rel="noreferrer"><Highlighted value={token.value} highlight={resolvedHighlight} /></a>)}
    </p>
    {compact && (clipped || expanded) && <Button className="tweet-expand" size="small" theme="borderless" icon={expanded ? <ChevronUp size={14} /> : <ChevronDown size={14} />} aria-expanded={expanded} aria-controls={id} onClick={() => setExpanded(!expanded)}>{t(expanded ? "archive.collapseText" : "archive.expandText")}</Button>}
  </div>;
}

export function ArticleCard({ article, compact }: { article: TweetArticle; compact: boolean }) {
  const [expanded, setExpanded] = useState(false);
  const bodyId = useId();
  useEffect(() => { setExpanded(false); }, [article, compact]);
  const bodyText = article.plainText || article.previewText || "";
  if (!article.title && !bodyText) return null;
  const lineCount = bodyText ? bodyText.split("\n").length : 0;
  const canExpand = compact && (bodyText.length > 220 || lineCount > 4);
  return (
    <div className="tweet-article-card">
      <div className="tweet-article-badge">
        <BookOpen size={13} aria-hidden="true" />
        <span>{t("X 长文章")}</span>
      </div>
      {article.title && <div className="tweet-article-title">{article.title}</div>}
      {bodyText && (
        <>
          <p id={bodyId} className={`tweet-article-body${compact && !expanded ? " tweet-article-body-clamped" : ""}`}>
            {bodyText}
          </p>
          {canExpand && (
            <Button
              className="tweet-expand"
              size="small"
              theme="borderless"
              icon={expanded ? <ChevronUp size={14} /> : <ChevronDown size={14} />}
              aria-expanded={expanded}
              aria-controls={bodyId}
              onClick={() => setExpanded((v) => !v)}
            >
              {expanded ? t("收起文章") : t("展开全文")}
            </Button>
          )}
        </>
      )}
    </div>
  );
}

export function PollCard({ poll }: { poll: TweetPoll }) {
  if (!poll.choices?.length) return null;
  const safeVotes = (raw: number | null | undefined) =>
    typeof raw === "number" && Number.isFinite(raw) && raw > 0 ? raw : 0;
  const sumVotes = poll.choices.reduce((sum, item) => sum + safeVotes(item.votes), 0);
  const rawTotal = typeof poll.totalVotes === "number" && Number.isFinite(poll.totalVotes) && poll.totalVotes > 0 ? poll.totalVotes : 0;
  const total = rawTotal > 0 ? rawTotal : sumVotes;
  const maxVotes = poll.choices.reduce((max, item) => Math.max(max, safeVotes(item.votes)), 0);
  return (
    <div className="tweet-poll-card">
      <div className="tweet-poll-choices">
        {poll.choices.map((choice, idx) => {
          const votes = safeVotes(choice.votes);
          const pct = total > 0 ? Math.min(100, Math.max(0, Math.round((votes / total) * 100))) : 0;
          const isLeading = maxVotes > 0 && votes === maxVotes;
          return (
            <div key={idx} className={`tweet-poll-choice${isLeading ? " tweet-poll-choice-leading" : ""}`}>
              <div className="tweet-poll-choice-row">
                <span className="tweet-poll-label">{choice.label}</span>
                <span className="tweet-poll-pct">
                  {pct}% ({votes.toLocaleString()})
                </span>
              </div>
              <div className="tweet-poll-track">
                <div className="tweet-poll-bar" style={{ width: `${pct}%` }} />
              </div>
            </div>
          );
        })}
      </div>
      <div className="tweet-poll-footer">
        <span>{t("共 {{value0}} 票", { value0: total.toLocaleString() })}</span>
        {poll.votingStatus === "true" && <span>· {t("已结束")}</span>}
      </div>
    </div>
  );
}

export function formatMetricCount(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 10_000) return `${(n / 1_000).toFixed(1)}K`;
  return n.toLocaleString();
}

export function TweetStatsBar({ metrics }: { metrics: TweetMetrics }) {
  const items: { value: number; label: string }[] = [];
  if (metrics.replies) items.push({ value: metrics.replies, label: t("回复") });
  if (metrics.retweets) items.push({ value: metrics.retweets, label: t("转发") });
  if (metrics.likes) items.push({ value: metrics.likes, label: t("点赞") });
  if (metrics.bookmarks) items.push({ value: metrics.bookmarks, label: t("书签") });
  if (metrics.views) items.push({ value: metrics.views, label: t("浏览") });
  if (items.length === 0) return null;
  return (
    <div className="tweet-stats-bar">
      {items.map((item, idx) => (
        <span key={idx} className="tweet-stat-item" title={`${item.label}: ${item.value.toLocaleString()}`}>
          <strong>{formatMetricCount(item.value)}</strong>
          <span>{item.label}</span>
        </span>
      ))}
    </div>
  );
}

const videoFile = /\.(mp4|webm|mov|m4v|ogv)$/i;

function MediaTile({ tweet, mediaIndex, owner, record, overflow = 0, offlineThumbnails = false, naturalRatio, onOpen, onMore }: {
  tweet: TweetData;
  mediaIndex?: Map<string, Media>;
  owner: { screenName: string; id: string };
  record: DownloadRecord;
  overflow?: number;
  offlineThumbnails?: boolean;
  naturalRatio?: number;
  onOpen: (record: DownloadRecord) => void;
  /** 提供时，“+N”叠层成为独立按钮，点击打开详情而不是当前这张媒体。 */
  onMore?: () => void;
}) {
  const mediaMeta = mediaIndex ? mediaIndex.get(mediaKey(record.mediaUrl)) : mediaOfRecord(tweet, record);
  const type = mediaMeta?.type ?? (videoFile.test(record.filePath) ? "video" : "photo");
  const altText = mediaMeta?.altText?.trim() || "";
  const video = type === "video" || type === "animated_gif" || videoFile.test(record.filePath);
  const imageCandidates = useMemo(() => {
    const list: MediaSourceCandidate[] = [];
    const push = (candidate?: MediaSourceCandidate) => {
      if (candidate && !list.some(item => item.url === candidate.url)) {
        list.push(candidate);
      }
    };
    const fallbackFile = resolveSafeDownloadUrl(record);
    const thumbCandidate = sanitizeMediaSrc(record.assetUrls?.thumbnail);
    const isLibraryFile = record.id > 0 && fallbackFile?.url === `/api/library/downloads/${record.id}/file`;
    if (offlineThumbnails) {
      if (thumbCandidate && !thumbCandidate.remote) push(thumbCandidate);
      if (record.id > 0) {
        push({ url: `/api/library/downloads/${record.id}/thumbnail`, remote: false });
      }
      if (fallbackFile && !fallbackFile.remote) push(fallbackFile);
    } else {
      // 网格/卡片里优先用 X 图床的小图变体，失败先回退本地缩略图再回退原文件。
      push(sanitizeMediaSrc(smallTwimgUrl(record.previewUrl)));
      push(thumbCandidate);
      if (isLibraryFile) {
        push({ url: `/api/library/downloads/${record.id}/thumbnail`, remote: false });
      }
      push(fallbackFile);
    }
    return list;
  }, [offlineThumbnails, record.assetUrls?.thumbnail, record.fileUrl, record.id, record.previewUrl]);
  const imageKey = `${offlineThumbnails}\0${record.id}\0${record.assetUrls?.thumbnail ?? ""}\0${record.fileUrl ?? ""}\0${record.previewUrl ?? ""}`;
  const [imageState, setImageState] = useState<{ key: string; index: number }>({ key: imageKey, index: 0 });
  const imageIndex = imageState.key === imageKey ? imageState.index : 0;
  const currentImage = imageCandidates.length > 0
    ? (imageIndex < imageCandidates.length ? imageCandidates[imageIndex] : imageCandidates[imageCandidates.length - 1])
    : undefined;
  const posterCandidates = useMemo(() => {
    const list: MediaSourceCandidate[] = [];
    const push = (candidate?: MediaSourceCandidate) => {
      if (candidate && !list.some(item => item.url === candidate.url)) {
        list.push(candidate);
      }
    };
    const thumbCandidate = sanitizeMediaSrc(record.assetUrls?.thumbnail);
    if (thumbCandidate && (!offlineThumbnails || !thumbCandidate.remote)) {
      push(thumbCandidate);
    }
    if (record.id > 0) {
      push({ url: `/api/library/downloads/${record.id}/preview`, remote: false });
    }
    if (!offlineThumbnails && record.previewUrl && !videoFile.test(record.previewUrl.split(/[?#]/)[0])) {
      push(sanitizeMediaSrc(smallTwimgUrl(record.previewUrl) ?? record.previewUrl));
    }
    return list;
  }, [offlineThumbnails, record.assetUrls?.thumbnail, record.id, record.previewUrl]);
  const posterKey = `${offlineThumbnails}\0${record.id}\0${record.assetUrls?.thumbnail ?? ""}\0${record.previewUrl ?? ""}`;
  const [posterState, setPosterState] = useState<{ key: string; index: number }>({ key: posterKey, index: 0 });
  const posterIndex = posterState.key === posterKey ? posterState.index : 0;
  const currentPoster = posterIndex < posterCandidates.length ? posterCandidates[posterIndex] : undefined;
  const label = `${video ? t("播放视频") : t("archive.openImage")} · @${owner.screenName} · ${owner.id} · ${record.id}`;
  const tileStyle = naturalRatio ? ({ aspectRatio: String(naturalRatio) } as React.CSSProperties) : undefined;
  return <div className="tweet-media-item" style={tileStyle}>
    <Button theme="borderless" type="tertiary" className="tweet-media-open" title={label} aria-label={label} onClick={() => onOpen(record)}>
      {video ? (
        currentPoster ? (
          <img
            src={currentPoster.url}
            loading="lazy"
            decoding="async"
            referrerPolicy={currentPoster.remote ? "no-referrer" : undefined}
            onError={() => setPosterState(current => ({ key: posterKey, index: (current.key === posterKey ? current.index : 0) + 1 }))}
            alt={altText || `${owner.screenName} · ${owner.id}`}
          />
        ) : (
          <span className="flex h-full w-full items-center justify-center bg-media-bg" aria-hidden="true" />
        )
      ) : currentImage ? (
        <img
          src={currentImage.url}
          loading="lazy"
          decoding="async"
          referrerPolicy={currentImage.remote ? "no-referrer" : undefined}
          onError={() => setImageState(current => {
            const next = (current.key === imageKey ? current.index : 0) + 1;
            return { key: imageKey, index: next < imageCandidates.length ? next : current.index };
          })}
          alt={altText || `${owner.screenName} · ${owner.id}`}
        />
      ) : (
        <span className="flex h-full w-full items-center justify-center bg-media-bg" aria-hidden="true" />
      )}
      {video && <span className="tweet-play-icon" aria-hidden="true"><Play size={20} fill="currentColor" /></span>}
      {type === "animated_gif" && <span className="tweet-media-badge" aria-hidden="true">GIF</span>}
      {overflow > 0 && !onMore && <span className="tweet-media-count" aria-hidden="true">+{overflow}</span>}
    </Button>
    {overflow > 0 && onMore && <Button theme="borderless" type="tertiary" className="tweet-media-count" title={t("archive.moreMedia", { count: overflow })} aria-label={t("archive.moreMedia", { count: overflow })} onClick={onMore}>+{overflow}</Button>}
    {altText && (
      <Popover
        trigger="click"
        position="topLeft"
        zIndex={1350}
        content={
          <div className="max-w-72 p-3 text-xs leading-5 text-fg-body space-y-1">
            <div className="font-semibold text-fg">{t("图片描述")}</div>
            <p className="whitespace-pre-wrap break-words m-0">{altText}</p>
          </div>
        }
      >
        <Button
          theme="borderless"
          type="tertiary"
          className="tweet-media-alt-btn"
          title={altText}
          aria-label={t("图片描述")}
          onClick={(e) => e.stopPropagation()}
        >
          ALT
        </Button>
      </Popover>
    )}
  </div>;
}

export function MediaGrid({ tweet, mediaIndex, owner, records, compact, offlineThumbnails, onOpen, onMore }: {
  tweet: TweetData;
  mediaIndex?: Map<string, Media>;
  owner: { screenName: string; id: string };
  records: DownloadRecord[];
  compact: boolean;
  offlineThumbnails?: boolean;
  onOpen: (record: DownloadRecord) => void;
  onMore: () => void;
}) {
  // 两种视图都按 X 时间线最多铺 4 格，多出的数量叠在最后一格上；
  // 紧凑视图的“+N”是独立按钮（打开详情），宽松视图/详情里仍是点开当前媒体。
  const localMediaIndex = useMemo(
    () => mediaIndex ?? buildMediaIndex(tweet.media),
    [mediaIndex, tweet.media],
  );
  const shown = records.slice(0, 4);
  const hidden = records.length - shown.length;
  const count = shown.length;
  const firstRecord = records[0];
  const singleRatio = useMemo(() => {
    if (count !== 1 || !firstRecord) return undefined;
    const meta = localMediaIndex.get(mediaKey(firstRecord.mediaUrl));
    if (meta?.width && meta?.height && meta.width > 0 && meta.height > 0) {
      return Math.min(1.85, Math.max(0.75, meta.width / meta.height));
    }
    return undefined;
  }, [count, firstRecord, localMediaIndex]);
  // 单图原始比例交给 CSS 变量，紧凑视图据此把宽度收窄到 280px 高度以内。
  const gridStyle = singleRatio ? ({ "--tweet-media-ratio": String(singleRatio) } as React.CSSProperties) : undefined;
  return <div className={`tweet-media tweet-media-count-${count}${count > 1 ? " tweet-media-multiple" : ""}`} style={gridStyle}>
    {shown.map((record, index) => <MediaTile key={record.id} tweet={tweet} mediaIndex={localMediaIndex} owner={owner} record={record} overflow={index === shown.length - 1 ? hidden : 0} offlineThumbnails={offlineThumbnails} naturalRatio={singleRatio} onOpen={onOpen} onMore={compact ? onMore : undefined} />)}
  </div>;
}

export function QuoteCard({ quote, quoteDownloads, compact, highlight, highlightRegex, offlineThumbnails, onOpen }: {
  quote: TweetData;
  quoteDownloads: DownloadRecord[];
  compact: boolean;
  highlight: string;
  highlightRegex?: RegExp | null;
  offlineThumbnails?: boolean;
  onOpen: (record: DownloadRecord) => void;
}) {
  const quoteMediaIndex = useMemo(() => buildMediaIndex(quote.media), [quote.media]);
  const owner = useMemo(() => ({ screenName: quote.author.screenName, id: quote.id }), [quote.author.screenName, quote.id]);
  const shown = quoteDownloads.slice(0, compact ? 2 : 3);
  const hidden = quoteDownloads.length - shown.length;
  const quoteHref = `/tweets?id=${encodeURIComponent(quote.id)}`;
  return <div className="tweet-quote">
    <div className="tweet-quote-header">
      <TweetAvatar name={quote.author.name} screenName={quote.author.screenName} avatarUrl={quote.author.avatarUrl} size="small" offlineThumbnails={offlineThumbnails} />
      <a className="tweet-quote-author" href={quoteHref} onClick={handleSPALinkClick(quoteHref)}>
        <strong>{quote.author.name || quote.author.screenName}</strong>
        <span>@{quote.author.screenName}</span>
      </a>
      <time dateTime={quote.createdAt} title={formatDateTime(quote.createdAt)}>{formatTweetTime(quote.createdAt)}</time>
    </div>
    <TweetText text={quote.text} compact={compact} highlight={highlight} highlightRegex={highlightRegex} isQuote />
    {shown.length > 0 && <div className={`tweet-quote-media tweet-media-count-${Math.min(shown.length, 3)}`} data-count={shown.length}>
      {shown.map((record, index) => <MediaTile key={record.id} tweet={quote} mediaIndex={quoteMediaIndex} owner={owner} record={record} overflow={index === shown.length - 1 ? hidden : 0} offlineThumbnails={offlineThumbnails} onOpen={onOpen} />)}
    </div>}
  </div>;
}

function isInteractiveClickTarget(target: EventTarget | null): boolean {
  if (!(target instanceof Element)) return false;
  return Boolean(target.closest('a, button, input, textarea, select, label, video, audio, [role="button"], .semi-popover, .semi-checkbox, .tweet-select-wrap, .tweet-media-item'));
}

export const TweetCard = React.memo(function TweetCard({
  tweet,
  compact,
  highlight,
  offlineThumbnails = false,
  active = false,
  selected = false,
  selectionMode = false,
  connectTop = false,
  connectBottom = false,
  onFilterAuthor,
  onOpenDetail,
  onOpenMedia,
  onMoreMedia,
  onRetry,
  onToggleStar,
  onOpenThread,
  onRequestDelete,
  onToggleSelect,
  retryPending,
}: {
  tweet: ArchivedTweet;
  compact: boolean;
  highlight: string;
  offlineThumbnails?: boolean;
  active?: boolean;
  selected?: boolean;
  selectionMode?: boolean;
  connectTop?: boolean;
  connectBottom?: boolean;
  onFilterAuthor: (screenName: string) => void;
  onOpenDetail: (tweetId: string) => void;
  onOpenMedia: (tweetId: string, record: DownloadRecord) => void;
  onMoreMedia: (tweetId: string) => void;
  onRetry: (id: string) => void;
  onToggleStar?: (tweetId: string, nextStarred: boolean) => void;
  onOpenThread?: (tweetId: string) => void;
  onRequestDelete?: (tweetId: string) => void;
  onToggleSelect?: (tweetId: string) => void;
  retryPending: boolean;
}) {
  useTranslation();
  const [copiedText, setCopiedText] = useState(false);
  const mountedRef = useRef(true);
  const copiedTimerRef = useRef<number | null>(null);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (copiedTimerRef.current !== null) window.clearTimeout(copiedTimerRef.current);
    };
  }, []);
  const display = useMemo(() => resolveTweetDisplay(tweet), [tweet]);
  const shown = display.tweet;
  const shownMediaIndex = useMemo(() => buildMediaIndex(shown.media), [shown.media]);
  const highlightRegex = useMemo(() => compileHighlightRegex(highlight), [highlight]);
  const { main, byRelated } = useMemo(
    () => splitRelatedDownloads(tweet.downloads, display.quotes),
    [tweet.downloads, display.quotes],
  );
  const owner = { screenName: shown.author.screenName, id: shown.id };
  const hasMedia = shown.media.length > 0 || display.quotes.some(q => q.media.length > 0);
  const retryable = hasMedia && !["completed", "not_requested"].includes(tweet.mediaStatus);
  const safeOriginalUrl = isSafeHttpUrl(shown.url) ? shown.url : undefined;
  const hasThread = Boolean(onOpenThread && (tweet.conversationId || tweet.replyToId));
  const metrics = shown.metrics;
  // 归档元信息收进时间戳 title，详情抽屉里有完整信息。
  const timeTitle = [
    `${t("发布于: ")}${formatDateTime(shown.createdAt)}`,
    tweet.archivedAt ? `${t("归档于")} ${formatDateTime(tweet.archivedAt)}` : "",
    `${tweet.downloads.length} ${t("个文件")}`,
    tweet.jobIds.length > 0 ? `${t("来源任务")} ${tweet.jobIds.map(id => `#${id}`).join(", ")}` : "",
  ].filter(Boolean).join("\n");
  const handleCopyText = () => {
    void copyToClipboard(shown.text, t("正文")).then((copied) => {
      if (!copied || !mountedRef.current) return;
      setCopiedText(true);
      if (copiedTimerRef.current !== null) window.clearTimeout(copiedTimerRef.current);
      copiedTimerRef.current = window.setTimeout(() => {
        copiedTimerRef.current = null;
        if (mountedRef.current) setCopiedText(false);
      }, 1500);
    });
  };
  const handleCardClick = (event: React.MouseEvent<HTMLElement>) => {
    if (event.defaultPrevented || isInteractiveClickTarget(event.target)) return;
    if (window.getSelection?.()?.toString().trim()) return;
    onOpenDetail(tweet.id);
  };
  const entryClass = [
    "tweet-entry",
    active ? "tweet-entry-active" : "",
    selected ? "tweet-entry-selected" : "",
    connectTop ? "tweet-entry-connect-top" : "",
    connectBottom ? "tweet-entry-connect-bottom" : "",
  ].filter(Boolean).join(" ");

  const repostHref = `/tweets?id=${encodeURIComponent(tweet.retweetedTweetId ?? "")}`;
  const replyHref = display.replyTo
    ? `/tweets?id=${encodeURIComponent(display.replyTo.id)}`
    : display.replyToId
      ? `/tweets?id=${encodeURIComponent(display.replyToId)}`
      : "";
  const missingRepostHref = display.missingRepostId ? `/tweets?id=${encodeURIComponent(display.missingRepostId)}` : "";
  const missingQuoteHref = display.missingQuoteId ? `/tweets?id=${encodeURIComponent(display.missingQuoteId)}` : "";

  return <article className={entryClass} data-tweet-id={tweet.id} onClick={handleCardClick}>
    {display.repostedBy && <a className="tweet-context" href={repostHref} onClick={handleSPALinkClick(repostHref)}>
      <Repeat2 size={14} aria-hidden="true" />
      <span>{t("archive.repostedFrom", { author: display.repostedBy.screenName })}</span>
    </a>}
    <div className="tweet-layout">
      <div className="tweet-avatar-col">
        {connectTop && <span className="tweet-thread-line tweet-thread-line-top" aria-hidden="true" />}
        <Button
          theme="borderless"
          type="tertiary"
          className="tweet-avatar-btn"
          title={t("筛选此作者")}
          aria-label={`@${shown.author.screenName}`}
          onClick={() => onFilterAuthor(shown.author.screenName)}
        >
          <TweetAvatar name={shown.author.name} screenName={shown.author.screenName} avatarUrl={shown.author.avatarUrl} offlineThumbnails={offlineThumbnails} />
        </Button>
        {connectBottom && <span className="tweet-thread-line tweet-thread-line-bottom" aria-hidden="true" />}
      </div>
      <div className="tweet-main">
        <header className="tweet-header">
          <div className="tweet-identity">
            <Button theme="borderless" type="tertiary" className="tweet-name-btn" title={t("筛选此作者")} onClick={() => onFilterAuthor(shown.author.screenName)}>
              <strong className="tweet-name">{shown.author.name || shown.author.screenName}</strong>
            </Button>
            <Button theme="borderless" type="tertiary" className="tweet-author" title={t("筛选此作者")} onClick={() => onFilterAuthor(shown.author.screenName)}>@{shown.author.screenName}</Button>
            <span className="tweet-separator" aria-hidden="true">·</span>
            <time dateTime={shown.createdAt} title={timeTitle}>{formatTweetTime(shown.createdAt)}</time>
          </div>
          {onToggleSelect && (
            <span className={`tweet-select-wrap${selected || selectionMode ? " tweet-select-wrap-visible" : ""}`}>
              <Checkbox
                className="tweet-select-checkbox"
                checked={Boolean(selected)}
                aria-label={t("选择推文 {{value0}}", { value0: tweet.id })}
                onChange={() => onToggleSelect(tweet.id)}
              />
            </span>
          )}
        </header>
        {display.replyTo ? <a className="tweet-reply-context" href={replyHref} onClick={handleSPALinkClick(replyHref)}><CornerUpLeft size={14} aria-hidden="true" /><span>{t("archive.replyingTo", { author: display.replyTo.author.screenName })}</span></a>
          : display.replyToId ? <a className="tweet-reply-context" href={replyHref} onClick={handleSPALinkClick(replyHref)}><CornerUpLeft size={14} aria-hidden="true" /><span>{t("archive.replyingToUnknown")}</span></a> : null}
        <div className={`tweet-content${main.length ? " tweet-has-media" : ""}`}>
          <div className="tweet-copy">
            {display.missingRepostId && <a className="tweet-note" href={missingRepostHref} onClick={handleSPALinkClick(missingRepostHref)}>{t("archive.retweetUnavailable", { id: display.missingRepostId })}</a>}
            <TweetText text={shown.text} compact={compact} highlight={highlight} highlightRegex={highlightRegex} />
            {shown.article && <ArticleCard article={shown.article} compact={compact} />}
            {shown.poll && <PollCard poll={shown.poll} />}
            {display.quotes.map(quote => <QuoteCard key={quote.id} quote={quote} quoteDownloads={byRelated.get(quote.id) ?? []} compact={compact} highlight={highlight} highlightRegex={highlightRegex} offlineThumbnails={offlineThumbnails} onOpen={record => onOpenMedia(tweet.id, record)} />)}
            {display.missingQuoteId && <a className="tweet-note" href={missingQuoteHref} onClick={handleSPALinkClick(missingQuoteHref)}>{t("archive.quoteUnavailable", { id: display.missingQuoteId })}</a>}
            {shown.media.length > 0 && main.length === 0 && tweet.mediaStatus !== "not_requested" && <Tag tone="warning">{t("archive.mediaMissing")}</Tag>}
            {tweet.mediaError && <p className="tweet-media-error">{tweet.mediaError}</p>}
          </div>
          {main.length > 0 && <MediaGrid tweet={shown} mediaIndex={shownMediaIndex} owner={owner} records={main} compact={compact} offlineThumbnails={offlineThumbnails} onOpen={record => onOpenMedia(tweet.id, record)} onMore={() => onMoreMedia(tweet.id)} />}
        </div>

        {/* X 风格底部互动与操作栏 */}
        <div className="tweet-toolbar" role="group" aria-label={t("archive.actions")}>
          <div className="tweet-engagement-bar">
            {hasThread ? (
              <Button
                className="tweet-action tweet-metric-action tweet-action-reply"
                size="small"
                theme="borderless"
                type="tertiary"
                icon={<MessageCircle size={15} />}
                title={t("查看长串对话")}
                aria-label={t("查看长串对话")}
                onClick={() => onOpenThread?.(tweet.id)}
              >
                {metrics?.replies ? <span className="tweet-metric-count">{formatMetricCount(metrics.replies)}</span> : null}
              </Button>
            ) : metrics?.replies ? (
              <span className="tweet-metric-pill" title={`${t("回复")}: ${metrics.replies.toLocaleString()}`}>
                <MessageCircle size={15} aria-hidden="true" />
                <span>{formatMetricCount(metrics.replies)}</span>
              </span>
            ) : null}
            {metrics?.retweets ? (
              <span className="tweet-metric-pill" title={`${t("转发")}: ${metrics.retweets.toLocaleString()}`}>
                <Repeat2 size={15} aria-hidden="true" />
                <span>{formatMetricCount(metrics.retweets)}</span>
              </span>
            ) : null}
            {metrics?.likes ? (
              <span className="tweet-metric-pill" title={`${t("点赞")}: ${metrics.likes.toLocaleString()}`}>
                <Heart size={15} aria-hidden="true" />
                <span>{formatMetricCount(metrics.likes)}</span>
              </span>
            ) : null}
            {metrics?.views ? (
              <span className="tweet-metric-pill" title={`${t("浏览")}: ${metrics.views.toLocaleString()}`}>
                <BarChart2 size={15} aria-hidden="true" />
                <span>{formatMetricCount(metrics.views)}</span>
              </span>
            ) : null}
            {onToggleStar && (
              <Button
                className={`tweet-action tweet-metric-action tweet-action-star${tweet.starred ? " tweet-action-starred" : ""}`}
                size="small"
                theme="borderless"
                type={tweet.starred ? "warning" : "tertiary"}
                icon={<Star size={15} fill={tweet.starred ? "currentColor" : "none"} />}
                title={tweet.starred ? t("取消收藏") : t("收藏推文")}
                aria-label={tweet.starred ? t("取消收藏") : t("收藏推文")}
                aria-pressed={Boolean(tweet.starred)}
                onClick={() => onToggleStar(tweet.id, !tweet.starred)}
              >
                {metrics?.bookmarks ? <span className="tweet-metric-count">{formatMetricCount(metrics.bookmarks)}</span> : null}
              </Button>
            )}
            {!onToggleStar && metrics?.bookmarks ? (
              <span className="tweet-metric-pill" title={`${t("书签")}: ${metrics.bookmarks.toLocaleString()}`}>
                <Bookmark size={15} aria-hidden="true" />
                <span>{formatMetricCount(metrics.bookmarks)}</span>
              </span>
            ) : null}
          </div>

          <div className="tweet-toolbar-actions">
            {retryable && <Button className="tweet-retry" size="small" theme="light" type="warning" icon={<RefreshCw size={13} />} loading={retryPending} disabled={retryPending} aria-busy={retryPending} onClick={() => onRetry(tweet.id)}>{t("archive.retryMedia")}</Button>}
            <div className="tweet-utility-actions">
              <Button className="tweet-action tweet-utility-btn" size="small" theme="borderless" type="tertiary" icon={<FileText size={15} />} title={t("查看归档详情")} aria-label={t("查看归档详情")} onClick={() => onOpenDetail(tweet.id)} />
              <Button className="tweet-action tweet-utility-btn" size="small" theme="borderless" type="tertiary" icon={copiedText ? <Check size={15} className="text-success" /> : <Copy size={15} />} title={t("复制正文")} aria-label={t("复制正文")} onClick={handleCopyText} />
              <Button className="tweet-action tweet-utility-btn tweet-original" size="small" theme="borderless" type="tertiary" icon={<ExternalLink size={15} />} title={t("archive.original")} aria-label={t("archive.original")} disabled={!safeOriginalUrl} onClick={() => { if (safeOriginalUrl) window.open(safeOriginalUrl, "_blank", "noopener,noreferrer"); }} />
              {onRequestDelete && (
                <Button
                  className="tweet-action tweet-action-delete"
                  size="small"
                  theme="borderless"
                  type="danger"
                  icon={<Trash2 size={15} />}
                  title={t("删除归档推文")}
                  aria-label={t("删除归档推文")}
                  onClick={() => onRequestDelete(tweet.id)}
                />
              )}
            </div>
          </div>
        </div>
      </div>
    </div>
  </article>;
});
