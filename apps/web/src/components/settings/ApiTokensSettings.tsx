import React, { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Check, Copy, Download, KeyRound, Plus, Puzzle, Trash2 } from "lucide-react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import List from "@douyinfe/semi-ui/lib/es/list";
import {
  apiTokensQueryRoot,
  createApiToken,
  deleteApiToken,
  getApiTokens,
} from "../../lib/api";
import { t, useTranslation } from "../../lib/i18n";
import { copyToClipboard, formatDateTime, notifyError } from "../common/CommonUI";
import { IconButton } from "../semi/button";
import { Field, Input, NumberInput } from "../semi/controls";
import { Alert, Empty } from "../semi/feedback";
import { Modal, Popconfirm } from "../semi/overlays";
import { toast } from "../semi/toast";
import { SettingsSection, downloadUrl } from "./SettingsSection";

export function ApiTokensSettings() {
  useTranslation();
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey: apiTokensQueryRoot,
    queryFn: ({ signal }) => getApiTokens(signal),
    retry: false,
  });

  const [createOpen, setCreateOpen] = useState(false);
  const [tokenName, setTokenName] = useState("");
  const [expiresInDays, setExpiresInDays] = useState<number | null>(null);
  const [revealedToken, setRevealedToken] = useState<string | null>(null);

  const tokens = Array.isArray(query.data) ? query.data : [];

  const createMutation = useMutation({
    mutationFn: () =>
      createApiToken({
        name: tokenName.trim(),
        expiresInDays: expiresInDays && expiresInDays > 0 ? expiresInDays : undefined,
      }),
    onSuccess: (res) => {
      setCreateOpen(false);
      setTokenName("");
      setExpiresInDays(null);
      setRevealedToken(res.plaintext);
      void queryClient.invalidateQueries({ queryKey: apiTokensQueryRoot });
      toast.success({ message: t("API 令牌已创建") });
    },
    onError: notifyError(t("创建失败")),
  });

  const deleteMutation = useMutation({
    mutationFn: deleteApiToken,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: apiTokensQueryRoot });
      toast.success({ message: t("API 令牌已吊销") });
    },
    onError: notifyError(t("删除失败")),
  });

  return (
    <SettingsSection
      id="settings-integrations"
      icon={<KeyRound size={16} className="shrink-0" aria-hidden="true" />}
      title={t("API 令牌与浏览器扩展")}
      description={t("Personal API Token (oxd_...) 可用于浏览器油猴脚本、iOS 快捷指令、自动化脚本以及 RSS 订阅鉴权。")}
      actions={
        <Button type="tertiary" icon={<Plus size={16} />} onClick={() => setCreateOpen(true)}>
          {t("创建 API 令牌")}
        </Button>
      }
    >
      {revealedToken && (
        <Alert
          type="warning"
          showIcon
          message={t("请立即复制并妥善保存新令牌，关闭后将无法再次查看明文")}
          description={
            <div className="mt-2 flex flex-wrap items-center gap-2">
              <code className="break-all rounded bg-surface-muted px-2 py-1 font-mono text-xs text-fg">{revealedToken}</code>
              <Button size="small" type="tertiary" icon={<Copy size={14} />} onClick={() => void copyToClipboard(revealedToken, t("API 令牌"))}>
                {t("复制令牌")}
              </Button>
              <Button size="small" type="tertiary" icon={<Check size={14} />} onClick={() => setRevealedToken(null)}>
                {t("我已保存")}
              </Button>
            </div>
          }
        />
      )}

      {tokens.length === 0 ? (
        <Empty className="py-4" description={t("尚未创建 Personal API Token")} />
      ) : (
        <List
          bordered
          split
          dataSource={tokens}
          renderItem={(tok) => (
            <List.Item
              key={tok.id}
              main={
                <div className="min-w-0 space-y-0.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-sm font-semibold text-fg">{tok.name}</span>
                    <code className="rounded bg-surface-muted px-1.5 py-0.5 font-mono text-fg-muted">{tok.tokenPrefix}…</code>
                  </div>
                  <div className="text-xs text-fg-subtle">
                    {t("创建于")}: {formatDateTime(tok.createdAt)}
                    {tok.lastUsedAt ? ` · ${t("最近使用")}: ${formatDateTime(tok.lastUsedAt)}` : ` · ${t("尚未使用")}`}
                    {tok.expiresAt ? ` · ${t("过期时间")}: ${formatDateTime(tok.expiresAt)}` : ` · ${t("永不过期")}`}
                  </div>
                </div>
              }
              extra={
                <Popconfirm
                  title={t("吊销 API 令牌")}
                  description={t("确定吊销令牌 “{{value0}}”？使用该令牌的脚本与 RSS 订阅将立即失效。", { value0: tok.name })}
                  danger
                  onConfirm={() => deleteMutation.mutate(tok.id)}
                >
                  <IconButton
                    size="small"
                    theme="borderless"
                    type="danger"
                    icon={<Trash2 size={14} />}
                    aria-label={`${t("吊销令牌")} ${tok.name}`}
                  />
                </Popconfirm>
              }
            />
          )}
        />
      )}

      {/* 浏览器伴侣脚本与外部集成卡片 */}
      <Card
        bodyStyle={{ padding: 16 }}
        header={
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2 text-sm font-semibold leading-5 text-fg">
              <Puzzle size={16} className="shrink-0 text-brand-500" aria-hidden="true" />
              <span>{t("浏览器伴侣脚本 (Tampermonkey / Violentmonkey)")}</span>
            </div>
            <Button
              size="small"
              type="tertiary"
              icon={<Download size={14} />}
              onClick={() => downloadUrl("/api/extensions/userscript.user.js", "open-xdownload.user.js")}
            >
              {t("下载安装伴侣脚本 (.user.js)")}
            </Button>
          </div>
        }
      >
        <p className="m-0 text-xs leading-5 text-fg-muted">
          {t("安装后将在 X 页面每条推文旁注入“归档”按钮（按住 Shift 归档完整长串），并支持通过油猴菜单一键同步当前登录 X Cookie 到账号池。")}
        </p>
        <code className="mt-3 block break-all rounded border border-line bg-surface-muted px-3 py-2 font-mono text-xs leading-4 text-fg-muted">
          {t("RSS 订阅示例")}: {typeof window !== "undefined" ? window.location.origin : ""}/api/rss/tweets?token=oxd_...
        </code>
      </Card>

      <Modal
        open={createOpen}
        onClose={() => setCreateOpen(false)}
        title={t("创建 API 令牌")}
        footer={
          <div className="flex justify-end gap-2">
            <Button type="tertiary" onClick={() => setCreateOpen(false)}>{t("取消")}</Button>
            <Button
              theme="solid"
              disabled={!tokenName.trim() || createMutation.isPending}
              loading={createMutation.isPending}
              onClick={() => createMutation.mutate()}
            >
              {t("生成令牌")}
            </Button>
          </div>
        }
      >
        <div className="flex flex-col gap-4">
          <Field label={t("令牌名称")}>
            <Input
              value={tokenName}
              onChange={(e) => setTokenName(e.target.value)}
              placeholder={t("例如：Chrome 油猴脚本、iOS 快捷指令、RSS 阅读器")}
            />
          </Field>
          <Field label={t("有效天数 (留空为永不过期)")}>
            <NumberInput
              min={1}
              max={3650}
              value={expiresInDays}
              onChange={setExpiresInDays}
              placeholder={t("永不过期")}
              addonAfter={t("天")}
            />
          </Field>
        </div>
      </Modal>
    </SettingsSection>
  );
}
