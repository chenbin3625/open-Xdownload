import React from "react";
import STabs from "@douyinfe/semi-ui/lib/es/tabs";

export interface TabItem {
  key: string;
  label: React.ReactNode;
  children?: React.ReactNode;
}

export function Tabs({ value, onChange, items, className }: { value: string; onChange: (v: string) => void; items: TabItem[]; className?: string }) {
  return (
    <STabs activeKey={value} onChange={onChange} className={className}>
      {items.map(item => (
        <STabs.TabPane itemKey={item.key} tab={item.label} key={item.key}>
          {item.key === value && item.children}
        </STabs.TabPane>
      ))}
    </STabs>
  );
}
