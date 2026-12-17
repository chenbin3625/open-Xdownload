import { Languages } from "lucide-react";
import { useState } from "react";
import { readLanguagePreference, setLanguagePreference, useTranslation, type LanguagePreference } from "../../lib/i18n";
import Select from "@douyinfe/semi-ui/lib/es/select";

export function LanguageSettings() {
  const { t } = useTranslation();
  const [preference, setPreference] = useState(readLanguagePreference);
  return (
    <div className="min-w-0">
      <label
        id="interface-language-label"
        htmlFor="interface-language"
        className="m-0 flex items-center gap-2 text-base font-semibold leading-6 text-fg"
      >
        <Languages size={16} className="shrink-0 text-brand-500" aria-hidden="true" />
        <span>{t("language.label")}</span>
      </label>
      <div className="mt-3">
        <Select
          id="interface-language"
          value={preference}
          aria-labelledby="interface-language-label"
          onChange={(value) => {
            const next = value as LanguagePreference;
            setPreference(next);
            void setLanguagePreference(next);
          }}
          optionList={[
            { value: "auto", label: t("language.auto"), showTick: false },
            { value: "zh-CN", label: "中文", showTick: false },
            { value: "en", label: "English", showTick: false },
          ]}
          className="w-full sm:max-w-xs"
        />
      </div>
    </div>
  );
}
