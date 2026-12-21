import type { ArchiveFilter, ArchiveSchedule } from "../../lib/api";
import { t } from "../../lib/i18n";
import { formatIntervalMinutes } from "../common/CommonUI";
import { cleanArchiveFilter } from "../common/ArchiveFilterFields";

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
