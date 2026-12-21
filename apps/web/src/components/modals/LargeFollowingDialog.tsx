import Button from "@douyinfe/semi-ui/lib/es/button";
import { useEffect, useMemo, useState } from "react";
import { t, useTranslation } from "../../lib/i18n";
import { Checkbox, NumberInput, Select, type NumberInputProps } from "../semi/controls";
import { Alert } from "../semi/feedback";
import { Modal } from "../semi/overlays";

const integerPrecision = { precision: 0 } as unknown as Partial<NumberInputProps>;

/** 关注数达到该值时，创建关注归档前先提示首轮耗时并给出拆分方案。 */
export const LARGE_FOLLOWING_THRESHOLD = 200;
/** 创建前最多预查的关注目标数，避免一次粘贴大量目标时并发请求过多。 */
export const MAX_FOLLOWING_PREVIEWS = 20;
/** 即时任务拆成每日计划时，默认每天处理的人数，用于推算默认天数。 */
const DEFAULT_USERS_PER_DAY = 150;
/** 定时计划默认在约 7 轮内完成首轮。 */
const DEFAULT_SCHEDULE_ROUNDS = 7;
const MAX_BATCH_SIZE = 1000;
const RANGE_DAY_OPTIONS = [30, 90, 180, 365];

export interface LargeFollowingTarget {
  /** 与提交的 JobRequest.input 一致。 */
  input: string;
  screenName: string;
  followingCount: number;
}

export interface LargeFollowingPlan {
  /** 需要应用方案的大目标 input。 */
  targets: string[];
  /** 每个大目标每轮最多处理的用户数；缺省表示不拆分。 */
  batchSizes?: Record<string, number>;
  /** 只归档该日期（UTC，YYYY-MM-DD）之后的推文；缺省表示沿用原过滤规则。 */
  sinceDate?: string;
  /** 即时任务拆分时的天数，仅用于提示。 */
  days?: number;
}

const clamp = (value: number, min: number, max: number) => Math.min(max, Math.max(min, value));

export function defaultSplitDays(count: number) {
  return clamp(Math.ceil(count / DEFAULT_USERS_PER_DAY), 2, 30);
}

export function batchSizeForDays(count: number, days: number) {
  return clamp(Math.ceil(count / Math.max(1, days)), 1, MAX_BATCH_SIZE);
}

export function defaultScheduleBatchSize(count: number) {
  return clamp(Math.ceil(count / DEFAULT_SCHEDULE_ROUNDS), 1, MAX_BATCH_SIZE);
}

/**
 * 按关注数建议的归档时间范围（天）：关注越多，每人保留的时间线越短，
 * 让首轮请求量大致维持在同一量级。取值总在 RANGE_DAY_OPTIONS 中。
 */
export function suggestedRangeDays(count: number) {
  if (count >= 1500) return 30;
  if (count >= 800) return 90;
  if (count >= 400) return 180;
  return 365;
}

/** 今天（UTC）往前 days 天的日期，与后端 sinceDate 的 UTC 口径一致。 */
export function sinceDateDaysAgo(days: number, now = Date.now()) {
  return new Date(now - days * 24 * 60 * 60 * 1000).toISOString().slice(0, 10);
}

export function hasCompatibleRangeForUntil(existingUntilDate?: string, now = Date.now()) {
  if (!existingUntilDate) return true;
  return RANGE_DAY_OPTIONS.some(days => sinceDateDaysAgo(days, now) <= existingUntilDate);
}

export function LargeFollowingDialog({
  open,
  targets,
  scheduleMode,
  existingSinceDate,
  existingUntilDate,
  existingBatchSize,
  pending,
  onCancel,
  onDirect,
  onConfirm,
}: {
  open: boolean;
  targets: LargeFollowingTarget[];
  scheduleMode: boolean;
  existingSinceDate?: string;
  existingUntilDate?: string;
  existingBatchSize?: number;
  pending: boolean;
  onCancel: () => void;
  onDirect: () => void;
  onConfirm: (plan: LargeFollowingPlan) => void;
}) {
  useTranslation();
  const maxCount = useMemo(() => Math.max(0, ...targets.map(target => target.followingCount)), [targets]);
  const hasExistingBatchSize = scheduleMode && Boolean(existingBatchSize && existingBatchSize > 0);
  const suggestedRange = suggestedRangeDays(maxCount);
  const compatibleRangeOptions = useMemo(
    () => (existingUntilDate ? RANGE_DAY_OPTIONS.filter(value => sinceDateDaysAgo(value) <= existingUntilDate) : RANGE_DAY_OPTIONS),
    [existingUntilDate],
  );
  const hasCompatibleRange = compatibleRangeOptions.length > 0;
  const suggestedRangeCompatible = !existingUntilDate || sinceDateDaysAgo(suggestedRange) <= existingUntilDate;
  const defaultRangeDays = suggestedRangeCompatible
    ? suggestedRange
    : (compatibleRangeOptions[0] ?? suggestedRange);

  const [splitEnabled, setSplitEnabled] = useState(!hasExistingBatchSize);
  const [days, setDays] = useState<number | null>(() => defaultSplitDays(maxCount));
  const [perRun, setPerRun] = useState<number | null>(() =>
    hasExistingBatchSize ? existingBatchSize! : defaultScheduleBatchSize(maxCount),
  );
  const [rangeEnabled, setRangeEnabled] = useState(!existingSinceDate && suggestedRangeCompatible);
  const [rangeDays, setRangeDays] = useState(() => String(defaultRangeDays));

  // 每次打开都按当前目标重新给出默认值。
  useEffect(() => {
    if (!open) return;
    setSplitEnabled(!hasExistingBatchSize);
    setDays(defaultSplitDays(maxCount));
    setPerRun(hasExistingBatchSize ? existingBatchSize! : defaultScheduleBatchSize(maxCount));
    setRangeEnabled(!existingSinceDate && suggestedRangeCompatible);
    setRangeDays(String(defaultRangeDays));
  }, [open, maxCount, existingSinceDate, existingBatchSize, hasExistingBatchSize, suggestedRangeCompatible, defaultRangeDays]);

  const daysValid = days !== null && Number.isInteger(days) && days >= 1 && days <= 60;
  const perRunValid = perRun !== null && Number.isInteger(perRun) && perRun >= 1 && perRun <= MAX_BATCH_SIZE;
  const splitValid = !splitEnabled || (scheduleMode ? perRunValid : daysValid);
  const selectedSinceDate = sinceDateDaysAgo(Number(rangeDays));
  const rangeConflictsUntil = Boolean(existingUntilDate && selectedSinceDate > existingUntilDate);
  const rangeValid = !rangeEnabled || (hasCompatibleRange && !rangeConflictsUntil);
  const confirmDisabled = pending || (!splitEnabled && !rangeEnabled) || !splitValid || !rangeValid;

  const confirm = () => {
    if (confirmDisabled) return;
    const plan: LargeFollowingPlan = { targets: targets.map(target => target.input) };
    if (splitEnabled) {
      plan.batchSizes = Object.fromEntries(targets.map(target => [
        target.input,
        scheduleMode ? perRun! : batchSizeForDays(target.followingCount, days!),
      ]));
      if (!scheduleMode) plan.days = days!;
    }
    if (rangeEnabled) plan.sinceDate = selectedSinceDate;
    onConfirm(plan);
  };

  return (
    <Modal
      open={open}
      onClose={() => {
        if (!pending) onCancel();
      }}
      width="min(92vw, 34rem)"
      title={t("关注列表较大")}
      footer={
        <div className="flex flex-wrap items-center justify-end gap-2">
          <Button type="tertiary" onClick={onCancel} disabled={pending}>{t("取消")}</Button>
          <Button type="tertiary" onClick={onDirect} disabled={pending}>{t("直接创建")}</Button>
          <Button theme="solid" onClick={confirm} disabled={confirmDisabled} loading={pending}>{t("按所选方式创建")}</Button>
        </div>
      }
    >
      <div className="space-y-4 text-sm">
        <Alert type="warning" message={t("首次归档耗时会很久")} description={t("以下目标关注的账号较多，首次归档要逐个读取每个用户的时间线，期间也会占用账号配额。建议分批执行或缩短时间范围。")} />
        <ul
          className="divide-y divide-line overflow-hidden rounded-card border border-line bg-surface-muted/35"
          aria-label={t("关注数较多的目标")}
        >
          {targets.map(target => (
            <li key={target.input} className="flex items-center justify-between gap-3 px-3 py-2 text-xs">
              <span className="min-w-0 truncate font-mono font-medium text-fg" title={`@${target.screenName || target.input}`}>
                @{target.screenName || target.input}
              </span>
              <span className="shrink-0 tabular-nums text-fg-muted">
                {t("关注 {{value0}} 人", { value0: target.followingCount })}
                {splitEnabled && (scheduleMode
                  ? perRunValid && <> · {t("约 {{value0}} 轮完成首轮", { value0: Math.ceil(target.followingCount / perRun!) })}</>
                  : daysValid && <> · {t("每天最多 {{value0}} 人", { value0: batchSizeForDays(target.followingCount, days!) })}</>)}
              </span>
            </li>
          ))}
        </ul>

        <div className="create-job-strategy-card space-y-2.5 p-3.5" data-active={splitEnabled || undefined}>
          <Checkbox checked={splitEnabled} onChange={setSplitEnabled} label={t("分批执行")} />
          {splitEnabled && (
            <div className="space-y-2 pl-6">
              {scheduleMode ? (
                <div className="flex items-center gap-2 text-xs">
                  <span className="text-fg-body">{t("每轮最多")}</span>
                  <div className="w-32">
                    <NumberInput {...integerPrecision} aria-label={t("每轮最多处理的关注用户数")} min={1} max={MAX_BATCH_SIZE} value={perRun} onChange={setPerRun} addonAfter={t("人")} />
                  </div>
                </div>
              ) : (
                <div className="flex items-center gap-2 text-xs">
                  <span className="text-fg-body">{t("分")}</span>
                  <div className="w-28">
                    <NumberInput {...integerPrecision} aria-label={t("分批天数")} min={1} max={60} value={days} onChange={setDays} addonAfter={t("天")} />
                  </div>
                  <span className="text-fg-body">{t("完成")}</span>
                </div>
              )}
              <p className="text-xs leading-relaxed text-fg-muted">
                {scheduleMode
                  ? t("每轮只处理最久未归档的一部分用户。首轮完成后按同样节奏轮转做增量更新，可随时在定时计划里调整。")
                  : t("将改为创建每日执行的定时计划并立即运行第一轮，每天只处理最久未归档的一部分用户，其他任务不会被长时间占用。首轮完成后按同样节奏轮转做增量更新，可随时在定时计划里调整。")}
              </p>
            </div>
          )}
          {!splitEnabled && hasExistingBatchSize && (
            <p className="pl-6 text-xs text-fg-muted">
              {t("每轮最多")} {existingBatchSize} {t("人")}
            </p>
          )}
        </div>

        <div className="create-job-strategy-card space-y-2.5 p-3.5" data-active={rangeEnabled || undefined}>
          <Checkbox checked={rangeEnabled} disabled={!hasCompatibleRange} onChange={setRangeEnabled} label={t("只归档最近一段时间")} />
          {rangeEnabled && (
            <div className="space-y-2 pl-6">
              <div className="w-44">
                <Select
                  ariaLabel={t("归档时间范围")}
                  value={rangeDays}
                  onChange={setRangeDays}
                  options={compatibleRangeOptions.map(value => ({
                    value: String(value),
                    label: value === suggestedRange
                      ? t("最近 {{value0}} 天（建议）", { value0: value })
                      : t("最近 {{value0}} 天", { value0: value }),
                  }))}
                />
              </div>
              <p className="text-xs leading-relaxed text-fg-muted">
                {t("每个用户的时间线翻到 {{value0}} 之前就停止，更早的内容不会下载。", { value0: selectedSinceDate })}
                {" "}
                {t("按关注 {{value0}} 人估算，建议只归档最近 {{value1}} 天。", { value0: maxCount, value1: suggestedRange })}
              </p>
              {rangeConflictsUntil && (
                <p className="text-xs text-danger">{t("开始日期不能晚于结束日期")}</p>
              )}
            </div>
          )}
          {!rangeEnabled && existingSinceDate && (
            <p className="pl-6 text-xs text-fg-muted">{t("过滤规则已设置起始日期 {{value0}}", { value0: existingSinceDate })}</p>
          )}
          {!rangeEnabled && existingUntilDate && !suggestedRangeCompatible && (
            <p className="pl-6 text-xs text-fg-muted">
              {t("发布结束日期")}: {existingUntilDate}（{t("开始日期不能晚于结束日期")}）
            </p>
          )}
        </div>
      </div>
    </Modal>
  );
}
