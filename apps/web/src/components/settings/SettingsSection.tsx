import React from "react";
import Card from "@douyinfe/semi-ui/lib/es/card";
import { cn } from "../../lib/cn";

/**
 * 设置分区外壳：统一使用 Semi Card，提供图标标题、说明、页头操作与可选页脚。
 */
export function SettingsSection({
  id,
  icon,
  title,
  titleExtra,
  description,
  actions,
  footer,
  children,
  className,
  sectionRef,
}: {
  id?: string;
  icon?: React.ReactNode;
  title: React.ReactNode;
  titleExtra?: React.ReactNode;
  description?: React.ReactNode;
  actions?: React.ReactNode;
  footer?: React.ReactNode;
  children: React.ReactNode;
  className?: string;
  sectionRef?: React.Ref<HTMLElement>;
}) {
  return (
    <section ref={sectionRef} id={id} className={cn("settings-section min-w-0", className)}>
      <Card
        header={
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="min-w-0 flex-1">
              <div className="flex min-w-0 flex-wrap items-center gap-2">
                <h2 className="m-0 flex min-w-0 items-center gap-2 text-base font-semibold leading-6 text-fg">
                  {icon && (
                    <span className="inline-flex shrink-0 items-center text-brand-500" aria-hidden="true">
                      {icon}
                    </span>
                  )}
                  <span>{title}</span>
                </h2>
                {titleExtra}
              </div>
              {description && (
                <p className="m-0 mt-1 max-w-3xl text-xs leading-5 text-fg-muted">{description}</p>
              )}
            </div>
            {actions && <div className="flex shrink-0 flex-wrap items-center gap-2">{actions}</div>}
          </div>
        }
        footer={footer}
        footerLine={Boolean(footer)}
      >
        <div className="flex min-w-0 flex-col gap-4">
          {children}
        </div>
      </Card>
    </section>
  );
}

/** 统计小卡片：基于 Semi Card 的紧凑数值展示。 */
export function SettingsStat({
  label,
  value,
  sub,
  inline = false,
  action,
}: {
  label: React.ReactNode;
  value: React.ReactNode;
  sub?: React.ReactNode;
  inline?: boolean;
  action?: React.ReactNode;
}) {
  return (
    <Card bodyStyle={{ padding: 16 }} className="min-w-0">
      {inline ? (
        <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
          <span className="text-fg-muted">{label}</span>
          <span className="flex items-center gap-2">
            <span className="font-mono tabular-nums text-fg">{value}</span>
            {action}
          </span>
        </div>
      ) : (
        <>
          <div className="flex items-start justify-between gap-2">
            <div className="text-xs leading-4 text-fg-muted">{label}</div>
            {action}
          </div>
          <div className="mt-1 text-xl font-semibold leading-7 tabular-nums text-fg">{value}</div>
          {sub && <div className="text-xs leading-4 tabular-nums text-fg-subtle">{sub}</div>}
        </>
      )}
    </Card>
  );
}

/** 通过临时链接触发同源下载（保持 Semi Button 原生渲染，不伪造 `<a>` 按钮）。 */
export function downloadUrl(url: string, filename?: string) {
  const link = document.createElement("a");
  link.href = url;
  if (filename) link.download = filename;
  document.body.appendChild(link);
  link.click();
  link.remove();
}
