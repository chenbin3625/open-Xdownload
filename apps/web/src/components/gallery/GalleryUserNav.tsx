import React from "react";
import { Search } from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Input from "@douyinfe/semi-ui/lib/es/input";
import { t, useTranslation } from "../../lib/i18n";
import { ClearIcon } from "../semi/clearIcon";

export interface GalleryUserNavOption {
  value: string;
  label: string;
}

export interface GalleryUserNavProps {
  activeUser: string;
  search: string;
  onSearchChange: (value: string) => void;
  normalizedSearch: string;
  options: GalleryUserNavOption[];
  totalCount: number;
  userLimit: number;
  onLoadMore: () => void;
  searchPending: boolean;
  isError: boolean;
  hasMoreUsers: boolean;
  onSelectUser: (screenName: string) => void;
  onViewAccounts: () => void;
}

export const GalleryUserNav = React.memo(function GalleryUserNav({
  activeUser,
  search,
  onSearchChange,
  normalizedSearch,
  options,
  totalCount,
  userLimit,
  onLoadMore,
  searchPending,
  isError,
  hasMoreUsers,
  onSelectUser,
  onViewAccounts,
}: GalleryUserNavProps) {
  useTranslation();
  const visibleOptions = normalizedSearch ? options : options.slice(0, userLimit);

  return (
    <aside className="gallery-user-nav" aria-label={t("媒体库用户导航")}>
      <div className="gallery-user-nav-heading">
        <span className="gallery-user-nav-title text-sm font-semibold text-fg">{t("按用户浏览")}</span>
        <span className="gallery-user-nav-count text-xs text-fg-muted">{totalCount}</span>
      </div>
      <div className="gallery-user-nav-search">
        <Input
          size="small"
          prefix={<Search size={14} />}
          aria-label={t("搜索用户...")}
          placeholder={t("搜索用户...")}
          value={search}
          onChange={onSearchChange}
          showClear
          clearIcon={<ClearIcon />}
        />
      </div>
      <div
        className={`gallery-user-nav-scroll${searchPending ? " opacity-60 transition-opacity" : ""}`}
        aria-busy={searchPending}
      >
        <Button
          type={activeUser === "all" ? "primary" : "tertiary"}
          theme={activeUser === "all" ? "light" : "borderless"}
          className={`gallery-user-nav-item gallery-user-nav-all${activeUser === "all" ? " gallery-user-nav-item-active" : ""}`}
          onClick={() => onSelectUser("all")}
        >
          {t("全部用户")}
        </Button>
        <div className="gallery-user-nav-list">
          {visibleOptions.map((option) => {
            const screenName = option.value;
            const label = option.label.replace(/\s*\(@[^)]*\)$/, "");
            const active = activeUser.toLowerCase() === screenName.toLowerCase();
            return (
              <Button
                key={option.value}
                type={active ? "primary" : "tertiary"}
                theme={active ? "light" : "borderless"}
                className={`gallery-user-nav-item${active ? " gallery-user-nav-item-active" : ""}`}
                onClick={() => onSelectUser(screenName)}
                title={option.label}
              >
                <span className="truncate">{label || `@${screenName}`}</span>
              </Button>
            );
          })}
          {normalizedSearch && !searchPending && isError && options.length === 0 && (
            <div className="gallery-user-nav-empty">{t("加载账号列表失败")}</div>
          )}
          {normalizedSearch && !searchPending && !isError && options.length === 0 && (
            <div className="gallery-user-nav-empty">{t("没有匹配的用户")}</div>
          )}
        </div>
      </div>
      {!normalizedSearch && hasMoreUsers && (
        <Button type="tertiary" theme="borderless" className="gallery-user-nav-more" onClick={onLoadMore}>
          {t("更多用户")}
        </Button>
      )}
      <Button
        type="tertiary"
        className="gallery-user-nav-more gallery-user-nav-accounts"
        onClick={onViewAccounts}
      >
        {t("查看账号卡片")}
      </Button>
    </aside>
  );
});
