import { t, useTranslation } from "../../lib/i18n";
import { useQueryClient } from "@tanstack/react-query";
import { LogIn, RefreshCw, UserPlus } from "lucide-react";
import React, { createContext, useCallback, useEffect, useRef, useState } from "react";
import { ApiError, getLoginSession, loginAccount, type LoginSession } from "../../lib/api";
import { noteSessionChange, sessionChangedKey, sessionInvalidatedEvent } from "../../lib/session";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import { Field, Input } from "../semi/field";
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
  const sessionCheck = useRef(0);
  const lastFocusCheckRef = useRef(0);
  const checkAbortRef = useRef<AbortController | null>(null);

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
      if (error instanceof DOMException && error.name === "AbortError") return;
      if (!sessionRef.current) {
        setLoadError(error instanceof Error ? error.message : t("无法连接服务器"));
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
    <main className="auth-page flex min-h-dvh items-center justify-center bg-canvas px-4 py-10">
      <Card className="auth-card w-full max-w-[26rem]">
        <div className="mb-7 flex items-center gap-3">
          <img src="/icon.svg" alt="" className="size-10 shrink-0" />
          <div className="min-w-0">
            <span className="block min-w-0 break-words text-xl font-semibold leading-7 text-fg">open-Xdownload</span>
            <p className="mt-0.5 text-xs text-fg-muted">{t("推文多媒体归档工作台")}</p>
          </div>
        </div>
        {loadError ? (
          <div className="space-y-4">
            <p role="alert" className="break-words text-sm text-danger-strong">{loadError}</p>
            <Button type="tertiary" icon={<RefreshCw className="size-4" />} onClick={() => void checkSession()}>{t("重试")}</Button>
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
          <div role="status" aria-label={t("正在检查登录状态")} className="flex justify-center py-8">
            <Spinner className="size-5 text-brand-500" />
          </div>
        )}
      </Card>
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
    <form onSubmit={submit} className="space-y-5">
      <h1 className="text-lg font-semibold text-fg">{setup ? t("创建账号") : t("登录")}</h1>
      {notice && <p role="status" className="rounded-control bg-surface-muted px-3 py-2 text-xs text-fg-muted">{notice}</p>}
      <Field label={t("用户名")}>
        <Input autoComplete="username" value={username} onChange={(e) => setUsername(e.target.value)} required maxLength={64} autoFocus disabled={pending} />
      </Field>
      <Field label={t("密码")}>
        <Input key={setup ? "setup" : "login"} type="password" autoComplete={setup ? "new-password" : "current-password"} value={password} onChange={(e) => setPassword(e.target.value)} minLength={setup ? 8 : undefined} required disabled={pending} />
      </Field>
      {setup && <Field label={t("确认密码")}>
        <Input type="password" autoComplete="new-password" value={confirmation} onChange={(e) => setConfirmation(e.target.value)} minLength={8} required disabled={pending} />
      </Field>}
      {error && <p role="alert" className="break-words text-sm text-danger-strong">{error}</p>}
      <Button htmlType="submit" theme="solid" block loading={pending} disabled={pending} aria-busy={pending} icon={setup ? <UserPlus className="size-4" /> : <LogIn className="size-4" />}>
        {setup ? t("创建账号") : t("登录")}
      </Button>
    </form>
  );
}
