import { t, useTranslation } from "../../lib/i18n";
import {
  Clock,
  Images,
  Settings,
  ListChecks,
  FileText,
} from "lucide-react";
import React, { useLayoutEffect, useMemo, useRef } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Nav from "@douyinfe/semi-ui/lib/es/navigation";
import { isTaskCenterSection, type SectionKey } from "../../lib/useRouteState";

export interface AppSidebarProps {
  activeSection: SectionKey;
  onSectionChange: (section: SectionKey) => void;
}

const navigationGroups = [
  {
    key: "task-management",
    label: "任务管理",
    items: [
      { key: "tasks", icon: ListChecks, label: "任务中心" },
      { key: "schedules", icon: Clock, label: "归档计划" },
    ],
  },
  {
    key: "media-browsing",
    label: "媒体浏览",
    items: [
      { key: "gallery", icon: Images, label: "媒体归档" },
      { key: "tweets", icon: FileText, label: "archive.title" },
    ],
  },
] as const;

const defaultOpenKeys = navigationGroups.map(({ key }) => key);
const settingsItem = { key: "settings", icon: Settings, label: "系统配置" } as const;
const navigationItems = [...navigationGroups[0].items, ...navigationGroups[1].items, settingsItem];

export const AppSidebar = React.memo(function AppSidebar({
  activeSection,
  onSectionChange,
}: AppSidebarProps) {
  const { i18n } = useTranslation();
  const currentKey = isTaskCenterSection(activeSection) ? "tasks" : activeSection;
  const sidebar = useRef<HTMLElement>(null);
  const selectedKeys = useMemo(() => [currentKey], [currentKey]);
  const language = i18n.resolvedLanguage;
  const navItems = useMemo(() => [
    ...navigationGroups.map(({ key, label, items }) => ({
      itemKey: key,
      text: t(label),
      items: items.map(({ key: itemKey, label: itemLabel, icon: ItemIcon }) => ({
        itemKey,
        text: t(itemLabel),
        icon: <ItemIcon className="size-[18px] shrink-0" />,
      })),
    })),
    { itemKey: settingsItem.key, text: t(settingsItem.label), icon: <Settings className="size-[18px] shrink-0" /> },
  ], [language]);

  useLayoutEffect(() => {
    sidebar.current?.querySelector('[role="menu"]')?.setAttribute("aria-label", t("主导航"));
  }, [language]);

  return (
    <aside ref={sidebar} className="app-sidebar flex min-h-full w-full shrink-0 flex-col justify-between border-r border-line bg-surface select-none lg:w-50">
      <div className="sidebar-content">
        {/* 品牌区 */}
        <div className="sidebar-brand flex items-center gap-2.5">
          <div className="sidebar-brand-icon">
            <img src="/icon.svg" alt="" className="size-7 shrink-0 rounded-[6px]" />
          </div>
          <div className="min-w-0">
            <div className="truncate text-sm font-semibold tracking-[-0.01em] text-fg">open-Xdownload</div>
            <p className="truncate text-xs text-fg-muted">{t("推文多媒体归档工作台")}</p>
          </div>
        </div>

        <Nav
          limitIndent
          selectedKeys={selectedKeys}
          defaultOpenKeys={defaultOpenKeys}
          renderWrapper={({ itemElement, props }) => {
            const title = typeof props.text === "string" ? props.text : undefined;
            const extra: { "aria-current"?: string; title?: string } = {};
            if (props.itemKey === currentKey) extra["aria-current"] = "page";
            if (title) extra.title = title;
            return Object.keys(extra).length ? React.cloneElement(itemElement, extra) : itemElement;
          }}
          onSelect={data => onSectionChange(data.itemKey as SectionKey)}
          items={navItems}
          style={{ border: 0, width: "100%", paddingInline: 0 }}
        />

      </div>

    </aside>
  );
});

export const AppMobileNavigation = React.memo(function AppMobileNavigation({ activeSection, onSectionChange }: AppSidebarProps) {
  useTranslation();
  const currentKey = isTaskCenterSection(activeSection) ? "tasks" : activeSection;

  return (
    <nav className="app-mobile-nav md:hidden" aria-label={t("主导航")}>
      {navigationItems.map(({ key, label, icon: Icon }) => {
        const active = currentKey === key;
        return (
          <Button
            key={key}
            theme="borderless"
            type={active ? "primary" : "tertiary"}
            className="app-mobile-nav-item"
            title={t(label)}
            aria-label={t(label)}
            aria-current={active ? "page" : undefined}
            onClick={() => onSectionChange(key)}
          >
            <span className="app-mobile-nav-icon">
              <Icon size={19} strokeWidth={active ? 2.25 : 1.85} />
            </span>
            <span className="app-mobile-nav-label">{t(label)}</span>
          </Button>
        );
      })}
    </nav>
  );
});
