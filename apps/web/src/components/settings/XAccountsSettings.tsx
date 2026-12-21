import { t, useTranslation } from "../../lib/i18n";
import {
  Gauge,
  LockKeyhole,
  Pencil,
  RefreshCw,
  Star,
  Trash2,
  Unlock,
  Upload,
  Users,
} from "lucide-react";
import React, { useCallback, useEffect, useMemo, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import Button from "@douyinfe/semi-ui/lib/es/button";
import {
  checkAllXAccounts,
  checkXAccount,
  deleteXAccount,
  getProxies,
  getXAccounts,
  importXAccounts,
  proxiesQueryRoot,
  unlockXAccount,
  updateXAccount,
  updateXAccountDailyLimits,
  xAccountsQueryRoot,
  type ProxyView,
  type XAccountImportResult,
  type XAccountDailyLimits,
  type XAccountLock,
  type XAccountPatch,
  type XAccountView,
} from "../../lib/api";
import { formatDateTime, getErrorMessage, notifyError } from "../common/CommonUI";
import { IconButton } from "../semi/button";
import { Alert, Empty } from "../semi/feedback";
import { Field, Input, Select, Switch, Textarea } from "../semi/controls";
import { Modal, Popconfirm, Tooltip } from "../semi/overlays";
import { Tag } from "../semi/data";
import { Table, type TableColumn } from "../semi/table";
import { toast } from "../semi/toast";
import { SettingsSection, SettingsStat } from "./SettingsSection";
import { cn } from "../../lib/cn";
import { proxyDisplayName } from "./ProxySettings";

function accountLabel(account: XAccountView) {
  return account.screenName ? `@${account.screenName}` : account.authToken;
}

function queueLabel(queue: string) {
  if (queue === "*") {
    return t("账号级冷却");
  }
  return queue;
}

/** 剩余时间只用于展示，不参与调度；过期锁每次渲染时过滤，无需等刷新。 */
function formatRemaining(until: string, now: number) {
  const target = new Date(until).getTime();
  if (!Number.isFinite(target) || target <= now) {
    return "";
  }
  const totalSeconds = Math.ceil((target - now) / 1000);
  const minutes = Math.floor(totalSeconds / 60);
  const seconds = totalSeconds % 60;
  if (minutes >= 60) {
    const hours = Math.floor(minutes / 60);
    return t("{{value0}} 小时 {{value1}} 分", { value0: hours, value1: minutes % 60 });
  }
  if (minutes > 0) {
    return t("{{value0}} 分 {{value1}} 秒", { value0: minutes, value1: seconds });
  }
  return t("{{value0}} 秒", { value0: seconds });
}

function activeLocks(locks: XAccountLock[], now: number) {
  return locks.filter((lock) => {
    const until = new Date(lock.until).getTime();
    return Number.isFinite(until) && until > now;
  });
}

const nowSubscribers = new Set<(now: number) => void>();
let nowTimer: number | null = null;

function subscribeNow(listener: (now: number) => void): () => void {
  nowSubscribers.add(listener);
  if (nowTimer === null) {
    nowTimer = window.setInterval(() => {
      const current = Date.now();
      for (const subscriber of nowSubscribers) {
        subscriber(current);
      }
    }, 1_000);
  }
  return () => {
    nowSubscribers.delete(listener);
    if (nowSubscribers.size === 0 && nowTimer !== null) {
      window.clearInterval(nowTimer);
      nowTimer = null;
    }
  };
}

/** 只有存在未过期锁时才需要每秒刷新剩余时间，所有实例共享单个定时器。 */
function useNow(active: boolean) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!active) {
      return;
    }
    setNow(Date.now());
    return subscribeNow(setNow);
  }, [active]);
  return now;
}

const LockCountdown = React.memo(function LockCountdown({ locks }: { locks: XAccountLock[] }) {
  useTranslation();
  const hasLocks = locks.length > 0;
  const now = useNow(hasLocks && activeLocks(locks, Date.now()).length > 0);
  const currentLocks = activeLocks(locks, now);
  if (currentLocks.length === 0) {
    return <span className="text-fg-subtle">—</span>;
  }
  return (
    <div className="flex flex-wrap gap-1">
      {currentLocks.map((lock) => (
        <span
          key={lock.queue}
          className="inline-flex items-center gap-1"
          title={
            lock.reason
              ? `${formatDateTime(lock.until)} · ${lock.reason}`
              : formatDateTime(lock.until)
          }
        >
          <Tag tone="warning" size="sm">
            {queueLabel(lock.queue)}
          </Tag>
          <span className="text-xs tabular-nums text-fg-muted">
            {t("剩余 {{value0}}", { value0: formatRemaining(lock.until, now) })}
          </span>
        </span>
      ))}
    </div>
  );
});

const LockedAccountsStat = React.memo(function LockedAccountsStat({ accounts }: { accounts: XAccountView[] }) {
  useTranslation();
  const hasAnyLock = accounts.some((account) => activeLocks(account.locks, Date.now()).length > 0);
  const now = useNow(hasAnyLock);
  const lockedCount = accounts.filter((account) => activeLocks(account.locks, now).length > 0).length;
  return (
    <SettingsStat
      label={t("受限账号")}
      value={lockedCount}
      tone={lockedCount > 0 ? "warning" : "default"}
    />
  );
});

const AccountUnlockButton = React.memo(function AccountUnlockButton({
  account,
  label,
  loading,
  disabled,
  onUnlock,
}: {
  account: XAccountView;
  label: string;
  loading: boolean;
  disabled: boolean;
  onUnlock: (id: number) => void;
}) {
  useTranslation();
  const hasLocks = account.locks.length > 0 && activeLocks(account.locks, Date.now()).length > 0;
  const now = useNow(hasLocks);
  if (activeLocks(account.locks, now).length === 0) return null;
  return (
    <Tooltip content={t("解锁")}>
      <Button
        theme="borderless"
        type="tertiary"
        icon={<Unlock className="size-4" />}
        aria-label={`${t("解锁")} ${label}`}
        loading={loading}
        disabled={disabled}
        onClick={() => {
          if (loading || disabled) return;
          onUnlock(account.id);
        }}
      />
    </Tooltip>
  );
});

function addPendingId(setter: React.Dispatch<React.SetStateAction<Set<number>>>, id: number) {
  setter((prev) => {
    const next = new Set(prev);
    next.add(id);
    return next;
  });
}

function removePendingId(setter: React.Dispatch<React.SetStateAction<Set<number>>>, id: number) {
  setter((prev) => {
    if (!prev.has(id)) return prev;
    const next = new Set(prev);
    next.delete(id);
    return next;
  });
}

type DailyLimitDraft = Record<keyof XAccountDailyLimits, string>;

function validDailyLimit(value: string, allowInherit: boolean) {
  return (allowInherit && value === "") || (/^\d+$/.test(value) && Number(value) <= 2147483647);
}

function DailyLimitFields({ value, inherit, disabled, onChange }: {
  value: DailyLimitDraft;
  inherit?: XAccountDailyLimits;
  disabled: boolean;
  onChange: (value: DailyLimitDraft) => void;
}) {
  const { t } = useTranslation();
  const fields = [
    { key: "userTweets", label: t("UserTweets 每日请求上限") },
    { key: "http429", label: t("HTTP 429 每日上限") },
  ] as const;
  return (
    <>
      <div className="grid gap-3 sm:grid-cols-2">
        {fields.map(({ key, label }) => (
          <Field key={key} label={label}>
            <Input
              aria-label={label}
              inputMode="numeric"
              value={value[key]}
              placeholder={inherit ? String(inherit[key]) : undefined}
              disabled={disabled}
              aria-invalid={!validDailyLimit(value[key], !!inherit)}
              onChange={(event) => onChange({ ...value, [key]: event.target.value })}
            />
          </Field>
        ))}
      </div>
      <p className="text-xs text-fg-muted">
        {inherit ? t("留空继承全局默认，填 0 表示不限。") : t("按 UTC 午夜重置，填 0 表示不限。429 达到上限后，该账号暂停所有业务 API 请求。")}{" "}
        <span className="font-mono tabular-nums">(0–2147483647)</span>
      </p>
    </>
  );
}

const GlobalDailyLimitsModal = React.memo(function GlobalDailyLimitsModal({
  original,
  pending,
  onClose,
  onSubmit,
}: {
  original: XAccountDailyLimits | null;
  pending: boolean;
  onClose: () => void;
  onSubmit: (patch: Partial<XAccountDailyLimits>) => void;
}) {
  const { t } = useTranslation();
  const [globalLimitsEdit, setGlobalLimitsEdit] = useState<{
    original: XAccountDailyLimits;
    draft: DailyLimitDraft;
  } | null>(null);

  useEffect(() => {
    if (!original) {
      setGlobalLimitsEdit(null);
      return;
    }
    setGlobalLimitsEdit({
      original,
      draft: { userTweets: String(original.userTweets), http429: String(original.http429) },
    });
  }, [original]);

  const canSave = Boolean(
    globalLimitsEdit &&
      !pending &&
      validDailyLimit(globalLimitsEdit.draft.userTweets, false) &&
      validDailyLimit(globalLimitsEdit.draft.http429, false),
  );

  function handleSave() {
    if (!globalLimitsEdit || pending || !canSave) return;
    const { draft, original: base } = globalLimitsEdit;
    const patch: Partial<XAccountDailyLimits> = {};
    if (Number(draft.userTweets) !== base.userTweets) patch.userTweets = Number(draft.userTweets);
    if (Number(draft.http429) !== base.http429) patch.http429 = Number(draft.http429);
    if (Object.keys(patch).length > 0) onSubmit(patch);
    else onClose();
  }

  return (
    <Modal
      open={original !== null}
      onClose={() => { if (!pending) onClose(); }}
      title={t("默认每日预算")}
      footer={
        <>
          <Button
            type="tertiary"
            disabled={pending}
            onClick={() => { if (!pending) onClose(); }}
          >
            {t("取消")}
          </Button>
          <Button
            theme="solid"
            loading={pending}
            disabled={!canSave}
            onClick={handleSave}
          >
            {t("保存")}
          </Button>
        </>
      }
    >
      {globalLimitsEdit && (
        <div className="flex flex-col gap-4">
          <DailyLimitFields
            value={globalLimitsEdit.draft}
            disabled={pending}
            onChange={(draft) =>
              setGlobalLimitsEdit((current) => (current ? { ...current, draft } : null))
            }
          />
        </div>
      )}
    </Modal>
  );
});

const ImportAccountsModal = React.memo(function ImportAccountsModal({
  open,
  pending,
  result,
  onClose,
  onSubmit,
}: {
  open: boolean;
  pending: boolean;
  result: XAccountImportResult | null;
  onClose: () => void;
  onSubmit: (text: string) => void;
}) {
  const { t } = useTranslation();
  const [importText, setImportText] = useState("");
  const importFormats = useMemo(
    () => [
      { example: "auth_token=xxx; ct0=yyy", label: t("Cookie 请求头字符串：一行一个账号") },
      { example: "auth_token ct0 / auth_token,ct0", label: t("两个裸值：auth_token 与 ct0，空格或逗号分隔") },
      { example: '{"auth_token":"xxx","ct0":"yyy"} 或 [{...}]', label: t("JSON 对象或数组") },
      { example: '[{"name":"auth_token","value":"xxx"},{"name":"ct0","value":"yyy"}]', label: t("浏览器扩展导出的 [{name,value}] 数组") },
    ],
    [t],
  );

  useEffect(() => {
    if (!open) {
      setImportText("");
    }
  }, [open]);

  useEffect(() => {
    // 仅在全部导入成功时清空输入框，部分或全部失败时保留内容方便用户修正重试。
    if (result && result.issues.length === 0 && result.created.length > 0) {
      setImportText("");
    }
  }, [result]);

  function handleClose() {
    if (pending) return;
    setImportText("");
    onClose();
  }

  function handleSubmit() {
    const text = importText.trim();
    if (!text || pending) return;
    onSubmit(text);
  }

  return (
    <Modal
      open={open}
      onClose={handleClose}
      title={t("导入 X 账号")}
      footer={
        <>
          <Button
            type="tertiary"
            disabled={pending}
            onClick={handleClose}
          >
            {t("关闭")}
          </Button>
          <Button
            theme="solid"
            loading={pending}
            disabled={!importText.trim() || pending}
            onClick={handleSubmit}
          >
            {t("导入")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <p className="text-sm text-fg-body">
          {t("需要登录 x.com 后从浏览器复制 Cookie。支持以下 4 种格式：")}
        </p>
        <ul className="m-0 flex list-none flex-col gap-1 rounded-card border border-line bg-surface-muted p-3 text-xs sm:grid sm:grid-cols-2">
          {importFormats.map((format) => (
            <li key={format.label} className="flex min-w-0 flex-col gap-0.5">
              <span>{format.label}</span>
              <code className="break-all text-fg-muted">{format.example}</code>
            </li>
          ))}
        </ul>
        <Field label={t("账号导入内容")}>
          <Textarea
            rows={7}
            value={importText}
            aria-label={t("账号导入内容")}
            placeholder={'auth_token=xxx; ct0=yyy\n{"auth_token":"xxx","ct0":"yyy"}'}
            className="font-mono text-xs"
            spellCheck={false}
            autoComplete="off"
            disabled={pending}
            onChange={(event) => setImportText(event.target.value)}
          />
        </Field>
        {result && (
          <div className="flex flex-col gap-2" role="status">
            <Alert
              type={result.created.length > 0 ? "success" : "warning"}
              message={t("已导入 {{value0}} 个账号", { value0: result.created.length })}
              description={
                result.created.length > 0
                  ? result.created.map(accountLabel).join("、")
                  : undefined
              }
            />
            {result.issues.length > 0 && (
              <div className="flex flex-col gap-1">
                <p className="m-0 text-xs font-semibold text-fg-body">
                  {t("以下 {{value0}} 个条目未导入：", { value0: result.issues.length })}
                </p>
                <ul className="m-0 mt-1.5 flex list-none flex-col gap-1 p-0">
                  {result.issues.map((issue) => (
                    <li key={`${issue.index}-${issue.reason}`} className="flex flex-wrap gap-1.5 break-all">
                      <span className="font-semibold">
                        {t("第 {{value0}} 条", { value0: issue.index + 1 })}
                      </span>
                      <span>{issue.reason}</span>
                    </li>
                  ))}
                </ul>
              </div>
            )}
          </div>
        )}
      </div>
    </Modal>
  );
});

const EditAccountModal = React.memo(function EditAccountModal({
  account,
  dailyLimits,
  apiProxies,
  proxyById,
  pending,
  checkAllPending,
  onClose,
  onSubmit,
}: {
  account: XAccountView | null;
  dailyLimits?: XAccountDailyLimits;
  apiProxies: ProxyView[];
  proxyById: Map<number, ProxyView>;
  pending: boolean;
  checkAllPending: boolean;
  onClose: () => void;
  onSubmit: (id: number, patch: XAccountPatch) => void;
}) {
  const { t } = useTranslation();
  const [editUserAgent, setEditUserAgent] = useState("");
  const [editProxyId, setEditProxyId] = useState<number | null>(null);
  const [editCookie, setEditCookie] = useState("");
  const [accountLimitsEdit, setAccountLimitsEdit] = useState<DailyLimitDraft>({
    userTweets: "",
    http429: "",
  });

  useEffect(() => {
    if (!account) {
      setEditUserAgent("");
      setEditProxyId(null);
      setEditCookie("");
      setAccountLimitsEdit({ userTweets: "", http429: "" });
      return;
    }
    setEditUserAgent(account.userAgent);
    setEditProxyId(account.proxyId ?? 0);
    setEditCookie("");
    setAccountLimitsEdit({
      userTweets: account.dailyUserTweetsLimit >= 0 ? String(account.dailyUserTweetsLimit) : "",
      http429: account.daily429Limit >= 0 ? String(account.daily429Limit) : "",
    });
  }, [account]);

  const editProxyOptions = useMemo(() => {
    const options = [
      { value: "0", label: t("使用全局默认代理") },
      ...apiProxies.map((proxy) => ({
        value: String(proxy.id),
        label: `${proxyDisplayName(proxy)} · ${proxy.url}${proxy.isDefault ? ` (${t("全局默认")})` : ""}${proxy.overLimit ? ` (${t("已超限")})` : ""}`,
      })),
    ];
    const currentId = account?.proxyId ?? 0;
    if (
      currentId !== 0 &&
      !apiProxies.some((proxy) => proxy.id === currentId)
    ) {
      const bound = proxyById.get(currentId);
      const label = bound
        ? `${proxyDisplayName(bound)} · ${bound.url}`
        : account?.proxy
          ? `${t("当前绑定代理")} · ${account.proxy}`
          : t("当前绑定代理 (#{{value0}})", { value0: currentId });
      options.push({ value: String(currentId), label });
    }
    return options;
  }, [apiProxies, account, proxyById, t]);

  function handleClose() {
    if (pending) return;
    setEditUserAgent("");
    setEditProxyId(null);
    setEditCookie("");
    onClose();
  }

  function handleSubmit() {
    if (!account || pending || checkAllPending) return;
    const patch: XAccountPatch = {};
    if (editUserAgent.trim() !== account.userAgent) {
      patch.userAgent = editUserAgent.trim();
    }
    const nextProxyId = editProxyId ?? account.proxyId ?? 0;
    if (nextProxyId !== (account.proxyId ?? 0)) {
      patch.proxyId = nextProxyId;
    }
    if (account.source !== "env" && editCookie.trim()) {
      patch.cookie = editCookie.trim();
    }
    if (dailyLimits) {
      const nextUserTweetsLimit =
        accountLimitsEdit.userTweets === "" ? -1 : Number(accountLimitsEdit.userTweets);
      const next429Limit =
        accountLimitsEdit.http429 === "" ? -1 : Number(accountLimitsEdit.http429);
      if (nextUserTweetsLimit !== account.dailyUserTweetsLimit) {
        patch.dailyUserTweetsLimit = nextUserTweetsLimit;
      }
      if (next429Limit !== account.daily429Limit) {
        patch.daily429Limit = next429Limit;
      }
    }
    if (Object.keys(patch).length === 0) {
      handleClose();
      return;
    }
    onSubmit(account.id, patch);
  }

  return (
    <Modal
      open={account !== null}
      onClose={handleClose}
      title={t("编辑账号")}
      description={account ? accountLabel(account) : undefined}
      footer={
        <>
          <Button
            type="tertiary"
            disabled={pending}
            onClick={handleClose}
          >
            {t("取消")}
          </Button>
          <Button
            theme="solid"
            loading={pending}
            disabled={
              pending ||
              checkAllPending ||
              !validDailyLimit(accountLimitsEdit.userTweets, true) ||
              !validDailyLimit(accountLimitsEdit.http429, true)
            }
            onClick={handleSubmit}
          >
            {t("保存")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <Field label={t("User-Agent（留空使用全局默认）")}>
          <Input
            value={editUserAgent}
            aria-label={t("User-Agent")}
            disabled={pending}
            onChange={(event) => setEditUserAgent(event.target.value)}
          />
        </Field>
        <Field label={t("代理")}>
          <Select
            ariaLabel={t("代理")}
            value={String(editProxyId ?? account?.proxyId ?? 0)}
            options={editProxyOptions}
            disabled={pending}
            onChange={(value) => setEditProxyId(Number(value))}
          />
          <p className="mt-1 text-xs text-fg-muted">
            {t("仅列出用途包含 API 获取的代理。")}
          </p>
        </Field>
        {dailyLimits && (
          <DailyLimitFields
            value={accountLimitsEdit}
            inherit={dailyLimits}
            disabled={pending}
            onChange={setAccountLimitsEdit}
          />
        )}
        {account?.source === "env" ? (
          <Alert
            type="info"
            message={t("环境变量账号的 Cookie 由环境变量提供，不能在这里替换。")}
          />
        ) : (
          <Field label={t("替换 Cookie（留空则不修改）")}>
            <Textarea
              rows={4}
              value={editCookie}
              aria-label={t("替换 Cookie")}
              placeholder={"auth_token=xxx; ct0=yyy"}
              className="font-mono text-xs"
              spellCheck={false}
              autoComplete="off"
              disabled={pending}
              onChange={(event) => setEditCookie(event.target.value)}
            />
          </Field>
        )}
      </div>
    </Modal>
  );
});

export const XAccountsSettings = React.memo(function XAccountsSettings() {
  const { t, i18n } = useTranslation();
  const queryClient = useQueryClient();
  const [importOpen, setImportOpen] = useState(false);
  const [importResult, setImportResult] = useState<XAccountImportResult | null>(null);
  const [editing, setEditing] = useState<XAccountView | null>(null);
  const [globalLimitsOriginal, setGlobalLimitsOriginal] = useState<XAccountDailyLimits | null>(null);
  const [checkingIds, setCheckingIds] = useState<Set<number>>(() => new Set());
  const [updatingIds, setUpdatingIds] = useState<Set<number>>(() => new Set());
  const [togglingIds, setTogglingIds] = useState<Set<number>>(() => new Set());
  const [unlockingIds, setUnlockingIds] = useState<Set<number>>(() => new Set());
  const [deletingIds, setDeletingIds] = useState<Set<number>>(() => new Set());

  const query = useQuery({
    queryKey: xAccountsQueryRoot,
    queryFn: ({ signal }) => getXAccounts(signal),
    refetchInterval: 30_000,
  });
  const proxiesQuery = useQuery({
    queryKey: proxiesQueryRoot,
    queryFn: ({ signal }) => getProxies(signal),
    retry: false,
  });
  const accounts = query.data?.accounts ?? [];
  const scraping = query.data?.scraper;
  const dailyLimits = query.data?.dailyLimits;
  const proxies = proxiesQuery.data?.proxies ?? [];
  const apiProxies = useMemo(() => proxies.filter((proxy) => proxy.api), [proxies]);
  const proxyById = useMemo(() => new Map(proxies.map((proxy) => [proxy.id, proxy])), [proxies]);

  const refresh = () => queryClient.invalidateQueries({ queryKey: xAccountsQueryRoot });

  const updateDailyLimits = useMutation({
    mutationFn: updateXAccountDailyLimits,
    onSuccess: (limits) => {
      queryClient.setQueryData<typeof query.data>(xAccountsQueryRoot, (current) => current && { ...current, dailyLimits: limits });
      setGlobalLimitsOriginal(null);
      void refresh();
    },
    onError: notifyError(t("保存每日预算失败")),
  });

  const importMutation = useMutation({
    mutationFn: importXAccounts,
    onSuccess: (result) => {
      setImportResult(result);
      void refresh();
      void queryClient.invalidateQueries({ queryKey: proxiesQueryRoot });
    },
    onError: notifyError(t("导入账号失败")),
  });

  const checkOne = useMutation({
    mutationFn: checkXAccount,
    onMutate: (id) => addPendingId(setCheckingIds, id),
    onSettled: (_data, _error, id) => removePendingId(setCheckingIds, id),
    onSuccess: (result) => {
      if (result.ok) {
        toast.success({
          message: t("账号检测通过"),
          description: result.screenName ? `@${result.screenName}` : undefined,
        });
      } else {
        toast.warning({
          message: t("账号检测未通过"),
          description: result.error ?? result.account.errorMsg,
        });
      }
      void refresh();
    },
    onError: notifyError(t("账号检测失败")),
  });

  const checkAll = useMutation({
    mutationFn: checkAllXAccounts,
    onSuccess: (result) => {
      const failed = result.results.filter((item) => !item.ok).length;
      const description = t("成功 {{value0}} 个，失败 {{value1}} 个", {
        value0: result.results.length - failed,
        value1: failed,
      });
      if (failed > 0) {
        toast.warning({ message: t("全部检测完成，部分账号异常"), description });
      } else {
        toast.success({ message: t("全部检测完成"), description });
      }
      void refresh();
    },
    onError: notifyError(t("全部检测失败")),
  });

  const updateRow = useMutation({
    mutationFn: ({ id, patch }: { id: number; patch: XAccountPatch }) =>
      updateXAccount(id, patch),
    onMutate: ({ id, patch }) => {
      addPendingId(setUpdatingIds, id);
      if (patch.active !== undefined) {
        addPendingId(setTogglingIds, id);
      }
    },
    onSettled: (_data, _error, { id, patch }) => {
      removePendingId(setUpdatingIds, id);
      if (patch.active !== undefined) {
        removePendingId(setTogglingIds, id);
      }
    },
    onSuccess: () => void refresh(),
    onError: notifyError(t("更新账号失败")),
  });

  const editMutation = useMutation({
    mutationFn: ({ id, patch }: { id: number; patch: XAccountPatch }) =>
      updateXAccount(id, patch),
    onSuccess: (_data, variables) => {
      setEditing(null);
      toast.success({ message: t("账号已更新") });
      void refresh();
      if (variables.patch.proxyId !== undefined) {
        void queryClient.invalidateQueries({ queryKey: proxiesQueryRoot });
      }
    },
    onError: notifyError(t("更新账号失败")),
  });

  const remove = useMutation({
    mutationFn: deleteXAccount,
    onMutate: (id) => addPendingId(setDeletingIds, id),
    onSettled: (_data, _error, id) => removePendingId(setDeletingIds, id),
    onSuccess: () => {
      toast.success({ message: t("账号已删除") });
      void refresh();
      void queryClient.invalidateQueries({ queryKey: proxiesQueryRoot });
    },
    onError: notifyError(t("删除账号失败")),
  });

  const unlock = useMutation({
    mutationFn: unlockXAccount,
    onMutate: (id) => addPendingId(setUnlockingIds, id),
    onSettled: (_data, _error, id) => removePendingId(setUnlockingIds, id),
    onSuccess: () => {
      toast.success({ message: t("账号已解锁") });
      void refresh();
    },
    onError: notifyError(t("解锁账号失败")),
  });

  const anyRowBusy =
    checkingIds.size > 0 ||
    updatingIds.size > 0 ||
    unlockingIds.size > 0 ||
    deletingIds.size > 0 ||
    editMutation.isPending;

  const openImport = useCallback(() => {
    setImportResult(null);
    setImportOpen(true);
  }, []);

  const closeImport = useCallback(() => {
    if (importMutation.isPending) {
      return;
    }
    setImportOpen(false);
    setImportResult(null);
  }, [importMutation.isPending]);

  const submitImport = useCallback((text: string) => {
    if (!text || importMutation.isPending) {
      return;
    }
    importMutation.mutate(text);
  }, [importMutation.isPending, importMutation.mutate]);

  const checkAllPending = checkAll.isPending;
  const editPending = editMutation.isPending;
  const editingId = editing?.id;

  const openEdit = useCallback((account: XAccountView) => {
    if (checkAllPending) {
      return;
    }
    setEditing(account);
  }, [checkAllPending]);

  const closeEdit = useCallback(() => {
    if (editMutation.isPending) {
      return;
    }
    setEditing(null);
  }, [editMutation.isPending]);

  const submitEdit = useCallback((id: number, patch: XAccountPatch) => {
    if (editMutation.isPending || checkAll.isPending) {
      return;
    }
    editMutation.mutate({ id, patch });
  }, [editMutation.isPending, editMutation.mutate, checkAll.isPending]);

  const submitGlobalLimits = useCallback((patch: Partial<XAccountDailyLimits>) => {
    if (updateDailyLimits.isPending) return;
    updateDailyLimits.mutate(patch);
  }, [updateDailyLimits.isPending, updateDailyLimits.mutate]);

  const handleCheckOne = useCallback((id: number) => {
    if (checkingIds.has(id) || checkAllPending) return;
    checkOne.mutate(id);
  }, [checkingIds, checkAllPending, checkOne.mutate]);
  const handleUpdateRow = useCallback((id: number, patch: XAccountPatch) => {
    if (updatingIds.has(id) || checkAllPending) return;
    updateRow.mutate({ id, patch });
  }, [updatingIds, checkAllPending, updateRow.mutate]);
  const handleUnlock = useCallback((id: number) => {
    if (unlockingIds.has(id) || checkAllPending) return;
    unlock.mutate(id);
  }, [unlockingIds, checkAllPending, unlock.mutate]);
  const handleRemove = useCallback((id: number) => {
    if (deletingIds.has(id) || checkAllPending) return;
    remove.mutate(id);
  }, [checkAllPending, deletingIds, remove.mutate]);
  const accountRowKey = useCallback((account: XAccountView) => account.id, []);
  const renderExpandedAccount = useCallback((account: XAccountView) => (
    <div className="flex flex-col gap-2 py-0.5">
      <h3 className="m-0 text-xs font-semibold tracking-wide text-fg-muted">{t("今日请求明细")}</h3>
      {account.requestsByQueue.length > 0 ? (
        <ul className="m-0 grid list-none gap-1.5 p-0 sm:grid-cols-2 lg:grid-cols-3">
          {account.requestsByQueue.map((item) => (
            <li
              key={item.queue}
              className="flex flex-wrap items-center justify-between gap-2 rounded-sm border border-line bg-surface px-2.5 py-1.5"
            >
              <span className="font-mono text-xs font-medium text-fg">{queueLabel(item.queue)}</span>
              <span className="font-mono text-xs tabular-nums text-fg-muted">{t("{{value0}} 次尝试 · {{value1}} 次成功 · {{value2}} 次 429", {
                value0: item.attempts, value1: item.requests, value2: item.http429,
              })}</span>
            </li>
          ))}
        </ul>
      ) : (
        <p className="m-0 text-xs text-fg-muted">{t("今天还没有请求")}</p>
      )}
    </div>
  ), [t]);

  const columns = useMemo<TableColumn<XAccountView>[]>(() => [
    {
      key: "account",
      title: t("账号"),
      width: 170,
      render: (account) => (
        <div className="flex min-w-0 flex-col gap-0.5">
          {account.screenName ? (
            <span className="truncate text-sm font-semibold text-fg" title={`@${account.screenName}`}>@{account.screenName}</span>
          ) : (
            <code className="truncate font-mono text-xs text-fg" title={account.authToken}>{account.authToken}</code>
          )}
          <span className="font-mono text-xs tabular-nums text-fg-subtle">#{account.id}</span>
        </div>
      ),
    },
    {
      key: "proxy",
      title: t("代理"),
      width: 140,
      render: (account) => {
        if (!account.proxyId) {
          return <Tag tone="neutral" size="sm">{t("全局默认")}</Tag>;
        }
        const bound = proxyById.get(account.proxyId);
        if (bound) {
          return (
            <span className="text-xs" title={bound.url}>
              {proxyDisplayName(bound)}
            </span>
          );
        }
        if (account.proxy) {
          return <span className="text-xs" title={account.proxy}>{account.proxy}</span>;
        }
        return <span className="text-xs text-fg-subtle">#{account.proxyId}</span>;
      },
    },
    {
      key: "primary",
      title: t("主账号"),
      width: 76,
      align: "center",
      render: (account) =>
        account.isPrimary ? (
          <Tag tone="brand" size="sm" icon={<Star className="size-3" />}>
            {t("主账号")}
          </Tag>
        ) : (
          <span className="text-fg-subtle">—</span>
        ),
    },
    {
      key: "source",
      title: t("来源"),
      width: 110,
      render: (account) =>
        account.source === "env" ? (
          <Tooltip content={t("环境变量账号为只读，不能删除或替换 Cookie")}>
            <span tabIndex={0}>
              <Tag tone="neutral" size="sm" icon={<LockKeyhole className="size-3" />}>
                {t("环境变量 · 只读")}
              </Tag>
            </span>
          </Tooltip>
        ) : (
          <Tag tone="info" size="sm">
            {t("本地导入")}
          </Tag>
        ),
    },
    {
      key: "status",
      title: t("状态"),
      width: 120,
      render: (account) => (
        <div className="flex flex-col items-start gap-1">
          <Tag tone={account.active ? "success" : "danger"} size="sm">
            {account.active ? t("启用") : t("停用")}
          </Tag>
          {account.errorMsg && <p className="m-0 break-all text-xs text-danger">{account.errorMsg}</p>}
        </div>
      ),
    },
    {
      key: "locks",
      title: t("当前锁"),
      width: 170,
      render: (account) => <LockCountdown locks={account.locks} />,
    },
    {
      key: "requests",
      title: t("今日请求数"),
      width: 112,
      align: "right",
      render: (account) => {
        const userTweetsLimit = account.dailyUserTweetsLimit >= 0 ? account.dailyUserTweetsLimit : dailyLimits?.userTweets;
        const http429Limit = account.daily429Limit >= 0 ? account.daily429Limit : dailyLimits?.http429;
        return (
          <div className="tabular-nums">
            <span className="text-sm font-semibold text-fg">{account.requestsToday}</span>
            {dailyLimits && (
              <div className="mt-0.5 space-y-0.5 whitespace-nowrap font-mono text-[11px] text-fg-muted">
                <p className={cn("m-0", userTweetsLimit && account.userTweetsAttemptsToday >= userTweetsLimit && "font-semibold text-warning")}
                  title={userTweetsLimit && account.userTweetsAttemptsToday >= userTweetsLimit ? t("每日预算已用尽") : undefined}>
                  UserTweets {account.userTweetsAttemptsToday}{userTweetsLimit ? ` / ${userTweetsLimit}` : ""}
                </p>
                <p className={cn("m-0", http429Limit && account.http429Today >= http429Limit && "font-semibold text-warning")}
                  title={http429Limit && account.http429Today >= http429Limit ? t("每日预算已用尽") : undefined}>
                  HTTP 429 {account.http429Today}{http429Limit ? ` / ${http429Limit}` : ""}
                </p>
              </div>
            )}
          </div>
        );
      },
    },
    {
      key: "lastUsed",
      title: t("最后使用时间"),
      width: 130,
      render: (account) =>
        account.lastUsed ? (
          <span className="text-xs tabular-nums text-fg-muted">{formatDateTime(account.lastUsed)}</span>
        ) : (
          <span className="text-xs text-fg-subtle">{t("从未使用")}</span>
        ),
    },
    {
      key: "actions",
      title: t("操作"),
      width: 200,
      render: (account) => {
        const label = accountLabel(account);
        const isEnv = account.source === "env";
        const rowChecking = checkingIds.has(account.id);
        const rowUpdating = updatingIds.has(account.id) || (editPending && editingId === account.id);
        const rowToggling = togglingIds.has(account.id);
        const rowUnlocking = unlockingIds.has(account.id);
        const rowDeleting = deletingIds.has(account.id);
        const busy = rowUpdating || rowDeleting || checkAllPending;
        return (
          <div className="flex flex-wrap items-center gap-1">
            <Tooltip content={t("检测")}>
              <Button
                theme="borderless"
                type="tertiary"
                icon={<RefreshCw className={cn("size-4", rowChecking && "animate-spin")} />}
                aria-label={`${t("检测")} ${label}`}
                loading={rowChecking}
                disabled={rowChecking || busy}
                onClick={() => handleCheckOne(account.id)}
              />
            </Tooltip>
            <Tooltip content={account.active ? t("停用") : t("启用")}>
              <span>
                <Switch
                  checked={account.active}
                  loading={rowToggling}
                  disabled={busy || rowChecking}
                  ariaLabel={`${t("启用状态")} ${label}`}
                  onChange={(checked) => handleUpdateRow(account.id, { active: checked })}
                />
              </span>
            </Tooltip>
            <Tooltip content={account.isPrimary ? t("已是主账号") : t("设为主账号")}>
              <Button
                theme="borderless"
                type="tertiary"
                icon={<Star className={cn("size-4", account.isPrimary && "fill-current")} />}
                aria-label={`${t("设为主账号")} ${label}`}
                disabled={account.isPrimary || busy || rowChecking}
                onClick={() => handleUpdateRow(account.id, { isPrimary: true })}
              />
            </Tooltip>
            <Tooltip content={t("编辑")}>
              <Button
                theme="borderless"
                type="tertiary"
                icon={<Pencil className="size-4" />}
                aria-label={`${t("编辑")} ${label}`}
                disabled={busy || rowChecking}
                onClick={() => openEdit(account)}
              />
            </Tooltip>
            <AccountUnlockButton
              account={account}
              label={label}
              loading={rowUnlocking}
              disabled={rowUnlocking || rowUpdating || rowChecking || rowDeleting || checkAllPending}
              onUnlock={handleUnlock}
            />
            {isEnv ? (
              <Tooltip content={t("环境变量账号为只读，不能删除")}>
                <span tabIndex={0}>
                  <Button
                    theme="borderless"
                    type="danger"
                    icon={<Trash2 className="size-4" />}
                    aria-label={`${t("删除")} ${label}`}
                    title={t("环境变量账号为只读，不能删除")}
                    disabled
                  />
                </span>
              </Tooltip>
            ) : (
              <Popconfirm
                title={t("删除账号？")}
                description={t("将同时删除该账号的 Cookie、锁和请求统计。")}
                okText={t("删除")}
                cancelText={t("取消")}
                danger
                disabled={busy || rowChecking || rowUnlocking}
                onConfirm={() => handleRemove(account.id)}
              >
                <IconButton
                  theme="borderless"
                  type="danger"
                  icon={<Trash2 className="size-4" />}
                  aria-label={`${t("删除")} ${label}`}
                  loading={rowDeleting}
                  disabled={busy || rowChecking || rowUnlocking}
                />
              </Popconfirm>
            )}
          </div>
        );
      },
    },
  ], [
    checkAllPending,
    checkingIds,
    dailyLimits,
    deletingIds,
    editPending,
    editingId,
    handleCheckOne,
    handleRemove,
    handleUnlock,
    handleUpdateRow,
    i18n.resolvedLanguage,
    openEdit,
    proxyById,
    t,
    togglingIds,
    unlockingIds,
    updatingIds,
  ]);

  return (
    <SettingsSection
      id="settings-x-accounts"
      icon={<Users size={16} className="shrink-0" aria-hidden="true" />}
      title={t("X 账号池")}
      titleExtra={
        <Tooltip content={t("当前后端生效的爬虫实现，由 OPEN_XDOWNLOAD_SCRAPER 决定")}>
          <span tabIndex={0}>
            <Tag tone={scraping === "xscrape" ? "brand" : "neutral"} size="sm">
              {scraping ?? t("未知")}
            </Tag>
          </span>
        </Tooltip>
      }
      description={t("账号只通过导入 Cookie 添加，用于在多个账号间轮换以降低限流概率。")}
      actions={
        <div className="flex flex-wrap items-center gap-2">
          {dailyLimits && (
            <Button type="tertiary" icon={<Gauge size={16} />} onClick={() => setGlobalLimitsOriginal(dailyLimits)}>
              {t("默认每日预算")}
            </Button>
          )}
          <Button
            type="tertiary"
            icon={<RefreshCw className={cn("size-4", checkAll.isPending && "animate-spin")} />}
            loading={checkAll.isPending}
            disabled={checkAll.isPending || anyRowBusy || accounts.length === 0}
            onClick={() => {
              if (!checkAll.isPending && !anyRowBusy) checkAll.mutate();
            }}
          >
            {t("全部检测")}
          </Button>
          <Button
            theme="solid"
            icon={<Upload className="size-4" />}
            onClick={openImport}
          >
            {t("导入账号")}
          </Button>
        </div>
      }
    >
      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <SettingsStat label={t("全部账号")} value={accounts.length} />
        <SettingsStat
          label={t("已启用")}
          value={accounts.filter(account => account.active).length}
          tone={accounts.some(account => account.active) ? "success" : "default"}
        />
        <LockedAccountsStat accounts={accounts} />
        <SettingsStat
          label={t("异常账号")}
          value={accounts.filter(account => account.errorMsg).length}
          tone={accounts.some(account => account.errorMsg) ? "danger" : "default"}
        />
      </div>

      {query.isError ? (
        <Alert
          type="error"
          message={t("加载账号列表失败")}
          description={getErrorMessage(query.error)}
          action={<Button type="tertiary" onClick={() => void query.refetch()}>{t("重试")}</Button>}
        />
      ) : (
        <Table<XAccountView>
          columns={columns}
          data={accounts}
          rowKey={accountRowKey}
          loading={query.isLoading}
          minWidth={1196}
          className="rounded-card border border-line bg-surface"
          emptyText={
            <Empty
              description={
                <div className="flex flex-col items-center gap-2">
                  <p className="m-0">{t("还没有 X 账号。导入第一个账号后即可开始下载。")}</p>
                  <Button theme="solid" icon={<Upload className="size-4" />} onClick={openImport}>
                    {t("导入第一个账号")}
                  </Button>
                </div>
              }
            />
          }
          expandedRowRender={renderExpandedAccount}
        />
      )}

      <GlobalDailyLimitsModal
        original={globalLimitsOriginal}
        pending={updateDailyLimits.isPending}
        onClose={() => setGlobalLimitsOriginal(null)}
        onSubmit={submitGlobalLimits}
      />

      <ImportAccountsModal
        open={importOpen}
        pending={importMutation.isPending}
        result={importResult}
        onClose={closeImport}
        onSubmit={submitImport}
      />

      <EditAccountModal
        account={editing}
        dailyLimits={dailyLimits}
        apiProxies={apiProxies}
        proxyById={proxyById}
        pending={editMutation.isPending}
        checkAllPending={checkAll.isPending}
        onClose={closeEdit}
        onSubmit={submitEdit}
      />
    </SettingsSection>
  );
});
