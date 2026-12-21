import type { JobKind } from "./api";
import i18n, { t } from "./i18n";
import { toast } from "../components/semi/toast";

// 明文 HTTP（局域网部署的常态）下 navigator.clipboard 是 undefined，
// 直接调用会在事件处理里抛 TypeError。这里逐级降级到 execCommand，
// 返回真实结果交给调用方提示，不再无条件报“已复制”。
export async function writeClipboard(text: string) {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // 权限被拒时继续走 execCommand 兜底
  }
  const previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  let textarea: HTMLTextAreaElement | null = null;
  try {
    textarea = document.createElement("textarea");
    textarea.value = text;
    textarea.readOnly = true;
    textarea.setAttribute("aria-hidden", "true");
    textarea.tabIndex = -1;
    textarea.style.position = "fixed";
    textarea.style.top = "0";
    textarea.style.left = "-9999px";
    textarea.style.opacity = "0";
    // 弹窗打开时挂载到顶层 dialog 内，避免焦点陷阱抢回焦点导致 execCommand("copy") 失败。
    const dialogs = document.querySelectorAll('[role="dialog"], [role="alertdialog"]');
    const mountTarget = dialogs.length > 0 ? dialogs[dialogs.length - 1] : document.body;
    mountTarget.appendChild(textarea);
    textarea.focus({ preventScroll: true });
    textarea.select();
    return document.execCommand("copy");
  } catch {
    return false;
  } finally {
    textarea?.remove();
    if (previousFocus?.isConnected) {
      previousFocus.focus({ preventScroll: true });
    }
  }
}

export async function copyToClipboard(text: string, label = t("路径")) {
  const copied = await writeClipboard(text);
  if (copied) {
    toast.success({
      message: t("复制成功"),
      description: t("已复制{{value0}}到剪贴板", { value0: label }),
    });
  } else {
    toast.warning({
      message: t("复制失败"),
      description: t("当前浏览器环境不支持自动复制，请手动复制{{value0}}", { value0: label }),
    });
  }
  return copied;
}

export function formatIntervalMinutes(minutes: number) {
  if (!Number.isFinite(minutes) || minutes <= 0) {
    return t("未设置");
  }
  if (minutes % 1440 === 0) {
    const days = minutes / 1440;
    return t("每 {{value0}} 天", { value0: days, count: days });
  }
  if (minutes % 60 === 0) {
    const hours = minutes / 60;
    return t("每 {{value0}} 小时", { value0: hours, count: hours });
  }
  return t("每 {{value0}} 分钟", { value0: minutes, count: minutes });
}

// Reuse formatters across table rows and media cards in each language.
const dateTimeOptions: Intl.DateTimeFormatOptions = {
  year: "numeric",
  month: "2-digit",
  day: "2-digit",
  hour: "2-digit",
  minute: "2-digit",
};
const dateTimeFormatters = {
  "zh-CN": new Intl.DateTimeFormat("zh-CN", dateTimeOptions),
  en: new Intl.DateTimeFormat("en", dateTimeOptions),
};

export function formatDateTime(value: string) {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    return value;
  }
  return dateTimeFormatters[i18n.resolvedLanguage === "en" ? "en" : "zh-CN"].format(date);
}

export function clampPercent(value: number) {
  if (!Number.isFinite(value)) {
    return 0;
  }
  return Math.min(100, Math.max(0, Math.round(value * 100)));
}

export function kindLabel(kind: JobKind) {
  const labels: Record<string, string> = {
    tweet_link: t("单条推文"),
    media_url: t("媒体地址"),
    user: t("用户归档"),
    list: t("列表归档"),
    following: t("关注归档"),
    bookmarks: t("书签归档"),
    likes: t("点赞归档"),
    thread: t("长串归档"),
    search: t("搜索归档"),
    failed_retry: t("失败重试"),
    asset_migration: t("storage.migrationJob"),
  };
  return labels[kind] ?? t("未知类型");
}

export function getErrorMessage(error: unknown) {
  if (error instanceof Error) {
    return error.message;
  }
  if (typeof error === "string") {
    return error;
  }
  return t("未知错误");
}

export function notifyError(title: string) {
  return (error: unknown) => {
    toast.error({
      message: title,
      description: getErrorMessage(error),
    });
  };
}
