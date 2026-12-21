// 推文时间导航的纯函数：年月统一按 UTC 计算，与后端 /api/archive/tweets/months 的分组一致。

export function tweetMonthOf(createdAt: string | undefined) {
  if (!createdAt) return "";
  const timestamp = Date.parse(createdAt);
  if (!Number.isFinite(timestamp)) return "";
  return new Date(timestamp).toISOString().slice(0, 7);
}

/**
 * 返回时间线中第一条"到达或越过"目标年月的条目下标：倒序时是第一条不晚于该月的，
 * 正序时是第一条不早于该月的。没有这样的条目返回 -1。
 */
export function findMonthIndex(items: ReadonlyArray<{ createdAt: string }>, month: string, ascending: boolean) {
  for (let index = 0; index < items.length; index += 1) {
    const current = tweetMonthOf(items[index].createdAt);
    if (!current) continue;
    if (ascending ? current >= month : current <= month) return index;
  }
  return -1;
}

export interface TweetMonthYear {
  year: string;
  count: number;
  months: Array<{ month: string; count: number }>;
}

const STRICT_MONTH_PATTERN = /^\d{4}-(0[1-9]|1[0-2])$/;

/** 按年分组；ascending 为 true 时年份与月份都从早到晚排列，与时间线方向一致。 */
export function groupTweetMonths(months: ReadonlyArray<{ month: string; count: number }>, ascending: boolean): TweetMonthYear[] {
  const sorted = [...months]
    .filter(item => STRICT_MONTH_PATTERN.test(item.month) && item.count > 0)
    .sort((left, right) => (ascending ? left.month.localeCompare(right.month) : right.month.localeCompare(left.month)));
  const years: TweetMonthYear[] = [];
  for (const item of sorted) {
    const year = item.month.slice(0, 4);
    let group = years[years.length - 1];
    if (!group || group.year !== year) {
      group = { year, count: 0, months: [] };
      years.push(group);
    }
    group.count += item.count;
    group.months.push(item);
  }
  return years;
}

// 无限时间线的 pageParam：普通游标原样使用；"at:YYYY-MM" 表示从该年月开始的第一页（时间导航跳转）。
const ANCHOR_PREFIX = "at:";

export function anchorPageParam(month: string) {
  return `${ANCHOR_PREFIX}${month}`;
}

export function anchorMonthOf(pageParam: unknown) {
  if (typeof pageParam !== "string" || !pageParam.startsWith(ANCHOR_PREFIX)) return "";
  const month = pageParam.slice(ANCHOR_PREFIX.length);
  return STRICT_MONTH_PATTERN.test(month) ? month : "";
}

const monthFormatters = new Map<string, Intl.DateTimeFormat>();

/** "short" 用于导航里的月份（1月 / Jan），"long" 用于提示条（2026年1月 / January 2026）。 */
export function formatTweetMonth(month: string, language: string, style: "short" | "long") {
  if (!STRICT_MONTH_PATTERN.test(month)) return month;
  const date = new Date(`${month}-01T00:00:00Z`);
  if (Number.isNaN(date.getTime())) return month;
  const key = `${language}|${style}`;
  let formatter = monthFormatters.get(key);
  if (!formatter) {
    formatter = new Intl.DateTimeFormat(language, style === "short" ? { timeZone: "UTC", month: "short" } : { timeZone: "UTC", year: "numeric", month: "long" });
    monthFormatters.set(key, formatter);
  }
  return formatter.format(date);
}
