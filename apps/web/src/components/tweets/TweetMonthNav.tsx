import { memo, useLayoutEffect, useMemo, useRef } from "react";
import { CalendarDays } from "lucide-react";
import "../../styles/tweet-month-nav.css";
import { useTranslation } from "../../lib/i18n";
import Button from "@douyinfe/semi-ui/lib/es/button";
import type { TweetMonth } from "../../lib/archive";
import { formatTweetMonth, groupTweetMonths } from "../../lib/tweetMonths";

interface TweetMonthNavProps {
  months: TweetMonth[];
  /** 当前滚动位置所在的年月（YYYY-MM），用于高亮与展开所在年份。 */
  activeMonth: string;
  /** 时间线是否按发布时间正序；导航方向与时间线一致。 */
  ascending: boolean;
  /** 仅按发布时间排序时可以定位；按点赞等排序时只显示提示。 */
  disabled?: boolean;
  onJump: (month: string) => void;
}

/**
 * 推文时间导航：竖向年份列表，当前所在年份展开为月份。点击只负责定位时间线，不改变筛选条件。
 */
export const TweetMonthNav = memo(function TweetMonthNav({ months, activeMonth, ascending, disabled = false, onJump }: TweetMonthNavProps) {
  const { i18n, t } = useTranslation();
  const years = useMemo(() => groupTweetMonths(months, ascending), [months, ascending]);
  const activeYear = activeMonth.slice(0, 4) || years[0]?.year || "";
  const listRef = useRef<HTMLOListElement>(null);

  // 当前月份滚出导航列表的可视范围时，只滚动导航列表自身（桌面竖向、窄屏横向），不牵动页面滚动容器。
  useLayoutEffect(() => {
    const list = listRef.current;
    const current = list?.querySelector<HTMLElement>("[aria-current='true']");
    if (!list || !current) return;
    const listRect = list.getBoundingClientRect();
    const rect = current.getBoundingClientRect();
    if (rect.top < listRect.top) list.scrollTop -= listRect.top - rect.top;
    else if (rect.bottom > listRect.bottom) list.scrollTop += rect.bottom - listRect.bottom;
    if (rect.left < listRect.left) list.scrollLeft -= listRect.left - rect.left;
    else if (rect.right > listRect.right) list.scrollLeft += rect.right - listRect.right;
  }, [activeMonth, activeYear]);

  if (!disabled && years.length === 0) return null;
  const title = t("时间导航");

  return (
    <nav className="tweet-month-nav" aria-label={title}>
      <div className="tweet-month-nav-title"><CalendarDays size={15} aria-hidden="true" />{title}</div>
      {disabled ? (
        <p className="tweet-month-nav-hint">{t("按发布时间排序时可用")}</p>
      ) : (
        <ol ref={listRef} className="tweet-month-nav-list">
          {years.map(group => {
            const expanded = group.year === activeYear;
            const yearActive = expanded && !group.months.some(item => item.month === activeMonth);
            return (
              <li key={group.year} className={`tweet-month-nav-year${expanded ? " tweet-month-nav-year-expanded" : ""}`}>
                <Button
                  theme="borderless"
                  type="tertiary"
                  className="tweet-month-nav-year-button"
                  title={`${group.year} · ${t("archive.total", { count: group.count })}`}
                  aria-expanded={expanded}
                  aria-current={yearActive ? "true" : undefined}
                  onClick={() => onJump(group.months[0].month)}
                >
                  <span className="tweet-month-nav-year-label">{group.year}</span>
                  <span className="tweet-month-nav-year-count" aria-hidden="true">{group.count}</span>
                </Button>
                {expanded && (
                  <ol className="tweet-month-nav-months">
                    {group.months.map(item => {
                      const active = item.month === activeMonth;
                      const label = formatTweetMonth(item.month, i18n.language, "short");
                      const monthTitle = `${formatTweetMonth(item.month, i18n.language, "long")} · ${t("archive.total", { count: item.count })}`;
                      return (
                        <li key={item.month}>
                          <Button
                            theme="borderless"
                            type="tertiary"
                            className={`tweet-month-nav-month${active ? " tweet-month-nav-month-active" : ""}`}
                            title={monthTitle}
                            aria-label={monthTitle}
                            aria-current={active ? "true" : undefined}
                            onClick={() => onJump(item.month)}
                          >
                            <span className="tweet-month-nav-label">{label}</span>
                            <span className="tweet-month-nav-count" aria-hidden="true">{item.count}</span>
                          </Button>
                        </li>
                      );
                    })}
                  </ol>
                )}
              </li>
            );
          })}
        </ol>
      )}
    </nav>
  );
});
