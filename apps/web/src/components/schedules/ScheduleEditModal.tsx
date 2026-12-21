import React, { useEffect, useState } from "react";
import { Plus, Trash2 } from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Input from "@douyinfe/semi-ui/lib/es/input";
import InputNumber from "@douyinfe/semi-ui/lib/es/inputNumber";
import Select from "@douyinfe/semi-ui/lib/es/select";
import type { ArchiveSchedule } from "../../lib/api";
import { t, useTranslation } from "../../lib/i18n";
import { formatIntervalMinutes, kindLabel } from "../common/CommonUI";
import { ArchiveFilterFields, cleanArchiveFilter } from "../common/ArchiveFilterFields";
import { Checkbox, Field } from "../semi/controls";
import { Alert } from "../semi/feedback";
import { Modal, Tooltip } from "../semi/overlays";
import {
  createScheduleItemKey,
  editSchedule,
  isValidIntervalMinutes,
  parseIntervalMinutes,
  type EditingSchedule,
} from "./scheduleUtils";

export interface ScheduleEditModalProps {
  schedule: ArchiveSchedule | null;
  timeZone: string;
  saving: boolean;
  onClose: () => void;
  onSave: (editing: EditingSchedule) => void;
}

export const ScheduleEditModal = React.memo(function ScheduleEditModal({
  schedule,
  timeZone,
  saving,
  onClose,
  onSave,
}: ScheduleEditModalProps) {
  useTranslation();
  const [editing, setEditing] = useState<EditingSchedule | null>(null);

  useEffect(() => {
    setEditing(schedule ? editSchedule(schedule) : null);
  }, [schedule]);

  const editingInterval = editing ? parseIntervalMinutes(editing.intervalMinutes) : Number.NaN;
  const editingHasCron = Boolean(editing?.cronExpr?.trim());
  const editingIntervalValid = editingHasCron || isValidIntervalMinutes(editingInterval);

  return (
    <Modal
      className="schedules-edit-modal"
      open={Boolean(schedule)}
      onClose={() => {
        if (!saving) onClose();
      }}
      title={t("编辑计划")}
      footer={
        <div className="flex justify-end gap-2">
          <Button type="tertiary" disabled={saving} onClick={onClose}>
            {t("取消")}
          </Button>
          <Button
            theme="solid"
            loading={saving}
            disabled={
              !editing?.name.trim() ||
              !editing.items.length ||
              editing.items.some((item) => !item.input.trim()) ||
              saving ||
              !editingIntervalValid
            }
            onClick={() => editing && onSave(editing)}
          >
            {t("保存计划")}
          </Button>
        </div>
      }
    >
      {editing && (
        <div className="schedule-edit-form">
          <div className="schedule-edit-basics">
            <Field label={t("计划名称")}>
              <Input
                aria-label={t("计划名称")}
                value={editing.name}
                disabled={saving}
                onChange={(name) => setEditing((current) => (current ? { ...current, name } : current))}
              />
            </Field>
            <Field label={t("调度频率 (分钟)")}>
              <InputNumber
                min={5}
                precision={0}
                aria-label={t("调度频率 (分钟)")}
                max={43200}
                value={editing.intervalMinutes}
                disabled={saving}
                onChange={(value) => {
                  setEditing((current) =>
                    current
                      ? {
                          ...current,
                          intervalMinutes: value === "" || value === undefined || value === null ? "" : value,
                        }
                      : current,
                  );
                }}
              />
              <span className="text-xs text-fg-muted">
                {isValidIntervalMinutes(editingInterval) ? formatIntervalMinutes(editingInterval) : "—"}
              </span>
            </Field>
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <Field label={t("Cron 表达式 (可选)")}>
                <Input
                  aria-label={t("Cron 表达式 (可选)")}
                  value={editing.cronExpr ?? ""}
                  disabled={saving}
                  placeholder="0 3 * * * / @daily"
                  onChange={(cronExpr) => setEditing((current) => (current ? { ...current, cronExpr } : current))}
                />
              </Field>
              <Field label={t("时区 (IANA)")}>
                <Input
                  aria-label={t("时区 (IANA)")}
                  value={editing.timezone ?? ""}
                  disabled={saving}
                  placeholder={timeZone}
                  onChange={(timezone) => setEditing((current) => (current ? { ...current, timezone } : current))}
                />
              </Field>
            </div>
          </div>
          <fieldset className="schedule-edit-filter" disabled={saving}>
            <legend className="text-sm font-semibold text-fg">{t("归档过滤规则")}</legend>
            {editing.mixedFilters ? (
              <>
                <Alert
                  type="warning"
                  message={t("各目标的过滤规则不同，默认保留各自的规则。")}
                  description={t("下方以首个目标的规则为基础，关注去重取自首个关注目标。")}
                />
                <Checkbox
                  label={t("用下方规则覆盖所有目标的过滤规则")}
                  checked={editing.applySharedFilter}
                  onChange={(applySharedFilter) => {
                    if (!saving) setEditing((current) => (current ? { ...current, applySharedFilter } : current));
                  }}
                />
              </>
            ) : (
              <p className="text-xs text-fg-muted">{t("以下规则适用于计划中的所有目标。")}</p>
            )}
            <fieldset disabled={!editing.applySharedFilter} className="disabled:opacity-50">
              <ArchiveFilterFields
                value={editing.sharedFilter}
                showFollowingOverlap={editing.items.some((item) => item.kind === "following")}
                onChange={(sharedFilter) => {
                  if (editing.applySharedFilter && !saving) {
                    setEditing((current) => (current ? { ...current, sharedFilter } : current));
                  }
                }}
              />
            </fieldset>
          </fieldset>
          <div className="schedule-edit-targets">
            <h3 className="schedule-edit-heading text-sm font-semibold text-fg">{t("目标清单")}</h3>
            {editing.items.map((item, index) => (
              <div className="schedule-edit-target" key={item._key}>
                <Select
                  aria-label={`${t("目标类型")} ${index + 1}`}
                  value={item.kind}
                  disabled={saving}
                  onChange={(kind) =>
                    setEditing((current) =>
                      current
                        ? {
                            ...current,
                            items: current.items.map((entry) =>
                              entry._key === item._key
                                ? {
                                    ...entry,
                                    kind: String(kind) as ArchiveSchedule["items"][number]["kind"],
                                    filter: kind !== "following" && entry.filter?.skipFollowingOverlap
                                      ? cleanArchiveFilter({ ...entry.filter, skipFollowingOverlap: undefined })
                                      : entry.filter,
                                  }
                                : entry,
                            ),
                          }
                        : current,
                    )
                  }
                  optionList={[
                    { value: "user", label: kindLabel("user") },
                    { value: "list", label: kindLabel("list") },
                    { value: "following", label: kindLabel("following") },
                    { value: "bookmarks", label: kindLabel("bookmarks") },
                    { value: "likes", label: kindLabel("likes") },
                    { value: "search", label: kindLabel("search") },
                  ]}
                />
                <Input
                  aria-label={`${t("目标")} ${index + 1}`}
                  value={item.input}
                  disabled={saving}
                  onChange={(input) =>
                    setEditing((current) =>
                      current
                        ? {
                            ...current,
                            items: current.items.map((entry) =>
                              entry._key === item._key ? { ...entry, input, title: undefined } : entry,
                            ),
                          }
                        : current,
                    )
                  }
                />
                <Tooltip content={t("移除目标")}>
                  <Button
                    theme="borderless"
                    type="danger"
                    icon={<Trash2 size={16} />}
                    aria-label={`${t("移除目标")} ${index + 1}`}
                    disabled={saving}
                    onClick={() =>
                      setEditing((current) =>
                        current
                          ? {
                              ...current,
                              items: current.items.filter((entry) => entry._key !== item._key),
                            }
                          : current,
                      )
                    }
                  />
                </Tooltip>
              </div>
            ))}
          </div>
          <Button
            className="schedule-edit-add-target"
            type="tertiary"
            icon={<Plus size={16} />}
            disabled={saving}
            onClick={() =>
              setEditing((current) =>
                current
                  ? {
                      ...current,
                      items: [
                        ...current.items,
                        { _key: createScheduleItemKey(), kind: "user", input: "", archiveMode: "both" },
                      ],
                    }
                  : current,
              )
            }
          >
            {t("添加用户目标")}
          </Button>
        </div>
      )}
    </Modal>
  );
});
