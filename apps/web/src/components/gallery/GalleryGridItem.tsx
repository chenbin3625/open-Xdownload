import React, { useEffect, useMemo, useState } from "react";
import {
  ChevronRight,
  Copy,
  Download,
  ExternalLink,
  Film,
  Image as ImageIcon,
  Link,
  Play,
  Star,
  Trash2,
  Users,
  Video,
} from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import Checkbox from "@douyinfe/semi-ui/lib/es/checkbox";
import { formatBytes, type DownloadRecord, type LibraryUserSummary } from "../../lib/api";
import { t, useTranslation } from "../../lib/i18n";
import { handleSPALinkClick } from "../../lib/navigation";
import { smallTwimgUrl } from "../../lib/tweetDisplay";
import { copyToClipboard, formatDateTime } from "../common/CommonUI";
import {
  resolveSafeDownloadUrl,
  sanitizeMediaSrc,
  type MediaSourceCandidate,
} from "../tweets/mediaUrl";

const VIDEO_EXTENSIONS = [".mp4", ".mov", ".m4v", ".webm", ".ogv"];

function hasExtension(url: string, extensions: string[]) {
  const path = url.toLowerCase().split(/[?#]/)[0];
  return extensions.some((ext) => path.endsWith(ext));
}

export function displayFileName(item: DownloadRecord) {
  return item.filePath.split(/[\\/]/).pop() || item.filePath;
}

export function fileURL(item: DownloadRecord) {
  return resolveSafeDownloadUrl(item)?.url ?? "";
}

export function entryKey(item: DownloadRecord) {
  return item.id > 0 ? String(item.id) : item.filePath;
}

export function sourceTweetURL(item: DownloadRecord) {
  return item.tweetId ? `https://x.com/i/status/${encodeURIComponent(item.tweetId)}` : "";
}

function VideoPoster({
  item,
  offlineThumbnails,
  fileName,
  onOpen,
  fit,
}: {
  item: DownloadRecord;
  offlineThumbnails: boolean;
  fileName: string;
  onOpen: () => void;
  fit: "contain" | "cover";
}) {
  useTranslation();
  const sources = useMemo(() => {
    const list: MediaSourceCandidate[] = [];
    const push = (candidate?: MediaSourceCandidate) => {
      if (candidate && !list.some((entry) => entry.url === candidate.url)) {
        list.push(candidate);
      }
    };
    if (item.id > 0) {
      push({ url: `/api/library/downloads/${item.id}/preview`, remote: false });
    }
    if (!offlineThumbnails && item.previewUrl && !hasExtension(item.previewUrl, VIDEO_EXTENSIONS)) {
      push(sanitizeMediaSrc(smallTwimgUrl(item.previewUrl) ?? item.previewUrl));
    }
    return list;
  }, [item.previewUrl, item.id, offlineThumbnails]);
  const [sourceIndex, setSourceIndex] = useState(0);

  return (
    <Button
      theme="borderless"
      type="tertiary"
      className="gallery-video-poster group relative h-full w-full cursor-pointer border-0 bg-media-bg p-0 overflow-hidden"
      onClick={onOpen}
      aria-label={t("预览视频 {{value0}}", { value0: fileName })}
      title={t("预览视频 {{value0}}", { value0: fileName })}
    >
      <div className="absolute inset-0 flex flex-col items-center justify-center gap-1.5 text-media-fg">
        <Video className="size-8 text-brand-400 opacity-85" />
        <span className="text-xs opacity-80">{t("播放视频")}</span>
      </div>
      {sourceIndex < sources.length && (
        <img
          src={sources[sourceIndex].url}
          alt={fileName}
          loading="lazy"
          decoding="async"
          referrerPolicy={sources[sourceIndex].remote ? "no-referrer" : undefined}
          onError={() => setSourceIndex((current) => current + 1)}
          className={`gallery-card-media-img relative z-10 h-full w-full ${fit === "cover" ? "object-cover" : "object-contain"}`}
        />
      )}
      <div className="gallery-video-play-overlay" aria-hidden="true">
        <span className="gallery-video-play-btn">
          <Play className="size-4 translate-x-[1px] fill-current" />
        </span>
      </div>
    </Button>
  );
}

export const GalleryCard = React.memo(function GalleryCard({
  item,
  isVideo,
  isPreviewableImage,
  thumbnailFit,
  offlineThumbnails = false,
  onOpen,
  onToggleStar,
  onRequestDelete,
}: {
  item: DownloadRecord;
  isVideo: boolean;
  isPreviewableImage: boolean;
  thumbnailFit: "contain" | "cover";
  offlineThumbnails?: boolean;
  onOpen: (previewId: string) => void;
  onToggleStar?: (item: DownloadRecord) => void;
  onRequestDelete?: (item: DownloadRecord) => void;
}) {
  useTranslation();
  const fileName = displayFileName(item);
  const ext = fileName.split(".").pop()?.toUpperCase() || "FILE";
  const isGif = ext === "GIF";
  const safeDownload = useMemo(() => resolveSafeDownloadUrl(item), [item.id, item.fileUrl]);
  const previewURL = safeDownload?.url ?? "";
  // 缩略图默认优先图床小图，失败先回退本地缩略图再回退原文件；开启离线缩略图时直接走本地缩略图。
  const imageCandidates = useMemo(() => {
    const list: MediaSourceCandidate[] = [];
    const push = (candidate?: MediaSourceCandidate) => {
      if (candidate && !list.some((entry) => entry.url === candidate.url)) {
        list.push(candidate);
      }
    };
    const thumbCandidate = item.id > 0
      ? { url: `/api/library/downloads/${item.id}/thumbnail`, remote: false }
      : undefined;
    const fileFallback: MediaSourceCandidate | undefined = item.id > 0
      ? { url: `/api/library/downloads/${item.id}/file`, remote: false }
      : safeDownload;
    if (offlineThumbnails) {
      push(thumbCandidate);
      if (fileFallback && !fileFallback.remote) push(fileFallback);
    } else {
      push(sanitizeMediaSrc(smallTwimgUrl(item.previewUrl)));
      push(thumbCandidate);
      push(fileFallback);
    }
    return list;
  }, [offlineThumbnails, item.id, item.previewUrl, safeDownload]);
  const [imageIndex, setImageIndex] = useState(0);
  const [imageFailed, setImageFailed] = useState(false);
  useEffect(() => {
    setImageFailed(false);
    setImageIndex(0);
  }, [imageCandidates]);
  const safeIndex = imageIndex < imageCandidates.length ? imageIndex : 0;
  const currentImage = imageCandidates[safeIndex];

  return (
    <Card
      shadows="hover"
      className="gallery-card group min-w-0"
      cover={
        <div className="gallery-card-cover relative flex items-center justify-center overflow-hidden bg-surface-muted border-b border-line">
          {isVideo ? (
            <VideoPoster
              key={`${item.id}:${item.previewUrl || ""}:${offlineThumbnails}`}
              item={item}
              offlineThumbnails={offlineThumbnails}
              fileName={fileName}
              fit={thumbnailFit}
              onOpen={() => onOpen(entryKey(item))}
            />
          ) : isPreviewableImage ? (
            <div className="relative h-full w-full overflow-hidden">
              {imageFailed || !currentImage ? (
                <div className="gallery-card-fallback flex h-full flex-col items-center justify-center gap-1.5 text-fg-subtle">
                  <ImageIcon className="size-7 opacity-70" />
                  <span className="text-xs">{t("预览不可用")}</span>
                  {imageCandidates.length > 0 && (
                    <Button
                      size="small"
                      theme="borderless"
                      type="primary"
                      className="gallery-card-retry text-xs text-brand-600 hover:underline"
                      onClick={() => {
                        setImageFailed(false);
                        setImageIndex(0);
                      }}
                    >
                      {t("重试预览")}
                    </Button>
                  )}
                </div>
              ) : (
                <Button
                  theme="borderless"
                  type="tertiary"
                  className="group/img gallery-card-open relative block h-full w-full cursor-pointer border-0 bg-transparent p-0 overflow-hidden"
                  onClick={() => onOpen(entryKey(item))}
                  aria-label={t("查看图片 {{value0}}", { value0: fileName })}
                  title={t("查看图片 {{value0}}", { value0: fileName })}
                >
                  <div className="absolute inset-0 flex flex-col items-center justify-center gap-1 text-fg-subtle opacity-60">
                    <ImageIcon className="size-7" />
                    <span className="text-[11px] font-medium tracking-wide">{ext}</span>
                  </div>
                  <img
                    src={currentImage?.url}
                    alt={fileName}
                    loading="lazy"
                    decoding="async"
                    referrerPolicy={currentImage?.remote ? "no-referrer" : undefined}
                    onError={() => {
                      if (safeIndex + 1 < imageCandidates.length) setImageIndex(safeIndex + 1);
                      else setImageFailed(true);
                    }}
                    className={`gallery-card-media-img relative z-10 h-full w-full ${thumbnailFit === "cover" ? "object-cover" : "object-contain"}`}
                  />
                </Button>
              )}
            </div>
          ) : (
            <div className="gallery-card-fallback gallery-card-file flex flex-col items-center gap-1 text-fg-subtle">
              <Film className="size-7 opacity-70" />
              <span className="text-xs font-medium">{ext} {t(" 文件")}</span>
            </div>
          )}

          <span
            className={`gallery-card-badge${isVideo ? " gallery-card-badge-video" : isGif ? " gallery-card-badge-gif" : ""}`}
          >
            {isVideo && <Film size={11} className="shrink-0 opacity-90" aria-hidden="true" />}
            <span>{ext} · {formatBytes(item.bytes)}</span>
          </span>

          {item.starred && (
            <span className="gallery-card-starred-pill" aria-hidden="true">
              <Star size={11} className="fill-current" />
            </span>
          )}
        </div>
      }
    >
      <div className="gallery-card-body">
        <div className="gallery-card-heading flex min-w-0 items-center justify-between gap-1">
          <div className="gallery-card-title min-w-0 truncate text-sm font-semibold text-fg" title={fileName}>
            {fileName}
          </div>
          {onRequestDelete && (
            <Button
              size="small"
              className="gallery-card-delete shrink-0"
              theme="borderless"
              type="danger"
              icon={<Trash2 size={14} />}
              onClick={() => onRequestDelete(item)}
              title={t("删除媒体")}
              aria-label={t("删除媒体")}
            />
          )}
        </div>

        <div
          className="gallery-card-user flex items-center gap-1 truncate text-xs text-fg-muted"
          title={[item.userName || (!item.userScreenName ? t("未识别用户") : ""), item.userScreenName ? `@${item.userScreenName}` : ""].filter(Boolean).join(" ") || undefined}
        >
          {(item.userName || !item.userScreenName) && (
            <span className="min-w-0 truncate font-medium text-fg-body">{item.userName || t("未识别用户")}</span>
          )}
          {item.userScreenName && (
            <span className="min-w-0 truncate text-fg-muted">@{item.userScreenName}</span>
          )}
        </div>

        <div className="gallery-card-meta">
          {item.tweetId && (() => {
            const tweetHref = `/tweets?id=${encodeURIComponent(item.tweetId)}`;
            return <a className="text-brand-600" href={tweetHref} onClick={handleSPALinkClick(tweetHref)}>{t("archive.title")}</a>;
          })()}
          <time dateTime={item.createdAt} title={formatDateTime(item.createdAt)}>{formatDateTime(item.createdAt)}</time>
          <div className="gallery-card-actions">
            {item.id > 0 && onToggleStar && (
              <Button
                size="small"
                className={item.starred ? "gallery-card-star-active" : undefined}
                theme="borderless"
                type={item.starred ? "warning" : "tertiary"}
                icon={<Star size={14} fill={item.starred ? "currentColor" : "none"} />}
                onClick={() => onToggleStar(item)}
                title={item.starred ? t("取消收藏") : t("收藏媒体")}
                aria-label={item.starred ? t("取消收藏") : t("收藏媒体")}
                aria-pressed={Boolean(item.starred)}
              />
            )}
            {previewURL && (
              <a
                className="gallery-download semi-button semi-button-borderless semi-button-tertiary semi-button-size-small semi-button-with-icon-only"
                href={previewURL}
                download={fileName}
                title={t("下载原文件")}
                aria-label={t("下载原文件")}
              >
                <Download size={14} />
              </a>
            )}
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={<Copy size={14} />}
              onClick={() => void copyToClipboard(item.filePath, t("本地路径"))}
              title={t("复制本地路径")}
              aria-label={t("复制本地路径")}
            />
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={<Link size={14} />}
              onClick={() => void copyToClipboard(item.mediaUrl, t("原始下载直链"))}
              title={t("复制媒体直链")}
              aria-label={t("复制下载直链")}
            />
            {sourceTweetURL(item) && (
              <a
                className="gallery-source-link semi-button semi-button-borderless semi-button-tertiary semi-button-size-small semi-button-with-icon-only"
                href={sourceTweetURL(item)}
                target="_blank"
                rel="noreferrer"
                title={t("打开来源推文")}
                aria-label={t("打开来源推文")}
              >
                <ExternalLink size={14} />
              </a>
            )}
          </div>
        </div>
      </div>
    </Card>
  );
});

/** 账号卡片：用头像 + X 名字区分不同归档账号，点击进入该账号的媒体列表。 */
export const UserCard = React.memo(function UserCard({
  summary,
  offlineThumbnails = false,
  onOpen,
}: {
  summary: LibraryUserSummary;
  offlineThumbnails?: boolean;
  onOpen: (screenName: string) => void;
}) {
  useTranslation();
  const initial = (summary.displayName || summary.screenName).trim().charAt(0).toUpperCase();
  const avatarCandidates = useMemo(() => {
    const list: MediaSourceCandidate[] = [];
    const safeAvatar = sanitizeMediaSrc(summary.avatarUrl);
    if (summary.screenName && safeAvatar) {
      list.push({ url: `/api/avatars/${encodeURIComponent(summary.screenName)}`, remote: false });
    }
    if (safeAvatar && (!offlineThumbnails || !safeAvatar.remote)) {
      if (!list.some((entry) => entry.url === safeAvatar.url)) {
        list.push(safeAvatar);
      }
    }
    return list;
  }, [summary.screenName, summary.avatarUrl, offlineThumbnails]);
  const [avatarIdx, setAvatarIdx] = useState(0);
  useEffect(() => { setAvatarIdx(0); }, [summary.screenName, summary.avatarUrl, offlineThumbnails]);
  return (
    <Card shadows="hover" className="gallery-card gallery-user-card min-w-0">
      <Button
        theme="borderless"
        type="tertiary"
        onClick={() => onOpen(summary.screenName)}
        className="gallery-user-card-trigger flex w-full cursor-pointer items-center gap-3 border-0 bg-transparent p-0 text-left"
        aria-label={t("查看 @{{value0}} 的媒体", { value0: summary.screenName })}
      >
        {avatarIdx < avatarCandidates.length ? (
          <img
            src={avatarCandidates[avatarIdx].url}
            alt=""
            loading="lazy"
            decoding="async"
            referrerPolicy={avatarCandidates[avatarIdx].remote ? "no-referrer" : undefined}
            onError={() => setAvatarIdx((i) => i + 1)}
            className="gallery-user-card-avatar size-11 shrink-0 rounded-full border border-line object-cover"
          />
        ) : (
          <span className="gallery-user-card-avatar gallery-user-card-avatar-fallback flex size-11 shrink-0 items-center justify-center rounded-full border border-line text-sm font-semibold">
            {initial || <Users className="size-4" />}
          </span>
        )}
        <span className="min-w-0 flex-1">
          <span className="gallery-user-card-name block truncate text-sm font-semibold text-fg" title={summary.displayName || summary.screenName}>{summary.displayName || summary.screenName}</span>
          <span className="block truncate text-xs text-fg-muted" title={`@${summary.screenName}`}>@{summary.screenName}</span>
        </span>
        <ChevronRight size={15} className="gallery-user-card-chevron shrink-0 text-fg-muted" aria-hidden="true" />
      </Button>
      <div className="gallery-card-meta gallery-user-card-meta mt-3">
        <span className="gallery-user-card-stat tabular-nums">{t("{{value0}} 个媒体 · {{value1}}", { value0: summary.mediaCount, value1: formatBytes(summary.totalBytes) })}</span>
        <time className="tabular-nums">{formatDateTime(summary.latestAt)}</time>
      </div>
    </Card>
  );
});

export interface GalleryGridItemProps {
  item: DownloadRecord;
  entryKeyValue: string;
  index: number;
  isVideo: boolean;
  isPreviewableImage: boolean;
  selected: boolean;
  selectionDisabled: boolean;
  thumbnailFit: "contain" | "cover";
  offlineThumbnails: boolean;
  timelineDateLabel?: string;
  timelineDateAttr?: string;
  onShiftCapture: (shiftKey: boolean) => void;
  onToggleSelect: (key: string, index: number, checked: boolean, shiftKey: boolean) => void;
  onOpen: (previewId: string) => void;
  onToggleStar: (item: DownloadRecord) => void;
  onRequestDelete: (item: DownloadRecord) => void;
}

export const GalleryGridItem = React.memo(function GalleryGridItem({
  item,
  entryKeyValue,
  index,
  isVideo,
  isPreviewableImage,
  selected,
  selectionDisabled,
  thumbnailFit,
  offlineThumbnails,
  timelineDateLabel,
  timelineDateAttr,
  onShiftCapture,
  onToggleSelect,
  onOpen,
  onToggleStar,
  onRequestDelete,
}: GalleryGridItemProps) {
  useTranslation();
  return (
    <div
      className={`gallery-entry${selected ? " gallery-entry-selected" : ""}`}
    >
      {timelineDateLabel !== undefined && timelineDateAttr !== undefined && (
        <time className="gallery-timeline-date" dateTime={timelineDateAttr}>
          {timelineDateLabel}
        </time>
      )}
      <span
        className="gallery-entry-checkbox"
        onClickCapture={(e) => onShiftCapture(e.shiftKey)}
      >
        <Checkbox
          aria-label={`${t("选择文件")} ${displayFileName(item)}`}
          checked={selected}
          disabled={selectionDisabled}
          onChange={(event) => {
            const checked = Boolean(event.target.checked);
            const shiftKey = Boolean((event.nativeEvent as MouseEvent | undefined)?.shiftKey);
            onToggleSelect(entryKeyValue, index, checked, shiftKey);
          }}
        />
      </span>
      <GalleryCard
        item={item}
        isVideo={isVideo}
        isPreviewableImage={isPreviewableImage}
        thumbnailFit={thumbnailFit}
        offlineThumbnails={offlineThumbnails}
        onOpen={onOpen}
        onToggleStar={onToggleStar}
        onRequestDelete={onRequestDelete}
      />
    </div>
  );
});
