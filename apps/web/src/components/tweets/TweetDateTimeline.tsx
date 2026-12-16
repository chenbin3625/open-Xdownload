import { useMemo } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import { CalendarDays, X } from "lucide-react";
import { useTranslation } from "../../lib/i18n";

interface TweetDateItem {
  createdAt: string;
}

interface TweetDateTimelineProps {
  tweets: TweetDateItem[];
  fromDate: string;
  toDate: string;
  onSelectDate: (date: string) => void;
  onClear: () => void;
}

interface DateEntry {
  date: string;
  count: number;
}

function publishedDate(value: string) {
  const timestamp = Date.parse(value);
  if (!Number.isFinite(timestamp)) return "";
  return new Date(timestamp).toISOString().slice(0, 10);
}

function formatDate(date: string, language: string) {
  return new Intl.DateTimeFormat(language, {
    timeZone: "UTC",
    year: "numeric",
    month: "short",
    day: "numeric",
  }).format(new Date(`${date}T00:00:00Z`));
}

export function TweetDateTimeline({ tweets, fromDate, toDate, onSelectDate, onClear }: TweetDateTimelineProps) {
  const { i18n, t } = useTranslation();
  const entries = useMemo<DateEntry[]>(() => {
    const counts = new Map<string, number>();
    for (const tweet of tweets) {
      const date = publishedDate(tweet.createdAt);
      if (date) counts.set(date, (counts.get(date) ?? 0) + 1);
    }
    return [...counts.entries()]
      .map(([date, count]) => ({ date, count }))
      .sort((left, right) => right.date.localeCompare(left.date));
  }, [tweets]);
  const hasDateRange = Boolean(fromDate || toDate);

  return (
    <section className="tweet-date-timeline" aria-label={t("推文时间线")}>
      <div className="tweet-date-timeline-heading">
        <div className="tweet-date-timeline-title"><CalendarDays size={15} aria-hidden="true" />{t("推文时间线")}</div>
        {hasDateRange && (
          <Button
            theme="borderless"
            type="tertiary"
            size="small"
            icon={<X size={13} />}
            aria-label={t("清除时间筛选")}
            onClick={onClear}
          />
        )}
      </div>
      {entries.length > 0 ? (
        <ol className="tweet-date-timeline-list">
          {entries.map(({ date, count }) => {
            const selected = fromDate === date && toDate === date;
            const label = formatDate(date, i18n.language);
            return (
              <li key={date} className={`tweet-date-timeline-item${selected ? " tweet-date-timeline-item-selected" : ""}`}>
                <span className="tweet-date-timeline-node" aria-hidden="true" />
                <Button
                  theme="borderless"
                  type={selected ? "primary" : "tertiary"}
                  className="tweet-date-timeline-date"
                  aria-label={`${date} · ${label}`}
                  aria-pressed={selected}
                  onClick={() => onSelectDate(date)}
                >
                  <span>{label}</span>
                  <span className="tweet-date-timeline-count">{count}</span>
                </Button>
              </li>
            );
          })}
        </ol>
      ) : (
        <p className="tweet-date-timeline-empty">{t("暂无可选日期")}</p>
      )}
    </section>
  );
}
