import React from "react";
import STabs from "@douyinfe/semi-ui/lib/es/tabs";

export interface TabItem {
  key: string;
  label: React.ReactNode;
  children?: React.ReactNode;
}

export function Tabs({ value, onChange, items, className, type, size }: {
  value: string;
  onChange: (v: string) => void;
  items: TabItem[];
  className?: string;
  type?: "line" | "card" | "button" | "slash";
  size?: "small" | "medium" | "large";
}) {
  return (
    <STabs activeKey={value} onChange={onChange} className={className} type={type} size={size}>
      {items.map(item => (
        <STabs.TabPane itemKey={item.key} tab={item.label} key={item.key}>
          {item.key === value && item.children}
        </STabs.TabPane>
      ))}
    </STabs>
  );
}
