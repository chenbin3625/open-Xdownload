import React from "react";
import { X } from "lucide-react";
import { t } from "../../lib/i18n";

export function ClearIcon({ label = t("清空") }: { label?: string }) {
  return <span title={label} aria-hidden="true" className="inline-flex"><X size={14} /></span>;
}
