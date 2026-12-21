import "@douyinfe/semi-ui/react19-adapter";
import ConfigProvider from "@douyinfe/semi-ui/lib/es/configProvider";
import type { Locale } from "@douyinfe/semi-ui/lib/es/locale/interface";
import React, { useEffect, useState } from "react";
import { useTranslation } from "../../lib/i18n";

let cachedEnUS: Locale | undefined;
let inflightEnUS: Promise<Locale> | undefined;

export function preloadSemiLocale(language: string): Promise<void> {
  if (!language.startsWith("en")) return Promise.resolve();
  if (cachedEnUS) return Promise.resolve();
  if (!inflightEnUS) {
    inflightEnUS = import("@douyinfe/semi-ui/lib/es/locale/source/en_US")
      .then((module) => {
        cachedEnUS = module.default;
        return cachedEnUS;
      })
      .finally(() => {
        inflightEnUS = undefined;
      });
  }
  return inflightEnUS.then(() => undefined);
}

export function TooltipProvider({ children }: { children: React.ReactNode }) {
  const { i18n } = useTranslation();
  const isEnglish = i18n.language.startsWith("en");
  const [enLocale, setEnLocale] = useState<Locale | undefined>(() => cachedEnUS);

  useEffect(() => {
    if (!isEnglish || cachedEnUS) return;
    let active = true;
    void preloadSemiLocale(i18n.language)
      .then(() => {
        if (active && cachedEnUS) {
          setEnLocale(cachedEnUS);
        }
      })
      .catch(() => {});
    return () => {
      active = false;
    };
  }, [isEnglish, i18n.language]);

  // Semi ConfigProvider defaults to zh_CN internally; only dynamically load en_US when English is active.
  return <ConfigProvider locale={isEnglish ? (cachedEnUS ?? enLocale) : undefined}>{children}</ConfigProvider>;
}
