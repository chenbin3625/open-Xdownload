import { t, useTranslation } from "../../lib/i18n";
import {
  Bookmark,
  ChevronDown,
  ChevronUp,
  Clock,
  Filter,
  Heart,
  Link as LinkIcon,
  List as ListIcon,
  MessageSquareText,
  Plus,
  RotateCcw,
  Search,
  User,
  UserPlus,
} from "lucide-react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import React, { useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import {
  archiveScheduleQueryRoot,
  createArchiveSchedule,
  createJob,
  createJobsBatch,
  deleteArchiveSchedule,
  parseTweetLink,
  previewFollowing,
  runArchiveSchedule,
  updateArchiveSchedule,
  type ArchiveFilter,
  type ArchiveScheduleRequest,
  type JobKind,
  type JobRequest,
  type TweetData,
  type ArchiveMode,
} from "../../lib/api";
import { formatIntervalMinutes, getErrorMessage, notifyError } from "../../lib/format";
import { LargeFollowingDialog, hasCompatibleRangeForUntil, MAX_FOLLOWING_PREVIEWS, LARGE_FOLLOWING_THRESHOLD, type LargeFollowingPlan, type LargeFollowingTarget } from "./LargeFollowingDialog";
import { detectQuickInputTab } from "../../lib/quickInput";
import { ArchiveFilterFields, cleanArchiveFilter, countArchiveFilterRules } from "../common/ArchiveFilterFields";
import { invalidateWorkbenchQueries } from "../../lib/useDashboardEvents";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import RadioGroup from "@douyinfe/semi-ui/lib/es/radio/radioGroup";
import { Checkbox, Tabs, type TabItem, Field, Input, NumberInput, Select, Textarea, type NumberInputProps } from "../semi/controls";
import { Modal } from "../semi/overlays";
import { Tag } from "../semi/data";
import { toast } from "../semi/toast";

const integerPrecision = { precision: 0 } as unknown as Partial<NumberInputProps>;

class ScheduleRunError extends Error {
  readonly scheduleId: number;
  readonly causeError: unknown;

  constructor(scheduleId: number, causeError: unknown) {
    super(getErrorMessage(causeError));
    this.scheduleId = scheduleId;
    this.causeError = causeError;
  }
}

export interface CreateJobModalProps {
  open: boolean;
  onClose: () => void;
  initialInput?: string;
  initialKind?: JobKind | "schedule";
}

const tabKeys: string[] = ["user", "tweet_link", "list", "following", "thread", "bookmarks", "likes", "search"];
const nonSchedulableTabs = new Set(["tweet_link", "thread"]);

type BatchKind = Extract<JobKind, "user" | "list" | "following">;

function getBatchTabs(): {
  kind: BatchKind;
  label: string;
  icon: React.ReactNode;
  hint: string;
  placeholder: string;
}[] {
  return [
    {
      kind: "user",
      label: t("用户归档"),
      icon: <User className="size-4" />,
      hint: t("支持用户名、@screen_name、主页链接或数字 ID，支持换行、逗号或空格分隔"),
      placeholder: "elonmusk\n@sama, https://x.com/OpenAI\n44196397",
    },
    {
      kind: "list",
      label: t("列表归档"),
      icon: <ListIcon className="size-4" />,
      hint: t("输入 X 列表 ID 或完整列表 URL，支持换行、逗号或空格分隔"),
      placeholder: "1492019283\nhttps://x.com/i/lists/1647289190",
    },
    {
      kind: "following",
      label: t("关注关系归档"),
      icon: <UserPlus className="size-4" />,
      hint: t("输入目标账号，支持换行、逗号或空格分隔，自动获取其关注的账号并归档"),
      placeholder: "elonmusk, @OpenAI",
    },
  ];
}

// 可选协议 / www. / mobile.，x.com 或 twitter.com，支持 /i/user/<id>、@handle、纯 handle 与 1-20 位数字 ID。
const userIdLinkPattern =
  /^(?:https?:\/\/)?(?:(?:www|mobile)\.)?(?:x|twitter)\.com\/i\/user\/(\d{1,20})(?:[/?#]|$)/i;
const profileLinkPattern =
  /^(?:https?:\/\/)?(?:(?:www|mobile)\.)?(?:x|twitter)\.com\/@?([A-Za-z0-9_]{1,15})(?:[/?#]|$)/i;
const plainUserIdPattern = /^(\d{1,20})$/;
const plainHandlePattern = /^@?([A-Za-z0-9_]{1,15})$/;
const reservedProfilePaths = new Set([
  "i",
  "home",
  "explore",
  "search",
  "notifications",
  "messages",
  "settings",
  "lists",
  "hashtag",
  "compose",
  "login",
  "logout",
  "signup",
  "tos",
  "privacy",
]);
const xLinkPattern = /^(?:https?:\/\/)?(?:(?:www|mobile)\.)?(?:x|twitter)\.com(?:[/?#]|$)/i;
const statusLinkPattern = /\/status(?:es)?\/(\d{1,20})(?:[/?#]|$)/i;

function normalizeTweetURL(input: string) {
  const trimmed = input.trim();
  if (plainUserIdPattern.test(trimmed)) {
    return `https://x.com/i/status/${trimmed}`;
  }
  return xLinkPattern.test(trimmed) && !/^https?:\/\//i.test(trimmed) ? `https://${trimmed}` : trimmed;
}

function browserTimeZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  } catch {
    return "UTC";
  }
}

// 从主页链接、/i/user/<id>、@handle、纯 handle 或最长 20 位数字 ID 中取出用户标识；无法识别时返回 null。
export function parseScreenName(input: string): string | null {
  const trimmed = input.trim();
  const userIdLink = trimmed.match(userIdLinkPattern);
  if (userIdLink) return userIdLink[1];
  const profileLink = trimmed.match(profileLinkPattern);
  if (profileLink) {
    return reservedProfilePaths.has(profileLink[1].toLowerCase()) ? null : profileLink[1];
  }
  const plainUserId = trimmed.match(plainUserIdPattern);
  if (plainUserId) return plainUserId[1];
  const plainHandle = trimmed.match(plainHandlePattern);
  return plainHandle ? plainHandle[1] : null;
}

export interface BatchInputLine {
  lineNumber: number;
  tokenIndex?: number;
  raw: string;
  normalized: string;
  status: "valid" | "pending" | "duplicate" | "invalid";
  duplicateOf?: number;
}

export interface BatchInputSummary {
  items: JobRequest[];
  recognized: number;
  pendingValidation: number;
  duplicates: number;
  invalid: number;
  lines: BatchInputLine[];
}

export const batchExplicitSeparator = /[,，;；、]+/;

function looksLikeStructuredTarget(token: string, kind?: JobKind): boolean {
  const allowPlainHandle = kind === "user" || kind === "following";
  return (
    token.startsWith("@") ||
    xLinkPattern.test(token) ||
    plainUserIdPattern.test(token) ||
    (allowPlainHandle && plainHandlePattern.test(token))
  );
}

function splitBatchLineTokens(rawLine: string, kind?: JobKind): string[] {
  const trimmedLine = rawLine.trim();
  if (!trimmedLine) return [];
  const results: string[] = [];
  for (const chunk of trimmedLine.split(batchExplicitSeparator)) {
    const part = chunk.trim();
    if (!part) continue;
    const wsTokens = part.split(/\s+/).filter(Boolean);
    if (wsTokens.length > 1 && wsTokens.every(token => looksLikeStructuredTarget(token, kind))) {
      results.push(...wsTokens);
    } else {
      results.push(part);
    }
  }
  return results;
}

export function splitBatchTargets(raw: string, kind?: JobKind): string[] {
  const results: string[] = [];
  for (const rawLine of raw.split(/\r?\n/)) {
    results.push(...splitBatchLineTokens(rawLine, kind));
  }
  return results;
}

export function parseBatchInput(raw: string, kind: JobKind): BatchInputSummary {
  const seen = new Set<string>();
  const firstLineByValue = new Map<string, number>();
  const items: JobRequest[] = [];
  const lines: BatchInputLine[] = [];
  let recognized = 0;
  let pendingValidation = 0;
  let duplicates = 0;
  let invalid = 0;
  for (const [lineIndex, rawLine] of raw.split(/\r?\n/).entries()) {
    const tokens = splitBatchLineTokens(rawLine, kind);
    if (tokens.length === 0) continue;

    for (const [tokenIndex, token] of tokens.entries()) {
      let line = token.trim();
      if (!line) continue;

      // 清洗常见的输入前缀
      let validFormat = false;
      if (kind === "user" || kind === "following") {
        const parsed = parseScreenName(line);
        validFormat = parsed !== null;
        if (parsed) line = parsed;
      } else if (kind === "list") {
        const match = xLinkPattern.test(line) ? line.match(/\/lists\/(\d+)(?:[/?#]|$)/i) : line.match(/^(\d+)$/);
        validFormat = match !== null;
        if (match) line = match[1];
      } else if (kind === "tweet_link") {
        const normalized = normalizeTweetURL(line);
        if (xLinkPattern.test(normalized) && statusLinkPattern.test(normalized)) {
          validFormat = true;
          line = normalized;
        }
      }

      if (!line) continue;
      if (!validFormat) {
        invalid += 1;
        lines.push({ lineNumber: lineIndex + 1, tokenIndex, raw: token, normalized: line, status: "invalid" });
        continue;
      }
      const key = line.toLowerCase();
      if (seen.has(key)) {
        duplicates += 1;
        lines.push({ lineNumber: lineIndex + 1, tokenIndex, raw: token, normalized: line, status: "duplicate", duplicateOf: firstLineByValue.get(key) });
        continue;
      }
      recognized += 1;
      const pending = kind === "list" || /^\d+$/.test(line);
      if (pending) pendingValidation += 1;
      lines.push({ lineNumber: lineIndex + 1, tokenIndex, raw: token, normalized: line, status: pending ? "pending" : "valid" });
      firstLineByValue.set(key, lineIndex + 1);
      seen.add(key);
      items.push({ kind, input: line });
    }
  }

  return { items, recognized, pendingValidation, duplicates, invalid, lines };
}

type BatchTabMeta = ReturnType<typeof getBatchTabs>[number];

const BATCH_PREVIEW_LIMIT = 50;

function BatchTabContent({ tab, summary, value, onValueChange, onRemoveLine }: {
  tab: BatchTabMeta;
  summary: ReturnType<typeof parseBatchInput>;
  value: string;
  onValueChange: (value: string) => void;
  onRemoveLine: (kind: BatchKind, lineNumber: number, tokenIndex?: number) => void;
}) {
  useTranslation();
  const [showAllLines, setShowAllLines] = useState(false);
  const hasProblems = summary.duplicates > 0 || summary.invalid > 0;
  const { visibleLines, hiddenCount } = useMemo(() => {
    if (showAllLines || summary.lines.length <= BATCH_PREVIEW_LIMIT) {
      return { visibleLines: summary.lines, hiddenCount: 0 };
    }
    const problems: BatchInputLine[] = [];
    const normals: BatchInputLine[] = [];
    for (const line of summary.lines) {
      if (line.status === "invalid" || line.status === "duplicate") problems.push(line);
      else normals.push(line);
    }
    const keptNormals = normals.slice(0, BATCH_PREVIEW_LIMIT);
    const keptSet = new Set<BatchInputLine>([...problems, ...keptNormals]);
    return {
      visibleLines: summary.lines.filter((line) => keptSet.has(line)),
      hiddenCount: normals.length - keptNormals.length,
    };
  }, [showAllLines, summary.lines]);
  return (
    <div className="space-y-3 pt-1">
      <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-muted">
        <span className="min-w-0 flex-1 leading-relaxed">{tab.hint}</span>
        <span className="inline-flex shrink-0 items-center rounded-pill border border-brand-500/20 bg-brand-50 px-2.5 py-0.5 font-semibold whitespace-nowrap text-brand-600 tabular-nums">
          {t("待校验目标")} {summary.items.length} {t(" 个")}
        </span>
      </div>
      {(summary.recognized > 0 || summary.pendingValidation > 0 || hasProblems) && (
        <div className="flex flex-wrap items-center gap-1.5 text-xs tabular-nums" aria-live="polite">
          {summary.recognized > 0 && (
            <span className="rounded-control bg-success-soft/70 px-2 py-0.5 font-medium text-success-strong">
              {t("格式有效")} {summary.recognized}
            </span>
          )}
          {summary.pendingValidation > 0 && (
            <span className="rounded-control bg-warning-soft/70 px-2 py-0.5 font-medium text-warning-strong">
              {t("待后端校验")} {summary.pendingValidation}
            </span>
          )}
          {summary.duplicates > 0 && (
            <span className="rounded-control bg-warning-soft/80 px-2 py-0.5 font-medium text-warning-strong">
              {t("重复目标")} {summary.duplicates}
            </span>
          )}
          {summary.invalid > 0 && (
            <span className="rounded-control bg-danger-soft/80 px-2 py-0.5 font-medium text-danger-strong">
              {t("无效格式")} {summary.invalid}
            </span>
          )}
        </div>
      )}
      <Textarea
        rows={5}
        aria-label={tab.label}
        value={value}
        onChange={(e) => onValueChange(e.target.value)}
        placeholder={tab.placeholder}
        className="font-mono text-xs"
      />
      {summary.lines.length > 0 && (
        <div
          className="create-job-validation-list max-h-44 space-y-1 overflow-y-auto rounded-control border border-line bg-surface-muted/35 p-2"
          aria-label={t("逐行校验结果")}
        >
          {visibleLines.map((line, index) => (
            <div
              key={`${tab.kind}-${line.lineNumber}-${line.tokenIndex ?? index}`}
              className="flex min-w-0 items-center gap-2 rounded-sm px-1.5 py-1 text-xs hover:bg-surface-hover/60"
            >
              <span className="w-12 shrink-0 text-fg-subtle tabular-nums">{t("第 {{value0}} 行", { value0: line.lineNumber })}</span>
              <span className="min-w-0 flex-1 truncate font-mono text-fg-body" title={line.raw}>{line.normalized || line.raw}</span>
              {line.status === "valid" && <Tag tone="success" size="sm">{t("格式有效")}</Tag>}
              {line.status === "pending" && <Tag tone="warning" size="sm">{t("待后端校验")}</Tag>}
              {line.status === "invalid" && <Tag tone="danger" size="sm">{t("无效格式，已忽略")}</Tag>}
              {line.status === "duplicate" && <><Tag tone="danger" size="sm">{t("与第 {{value0}} 行重复，已忽略", { value0: line.duplicateOf })}</Tag><Button type="tertiary" size="small" onClick={() => onRemoveLine(tab.kind, line.lineNumber, line.tokenIndex)}>{t("移除重复行")}</Button></>}
            </div>
          ))}
          {(hiddenCount > 0 || (showAllLines && summary.lines.length > BATCH_PREVIEW_LIMIT)) && (
            <div className="pt-1">
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                onClick={() => setShowAllLines((current) => !current)}
              >
                {showAllLines ? t("收起") : `${t("展开全部")} (+${hiddenCount})`}
              </Button>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

function TweetLinkTabContent({
  value,
  batchMode,
  batchSummary,
  onToggleBatchMode,
  onChange,
  onParse,
  parsePending,
  parsedTweet,
}: {
  value: string;
  batchMode: boolean;
  batchSummary: BatchInputSummary;
  onToggleBatchMode: () => void;
  onChange: (value: string) => void;
  onParse: () => void;
  parsePending: boolean;
  parsedTweet: TweetData | null;
}) {
  useTranslation();
  const validSingleTweet = !batchMode && Boolean(value.trim()) && statusLinkPattern.test(normalizeTweetURL(value));
  return (
    <div className="space-y-3 pt-1">
      <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-muted">
        <span className="min-w-0 flex-1 leading-relaxed">
          {batchMode ? t("每行粘贴一条 X 推文链接或推文 ID，批量创建下载任务") : t("粘贴单条推文链接，可先解析预览或直接下载")}
        </span>
        <div className="flex shrink-0 items-center gap-2">
          {validSingleTweet && !parsedTweet && (
            <Tag tone="success" size="sm">{t("有效推文链接")}</Tag>
          )}
          <Button size="small" type="tertiary" onClick={onToggleBatchMode}>
            {batchMode ? t("切换单条解析") : t("批量多条链接")}
          </Button>
        </div>
      </div>
      {batchMode ? (
        <div className="space-y-2">
          <Textarea
            rows={5}
            aria-label={t("批量推文链接")}
            value={value}
            onChange={(e) => onChange(e.target.value)}
            placeholder={"https://x.com/username/status/1234567890\nhttps://x.com/openai/status/9876543210"}
            className="font-mono text-xs"
          />
          {batchSummary.lines.length > 0 && (
            <div className="flex flex-wrap gap-x-3 gap-y-1 text-xs text-fg-subtle tabular-nums" aria-live="polite">
              <span className="font-semibold text-brand-600">{t("有效推文链接")} {batchSummary.items.length}</span>
              {batchSummary.duplicates > 0 && <span className="text-warning-strong">{t("重复目标")} {batchSummary.duplicates}</span>}
              {batchSummary.invalid > 0 && <span className="text-danger">{t("无效格式")} {batchSummary.invalid}</span>}
            </div>
          )}
        </div>
      ) : (
        <div className="flex gap-2">
          <Input
            value={value}
            onChange={(e) => onChange(e.target.value)}
            onPaste={(event) => {
              const pasted = event.clipboardData?.getData("text") ?? "";
              if (splitBatchTargets(pasted).length > 1) {
                event.preventDefault();
                onChange(pasted);
                onToggleBatchMode();
              }
            }}
            onPressEnter={onParse}
            placeholder="https://x.com/username/status/1234567890"
          />
          <Button
            theme="solid"
            disabled={!value.trim() || parsePending}
            loading={parsePending}
            aria-busy={parsePending}
            onClick={onParse}
            className="shrink-0"
          >
            {t("解析推文")}</Button>
        </div>
      )}

      {!batchMode && parsedTweet && (
        <div className="space-y-2 rounded-card border border-line border-l-2 border-l-brand-500 bg-surface-muted/50 p-3.5 text-xs">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="min-w-0 break-all font-semibold text-fg">
              @{parsedTweet.author.screenName} <span className="font-normal text-fg-muted">({parsedTweet.author.name})</span>
            </span>
            <Tag tone="success" size="sm" className="tabular-nums">
              {parsedTweet.media.length} {t(" 个可用媒体")}
            </Tag>
          </div>
          <p className="line-clamp-2 leading-relaxed text-fg-body">
            {parsedTweet.text || t("无正文")}
          </p>
          <div className="flex flex-wrap items-center gap-2 font-mono text-[11px] text-fg-subtle">
            <span>{t("推文 ID: ")}{parsedTweet.id}</span>
            <span>·</span>
            <span>{t("发布于: ")}{parsedTweet.createdAt || t("未知")}</span>
          </div>
        </div>
      )}
    </div>
  );
}

export const CreateJobModal = React.memo(function CreateJobModal({
  open,
  onClose,
  initialInput = "",
  initialKind = "user",
}: CreateJobModalProps) {
  const { i18n } = useTranslation();
  const language = i18n.resolvedLanguage;
  const queryClient = useQueryClient();
  const customIntervalId = useId();
  const batchSizeId = useId();
  const cronInputId = useId();
  const tzInputId = useId();
  const [activeTab, setActiveTab] = useState<string>(() => (tabKeys.includes(initialKind) ? initialKind : "user"));
  const [archiveMode, setArchiveMode] = useState<ArchiveMode>("both");
  const [backfill, setBackfill] = useState(false);
  const [batchSize, setBatchSize] = useState(0);
  const [limitTargets, setLimitTargets] = useState(false);
  const [largeFollowingDialogOpen, setLargeFollowingDialogOpen] = useState(false);
  const [largeFollowingTargets, setLargeFollowingTargets] = useState<LargeFollowingTarget[]>([]);
  const [largeFollowingPending, setLargeFollowingPending] = useState(false);

  const [tweetUrl, setTweetUrl] = useState("");
  const [tweetBatchMode, setTweetBatchMode] = useState(false);
  const [batchInputs, setBatchInputs] = useState<Partial<Record<BatchKind, string>>>({});
  const [threadUrl, setThreadUrl] = useState("");
  const [threadIncludeReplies, setThreadIncludeReplies] = useState(false);
  const [bookmarkFolderId, setBookmarkFolderId] = useState("");
  const [likesTarget, setLikesTarget] = useState("");
  const [searchQuery, setSearchQuery] = useState("");
  const [searchProduct, setSearchProduct] = useState<"latest" | "top" | "media">("latest");

  const [archiveFilter, setArchiveFilter] = useState<ArchiveFilter | null>(null);
  const [filterExpanded, setFilterExpanded] = useState(true);

  const [parsedTweet, setParsedTweet] = useState<TweetData | null>(null);
  const parseSequence = useRef(0);
  const createSequence = useRef(0);
  const submittedSequenceRef = useRef<number | null>(null);
  const dirtySinceSubmitRef = useRef(false);
  const lastAppliedInitialKindRef = useRef<CreateJobModalProps["initialKind"]>(initialKind);
  const previewRequestRef = useRef(0);
  const previewAbortRef = useRef<AbortController | null>(null);
  const createdScheduleId = useRef<number | null>(null);
  const createdSchedulePlanKey = useRef<string | null>(null);

  const [isSchedule, setIsSchedule] = useState(() => initialKind === "schedule");
  const [scheduleName, setScheduleName] = useState("");
  const [scheduleTriggerType, setScheduleTriggerType] = useState<"interval" | "cron">("interval");
  const [intervalMinutes, setIntervalMinutes] = useState<number | null>(360);
  const [customFrequency, setCustomFrequency] = useState(false);
  const [cronExpr, setCronExpr] = useState("0 3 * * *");
  const [timezone, setTimezone] = useState(() => browserTimeZone());
  const openRef = useRef(open);
  openRef.current = open;
  const hasDraftRef = useRef(false);
  hasDraftRef.current =
    Object.values(batchInputs).some(value => value?.trim()) ||
    Boolean(tweetUrl.trim() || threadUrl.trim() || bookmarkFolderId.trim() || likesTarget.trim() || searchQuery.trim());

  const cleanupCreatedSchedule = useCallback(() => {
    const orphanId = createdScheduleId.current;
    createdScheduleId.current = null;
    createdSchedulePlanKey.current = null;
    if (orphanId === null) return;
    void deleteArchiveSchedule(orphanId)
      .catch(() => {})
      .finally(() => {
        void queryClient.invalidateQueries({ queryKey: archiveScheduleQueryRoot });
      });
  }, [queryClient]);

  const invalidatePendingWork = useCallback(() => {
    createSequence.current += 1;
    previewRequestRef.current += 1;
    previewAbortRef.current?.abort();
    previewAbortRef.current = null;
    setLargeFollowingPending(false);
    cleanupCreatedSchedule();
  }, [cleanupCreatedSchedule]);

  const markDraftDirty = useCallback(() => {
    dirtySinceSubmitRef.current = true;
    invalidatePendingWork();
  }, [invalidatePendingWork]);

  useEffect(() => () => {
    previewAbortRef.current?.abort();
    previewAbortRef.current = null;
  }, []);

  const resetDraftAndOptions = () => {
    createdScheduleId.current = null;
    createdSchedulePlanKey.current = null;
    dirtySinceSubmitRef.current = false;
    setLargeFollowingDialogOpen(false);
    setLargeFollowingTargets([]);
    setTweetUrl("");
    setTweetBatchMode(false);
    setBatchInputs({});
    setThreadUrl("");
    setThreadIncludeReplies(false);
    setBookmarkFolderId("");
    setLikesTarget("");
    setSearchQuery("");
    setSearchProduct("latest");
    setArchiveFilter(null);
    setScheduleName("");
    setIsSchedule(false);
    setScheduleTriggerType("interval");
    setArchiveMode("both");
    setBackfill(false);
    setBatchSize(0);
    setLimitTargets(false);
    setIntervalMinutes(360);
    setCustomFrequency(false);
    setCronExpr("0 3 * * *");
    setTimezone(browserTimeZone());
  };

  useEffect(() => {
    parseSequence.current += 1;
    createSequence.current += 1;
    previewRequestRef.current += 1;
    previewAbortRef.current?.abort();
    previewAbortRef.current = null;
    setLargeFollowingPending(false);
    setParsedTweet(null);
    if (!open) {
      cleanupCreatedSchedule();
      setLargeFollowingDialogOpen(false);
      setLargeFollowingTargets([]);
      return;
    }
    const kindChanged = lastAppliedInitialKindRef.current !== initialKind;
    lastAppliedInitialKindRef.current = initialKind;
    if (initialInput) {
      dirtySinceSubmitRef.current = true;
      const quickTab = detectQuickInputTab(initialInput);
      setActiveTab(quickTab);
      if (quickTab === "tweet_link") {
        setTweetBatchMode(false);
        setTweetUrl(normalizeTweetURL(initialInput));
      } else {
        setBatchInputs({ [quickTab]: initialInput });
      }
      setIsSchedule(initialKind === "schedule");
      return;
    }
    if (initialKind === "schedule") {
      setIsSchedule(true);
      setActiveTab(current => (!hasDraftRef.current || nonSchedulableTabs.has(current) ? "user" : current));
    } else {
      setIsSchedule(false);
      if (kindChanged || !hasDraftRef.current) {
        setActiveTab(tabKeys.includes(initialKind) ? initialKind : "user");
      }
    }
  }, [open, initialInput, initialKind, cleanupCreatedSchedule]);

  // 单条推文与长串不支持定时计划：切到该标签时勾选状态保留（切回可恢复），但不参与任何展示与提交。
  const scheduleMode = isSchedule && !nonSchedulableTabs.has(activeTab);
  const effectiveBackfill = !nonSchedulableTabs.has(activeTab) && archiveMode !== "media" && backfill;

  const currentBatchSummary = useMemo(() => {
    if (activeTab === "user" || activeTab === "list" || activeTab === "following") {
      const raw = batchInputs[activeTab as BatchKind] ?? "";
      return parseBatchInput(raw, activeTab as JobKind);
    }
    if (activeTab === "tweet_link" && tweetBatchMode) {
      return parseBatchInput(tweetUrl, "tweet_link");
    }
    return { items: [], recognized: 0, pendingValidation: 0, duplicates: 0, invalid: 0, lines: [] };
  }, [activeTab, batchInputs, tweetBatchMode, tweetUrl]);

  const resolvedTabItems = useMemo<JobRequest[]>(() => {
    if (activeTab === "user" || activeTab === "list" || activeTab === "following") {
      return currentBatchSummary.items;
    }
    if (activeTab === "bookmarks") {
      const folder = bookmarkFolderId.trim().replace(/^folder:\s*/i, "").trim();
      const input = folder ? `folder:${folder}` : "all";
      return [{ kind: "bookmarks", input, title: folder ? t("书签目录 {{value0}}", { value0: folder }) : t("全部书签") }];
    }
    if (activeTab === "likes") {
      const raw = likesTarget.trim();
      if (!raw || raw.toLowerCase() === "self") {
        return [{ kind: "likes", input: "self", title: t("我的点赞") }];
      }
      const parsed = parseScreenName(raw);
      if (!parsed) return [];
      return [{ kind: "likes", input: parsed, title: t("点赞 @{{value0}}", { value0: parsed }) }];
    }
    if (activeTab === "search") {
      const q = searchQuery.trim();
      if (!q) return [];
      const input = `${searchProduct}:${q}`;
      return [{ kind: "search", input, title: t("搜索: {{value0}}", { value0: q }) }];
    }
    if (activeTab === "thread") {
      const target = normalizeTweetURL(threadUrl);
      if (!target) return [];
      const input = threadIncludeReplies ? `replies:${target}` : target;
      return [{ kind: "thread", input, title: t("长串归档") }];
    }
    return [];
  }, [activeTab, currentBatchSummary.items, bookmarkFolderId, likesTarget, searchQuery, searchProduct, threadUrl, threadIncludeReplies]);

  const activeFilterRule = useMemo(() => cleanArchiveFilter(
    activeTab === "following" ? archiveFilter : { ...archiveFilter, skipFollowingOverlap: undefined },
  ), [activeTab, archiveFilter]);
  const activeFilterCount = countArchiveFilterRules(activeFilterRule);
  const activeFilterSummary = useMemo(() => {
    if (!activeFilterRule) return [];
    const pills: string[] = [];
    if (activeFilterRule.mediaTypes?.length) {
      const labelMap: Record<string, string> = {
        photo: t("图片"),
        video: t("视频"),
        animated_gif: "GIF",
      };
      pills.push(activeFilterRule.mediaTypes.map(type => labelMap[type] ?? type).join(" / "));
    }
    if (activeFilterRule.excludeRetweets) pills.push(t("跳过转推"));
    if (activeFilterRule.excludeReplies) pills.push(t("跳过回复"));
    if (activeFilterRule.skipFollowingOverlap) pills.push(t("关注归档中跳过已有单用户归档"));
    if (activeFilterRule.minBytes) pills.push(`≥ ${(activeFilterRule.minBytes / 1048576).toFixed(1)} MiB`);
    if (activeFilterRule.minWidth || activeFilterRule.minHeight) {
      pills.push(`≥ ${activeFilterRule.minWidth ?? 0}×${activeFilterRule.minHeight ?? 0}px`);
    }
    if (activeFilterRule.sinceDate || activeFilterRule.untilDate) {
      pills.push(`${activeFilterRule.sinceDate ?? "…"} ~ ${activeFilterRule.untilDate ?? "…"}`);
    }
    return pills;
  }, [activeFilterRule, language]);

  const removeBatchLine = useCallback((kind: BatchKind, lineNumber: number, tokenIndex?: number) => {
    markDraftDirty();
    setBatchInputs(current => {
      const lines = (current[kind] ?? "").split(/\r?\n/);
      if (lineNumber < 1 || lineNumber > lines.length) return current;
      const tokens = splitBatchLineTokens(lines[lineNumber - 1], kind);
      if (tokenIndex !== undefined && tokens.length > 1 && tokenIndex >= 0 && tokenIndex < tokens.length) {
        tokens.splice(tokenIndex, 1);
        lines[lineNumber - 1] = tokens.join(", ");
      } else {
        lines.splice(lineNumber - 1, 1);
      }
      return { ...current, [kind]: lines.join("\n") };
    });
  }, [markDraftDirty]);

  const parseMutation = useMutation({
    mutationFn: ({ url }: { url: string; sequence: number }) => parseTweetLink(url),
    onSuccess: (data, request) => {
      if (request.sequence !== parseSequence.current) return;
      setParsedTweet(data);
      toast.success({
        message: t("推文解析成功"),
        description: t("包含 {{value0}} 个媒体，作者 @{{value1}}", { value0: data.media.length, value1: data.author.screenName }),
      });
    },
    onError: (error, request) => {
      if (request.sequence === parseSequence.current) notifyError(t("解析失败"))(error);
    },
  });

  const createJobsMutation = useMutation({
    onMutate: (plan?: LargeFollowingPlan) => {
      const sequence = createSequence.current;
      submittedSequenceRef.current = sequence;
      dirtySinceSubmitRef.current = false;
      return {
        sequence,
        scheduleMode: scheduleMode || Boolean(plan?.days),
        intervalMinutes: plan?.days ? 1440 : intervalMinutes ?? 0,
        cronLabel: !plan?.days && scheduleTriggerType === "cron" ? cronExpr.trim() : "",
      };
    },
    mutationFn: async (plan?: LargeFollowingPlan) => {
      const effectiveScheduleMode = scheduleMode || Boolean(plan?.days);
      const effectiveFilter = plan?.sinceDate
        ? { ...(activeFilterRule ?? {}), sinceDate: plan.sinceDate }
        : activeFilterRule;
      if (effectiveFilter?.sinceDate && effectiveFilter?.untilDate && effectiveFilter.sinceDate > effectiveFilter.untilDate) {
        throw new Error(t("开始日期不能晚于结束日期"));
      }
      const filterPayload = effectiveFilter ? { filter: effectiveFilter } : {};

      if (activeTab === "tweet_link") {
        if (tweetBatchMode) {
          if (currentBatchSummary.items.length === 0) {
            throw new Error(t("请至少输入一条有效推文链接"));
          }
          return await createJobsBatch({
            items: currentBatchSummary.items.map(item => ({
              ...item,
              archiveMode,
              backfill: false,
              ...filterPayload,
            })),
          });
        }
        const targetUrl = normalizeTweetURL(tweetUrl);
        if (!targetUrl) throw new Error(t("请输入推文链接"));
        const title = parsedTweet
          ? t("推文 @{{value0}} ({{value1}})", { value0: parsedTweet.author.screenName, value1: parsedTweet.id })
          : `Tweet ${targetUrl.split("/").pop() || targetUrl}`;
        return [await createJob("tweet_link", targetUrl, title, { archiveMode, backfill: effectiveBackfill, ...filterPayload })];
      }

      if (activeTab === "thread") {
        const item = resolvedTabItems[0];
        if (!item) throw new Error(t("请输入推文链接或推文 ID"));
        return [await createJob("thread", item.input, item.title ?? "", { archiveMode, backfill: false, ...filterPayload })];
      }

      if (resolvedTabItems.length === 0) {
        throw new Error(t("请至少输入一个有效目标"));
      }

      if (effectiveScheduleMode) {
        const sanitizedIntervalMinutes =
          intervalMinutes !== null && Number.isInteger(intervalMinutes) && intervalMinutes >= 5 && intervalMinutes <= 43200
            ? intervalMinutes
            : 360;
        if (!plan?.days) {
          if (scheduleTriggerType === "cron") {
            if (!cronExpr.trim()) {
              throw new Error(t("请输入 Cron 表达式"));
            }
          } else if (intervalMinutes === null || !Number.isInteger(intervalMinutes) || intervalMinutes < 5 || intervalMinutes > 43200) {
            throw new Error(t("调度频率 (分钟)"));
          }
          if (archiveMode !== "media" && limitTargets && (!Number.isInteger(batchSize) || batchSize < 1 || batchSize > 1000)) {
            throw new Error(t("每轮最多用户数"));
          }
        }
        const defaultBatchSize = scheduleMode && limitTargets ? batchSize : 0;
        const payload: ArchiveScheduleRequest = {
          name:
            scheduleName.trim() ||
            t("自动归档 ({{value0}} 个目标)", { value0: resolvedTabItems.length }),
          enabled: true,
          intervalMinutes: plan?.days ? 1440 : scheduleTriggerType === "cron" ? sanitizedIntervalMinutes : intervalMinutes!,
          ...(plan?.days ? {} : scheduleTriggerType === "cron"
            ? { cronExpr: cronExpr.trim(), timezone: timezone.trim() || "UTC" }
            : {}),
          items: resolvedTabItems.map(item => ({
            ...item,
            archiveMode,
            backfill: effectiveBackfill,
            batchSize: archiveMode === "media"
              ? 0
              : plan?.batchSizes?.[item.input] ?? defaultBatchSize,
            ...filterPayload,
          })),
        };
        const planKey = JSON.stringify({ plan: plan ?? null, payload });
        const existingScheduleId = createdScheduleId.current;
        let scheduleId: number;
        if (existingScheduleId !== null) {
          scheduleId = existingScheduleId;
          if (createdSchedulePlanKey.current !== planKey) {
            await updateArchiveSchedule(scheduleId, payload);
            createdSchedulePlanKey.current = planKey;
            void queryClient.invalidateQueries({ queryKey: archiveScheduleQueryRoot });
          }
        } else {
          const schedule = await createArchiveSchedule(payload);
          scheduleId = schedule.id;
          createdScheduleId.current = schedule.id;
          createdSchedulePlanKey.current = planKey;
          void queryClient.invalidateQueries({ queryKey: archiveScheduleQueryRoot });
        }
        if (plan?.days) {
          try {
            await runArchiveSchedule(scheduleId);
          } catch (error) {
            throw new ScheduleRunError(scheduleId, error);
          }
        }
        return [];
      }

      if (createdScheduleId.current !== null) {
        const orphanId = createdScheduleId.current;
        createdScheduleId.current = null;
        createdSchedulePlanKey.current = null;
        await deleteArchiveSchedule(orphanId).catch(() => {});
        void queryClient.invalidateQueries({ queryKey: archiveScheduleQueryRoot });
      }

      return await createJobsBatch({
        items: resolvedTabItems.map(item => ({
          ...item,
          archiveMode,
          backfill: effectiveBackfill,
          ...(plan?.batchSizes?.[item.input] ? { batchSize: plan.batchSizes[item.input] } : {}),
          ...filterPayload,
        })),
      });
    },
    onSuccess: (jobs, _variables, request) => {
      void invalidateWorkbenchQueries(queryClient);
      const isCurrent = request?.sequence === createSequence.current;
      const closedWithoutEdits =
        !openRef.current &&
        request?.sequence === submittedSequenceRef.current &&
        !dirtySinceSubmitRef.current;
      // 弹窗在提交期间被关闭且未产生新编辑时，仍然提示提交结果并重置草稿，避免静默丢失反馈或误清重开后的新草稿。
      if (isCurrent || closedWithoutEdits) {
        if (request?.scheduleMode) {
          toast.success({
            message: t("定时归档计划已保存"),
            description: request.cronLabel ? `Cron: ${request.cronLabel}` : formatIntervalMinutes(request.intervalMinutes),
          });
        } else {
          toast.success({
            message: t("任务创建成功"),
            description: t("已成功入库 {{value0}} 个任务并开始后台下载", { value0: jobs.length }),
          });
        }
        resetDraftAndOptions();
        if (isCurrent) {
          handleClose();
        }
      }
    },
    onError: (error, _variables, request) => {
      const isCurrent = request?.sequence === createSequence.current;
      const closedWithoutEdits =
        !openRef.current &&
        request?.sequence === submittedSequenceRef.current &&
        !dirtySinceSubmitRef.current;
      if (isCurrent || closedWithoutEdits) {
        if (error instanceof ScheduleRunError) {
          toast.warning({
            message: `${t("定时归档计划已保存")} · ${t("立即执行")}: ${t("执行失败")}`,
            description: getErrorMessage(error.causeError),
          });
          return;
        }
        notifyError(t("创建失败"))(error);
      }
    },
  });

  const handleClose = () => {
    parseSequence.current += 1;
    invalidatePendingWork();
    setLargeFollowingDialogOpen(false);
    setLargeFollowingTargets([]);
    setParsedTweet(null);
    setIsSchedule(false);
    onClose();
  };

  const handleParseTweet = useCallback(() => {
    if (parseMutation.isPending) return;
    const trimmed = normalizeTweetURL(tweetUrl);
    if (!trimmed) return;
    setParsedTweet(null);
    parseSequence.current += 1;
    parseMutation.mutate({ url: trimmed, sequence: parseSequence.current });
  }, [parseMutation, tweetUrl]);

  // 关闭时只保留标签，内容组件不构建也不挂载；Semi Tabs 自身只挂载当前 tab 的内容。
  const tabItems: TabItem[] = useMemo(() => [
    ...getBatchTabs().map((tab) => ({
      key: tab.kind,
      label: (
        <span className="flex items-center gap-1.5">
          {tab.icon}
          <span>{tab.label}</span>
        </span>
      ),
      children: open ? (
        <BatchTabContent
          tab={tab}
          summary={currentBatchSummary}
          value={batchInputs[tab.kind] ?? ""}
          onValueChange={value => { markDraftDirty(); setBatchInputs(current => ({ ...current, [tab.kind]: value })); }}
          onRemoveLine={removeBatchLine}
        />
      ) : null,
    })),
    {
      key: "tweet_link",
      label: (
        <span className="flex items-center gap-1.5">
          <LinkIcon className="size-4" />
          <span>{t("单条推文")}</span>
        </span>
      ),
      children: open ? (
        <TweetLinkTabContent
          value={tweetUrl}
          batchMode={tweetBatchMode}
          batchSummary={currentBatchSummary}
          onToggleBatchMode={() => {
            markDraftDirty();
            setParsedTweet(null);
            setTweetBatchMode((mode) => !mode);
          }}
          onChange={value => { parseSequence.current += 1; markDraftDirty(); setTweetUrl(value); setParsedTweet(null); }}
          onParse={handleParseTweet}
          parsePending={parseMutation.isPending}
          parsedTweet={parsedTweet}
        />
      ) : null,
    },
    {
      key: "thread",
      label: (
        <span className="flex items-center gap-1.5">
          <MessageSquareText className="size-4" />
          <span>{t("长串归档")}</span>
        </span>
      ),
      children: open ? (
        <div className="space-y-3 pt-1">
          <p className="text-xs text-fg-muted">{t("输入长串中任意一条推文的链接或 ID，自动抓取整条作者对话线程")}</p>
          <Input
            aria-label={t("长串推文链接")}
            value={threadUrl}
            onChange={(e) => { markDraftDirty(); setThreadUrl(e.target.value); }}
            placeholder="https://x.com/username/status/1234567890"
          />
          <Checkbox
            checked={threadIncludeReplies}
            onChange={(checked) => { markDraftDirty(); setThreadIncludeReplies(checked); }}
            label={t("同时抓取他人回复（默认仅抓取作者自连长串）")}
          />
        </div>
      ) : null,
    },
    {
      key: "bookmarks",
      label: (
        <span className="flex items-center gap-1.5">
          <Bookmark className="size-4" />
          <span>{t("书签归档")}</span>
        </span>
      ),
      children: open ? (
        <div className="space-y-3 pt-1">
          <p className="text-xs text-fg-muted">{t("归档当前已登录 X 账号的书签；留空文件夹 ID 则同步全部书签")}</p>
          <Field label={t("书签文件夹 ID (可选)")}>
            <Input
              aria-label={t("书签文件夹 ID (可选)")}
              value={bookmarkFolderId}
              onChange={(e) => { markDraftDirty(); setBookmarkFolderId(e.target.value); }}
              placeholder={t("留空归档全部书签，或填写文件夹数字 ID")}
            />
          </Field>
        </div>
      ) : null,
    },
    {
      key: "likes",
      label: (
        <span className="flex items-center gap-1.5">
          <Heart className="size-4" />
          <span>{t("点赞归档")}</span>
        </span>
      ),
      children: open ? (
        <div className="space-y-3 pt-1">
          <p className="text-xs text-fg-muted">{t("归档已点赞的推文与媒体；留空则同步当前登录 X 账号的点赞列表")}</p>
          <Field label={t("目标账号 (可选)")}>
            <Input
              aria-label={t("目标账号 (可选)")}
              value={likesTarget}
              onChange={(e) => { markDraftDirty(); setLikesTarget(e.target.value); }}
              placeholder={t("留空归档当前账号，或填写 @username / 用户 ID")}
            />
          </Field>
        </div>
      ) : null,
    },
    {
      key: "search",
      label: (
        <span className="flex items-center gap-1.5">
          <Search className="size-4" />
          <span>{t("搜索归档")}</span>
        </span>
      ),
      children: open ? (
        <div className="space-y-3 pt-1">
          <p className="text-xs text-fg-muted">{t("支持 X 高级搜索语法，例如 #AI filter:media min_faves:100 from:OpenAI")}</p>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <Field label={t("搜索关键词 / 高级语法")} className="sm:col-span-2">
              <Input
                aria-label={t("搜索关键词 / 高级语法")}
                value={searchQuery}
                onChange={(e) => { markDraftDirty(); setSearchQuery(e.target.value); }}
                placeholder="#artwork filter:images min_faves:50"
              />
            </Field>
            <Field label={t("搜索排序")}>
              <Select
                ariaLabel={t("搜索排序")}
                value={searchProduct}
                onChange={(v) => { markDraftDirty(); setSearchProduct(v as "latest" | "top" | "media"); }}
                options={[
                  { value: "latest", label: t("最新 (Latest)") },
                  { value: "top", label: t("热门 (Top)") },
                  { value: "media", label: t("媒体 (Media)") },
                ]}
              />
            </Field>
          </div>
        </div>
      ) : null,
    },
  ], [
    batchInputs,
    bookmarkFolderId,
    currentBatchSummary,
    handleParseTweet,
    language,
    likesTarget,
    markDraftDirty,
    open,
    parseMutation.isPending,
    parsedTweet,
    removeBatchLine,
    searchProduct,
    searchQuery,
    threadIncludeReplies,
    threadUrl,
    tweetBatchMode,
    tweetUrl,
  ]);

  const canSubmit =
    activeTab === "tweet_link"
      ? tweetBatchMode
        ? currentBatchSummary.items.length > 0
        : Boolean(tweetUrl.trim())
      : resolvedTabItems.length > 0;

  const scheduleValid =
    scheduleTriggerType === "cron"
      ? Boolean(cronExpr.trim())
      : intervalMinutes !== null &&
        Number.isInteger(intervalMinutes) &&
        intervalMinutes >= 5 &&
        intervalMinutes <= 43200;

  const submitDisabled =
    !canSubmit ||
    createJobsMutation.isPending ||
    largeFollowingPending ||
    (scheduleMode &&
      (!scheduleValid ||
        (archiveMode !== "media" && limitTargets && (!Number.isInteger(batchSize) || batchSize < 1 || batchSize > 1000))));

  const handleModalKeyDown = (event: React.KeyboardEvent) => {
    if ((event.metaKey || event.ctrlKey) && event.key === "Enter" && !event.nativeEvent.isComposing) {
      if (!submitDisabled) {
        event.preventDefault();
        void requestCreate();
      }
    }
  };

  const configuredBatchSize =
    scheduleMode && archiveMode !== "media" && limitTargets && Number.isInteger(batchSize) && batchSize >= 1 && batchSize <= 1000
      ? batchSize
      : undefined;

  const requestCreate = async () => {
    if (createJobsMutation.isPending || largeFollowingPending) return;
    const alreadyConfiguredLargePolicy =
      configuredBatchSize !== undefined &&
      (Boolean(activeFilterRule?.sinceDate) || !hasCompatibleRangeForUntil(activeFilterRule?.untilDate));
    const shouldPreview =
      activeTab === "following" &&
      archiveMode !== "media" &&
      resolvedTabItems.length > 0 &&
      !alreadyConfiguredLargePolicy;
    if (!shouldPreview) {
      createJobsMutation.mutate();
      return;
    }
    const sequence = createSequence.current;
    const requestId = ++previewRequestRef.current;
    const controller = new AbortController();
    previewAbortRef.current?.abort();
    previewAbortRef.current = controller;
    setLargeFollowingPending(true);
    try {
      const targets = resolvedTabItems.slice(0, MAX_FOLLOWING_PREVIEWS);
      const previews: Array<Awaited<ReturnType<typeof previewFollowing>> | null> = new Array(targets.length).fill(null);
      let nextIndex = 0;
      const workerCount = Math.min(4, targets.length);
      await Promise.all(
        Array.from({ length: workerCount }, async () => {
          while (nextIndex < targets.length && !controller.signal.aborted) {
            const currentIndex = nextIndex++;
            try {
              previews[currentIndex] = await previewFollowing(targets[currentIndex].input, controller.signal);
            } catch {
              previews[currentIndex] = null;
            }
          }
        }),
      );
      // 预检期间取消、关闭或重新打开弹窗后，不再继续创建或弹出分批对话框。
      if (sequence !== createSequence.current || !openRef.current || controller.signal.aborted) return;
      const largeTargets = previews
        .filter((preview): preview is NonNullable<typeof preview> => Boolean(preview && preview.followingCount >= LARGE_FOLLOWING_THRESHOLD))
        .map(preview => ({ input: preview.input, screenName: preview.screenName, followingCount: preview.followingCount }));
      if (largeTargets.length > 0) {
        setLargeFollowingTargets(largeTargets);
        setLargeFollowingDialogOpen(true);
        return;
      }
      createJobsMutation.mutate();
    } finally {
      if (previewAbortRef.current === controller) previewAbortRef.current = null;
      if (previewRequestRef.current === requestId) setLargeFollowingPending(false);
    }
  };

  const directCreate = () => {
    setLargeFollowingDialogOpen(false);
    createJobsMutation.mutate();
  };

  const confirmLargeFollowing = (plan: LargeFollowingPlan) => {
    createJobsMutation.mutate(plan);
  };

  const targetCount = activeTab === "tweet_link" && tweetBatchMode
    ? currentBatchSummary.items.length
    : resolvedTabItems.length;

  return (
    <Modal
      open={open}
      onClose={handleClose}
      width="min(92vw, 44rem)"
      className="create-job-modal"
      title={
        <div className="flex items-center gap-3">
          <div className="flex size-9 shrink-0 items-center justify-center rounded-control border border-brand-500/20 bg-brand-50 text-brand-600">
            {scheduleMode ? <Clock className="size-4" /> : <Plus className="size-4" />}
          </div>
          <div className="min-w-0">
            {/* 标题字号交给 Semi 的模态标题（18/24），与其它弹窗同一层级。 */}
            <div className="tracking-[-0.01em]">{scheduleMode ? t("新建归档计划") : t("新建下载任务")}</div>
            <div className="hidden text-xs font-normal text-fg-muted sm:block">
              {t("目标与归档设置")}</div>
          </div>
        </div>
      }
      footer={
        <div className="flex w-full flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div className="flex flex-wrap items-center gap-2 text-xs text-fg-subtle">
            <span>
              {activeTab === "tweet_link" && !tweetBatchMode
                ? t("解析后点击立即下载入库")
                : activeTab === "thread"
                ? t("将抓取并归档整条长串对话")
                : scheduleMode
                ? t("将保存为包含 {{value0}} 个目标的定时计划", { value0: targetCount })
                : t("将同时创建 {{value0}} 个后台下载任务", { value0: targetCount })}
            </span>
            <span className="hidden items-center gap-1 opacity-75 sm:inline-flex" aria-hidden="true">
              <kbd className="kbd-hint">Ctrl</kbd>
              <span>+</span>
              <kbd className="kbd-hint">↵</kbd>
            </span>
          </div>
          <div className="flex items-center justify-end gap-2">
            <Button type="tertiary" onClick={handleClose}>
              {t("取消")}</Button>
            <Button
              theme="solid"
              disabled={submitDisabled}
              loading={createJobsMutation.isPending || largeFollowingPending}
              aria-busy={createJobsMutation.isPending || largeFollowingPending}
              onClick={() => void requestCreate()}
            >
              {scheduleMode
                ? t("保存定时计划")
                : (activeTab === "tweet_link" && !tweetBatchMode) || activeTab === "thread"
                ? t("立即下载")
                : t("批量下载 ({{value0}})", { value0: targetCount })}
            </Button>
          </div>
        </div>
      }
    >
      <div className="space-y-4 py-1" onKeyDown={handleModalKeyDown}>
        <div className="space-y-3 rounded-card border border-line bg-surface-muted/45 p-3">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            {!nonSchedulableTabs.has(activeTab) && (
              <Field label={t("执行方式")}>
                <RadioGroup
                  aria-label={t("执行方式")}
                  type="button"
                  value={isSchedule ? "schedule" : "once"}
                  onChange={event => { markDraftDirty(); setIsSchedule(event.target.value === "schedule"); }}
                  options={[{ value: "once", label: t("立即执行") }, { value: "schedule", label: t("定时计划") }]}
                />
              </Field>
            )}
            <Field label={t("archive.mode")}>
              <Select
                value={archiveMode}
                onChange={value => { markDraftDirty(); setArchiveMode(value as ArchiveMode); }}
                ariaLabel={t("archive.mode")}
                options={[
                  { value: "both", label: t("archive.both") },
                  { value: "tweets", label: t("archive.textOnly") },
                  { value: "media", label: t("archive.mediaOnly") },
                ]}
              />
            </Field>
          </div>
          {!nonSchedulableTabs.has(activeTab) && archiveMode !== "media" && (
            <div className="border-t border-line/70 pt-2.5">
              <Checkbox checked={backfill} onChange={checked => { markDraftDirty(); setBackfill(checked); }} label={t("archive.backfill")} />
            </div>
          )}
        </div>
        <div className="create-job-tabs">
          <Tabs
            value={activeTab}
            onChange={(key) => {
              markDraftDirty();
              setActiveTab(key);
              setParsedTweet(null);
            }}
            items={tabItems}
          />
        </div>

        {/* 归档过滤规则（默认展开，可折叠并展示摘要） */}
        <Card
          bodyStyle={{ padding: filterExpanded ? 12 : 0 }}
          header={
            <div className="flex flex-wrap items-center justify-between gap-2">
              <button
                type="button"
                className="create-job-filter-toggle flex min-w-0 flex-1 items-center gap-2 text-left text-sm font-semibold leading-5 text-fg"
                aria-expanded={filterExpanded}
                aria-label={`${t("归档过滤规则")} (${filterExpanded ? t("收起") : t("展开详情")})`}
                onClick={() => setFilterExpanded((expanded) => !expanded)}
              >
                <Filter className="size-4 shrink-0 text-fg-muted" aria-hidden="true" />
                <span>{t("归档过滤规则")}</span>
                {activeFilterCount > 0 && <Tag tone="brand" size="sm">{activeFilterCount}</Tag>}
                <span className="ml-auto inline-flex text-fg-muted" aria-hidden="true">
                  {filterExpanded ? <ChevronUp className="size-4" /> : <ChevronDown className="size-4" />}
                </span>
              </button>
              {activeFilterCount > 0 && (
                <Button size="small" type="tertiary" icon={<RotateCcw size={14} />} onClick={() => { markDraftDirty(); setArchiveFilter(null); }}>
                  {t("重置过滤")}
                </Button>
              )}
            </div>
          }
        >
          {filterExpanded ? (
            <ArchiveFilterFields value={activeFilterRule} onChange={(next) => { markDraftDirty(); setArchiveFilter(next); }} showFollowingOverlap={activeTab === "following"} />
          ) : activeFilterSummary.length > 0 ? (
            <div className="flex flex-wrap gap-1.5 px-3 py-2.5">
              {activeFilterSummary.map((summary) => (
                <Tag key={summary} tone="brand" size="sm">{summary}</Tag>
              ))}
            </div>
          ) : null}
        </Card>

        {/* 存为定时归档计划选项 (单条推文与长串除外) */}
        {scheduleMode && (
          <Card
            bodyStyle={{ padding: 14 }}
            header={
              <div className="flex flex-wrap items-center justify-between gap-3">
                <div className="flex min-w-0 items-center gap-2 text-sm font-semibold leading-5 text-fg">
                  <Clock className="size-4 shrink-0 text-fg-muted" aria-hidden="true" />
                  <span>{t("调度设置")}</span>
                </div>
                <RadioGroup
                  aria-label={t("触发方式")}
                  type="button"
                  buttonSize="small"
                  value={scheduleTriggerType}
                  onChange={(e) => { markDraftDirty(); setScheduleTriggerType(e.target.value as "interval" | "cron"); }}
                  options={[
                    { value: "interval", label: t("固定间隔") },
                    { value: "cron", label: "Cron" },
                  ]}
                />
              </div>
            }
          >
            {isSchedule && (
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <Field label={t("计划名称")}>
                  <Input
                    value={scheduleName}
                    onChange={(e) => { markDraftDirty(); setScheduleName(e.target.value); }}
                    placeholder={t("例如：重点博主媒体日常归档")}
                  />
                </Field>
                {scheduleTriggerType === "interval" ? (
                  <Field label={t("执行频率")}>
                    <Select ariaLabel={t("常用执行频率")} value={!customFrequency && intervalMinutes !== null && [30, 60, 360, 720, 1440].includes(intervalMinutes) ? String(intervalMinutes) : "custom"} onChange={value => { markDraftDirty(); setCustomFrequency(value === "custom"); if (value !== "custom") setIntervalMinutes(Number(value)); }} options={[30, 60, 360, 720, 1440].map(value => ({ value: String(value), label: formatIntervalMinutes(value) })).concat([{ value: "custom", label: t("自定义") }])} />
                    {(customFrequency || intervalMinutes === null || ![30, 60, 360, 720, 1440].includes(intervalMinutes)) && <NumberInput
                      {...integerPrecision}
                      id={customIntervalId}
                      min={5}
                      aria-label={t("调度频率 (分钟)")}
                      max={43200}
                      value={intervalMinutes}
                      onChange={(val) => { markDraftDirty(); setIntervalMinutes(val); }}
                      addonAfter={t("分钟")}
                    />}
                  </Field>
                ) : (
                  <>
                    <Field label={t("Cron 表达式")} htmlFor={cronInputId}>
                      <Input
                        id={cronInputId}
                        aria-label={t("Cron 表达式")}
                        value={cronExpr}
                        onChange={(e) => { markDraftDirty(); setCronExpr(e.target.value); }}
                        placeholder="0 3 * * * / @daily / @hourly"
                        className="font-mono"
                      />
                    </Field>
                    <Field label={t("时区 (IANA)")} htmlFor={tzInputId}>
                      <Input
                        id={tzInputId}
                        aria-label={t("时区 (IANA)")}
                        value={timezone}
                        onChange={(e) => { markDraftDirty(); setTimezone(e.target.value); }}
                        placeholder="Asia/Shanghai / UTC"
                        className="font-mono"
                      />
                    </Field>
                  </>
                )}
                {archiveMode !== "media" && (
                  <Field label={t("每轮最多用户数")}>
                    <Select
                      ariaLabel={t("每轮目标范围")}
                      value={limitTargets ? "limited" : "all"}
                      onChange={value => {
                        markDraftDirty();
                        setLimitTargets(value === "limited");
                        setBatchSize(current => value === "all" ? 0 : (Number.isInteger(current) && current >= 1 && current <= 1000 ? current : 50));
                      }}
                      options={[{ value: "all", label: t("全部目标") }, { value: "limited", label: t("限制数量") }]}
                    />
                    {limitTargets && <>
                    <NumberInput
                      {...integerPrecision}
                      id={batchSizeId}
                      min={1}
                      aria-label={t("每轮最多用户数")}
                      max={1000}
                      value={batchSize || null}
                      onChange={(val) => { markDraftDirty(); setBatchSize(val ?? 0); }}
                      addonAfter={t("人")}
                    />
                    </>}
                  </Field>
                )}
              </div>
            )}
          </Card>
        )}
      </div>
      <LargeFollowingDialog
        open={largeFollowingDialogOpen}
        targets={largeFollowingTargets}
        scheduleMode={scheduleMode}
        existingSinceDate={activeFilterRule?.sinceDate}
        existingUntilDate={activeFilterRule?.untilDate}
        existingBatchSize={configuredBatchSize}
        pending={createJobsMutation.isPending || largeFollowingPending}
        onCancel={() => {
          cleanupCreatedSchedule();
          setLargeFollowingDialogOpen(false);
        }}
        onDirect={directCreate}
        onConfirm={confirmLargeFollowing}
      />
    </Modal>
  );
});
