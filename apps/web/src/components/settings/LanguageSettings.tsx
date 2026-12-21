import { Languages } from "lucide-react";
import React, { useMemo, useState } from "react";
import { readLanguagePreference, setLanguagePreference, useTranslation, type LanguagePreference } from "../../lib/i18n";
import { Select } from "../semi/controls";

export const LanguageSettings = React.memo(function LanguageSettings() {
  const { t } = useTranslation();
  const [preference, setPreference] = useState(readLanguagePreference);
  const options = useMemo(
    () => [
      { value: "auto", label: t("language.auto") },
      { value: "zh-CN", label: "中文" },
      { value: "en", label: "English" },
    ],
    [t],
  );
  return (
    <div className="min-w-0">
      <label
        id="interface-language-label"
        htmlFor="interface-language"
        className="m-0 flex items-center gap-2.5 text-base font-semibold leading-6 text-fg"
      >
        <span className="settings-section-icon" aria-hidden="true">
          <Languages size={16} />
        </span>
        <span>{t("language.label")}</span>
      </label>
      <div className="mt-3.5">
        <Select
          id="interface-language"
          value={preference}
          ariaLabel={t("language.label")}
          onChange={(value) => {
            const next = value as LanguagePreference;
            setPreference(next);
            void setLanguagePreference(next);
          }}
          options={options}
          className="w-full sm:max-w-xs"
        />
      </div>
    </div>
  );
});
