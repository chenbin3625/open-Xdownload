import React, { useEffect, useState } from "react";
import { AlertCircle, CalendarClock, Plus, SlidersHorizontal, Target, Trash2 } from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Input from "@douyinfe/semi-ui/lib/es/input";
import InputNumber from "@douyinfe/semi-ui/lib/es/inputNumber";
import Select from "@douyinfe/semi-ui/lib/es/select";
import type { ArchiveSchedule } from "../../lib/api";
import { t, useTranslation } from "../../lib/i18n";
import { formatIntervalMinutes, kindLabel } from "../common/CommonUI";
import { ArchiveFilterFields, cleanArchiveFilter } from "../common/ArchiveFilterFields";
import { Checkbox, Field } from "../semi/controls";
import { Tag } from "../semi/data";
import { Alert } from "../semi/feedback";
import { Modal, Tooltip } from "../semi/overlays";
import {
  createScheduleItemKey,
  editSchedule,
  formatScheduleFrequency,
  isValidIntervalMinutes,
  parseIntervalMinutes,
  SCHEDULE_INTERVAL_PRESETS,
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
  const nameBlank = Boolean(editing && !editing.name.trim());
  const hasEmptyTargets = Boolean(
    editing && (!editing.items.length || editing.items.some((item) => !item.input.trim())),
  );

  const validationError = !editing
    ? null
    : nameBlank || hasEmptyTargets
      ? t("请填写完整的计划名称和目标")
      : !editingIntervalValid
        ? t("调度频率需在 5 至 43200 分钟之间")
        : null;

  const effectiveFrequencyPreview = editing
    ? editingHasCron
      ? formatScheduleFrequency({
          intervalMinutes: isValidIntervalMinutes(editingInterval) ? editingInterval : 360,
          cronExpr: editing.cronExpr?.trim(),
          timezone: editing.timezone?.trim() || timeZone,
        })
      : isValidIntervalMinutes(editingInterval)
        ? formatIntervalMinutes(editingInterval)
        : "—"
    : "—";

  return (
    <Modal
      className="schedules-edit-modal"
      width="min(94vw, 720px)"
      open={Boolean(schedule)}
      onClose={() => {
        if (!saving) onClose();
      }}
      title={t("编辑计划")}
      footer={
        <div className="schedule-edit-footer">
          <div className="schedule-edit-footer-hint" role="status" aria-live="polite">
            {validationError && (
              <span className="schedule-edit-validation">
                <AlertCircle size={14} className="shrink-0" aria-hidden="true" />
                <span>{validationError}</span>
              </span>
            )}
          </div>
          <div className="flex shrink-0 justify-end gap-2">
            <Button type="tertiary" disabled={saving} onClick={onClose}>
              {t("取消")}
            </Button>
            <Button
              theme="solid"
              loading={saving}
              disabled={Boolean(validationError) || saving}
              onClick={() => editing && onSave(editing)}
            >
              {t("保存计划")}
            </Button>
          </div>
        </div>
      }
    >
      {editing && (
        <div className="schedule-edit-form">
          <section className="schedule-edit-section">
            <div className="schedule-edit-section-head">
              <CalendarClock size={15} className="text-fg-muted" aria-hidden="true" />
              <h3 className="schedule-edit-heading text-sm font-semibold text-fg">{t("调度设置")}</h3>
            </div>
            <div className="schedule-edit-basics">
              <Field label={t("计划名称")}>
                <Input
                  aria-label={t("计划名称")}
                  placeholder={t("例如：重点博主媒体日常归档")}
                  value={editing.name}
                  validateStatus={nameBlank ? "error" : "default"}
                  disabled={saving}
                  onChange={(name) => setEditing((current) => (current ? { ...current, name } : current))}
                />
              </Field>

              <div className="schedule-edit-presets-wrap">
                <span className="schedule-edit-presets-label">{t("常用执行频率")}</span>
                <div className="schedule-edit-presets" role="group" aria-label={t("常用执行频率")}>
                  {SCHEDULE_INTERVAL_PRESETS.map((minutes) => {
                    const active = !editingHasCron && editingInterval === minutes;
                    return (
                      <button
                        key={minutes}
                        type="button"
                        disabled={saving}
                        className={`schedule-preset-chip ${active ? "is-active" : ""}`}
                        aria-pressed={active}
                        onClick={() =>
                          setEditing((current) =>
                            current ? { ...current, intervalMinutes: minutes } : current,
                          )
                        }
                      >
                        {formatIntervalMinutes(minutes)}
                      </button>
                    );
                  })}
                </div>
              </div>

              <Field label={t("调度频率 (分钟)")}>
                <div className="schedule-interval-row">
                  <InputNumber
                    min={5}
                    precision={0}
                    aria-label={t("调度频率 (分钟)")}
                    max={43200}
                    value={editing.intervalMinutes}
                    validateStatus={!editingIntervalValid ? "error" : "default"}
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
                  <span className={`schedule-interval-preview tabular-nums ${!editingIntervalValid ? "is-invalid" : ""}`}>
                    {isValidIntervalMinutes(editingInterval)
                      ? formatIntervalMinutes(editingInterval)
                      : !editingHasCron
                        ? t("调度频率需在 5 至 43200 分钟之间")
                        : "—"}
                  </span>
                </div>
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

              <div className="schedule-cadence-preview">
                <span className="schedule-cadence-preview-main">
                  <CalendarClock size={14} className="shrink-0 text-fg-muted" aria-hidden="true" />
                  <span className="text-fg-muted">{t("当前生效频率")}:</span>
                  <strong className="tabular-nums text-fg">{effectiveFrequencyPreview}</strong>
                </span>
                {editingHasCron && (
                  <span className="schedule-cadence-preview-note">
                    {t("填写 Cron 表达式后将优先按 Cron 调度，忽略固定分钟间隔。")}
                  </span>
                )}
              </div>
            </div>
          </section>

          <section className="schedule-edit-section">
            <div className="schedule-edit-section-head">
              <Target size={15} className="text-fg-muted" aria-hidden="true" />
              <h3 className="schedule-edit-heading text-sm font-semibold text-fg">{t("目标清单")}</h3>
              <Tag size="sm" className="tabular-nums">{editing.items.length}</Tag>
            </div>
            <p className="schedule-edit-section-hint">
              {t("支持使用空格或逗号一次输入多个目标，保存时将自动拆分。")}
            </p>
            <div className="schedule-edit-targets">
              {editing.items.map((item, index) => {
                const emptyInput = !item.input.trim();
                const hasPreservedMeta =
                  (item.archiveMode && item.archiveMode !== "both") ||
                  Boolean(item.backfill) ||
                  Boolean(item.batchSize && item.batchSize > 0);
                return (
                  <div className="schedule-edit-target-card" key={item._key}>
                    <div className="schedule-edit-target">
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
                                          filter:
                                            kind !== "following" && entry.filter?.skipFollowingOverlap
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
                        validateStatus={emptyInput ? "error" : "default"}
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
                    {hasPreservedMeta && (
                      <div className="schedule-edit-target-meta">
                        {item.archiveMode && item.archiveMode !== "both" && (
                          <Tag size="sm">
                            {item.archiveMode === "media" ? t("archive.mediaOnly") : t("archive.textOnly")}
                          </Tag>
                        )}
                        {item.backfill && <Tag size="sm" tone="info">{t("archive.backfill")}</Tag>}
                        {item.batchSize && item.batchSize > 0 ? (
                          <Tag size="sm" className="tabular-nums">
                            {t("每轮最多")} {item.batchSize}
                          </Tag>
                        ) : null}
                      </div>
                    )}
                  </div>
                );
              })}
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
          </section>

          <section className="schedule-edit-section">
            <fieldset className="schedule-edit-filter" disabled={saving}>
              <legend className="schedule-edit-filter-legend text-sm font-semibold text-fg">
                <SlidersHorizontal size={15} className="text-fg-muted" aria-hidden="true" />
                <span>{t("归档过滤规则")}</span>
              </legend>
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
                <p className="schedule-edit-section-hint">{t("以下规则适用于计划中的所有目标。")}</p>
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
          </section>
        </div>
      )}
    </Modal>
  );
});
