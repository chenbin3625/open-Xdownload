import type { ArchiveFilter, ArchiveSchedule } from "../../lib/api";
import { t } from "../../lib/i18n";
import { formatIntervalMinutes } from "../common/CommonUI";
import { cleanArchiveFilter } from "../common/ArchiveFilterFields";

export const SCHEDULE_INTERVAL_PRESETS = [30, 60, 360, 720, 1440, 4320, 10080] as const;

export type EditingScheduleItem = ArchiveSchedule["items"][number] & {
  _key: string;
};

export type EditingSchedule = Omit<ArchiveSchedule, "intervalMinutes" | "items"> & {
  intervalMinutes: number | string;
  items: EditingScheduleItem[];
  hadCron?: boolean;
  sharedFilter: ArchiveFilter | null;
  mixedFilters: boolean;
  applySharedFilter: boolean;
};

let nextScheduleItemKey = 0;

export function createScheduleItemKey(): string {
  nextScheduleItemKey += 1;
  return `schedule-item-${nextScheduleItemKey}`;
}

export function editSchedule(schedule: ArchiveSchedule): EditingSchedule {
  const { items } = schedule;
  // 关注去重只在关注目标之间比较，媒体类型的选择顺序不影响规则。
  const skipFollowingOverlap = items.find((item) => item.kind === "following")?.filter?.skipFollowingOverlap;
  const sharedFilter = cleanArchiveFilter({ ...items[0]?.filter, skipFollowingOverlap });
  const rules = items.map(({ filter }) => JSON.stringify(cleanArchiveFilter({
    ...filter,
    mediaTypes: filter?.mediaTypes?.slice().sort(),
    skipFollowingOverlap: undefined,
  })));
  const mixedFilters = items.some((item, index) =>
    rules[index] !== rules[0] ||
    (item.kind === "following" && Boolean(item.filter?.skipFollowingOverlap) !== Boolean(skipFollowingOverlap)),
  );
  return {
    ...schedule,
    items: items.map((item) => ({ ...item, _key: createScheduleItemKey() })),
    hadCron: Boolean(schedule.cronExpr),
    sharedFilter: sharedFilter ?? null,
    mixedFilters,
    applySharedFilter: !mixedFilters,
  };
}

export function formatScheduleFrequency(schedule: Pick<ArchiveSchedule, "intervalMinutes" | "cronExpr" | "timezone">) {
  if (schedule.cronExpr?.trim()) {
    return schedule.timezone ? `${schedule.cronExpr} (${schedule.timezone})` : schedule.cronExpr;
  }
  return formatIntervalMinutes(schedule.intervalMinutes);
}

export function parseIntervalMinutes(value: number | string): number {
  if (typeof value === "string") {
    if (value.trim() === "") return Number.NaN;
    return Number(value);
  }
  return value;
}

export function isValidIntervalMinutes(value: number): boolean {
  return Number.isInteger(value) && value >= 5 && value <= 43200;
}

export function localTimeZone() {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  } catch {
    return "UTC";
  }
}

export function runStatusLabel(status: ArchiveSchedule["lastRunStatus"]) {
  if (status === "running") return { label: t("执行中"), tone: "brand" as const };
  if (status === "success") return { label: t("上轮成功"), tone: "success" as const };
  if (status === "failed") return { label: t("上轮失败"), tone: "danger" as const };
  if (status === "canceled") return { label: t("上轮已取消"), tone: "default" as const };
  return null;
}

export function formatRelativeScheduleTime(iso?: string, nowMs = Date.now()): string | null {
  if (!iso) return null;
  const targetMs = new Date(iso).getTime();
  if (!Number.isFinite(targetMs)) return null;
  const diffMs = targetMs - nowMs;
  if (diffMs < -5 * 60_000) return t("等待调度");
  if (diffMs <= 60_000) return t("即将运行");
  const diffMins = Math.round(diffMs / 60_000);
  if (diffMins < 60) return t("{{value0}} 分钟后", { value0: diffMins });
  const diffHours = Math.round(diffMins / 60);
  if (diffHours < 24) return t("{{value0}} 小时后", { value0: diffHours });
  const diffDays = Math.round(diffHours / 24);
  return t("{{value0}} 天后", { value0: diffDays });
}

export function formatRunDuration(startedAt?: string, finishedAt?: string): string | null {
  if (!startedAt || !finishedAt) return null;
  const startMs = new Date(startedAt).getTime();
  const endMs = new Date(finishedAt).getTime();
  if (!Number.isFinite(startMs) || !Number.isFinite(endMs) || endMs < startMs) return null;
  const diffSeconds = Math.round((endMs - startMs) / 1000);
  if (diffSeconds < 60) {
    return t("{{value0}} 秒", { value0: diffSeconds });
  }
  const totalMinutes = Math.floor(diffSeconds / 60);
  const remSeconds = diffSeconds % 60;
  if (totalMinutes < 60) {
    return t("{{value0}} 分 {{value1}} 秒", { value0: totalMinutes, value1: remSeconds });
  }
  const hours = Math.floor(totalMinutes / 60);
  const remMinutes = totalMinutes % 60;
  return t("{{value0}} 小时 {{value1}} 分", { value0: hours, value1: remMinutes });
}

export function countActiveFilterRules(filter?: ArchiveFilter | null): number {
  const cleaned = cleanArchiveFilter(filter);
  if (!cleaned) return 0;
  let count = 0;
  if (cleaned.mediaTypes?.length) count += 1;
  if (cleaned.excludeReplies) count += 1;
  if (cleaned.excludeRetweets) count += 1;
  if (cleaned.minWidth) count += 1;
  if (cleaned.minHeight) count += 1;
  if (cleaned.minBytes) count += 1;
  if (cleaned.sinceDate) count += 1;
  if (cleaned.untilDate) count += 1;
  if (cleaned.skipFollowingOverlap) count += 1;
  return count;
}
