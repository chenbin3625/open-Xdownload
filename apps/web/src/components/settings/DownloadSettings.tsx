import { t, useTranslation } from "../../lib/i18n";
import React from "react";
import {
  FileCode2,
  Filter,
  History,
  ImageOff,
  Repeat2,
  RotateCcw,
  RotateCw,
  UserPlus,
} from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import type { AppConfig } from "../../lib/api";
import { cn } from "../../lib/cn";
import { ArchiveFilterFields, countArchiveFilterRules } from "../common/ArchiveFilterFields";
import { Switch } from "../semi/controls";
import { Tag } from "../semi/data";

const toggleFields = [
  ["autoRetryFailed", "失败推文自动重试", "自动创建独立任务，重试已到重试时间的失败推文。", "切换失败推文自动重试", RotateCw],
  ["includeNestedTweetMedia", "引用/转推媒体入库", "开启后会把引用或转推中的媒体也纳入单条下载和批量归档；关闭时只处理当前推文本体媒体。", "切换引用/转推媒体入库", Repeat2],
  ["incrementalArchive", "增量归档模式", "开启后重复归档从上次成功位置继续，节省 X API 配额。", "切换增量归档模式", History],
  ["writeMetadataSidecar", "写入元数据 Sidecar 与 XMP", "归档媒体时同步生成 .json 元数据，并向 JPEG/PNG 无损嵌入 XMP 来源链接与作者信息。", "切换写入元数据", FileCode2],
  ["offlineThumbnails", "离线优先缩略图", "开启后媒体库与推文页优先使用本地缩略图缓存，不访问外部 X 图床，适合离线或纯内网环境。", "切换离线优先缩略图", ImageOff],
  ["autoFollowProtected", "保护账号自动关注", "遇到受保护账号时自动发送关注请求，需使用已登录的 X 账号。", "切换保护账号自动关注", UserPlus],
] as const;

export function DownloadSettingsFields({
  draft,
  onChange,
}: {
  draft: AppConfig;
  onChange: React.Dispatch<React.SetStateAction<AppConfig>>;
}) {
  useTranslation();
  const filterCount = countArchiveFilterRules(draft.archiveFilter);
  const toggleItems = toggleFields.map(([key, label, description, ariaLabel, Icon]) => ({
    key,
    label,
    description,
    ariaLabel,
    Icon,
    checked: Boolean(draft[key]),
    onToggle: (checked: boolean) => onChange((current) => ({ ...current, [key]: checked })),
  }));

  return (
    <div className="flex flex-col gap-4">
      <div className="settings-toggle-grid">
        {toggleItems.map(({ key, label, description, ariaLabel, Icon, checked, onToggle }) => (
          <div
            key={key}
            className={cn("settings-toggle-card", checked && "is-checked")}
          >
            <div className="flex min-w-0 flex-1 items-start gap-3">
              <span className="settings-toggle-icon" aria-hidden="true">
                <Icon size={15} />
              </span>
              <div className="min-w-0 flex-1">
                <div className="text-sm font-semibold leading-5 text-fg">{t(label)}</div>
                <p className="m-0 mt-1 text-xs leading-5 text-fg-muted">{t(description)}</p>
              </div>
            </div>
            <div className="shrink-0 pt-0.5">
              <Switch
                checked={checked}
                onChange={onToggle}
                ariaLabel={t(ariaLabel)}
              />
            </div>
          </div>
        ))}
      </div>

      <Card
        className="settings-subcard"
        bodyStyle={{ padding: 16 }}
        header={
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex min-w-0 items-center gap-2 text-sm font-semibold leading-5 text-fg">
              <Filter className="size-4 shrink-0 text-brand-500" aria-hidden="true" />
              <span>{t("全局归档过滤规则")}</span>
              {filterCount > 0 && <Tag tone="brand" size="sm" className="tabular-nums">{filterCount}</Tag>}
            </div>
            {filterCount > 0 && (
              <Button
                size="small"
                type="tertiary"
                icon={<RotateCcw size={14} />}
                onClick={() => onChange((c) => ({ ...c, archiveFilter: null }))}
              >
                {t("重置过滤")}
              </Button>
            )}
          </div>
        }
      >
        <ArchiveFilterFields
          wide
          value={draft.archiveFilter}
          onChange={(archiveFilter) => onChange((current) => ({ ...current, archiveFilter }))}
        />
      </Card>
    </div>
  );
}
