import { t, useTranslation } from "../../lib/i18n";
import { useQueryClient } from "@tanstack/react-query";
import { AlertCircle, Info, Lock, LogIn, Monitor, Moon, RefreshCw, Sun, User, UserPlus } from "lucide-react";
import React, { createContext, useCallback, useEffect, useRef, useState } from "react";
import { ApiError, getLoginSession, loginAccount, type LoginSession } from "../../lib/api";
import { noteSessionChange, sessionChangedKey, sessionInvalidatedEvent } from "../../lib/session";
import { readThemePreference, setThemePreference, subscribeTheme, type ThemePreference } from "../../lib/theme";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import Tooltip from "@douyinfe/semi-ui/lib/es/tooltip";
import { Field, Input, PasswordInput } from "../semi/field";
import { Spinner } from "../semi/feedback";

export const AccountContext = createContext("");

const FOCUS_CHECK_COOLDOWN_MS = 10_000;

export function AuthGate({ children, initialSession = null }: { children: React.ReactNode; initialSession?: LoginSession | null }) {
  useTranslation();
  const queryClient = useQueryClient();
  const [session, setSession] = useState<LoginSession | null>(initialSession);
  const initialAuthenticatedRef = useRef(Boolean(initialSession?.authenticated));
  const sessionRef = useRef<LoginSession | null>(session);
  sessionRef.current = session;
  const [loadError, setLoadError] = useState("");
  const [notice, setNotice] = useState("");
  const [themePref, setThemePref] = useState<ThemePreference>(() => readThemePreference());
  const sessionCheck = useRef(0);
  const lastFocusCheckRef = useRef(0);
  const checkAbortRef = useRef<AbortController | null>(null);

  useEffect(() => subscribeTheme(setThemePref), []);

  const cycleTheme = () => {
    const order: ThemePreference[] = ["system", "light", "dark"];
    const next = order[(order.indexOf(themePref) + 1) % order.length];
    setThemePreference(next);
  };
  const themeLabel = themePref === "dark" ? t("深色模式") : themePref === "light" ? t("浅色模式") : t("跟随系统");
  const themeIcon = themePref === "dark" ? <Moon className="size-4" /> : themePref === "light" ? <Sun className="size-4" /> : <Monitor className="size-4" />;

  const checkSession = useCallback(async () => {
    checkAbortRef.current?.abort();
    const controller = new AbortController();
    checkAbortRef.current = controller;
    const check = ++sessionCheck.current;
    setLoadError("");
    try {
      const current = await getLoginSession(controller.signal);
      if (check !== sessionCheck.current || controller.signal.aborted) return;
      if (!current.authenticated) {
        queryClient.clear();
        if (sessionRef.current?.authenticated) {
          setNotice(t("登录已失效，请重新登录"));
        }
      } else {
        setNotice("");
      }
      setSession((prev) =>
        prev &&
        prev.configured === current.configured &&
        prev.authenticated === current.authenticated &&
        (prev.username ?? "") === (current.username ?? "")
          ? prev
          : current,
      );
    } catch (error) {
      if (check !== sessionCheck.current || controller.signal.aborted) return;
      if (!sessionRef.current) {
        const message =
          (error instanceof Error || error instanceof DOMException) && error.message
            ? error.message
            : t("无法连接服务器");
        setLoadError(message);
      }
    } finally {
      if (checkAbortRef.current === controller) {
        checkAbortRef.current = null;
      }
    }
  }, [queryClient]);

  useEffect(() => {
    if (!initialAuthenticatedRef.current) {
      void checkSession();
    }
    const invalidated = (event: Event) => {
      const detail = (event as CustomEvent<{ intentional?: boolean; silent?: boolean }> | undefined)?.detail;
      const intentional = Boolean(detail?.intentional || detail?.silent);
      checkAbortRef.current?.abort();
      checkAbortRef.current = null;
      sessionCheck.current += 1;
      queryClient.clear();
      setSession({ configured: true, authenticated: false });
      setLoadError("");
      setNotice(intentional ? "" : t("登录已失效，请重新登录"));
    };
    const storageChanged = (event: StorageEvent) => {
      if (event.key === sessionChangedKey) {
        noteSessionChange(false);
        void checkSession();
      }
    };
    window.addEventListener(sessionInvalidatedEvent, invalidated);
    window.addEventListener("storage", storageChanged);
    return () => {
      checkAbortRef.current?.abort();
      checkAbortRef.current = null;
      sessionCheck.current += 1;
      window.removeEventListener(sessionInvalidatedEvent, invalidated);
      window.removeEventListener("storage", storageChanged);
    };
  }, [checkSession, queryClient]);

  useEffect(() => {
    if (!session?.authenticated) return;
    const handleFocus = () => {
      const now = Date.now();
      if (now - lastFocusCheckRef.current < FOCUS_CHECK_COOLDOWN_MS) return;
      lastFocusCheckRef.current = now;
      void checkSession();
    };
    window.addEventListener("focus", handleFocus);
    return () => {
      window.removeEventListener("focus", handleFocus);
    };
  }, [checkSession, session?.authenticated]);

  if (session?.authenticated) {
    return <AccountContext.Provider value={session.username ?? ""}>{children}</AccountContext.Provider>;
  }

  return (
    <main className="auth-page flex min-h-dvh flex-col items-center justify-center bg-canvas px-4 py-10">
      <div className="fixed top-4 right-4 z-10">
        <Tooltip content={`${t("切换外观")}: ${themeLabel}`}>
          <Button
            theme="borderless"
            type="tertiary"
            icon={themeIcon}
            onClick={cycleTheme}
            aria-label={`${t("切换外观")}: ${themeLabel}`}
          />
        </Tooltip>
      </div>

      <div className="flex w-full max-w-[26rem] flex-col items-center gap-4">
        <Card className="auth-card w-full max-w-[26rem]" bodyStyle={{ padding: "28px 26px" }}>
          <div className="mb-6 flex items-center gap-3.5 border-b border-line pb-5">
            <div className="auth-brand-icon">
              <img src="/icon.svg" alt="" className="size-7 shrink-0 rounded-[6px]" />
            </div>
            <div className="min-w-0">
              <span className="block min-w-0 break-words text-xl font-semibold leading-7 tracking-[-0.015em] text-fg">
                open-Xdownload
              </span>
              <p className="mt-0.5 text-xs text-fg-muted">{t("推文多媒体归档工作台")}</p>
            </div>
          </div>
          {loadError ? (
            <div className="space-y-4">
              <div role="alert" className="flex items-start gap-2.5 rounded-card border border-danger/25 bg-danger-soft/60 px-3.5 py-3 text-sm text-danger-strong">
                <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
                <p className="min-w-0 break-words">{loadError}</p>
              </div>
              <Button type="tertiary" block icon={<RefreshCw className="size-4" />} onClick={() => void checkSession()}>
                {t("重试")}
              </Button>
            </div>
          ) : session ? (
            <LoginForm
              setup={!session.configured}
              notice={notice}
              onConfigured={() => setSession({ configured: true, authenticated: false })}
              onLogin={(username) => {
                sessionCheck.current += 1;
                noteSessionChange();
                queryClient.clear();
                setNotice("");
                setSession({ configured: true, authenticated: true, username });
              }}
            />
          ) : (
            <div role="status" aria-label={t("正在检查登录状态")} className="flex flex-col items-center justify-center gap-3 py-8">
              <Spinner className="size-5 text-brand-500" />
              <span className="text-xs text-fg-muted">{t("正在检查登录状态")}</span>
            </div>
          )}
        </Card>
        <p className="font-mono text-xs text-fg-muted opacity-75">v{__APP_VERSION__}</p>
      </div>
    </main>
  );
}

function LoginForm({ setup, notice, onLogin, onConfigured }: {
  setup: boolean;
  notice: string;
  onLogin: (username: string) => void;
  onConfigured: () => void;
}) {
  useTranslation();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirmation, setConfirmation] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (pending) return;
    setError("");
    const trimmedUsername = username.trim();
    if (!trimmedUsername) {
      setUsername("");
      return;
    }
    if (setup && password !== confirmation) {
      setError(t("两次输入的密码不一致"));
      return;
    }
    setPending(true);
    try {
      const result = await loginAccount(trimmedUsername, password, setup);
      onLogin(result.username);
    } catch (error) {
      if (error instanceof ApiError && error.status === 409) {
        setConfirmation("");
        onConfigured();
      }
      setError(error instanceof Error ? error.message : t("登录失败"));
    } finally { setPending(false); }
  }

  return (
    <form onSubmit={submit} className="space-y-4">
      <h1 className="text-lg font-semibold tracking-[-0.01em] text-fg">{setup ? t("创建账号") : t("登录")}</h1>
      {notice && (
        <div role="status" className="flex items-start gap-2 rounded-control border border-line bg-surface-muted/80 px-3 py-2.5 text-xs text-fg-body">
          <Info className="mt-0.5 size-3.5 shrink-0 text-fg-muted" aria-hidden="true" />
          <span>{notice}</span>
        </div>
      )}
      <Field label={t("用户名")}>
        <Input
          autoComplete="username"
          prefix={<User className="size-4" />}
          value={username}
          onChange={(e) => setUsername(e.target.value)}
          required
          maxLength={64}
          autoFocus
          disabled={pending}
        />
      </Field>
      <Field label={t("密码")}>
        <PasswordInput
          key={setup ? "setup" : "login"}
          autoComplete={setup ? "new-password" : "current-password"}
          prefix={<Lock className="size-4" />}
          value={password}
          onChange={(e) => setPassword(e.target.value)}
          minLength={setup ? 8 : undefined}
          required
          disabled={pending}
        />
      </Field>
      {setup && (
        <Field label={t("确认密码")}>
          <PasswordInput
            autoComplete="new-password"
            prefix={<Lock className="size-4" />}
            value={confirmation}
            onChange={(e) => setConfirmation(e.target.value)}
            minLength={8}
            required
            disabled={pending}
          />
        </Field>
      )}
      {error && (
        <div role="alert" className="flex items-start gap-2 rounded-control border border-danger/25 bg-danger-soft/60 px-3 py-2.5 text-sm text-danger-strong">
          <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
          <p className="min-w-0 break-words">{error}</p>
        </div>
      )}
      <div className="pt-1">
        <Button
          htmlType="submit"
          theme="solid"
          size="large"
          block
          loading={pending}
          disabled={pending}
          aria-busy={pending}
          icon={setup ? <UserPlus className="size-4" /> : <LogIn className="size-4" />}
        >
          {setup ? t("创建账号") : t("登录")}
        </Button>
      </div>
    </form>
  );
}
