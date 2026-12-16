import React, { forwardRef, useEffect, useId, useLayoutEffect, useMemo, useState, useRef } from "react";
import SCheckbox from "@douyinfe/semi-ui/lib/es/checkbox";
import InputNumber from "@douyinfe/semi-ui/lib/es/inputNumber";
import SSelect from "@douyinfe/semi-ui/lib/es/select";
import SSwitch from "@douyinfe/semi-ui/lib/es/switch";
import TextArea from "@douyinfe/semi-ui/lib/es/input/textarea";
import { cn } from "../../lib/cn";
import { t } from "../../lib/i18n";
import { Field, Input, PasswordInput, useFieldId, type InputProps } from "./field";
import { Tabs, type TabItem } from "./tabs";

export { Field, Input, PasswordInput, Tabs, useFieldId, type InputProps, type TabItem };
export interface TextareaProps extends React.TextareaHTMLAttributes<HTMLTextAreaElement> { containerClassName?: string }
export const Textarea = forwardRef<HTMLTextAreaElement, TextareaProps>(function Textarea({ onChange, containerClassName, className, id, readOnly, ...props }, ref) {
  const fieldId = useFieldId();
  return <TextArea {...props as React.ComponentProps<typeof TextArea>} readonly={readOnly} id={id ?? fieldId} className={cn(containerClassName, className)} onChange={(_, event) => onChange?.(event as unknown as React.ChangeEvent<HTMLTextAreaElement>)} ref={ref} />;
});
export interface NumberInputProps extends Omit<React.InputHTMLAttributes<HTMLInputElement>, "size" | "value" | "onChange"> { value: number | null; onChange: (v: number | null) => void; size?: "sm" | "md"; addonAfter?: React.ReactNode }
export const NumberInput = forwardRef<HTMLInputElement, NumberInputProps>(function NumberInput({ value, onChange, size, addonAfter, id, ...props }, ref) {
  const fieldId = useFieldId(); return <InputNumber {...props as React.ComponentProps<typeof InputNumber>} id={id ?? fieldId} value={value ?? ""} forwardedRef={ref as React.ComponentProps<typeof InputNumber>["forwardedRef"]} onChange={v => { if (v === "" || v === null || v === undefined || (typeof v === "string" && v.trim() === "")) { onChange(null); return; } const parsed = typeof v === "number" ? v : Number(v); onChange(Number.isFinite(parsed) ? parsed : null); }} size={size === "sm" ? "small" : "default"} suffix={addonAfter} />;
});
export interface SelectOption { value: string; label: string }
interface SelectProps { value: string; onChange: (value: string) => void; options: SelectOption[]; placeholder?: string; size?: "sm" | "md"; className?: string; ariaLabel?: string; id?: string; disabled?: boolean; motion?: boolean }
function normalizeSelectValue(value: unknown): string {
  return value === null || value === undefined ? "" : String(value);
}
export function Select({ onChange, options, size, ariaLabel, id, ...props }: SelectProps) {
  const fieldId = useFieldId(); const labelId = useId();
  const select = useRef<SSelect>(null); const [open, setOpen] = useState(false);
  const optionList = useMemo(() => options.map(option => ({ ...option, showTick: false })), [options]);
  useEffect(() => {
    if (!open) return;
    const handleEsc = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || event.isComposing) return;
      event.preventDefault();
      event.stopPropagation();
      event.stopImmediatePropagation();
      select.current?.close();
      select.current?.triggerRef.current?.focus();
    };
    window.addEventListener("keydown", handleEsc, true);
    return () => window.removeEventListener("keydown", handleEsc, true);
  }, [open]);
  return <>{ariaLabel && <span id={labelId} className="sr-only">{ariaLabel}</span>}<SSelect {...props} ref={select} id={id ?? fieldId} aria-labelledby={ariaLabel ? labelId : fieldId ? `${fieldId}-label` : undefined} onDropdownVisibleChange={setOpen} optionList={optionList} onChange={value => onChange(normalizeSelectValue(value))} size={size === "sm" ? "small" : "default"} /></>;
}
const VIRTUALIZE_OPTIONS_THRESHOLD = 100;
export const SearchSelect = React.memo(function SearchSelect({ searchPlaceholder, onChange, options, size, ariaLabel, ...props }: SelectProps & { searchPlaceholder?: string }) {
  const fieldId = useFieldId(); const labelId = useId();
  const select = useRef<SSelect>(null); const [open, setOpen] = useState(false);
  const listId = `${labelId}-listbox`;
  const searchLabel = [ariaLabel, searchPlaceholder ?? t("搜索...")].filter(Boolean).join(" ");
  const optionList = useMemo(() => options.map(option => ({ ...option, showTick: false })), [options]);
  const virtualize = useMemo(
    () => (optionList.length > VIRTUALIZE_OPTIONS_THRESHOLD ? { height: 270, width: "100%", itemSize: 36 } : undefined),
    [optionList.length],
  );
  useEffect(() => {
    if (!open) return;
    const handleEsc = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || event.isComposing) return;
      event.preventDefault();
      event.stopPropagation();
      event.stopImmediatePropagation();
      select.current?.close();
      select.current?.triggerRef.current?.focus();
    };
    window.addEventListener("keydown", handleEsc, true);
    return () => window.removeEventListener("keydown", handleEsc, true);
  }, [open]);
  useLayoutEffect(() => {
    if (!open) return;
    const observer = new MutationObserver(labelList);
    function labelList() {
      const list = select.current?.optionContainerEl.current?.querySelector('[role="listbox"]');
      if (list) { list.id = listId; select.current?.triggerRef.current?.setAttribute("aria-controls", listId); observer.disconnect(); }
    }
    observer.observe(document.body, { childList: true, subtree: true });
    labelList();
    return () => observer.disconnect();
  }, [open, listId]);
  return <>{ariaLabel && <span id={labelId} className="sr-only">{ariaLabel}</span>}<SSelect {...props} ref={select} id={props.id ?? fieldId} aria-labelledby={ariaLabel ? labelId : fieldId ? `${fieldId}-label` : undefined} filter searchPosition="dropdown" virtualize={virtualize} onDropdownVisibleChange={setOpen} inputProps={{ autoFocus: true, role: "combobox", "aria-label": searchLabel, "aria-expanded": open, "aria-controls": listId, "aria-autocomplete": "list", onKeyDownCapture: event => {
    if (event.key === "Escape" && !event.nativeEvent.isComposing) {
      event.preventDefault(); event.stopPropagation();
      event.nativeEvent.stopPropagation();
      event.nativeEvent.stopImmediatePropagation?.();
      select.current?.close(); select.current?.triggerRef.current?.focus();
    }
  } }} searchPlaceholder={searchPlaceholder ?? t("搜索...")} emptyContent={t("无匹配项")} optionList={optionList} onChange={value => onChange(normalizeSelectValue(value))} size={size === "sm" ? "small" : "default"} /></>;
});
export function Switch({ ariaLabel, onChange, ...props }: { checked: boolean; onChange: (v: boolean) => void; loading?: boolean; disabled?: boolean; ariaLabel?: string }) { return <SSwitch {...props} disabled={props.disabled || props.loading} aria-label={ariaLabel} onChange={checked => onChange(checked)} />; }
export function Checkbox({ onChange, label, ariaLabel, ...props }: { checked: boolean; onChange: (v: boolean) => void; label?: React.ReactNode; ariaLabel?: string; id?: string; disabled?: boolean }) { return <SCheckbox {...props} aria-label={ariaLabel} onChange={e => onChange(e.target.checked === true)}>{label}</SCheckbox>; }
