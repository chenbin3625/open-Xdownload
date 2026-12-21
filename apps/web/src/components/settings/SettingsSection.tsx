import React from "react";
import Card from "@douyinfe/semi-ui/lib/es/card";
import { cn } from "../../lib/cn";

export type SettingsStatTone = "default" | "brand" | "success" | "warning" | "danger";

/**
 * 设置分区外壳：统一使用 Semi Card，提供图标标题、说明、页头操作与脏状态边框反馈。
 */
export function SettingsSection({
  id,
  icon,
  title,
  titleExtra,
  description,
  actions,
  dirty = false,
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
  dirty?: boolean;
  children: React.ReactNode;
  className?: string;
  sectionRef?: React.Ref<HTMLElement>;
}) {
  return (
    <section ref={sectionRef} id={id} className={cn("settings-section min-w-0", className)}>
      <Card
        className={cn("settings-section-card", dirty && "is-dirty")}
        header={
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="flex min-w-0 flex-1 items-start gap-2.5">
              {icon && (
                <span className="settings-section-icon" aria-hidden="true">
                  {icon}
                </span>
              )}
              <div className="min-w-0 flex-1">
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <h2 className="m-0 flex min-w-0 items-center text-base font-semibold leading-6 text-fg">
                    <span>{title}</span>
                  </h2>
                  {titleExtra}
                </div>
                {description && (
                  <p className="m-0 mt-1 max-w-3xl text-xs leading-5 text-fg-muted">{description}</p>
                )}
              </div>
            </div>
            {actions && <div className="flex shrink-0 flex-wrap items-center gap-2">{actions}</div>}
          </div>
        }
      >
        <div className="flex min-w-0 flex-col gap-4">
          {children}
        </div>
      </Card>
    </section>
  );
}

const statValueToneClasses: Record<SettingsStatTone, string> = {
  default: "text-fg",
  brand: "text-brand-600",
  success: "text-success-strong",
  warning: "text-warning-strong",
  danger: "text-danger-strong",
};

/** 统计小卡片：基于 Semi Card 的紧凑数值展示，支持语义色调与等宽数字排版。 */
export function SettingsStat({
  label,
  value,
  sub,
  action,
  tone = "default",
}: {
  label: React.ReactNode;
  value: React.ReactNode;
  sub?: React.ReactNode;
  action?: React.ReactNode;
  tone?: SettingsStatTone;
}) {
  return (
    <Card
      bodyStyle={{ padding: 16 }}
      className={cn("settings-stat-card min-w-0", tone !== "default" && `tone-${tone}`)}
    >
      <div className="flex items-start justify-between gap-2">
        <div className="text-xs font-medium leading-4 text-fg-muted">{label}</div>
        {action}
      </div>
      <div className={cn("mt-1.5 text-xl font-semibold leading-7 tabular-nums", statValueToneClasses[tone])}>
        {value}
      </div>
      {sub && <div className="mt-0.5 text-xs leading-4 tabular-nums text-fg-subtle">{sub}</div>}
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
