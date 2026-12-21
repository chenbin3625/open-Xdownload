import React, { createContext, forwardRef, useCallback, useContext, useId, useRef, useState } from "react";
// 只取 Label：整个 Form 入口会连带 Upload/Cascader/Slider 等字段组件（约 300 KB）。
import FormLabel from "@douyinfe/semi-ui/lib/es/form/label";
import "@douyinfe/semi-foundation/lib/es/form/form.css";
import SInput from "@douyinfe/semi-ui/lib/es/input";
import { Eye, EyeOff, X } from "lucide-react";
import { cn } from "../../lib/cn";
import { t, useTranslation } from "../../lib/i18n";
import { IconButton } from "./button";

const FieldContext = createContext<string | undefined>(undefined);
export function useFieldId() { return useContext(FieldContext); }

export function Field({ label, tooltip, htmlFor, children, className }: { label: React.ReactNode; tooltip?: React.ReactNode; htmlFor?: string; children: React.ReactNode; className?: string }) {
  const generated = useId();
  const id = htmlFor ?? generated;
  return (
    <FieldContext.Provider value={id}>
      <div className={cn("semi-field", className)}>
        <div className="flex items-center gap-1">
          <FormLabel id={`${id}-label`} name={id} text={label} />
          {tooltip}
        </div>
        {children}
      </div>
    </FieldContext.Provider>
  );
}

export interface InputProps extends Omit<React.InputHTMLAttributes<HTMLInputElement>, "size" | "prefix"> {
  size?: "sm" | "md";
  prefix?: React.ReactNode;
  suffix?: React.ReactNode;
  allowClear?: boolean;
  onPressEnter?: (e: React.KeyboardEvent<HTMLInputElement>) => void;
  onClear?: () => void;
  containerClassName?: string;
  mode?: "password";
}

export const Input = forwardRef<HTMLInputElement, InputProps>(function Input({ size, onChange, onPressEnter, containerClassName, className, id, allowClear, onClear, mode, suffix, readOnly, defaultValue, value: controlledValue, ...props }, ref) {
  useTranslation();
  const fieldId = useFieldId();
  const [visible, setVisible] = useState(false);
  const [internalValue, setInternalValue] = useState(defaultValue ?? "");
  const isControlled = controlledValue !== undefined;
  const value = isControlled ? controlledValue : internalValue;
  const generatedId = useId();
  const inputId = id ?? fieldId ?? generatedId;
  const inputRef = useRef<HTMLInputElement | null>(null);
  const setRefs = useCallback(
    (node: HTMLInputElement | null) => {
      inputRef.current = node;
      if (typeof ref === "function") {
        ref(node);
      } else if (ref) {
        ref.current = node;
      }
    },
    [ref],
  );
  const actions = (
    <>
      {allowClear && value !== "" && !props.disabled && !readOnly && (
        <IconButton
          theme="borderless"
          type="tertiary"
          size="small"
          icon={<X size={14} />}
          aria-label={t("清空")}
          onClick={() => {
            if (!isControlled) setInternalValue("");
            onClear?.();
            const input = inputRef.current;
            if (input) {
              input.value = "";
              onChange?.({
                target: input,
                currentTarget: input,
                type: "change",
                preventDefault: () => {},
                stopPropagation: () => {},
              } as React.ChangeEvent<HTMLInputElement>);
              input.focus();
            } else {
              const target = { value: "" } as HTMLInputElement;
              onChange?.({
                target,
                currentTarget: target,
                type: "change",
                preventDefault: () => {},
                stopPropagation: () => {},
              } as React.ChangeEvent<HTMLInputElement>);
            }
          }}
        />
      )}
      {mode === "password" && (
        <IconButton
          theme="borderless"
          type="tertiary"
          size="small"
          icon={visible ? <EyeOff size={14} /> : <Eye size={14} />}
          aria-label={t(visible ? "隐藏" : "显示")}
          aria-pressed={visible}
          onClick={() => setVisible(v => !v)}
        />
      )}
      {suffix}
    </>
  );
  return (
    <SInput
      {...props as React.ComponentProps<typeof SInput>}
      readonly={readOnly}
      value={value as string | number}
      id={inputId}
      type={mode === "password" ? (visible ? "text" : "password") : props.type}
      size={size === "sm" ? "small" : "default"}
      className={cn(containerClassName, className)}
      suffix={allowClear || mode || suffix ? actions : undefined}
      onChange={(v, event) => { if (!isControlled) setInternalValue(v); onChange?.(event); }}
      onEnterPress={e => { if (!e.nativeEvent.isComposing) onPressEnter?.(e); }}
      ref={setRefs}
    />
  );
});

export const PasswordInput = forwardRef<HTMLInputElement, InputProps>((props, ref) => <Input {...props} ref={ref} mode="password" />);
