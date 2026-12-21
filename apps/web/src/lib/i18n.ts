import i18n from "i18next";
import { initReactI18next } from "react-i18next";

export { useTranslation } from "react-i18next";
export type LanguagePreference = "auto" | "zh-CN" | "en";
export type SupportedLanguage = "zh-CN" | "en";
export const languageStorageKey = "open-xdownload-language";
let sessionPreference: LanguagePreference | undefined;

const localeLoaders: Record<SupportedLanguage, () => Promise<Record<string, string>>> = {
  "zh-CN": () => import("../locales/zh-CN.json").then((module) => module.default),
  en: () => import("../locales/en.json").then((module) => module.default),
};
const inflightLocales = new Map<SupportedLanguage, Promise<void>>();

export function browserLanguage(languages: readonly string[] = []): SupportedLanguage {
  for (const language of languages) {
    if (/^zh(?:-|$)/i.test(language)) return "zh-CN";
    if (/^en(?:-|$)/i.test(language)) return "en";
  }
  return "en";
}

export function readLanguagePreference(): LanguagePreference {
  if (sessionPreference !== undefined) return sessionPreference;
  try {
    const stored = localStorage.getItem(languageStorageKey);
    if (stored === "zh-CN" || stored === "en") return stored;
  } catch {
    // Language switching still works when browser storage is unavailable.
  }
  return "auto";
}

export function resolveLanguage(preference: LanguagePreference = readLanguagePreference()): SupportedLanguage {
  return preference === "auto"
    ? browserLanguage(typeof navigator === "undefined" ? [] : navigator.languages?.length ? navigator.languages : [navigator.language])
    : preference;
}

function normalizeSupportedLanguage(language: string | undefined): SupportedLanguage | undefined {
  if (!language) return undefined;
  if (/^zh(?:-|$)/i.test(language)) return "zh-CN";
  if (/^en(?:-|$)/i.test(language)) return "en";
  return undefined;
}

export function ensureLocaleLoaded(language: SupportedLanguage): Promise<void> {
  if (i18n.hasResourceBundle(language, "translation")) {
    return Promise.resolve();
  }
  let pending = inflightLocales.get(language);
  if (!pending) {
    pending = localeLoaders[language]()
      .then((bundle) => {
        i18n.addResourceBundle(language, "translation", bundle, true, true);
      })
      .finally(() => {
        inflightLocales.delete(language);
      });
    inflightLocales.set(language, pending);
  }
  return pending;
}

const initialLanguage = resolveLanguage(readLanguagePreference());

void i18n.use(initReactI18next).init({
  resources: {},
  lng: initialLanguage,
  fallbackLng: "zh-CN",
  supportedLngs: ["zh-CN", "en"],
  keySeparator: false,
  nsSeparator: false,
  interpolation: { escapeValue: false },
  react: { useSuspense: false },
  initAsync: false,
});

let changeLanguageSeq = 0;
const originalChangeLanguage = i18n.changeLanguage.bind(i18n);
i18n.changeLanguage = (async (lng?: string, callback?: Parameters<typeof i18n.changeLanguage>[1]) => {
  const seq = ++changeLanguageSeq;
  const target = normalizeSupportedLanguage(lng);
  if (target) {
    await ensureLocaleLoaded(target);
  }
  if (seq !== changeLanguageSeq) {
    return i18n.t;
  }
  return originalChangeLanguage(lng, callback);
}) as typeof i18n.changeLanguage;

function updateDocumentLanguage(language: string) {
  if (typeof document !== "undefined") document.documentElement.lang = language;
}
i18n.on("languageChanged", updateDocumentLanguage);
updateDocumentLanguage(i18n.language);

export async function initI18n(): Promise<SupportedLanguage> {
  const seq = ++changeLanguageSeq;
  const language = resolveLanguage(readLanguagePreference());
  await ensureLocaleLoaded(language);
  if (seq !== changeLanguageSeq) {
    return resolveLanguage(readLanguagePreference());
  }
  await originalChangeLanguage(language);
  updateDocumentLanguage(language);
  return language;
}

export async function setLanguagePreference(preference: LanguagePreference) {
  sessionPreference = preference;
  try {
    localStorage.setItem(languageStorageKey, preference);
  } catch {
    // Keep the selected language for this session even if it cannot be saved.
  }
  await i18n.changeLanguage(resolveLanguage(preference));
}

/** 仅用于测试重置内存中的会话语言偏好，防止跨用例状态泄漏。 */
export function resetLanguagePreference() {
  sessionPreference = undefined;
}

export const t = i18n.t.bind(i18n);
export default i18n;
