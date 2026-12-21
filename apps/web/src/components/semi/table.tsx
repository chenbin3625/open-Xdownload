import React, { useCallback, useId, useMemo, useState } from "react";
import STable from "@douyinfe/semi-ui/lib/es/table";
import { ChevronRight } from "lucide-react";
import { t, useTranslation } from "../../lib/i18n";
import { IconButton } from "./button";

// Semi Table 体积约 200 KB，单独成文件，避免只用 Tag/Pagination 的页面把它带进首屏。
export interface TableColumn<T> { key: string; title: React.ReactNode; width?: number; align?: "left" | "right" | "center"; render: (record: T) => React.ReactNode }
export function Table<T extends object>({ columns, data, rowKey, loading, minWidth, expandedRowRender, emptyText, footer, className }: { columns: TableColumn<T>[]; data: T[]; rowKey: (record: T) => string | number; loading?: boolean; minWidth?: number; expandedRowRender?: (record: T) => React.ReactNode; emptyText?: React.ReactNode; footer?: React.ReactNode; className?: string }) {
  const { i18n } = useTranslation();
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const id = useId();
  const dataColumns = useMemo(
    () => columns.map(col => ({ key: col.key, title: col.title, width: col.width, align: col.align, render: (_text: unknown, record: T) => col.render(record) })),
    [columns],
  );
  const expandColumn = useMemo(() => {
    if (!expandedRowRender) return null;
    return {
      key: "expand",
      title: "",
      width: 56,
      align: "center" as const,
      render: (_text: unknown, record: T) => {
        const key = String(rowKey(record));
        const open = expanded.has(key);
        return (
          <IconButton
            theme="borderless"
            type="tertiary"
            aria-label={t(open ? "收起详情" : "展开详情")}
            aria-expanded={open}
            aria-controls={`${id}-${key}`}
            icon={<ChevronRight size={16} className={open ? "rotate-90" : undefined} />}
            onClick={() => setExpanded(current => {
              const next = new Set(current);
              if (next.has(key)) next.delete(key);
              else next.add(key);
              return next;
            })}
          />
        );
      },
    };
  }, [expanded, expandedRowRender, rowKey, id, i18n.resolvedLanguage]);
  const semiColumns = useMemo(
    () => (expandColumn ? [expandColumn, ...dataColumns] : dataColumns),
    [expandColumn, dataColumns],
  );
  const expandedRowKeys = useMemo(() => Array.from(expanded), [expanded]);
  const semiRowKey = useCallback((record?: T) => (record ? String(rowKey(record)) : ""), [rowKey]);
  const semiScroll = useMemo(() => (minWidth ? { x: minWidth } : undefined), [minWidth]);
  const semiFooter = useMemo(() => (footer ? () => footer : undefined), [footer]);
  const semiExpandedRowRender = useMemo(
    () => (expandedRowRender
      ? (record?: T) => {
          if (!record) return null;
          const key = String(rowKey(record));
          return expanded.has(key) ? <div id={`${id}-${key}`}>{expandedRowRender(record)}</div> : null;
        }
      : undefined),
    [expanded, expandedRowRender, id, rowKey],
  );
  return <STable<T> className={className} columns={semiColumns} dataSource={data} rowKey={semiRowKey} loading={loading} pagination={false} scroll={semiScroll} expandedRowRender={semiExpandedRowRender} hideExpandedColumn expandIcon={false} expandedRowKeys={expandedRowKeys} keepDOM={false} empty={emptyText ?? t("暂无数据")} footer={semiFooter} size="small" />;
}
