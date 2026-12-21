import React, { useEffect, useMemo, useRef, useState } from "react";
import Button from "@douyinfe/semi-ui/lib/es/button";
import Card from "@douyinfe/semi-ui/lib/es/card";
import List from "@douyinfe/semi-ui/lib/es/list";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Copy, Eye, Film, FolderOpen, HardDrive, Image, Pencil, Plus, RefreshCw, Save, Server, SlidersHorizontal, Trash2 } from "lucide-react";
import {
  api,
  cleanupOptionsQueryRoot,
  maintenanceStatsQueryRoot,
  type AssetKind,
  type TweetData,
} from "../../lib/api";
import { getStorage, getTweets, migrateStorage, saveStorage, storageQueryKey, type AssetRule, type StorageDocument, type StorageTarget } from "../../lib/archive";
import { t, useTranslation } from "../../lib/i18n";
import { Alert, ListSkeleton } from "../semi/feedback";
import { Field, Input, PasswordInput, Select, Switch } from "../semi/controls";
import { Modal, Popconfirm, Tooltip } from "../semi/overlays";
import { Tag } from "../semi/data";
import { toast } from "../semi/toast";
import { FilenameStrategy } from "./FilenameStrategy";
import { SettingsSection } from "./SettingsSection";
import { copyToClipboard } from "../common/CommonUI";

const LocalDirectoryPicker = React.lazy(() =>
  import("./LocalDirectoryPicker").then((module) => ({ default: module.LocalDirectoryPicker })),
);

const kinds: AssetKind[] = ["image", "video"];
const SECRET_PLACEHOLDER = "********";
const CLEAR_SECRET_SENTINEL = "__CLEAR__";
const S3_CREDENTIAL_ENV_PATTERN = /^OPEN_XDOWNLOAD_S3_[A-Z0-9_]+$/;

type S3SecretField = "accessKey" | "secretKey" | "sessionToken";

interface SecretFieldState {
  hasSaved: boolean;
  clear: boolean;
  value: string;
}

type S3SecretsState = Record<S3SecretField, SecretFieldState>;

function emptyS3Secrets(): S3SecretsState {
  return {
    accessKey: { hasSaved: false, clear: false, value: "" },
    secretKey: { hasSaved: false, clear: false, value: "" },
    sessionToken: { hasSaved: false, clear: false, value: "" },
  };
}

function initS3SecretState(draftVal: string | undefined, serverVal: string | undefined): SecretFieldState {
  if (draftVal === CLEAR_SECRET_SENTINEL) {
    return { hasSaved: true, clear: true, value: "" };
  }
  if (draftVal === SECRET_PLACEHOLDER || ((draftVal ?? "") === "" && serverVal === SECRET_PLACEHOLDER)) {
    return { hasSaved: true, clear: false, value: "" };
  }
  return { hasSaved: false, clear: false, value: draftVal ?? "" };
}

function initS3Secrets(target: StorageTarget, serverTarget?: StorageTarget): S3SecretsState {
  return {
    accessKey: initS3SecretState(target.accessKey, serverTarget?.accessKey),
    secretKey: initS3SecretState(target.secretKey, serverTarget?.secretKey),
    sessionToken: initS3SecretState(target.sessionToken, serverTarget?.sessionToken),
  };
}

function resolveS3SecretValue(state: SecretFieldState): string {
  const trimmed = state.value.trim();
  if (trimmed !== "") return trimmed;
  if (state.clear) return CLEAR_SECRET_SENTINEL;
  return "";
}

function isValidS3CredentialEnvName(value: string | undefined): boolean {
  const trimmed = (value ?? "").trim();
  return trimmed === "" || S3_CREDENTIAL_ENV_PATTERN.test(trimmed);
}

function isValidS3Endpoint(endpoint: string | undefined): boolean {
  const trimmed = (endpoint ?? "").trim();
  if (!trimmed) return false;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== "http:" && parsed.protocol !== "https:") return false;
    if (!parsed.hostname) return false;
    if (parsed.username || parsed.password || parsed.search || parsed.hash) return false;
    if (parsed.pathname && parsed.pathname !== "/") return false;
    return true;
  } catch {
    return false;
  }
}

function sanitizeStorageDocumentForPreview(document: StorageDocument): StorageDocument {
  return {
    ...document,
    targets: document.targets.map(({ accessKey: _a, secretKey: _s, sessionToken: _t, ...rest }) => rest),
  };
}

function nextTargetId(targets: StorageTarget[]): string {
  const used = new Set(targets.map((item) => item.id));
  let index = 1;
  while (used.has(`target-${index}`)) index += 1;
  return `target-${index}`;
}

function StoragePathPreview({ document, kind }: { document: StorageDocument; kind: AssetKind }) {
  const client = useQueryClient();
  const [location, setLocation] = useState("");
  const current = useRef(document); current.current = document;
  useEffect(() => setLocation(""), [document]);
  const preview = useMutation({ mutationFn: async (submitted: StorageDocument) => {
    let sample: TweetData | undefined;
    try {
      const page = await client.fetchQuery({
        queryKey: ["storage-preview-tweets"],
        queryFn: ({ signal }) => getTweets(new URLSearchParams({ pageSize: "1" }), signal),
        staleTime: 60_000,
      });
      sample = page?.items?.[0];
    } catch {
      sample = undefined;
    }
    const tweet = sample ?? { id: "2120206875581186293", text: t("归档预览"), createdAt: "2026-11-10T12:00:00Z", author: { id: "44196397", name: "Author", screenName: "author" }, media: [] };
    const video = kind === "video";
    const index = tweet.media.findIndex(media => video ? media.type !== "photo" : media.type === "photo");
    const media = tweet.media[index] ?? { id: video ? "video-1" : "image-1", type: video ? "video" : "photo" };
    const extension = kind === "video" ? "mp4" : "jpg";
    return api<{ location: string }>("/api/storage/preview", {
      method: "POST",
      body: JSON.stringify({
        document: sanitizeStorageDocumentForPreview(submitted),
        kind,
        tweet,
        media,
        index: Math.max(0, index),
        extension,
      }),
    });
  }, onSuccess: (value, submitted) => { if (current.current === submitted) setLocation(value.location); } });
  return <div className="mt-3 flex flex-wrap items-center gap-2">
    <Button type="tertiary" size="small" icon={<Eye size={14} />} aria-label={`${t(`storage.kind.${kind}`)} ${t("storage.preview")}`} loading={preview.isPending} disabled={preview.isPending} onClick={() => preview.mutate(document)}>{t("storage.preview")}</Button>
    {location && <>
      <output className="min-w-0 flex-1 break-all rounded border border-line bg-surface-muted px-2.5 py-1.5 font-mono text-xs text-fg">{location}</output>
      <Tooltip content={t("复制本地路径")}><Button size="small" theme="borderless" icon={<Copy size={14} />} aria-label={t("复制本地路径")} onClick={() => void copyToClipboard(location, t("本地路径"))} /></Tooltip>
    </>}
    {preview.isError && preview.variables === document && <span className="text-xs text-danger">{preview.error.message}</span>}
  </div>;
}

export const StorageManagement = React.memo(function StorageManagement() {
  const { t } = useTranslation();
  const client = useQueryClient();
  const query = useQuery({ queryKey: storageQueryKey, queryFn: ({ signal }) => getStorage(signal) });
  const [draft, setDraft] = useState<StorageDocument | null>(null);
  const currentDraft = useRef(draft); currentDraft.current = draft;
  const [dirty, setDirty] = useState(false);
  const [migrationId, setMigrationId] = useState<number | null>(null);
  const [pickingDirectory, setPickingDirectory] = useState(false);
  const pickingDirectoryRef = useRef(pickingDirectory); pickingDirectoryRef.current = pickingDirectory;
  const [targetsModalOpen, setTargetsModalOpen] = useState(false);
  const [editingTarget, setEditingTarget] = useState<StorageTarget | null>(null);
  const [editingSecrets, setEditingSecrets] = useState<S3SecretsState>(emptyS3Secrets);
  const [isNewTarget, setIsNewTarget] = useState(false);
  const baseDirectoryOptions = useMemo(
    () => [
      { value: "", label: t("全部放在同一目录") },
      { value: "{username}", label: t("按用户") },
      { value: "{display_name} (@{username})", label: t("按用户昵称 (@用户名)") },
      { value: "{username}/{year}/{month}", label: t("按用户 / 年 / 月") },
      { value: "{year}/{month}", label: t("按年 / 月") },
      { value: "{kind}/{username}", label: t("按媒体类型 / 用户") },
      { value: "{kind}/{display_name} (@{username})", label: t("按媒体类型 / 用户昵称 (@用户名)") },
      { value: "{author_id}/{tweet_id}", label: t("按用户编号 / 推文编号") },
    ],
    [t],
  );
  const storageTypeOptions = useMemo(
    () => [
      { value: "local", label: t("本地磁盘 (Local)") },
      { value: "nas", label: t("网络存储 (NAS)") },
      { value: "s3", label: t("对象存储 (S3 / R2 / MinIO)") },
    ],
    [t],
  );
  const targetOptions = useMemo(
    () => (draft?.targets ?? []).map((item) => ({ value: item.id, label: item.name || item.id })),
    [draft?.targets],
  );
  useEffect(() => { if (query.data && !dirty) setDraft(query.data); }, [query.data, dirty]);
  useEffect(() => {
    if (!dirty) return;
    const protectDraft = (event: BeforeUnloadEvent) => { event.preventDefault(); event.returnValue = ""; };
    const protectNavigation = (event: Event) => event.preventDefault();
    window.addEventListener("beforeunload", protectDraft);
    window.addEventListener("settings:before-navigate", protectNavigation);
    return () => { window.removeEventListener("beforeunload", protectDraft); window.removeEventListener("settings:before-navigate", protectNavigation); };
  }, [dirty]);
  function update(next: StorageDocument) { setDraft({ ...next, enabled: true }); setDirty(true); }
  const save = useMutation({ mutationFn: saveStorage, onSuccess: (document, submitted) => {
    client.setQueryData(storageQueryKey, document);
    void client.invalidateQueries({ queryKey: cleanupOptionsQueryRoot });
    void client.invalidateQueries({ queryKey: maintenanceStatsQueryRoot });
    const edited = currentDraft.current !== submitted;
    setDraft(current => edited && current ? { ...current, version: document.version, targets: current.targets.map(target => ({ ...target, version: document.targets.find(saved => saved.id === target.id)?.version ?? target.version })) } : document);
    setDirty(edited); toast.success({ message: t("storage.saved") });
  }, onError: error => toast.error({ message: error.message }) });
  const migration = useMutation({ mutationFn: migrateStorage, onSuccess: job => { setMigrationId(job.id); void client.invalidateQueries({ queryKey: ["jobs"] }); toast.success({ message: t("storage.migrationQueued") }); }, onError: error => toast.error({ message: error.message }) });
  if (!draft) {
    return (
      <SettingsSection
        id="settings-storage"
        icon={<HardDrive size={16} className="shrink-0" aria-hidden="true" />}
        title={t("存储设置")}
      >
        {query.isError ? (
          <Alert
            type="error"
            message={query.error.message}
            action={<Button type="tertiary" onClick={() => void query.refetch()}>{t("重试")}</Button>}
          />
        ) : (
          <ListSkeleton rows={3} />
        )}
      </SettingsSection>
    );
  }
  const target = draft.targets.find(item => item.id === draft.default.targetId);
  function changeRoot(root: string) {
    if (root === target?.root) return;
    update({ ...draft!, targets: draft!.targets.map(item => item.id === target?.id ? { ...item, root } : item) });
  }
  function openDirectoryPicker() {
    void client.invalidateQueries({ queryKey: ["local-directories"] });
    setPickingDirectory(true);
  }
  function ruleFields(kind: AssetKind | "default", rule: AssetRule, inherited = false) {
    const change = (patch: Partial<AssetRule>) => update(kind === "default" ? { ...draft!, default: { ...rule, ...patch } } : { ...draft!, rules: { ...draft!.rules, [kind]: { ...rule, ...patch } } });
    const directories = baseDirectoryOptions.some(item => item.value === rule.directoryTemplate)
      ? baseDirectoryOptions
      : [...baseDirectoryOptions, { value: rule.directoryTemplate, label: t("保留现有分类方式") }];
    const ruleTarget = draft!.targets.find(item => item.id === rule.targetId);
    return <>
      {kind !== "default" && <Field label={t("storage.target")} className="storage-media-field"><Select disabled={inherited} ariaLabel={`${t(`storage.kind.${kind}`)} ${t("storage.target")}`} value={rule.targetId} options={targetOptions} onChange={targetId => { if (targetId !== rule.targetId) change({ targetId }); }} /><span className="break-all text-xs text-fg-muted">{ruleTarget?.type === "s3" ? `s3://${ruleTarget.bucket ?? ""}` : ruleTarget?.root}</span></Field>}
      <Field label={t("分类存储策略")} className={kind !== "default" ? "storage-media-field" : undefined}>
        <Select disabled={inherited} ariaLabel={kind === "default" ? t("分类存储策略") : `${t(`storage.kind.${kind}`)} ${t("分类存储策略")}`} value={rule.directoryTemplate} options={directories} onChange={directoryTemplate => { if (directoryTemplate !== rule.directoryTemplate) change({ directoryTemplate, directoryTemplateSet: true }); }} />
        {rule.prefix && <span className="break-all text-xs text-fg-muted">{t("storage.prefix")}: {rule.prefix}</span>}
        <div className="flex items-center gap-2 pt-0.5"><Switch disabled={inherited} checked={Boolean(rule.separateFolder || rule.directoryTemplate.includes("{kind}"))} ariaLabel={`${kind === "default" ? "" : `${t(`storage.kind.${kind}`)} `}${t("按媒体类型分文件夹")}`} onChange={separateFolder => change({
          separateFolder,
          ...(!separateFolder && rule.directoryTemplate.includes("{kind}") ? { directoryTemplate: rule.directoryTemplate.replaceAll("{kind}", "").split("/").filter(Boolean).join("/"), directoryTemplateSet: true } : {}),
        })} /><span className="text-xs text-fg-body">{t("按媒体类型分文件夹")}</span></div>
      </Field>
      <Field label={t("命名策略")} className={kind !== "default" ? "storage-media-field sm:col-span-2" : undefined}><FilenameStrategy disabled={inherited} labelPrefix={kind === "default" ? "" : t(`storage.kind.${kind}`)} value={rule.filenameTemplate} onChange={filenameTemplate => { if (filenameTemplate !== rule.filenameTemplate) change({ filenameTemplate }); }} /></Field>
    </>;
  }
  return <SettingsSection
    id="settings-storage"
    icon={<HardDrive size={16} className="shrink-0" aria-hidden="true" />}
    title={t("存储设置")}
    dirty={dirty}
    actions={<>
      {dirty && <Tag tone="warning">{t("storage.unsaved")}</Tag>}
      <Button theme="solid" icon={<Save size={16} />} disabled={!dirty || save.isPending} loading={save.isPending} onClick={() => { if (!dirty || save.isPending) return; save.mutate(draft); }}>{t("保存存储设置")}</Button>
    </>}
  >
    <div className="grid gap-4 lg:grid-cols-12 lg:items-stretch">
      <Card className="settings-subcard h-full min-w-0 lg:col-span-5" header={
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="m-0 flex items-center gap-1.5 text-sm font-semibold leading-5 text-fg">
            <FolderOpen size={14} className="shrink-0 text-fg-muted" aria-hidden="true" />
            <span>{t("storage.location")}</span>
          </h3>
          <Button type="tertiary" size="small" icon={<Server size={14} />} onClick={() => { setEditingTarget(null); setTargetsModalOpen(true); }}>
            {t("管理存储目标")} ({draft.targets.length})
          </Button>
        </div>
      }>
        <div className="flex flex-col gap-3">
          {draft.targets.length > 1 && <Field label={t("storage.target")}><Select ariaLabel={t("storage.target")} value={draft.default.targetId} options={targetOptions} onChange={targetId => { if (targetId !== draft.default.targetId) update({ ...draft, default: { ...draft.default, targetId } }); }} /></Field>}
          <Field label={t("保存目录")}><div className="flex min-w-0 gap-2"><Input aria-label={t("保存目录")} value={target?.type === "s3" ? `s3://${target.bucket ?? ""}` : target?.root ?? ""} disabled={target?.type === "s3"} onChange={event => changeRoot(event.target.value)} />{target?.type !== "s3" && <Tooltip content={t("选择目录")}><Button type="tertiary" icon={<FolderOpen size={16} />} aria-label={t("选择目录")} onClick={openDirectoryPicker} /></Tooltip>}</div></Field>
        </div>
      </Card>
      <Card className="settings-subcard h-full min-w-0 lg:col-span-7" header={
        <h3 className="m-0 flex items-center gap-1.5 text-sm font-semibold leading-5 text-fg">
          <SlidersHorizontal size={14} className="shrink-0 text-fg-muted" aria-hidden="true" />
          <span>{t("storage.default")}</span>
        </h3>
      }>
        <div className="flex flex-col gap-3">
          <div className="grid gap-4 md:grid-cols-2">{ruleFields("default", draft.default)}</div>
          <div className="text-xs leading-4 text-fg-subtle">{t("文件名上限：240 字节（含扩展名）")}</div>
        </div>
      </Card>
    </div>

    <div className="flex flex-col gap-3">
      <h3 className="m-0 text-sm font-semibold leading-5 text-fg">{t("按媒体类型单独设置")}</h3>
      <div className="grid gap-4 lg:grid-cols-2">
        {kinds.map(kind => <div role="group" aria-label={t(`storage.kind.${kind}`)} key={kind} className="min-w-0">
          <Card bodyStyle={{ padding: 16 }} className="settings-subcard h-full min-w-0">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <span className="flex items-center gap-2 text-sm font-semibold text-fg">
                {kind === "video" ? <Film size={15} className="shrink-0 text-brand-500" aria-hidden="true" /> : <Image size={15} className="shrink-0 text-brand-500" aria-hidden="true" />}
                <span>{t(`storage.kind.${kind}`)}</span>
              </span>
              <div className="flex items-center gap-2">
                <Tag size="sm" tone={draft.rules[kind] ? "brand" : "neutral"}>{t(draft.rules[kind] ? "单独设置" : "使用默认")}</Tag>
                <Switch checked={Boolean(draft.rules[kind])} ariaLabel={`${t(`storage.kind.${kind}`)} ${t("单独设置")}`} onChange={custom => { const rules = { ...draft.rules }; if (custom) rules[kind] = { ...draft.default }; else delete rules[kind]; update({ ...draft, rules }); }} />
              </div>
            </div>
            {draft.rules[kind] ? (
              <div className="mt-4 grid gap-3.5 sm:grid-cols-2">
                {ruleFields(kind, { ...draft.rules[kind]!, separateFolder: draft.rules[kind]?.separateFolder ?? draft.default.separateFolder })}
              </div>
            ) : (
              <div className="mt-3 flex flex-wrap items-center gap-x-2 gap-y-1 rounded-sm border border-line bg-surface px-3 py-2 text-xs leading-5 text-fg-muted">
                <span className="break-all font-medium text-fg-body">{target?.name || target?.id} · {target?.type === "s3" ? `s3://${target?.bucket ?? ""}` : target?.root}</span>
                <span aria-hidden="true">·</span>
                <span>{baseDirectoryOptions.find(option => option.value === draft.default.directoryTemplate)?.label || t("保留现有分类方式")}</span>
                <span aria-hidden="true">·</span>
                <span>{t("命名策略")}: {draft.default.filenameTemplate.replace(/\{(date|display_name|text|tweet_id|media_id|username|index|ext)\}/g, (_token, field: string) => t(({ date: "推文日期", display_name: "用户昵称", text: "正文", tweet_id: "推文编号", media_id: "媒体编号", username: "用户名", index: "媒体序号", ext: "扩展名" } as Record<string, string>)[field]))}</span>
              </div>
            )}
            <StoragePathPreview document={draft} kind={kind} />
          </Card>
        </div>)}
      </div>
    </div>

    <Card bodyStyle={{ padding: 16 }} className="settings-action-callout">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold leading-5 text-fg">{t("历史文件整理")}</h3>
          <p className="m-0 mt-1 text-xs leading-4 text-fg-muted">{dirty ? t("请先保存存储设置") : t("storage.sourceRetained")}</p>
          {migrationId && (
            <a
              className="mt-1 inline-block text-xs font-medium text-brand-600"
              href="/tasks"
              onClick={(event) => {
                if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
                event.preventDefault();
                window.history.pushState({}, "", "/tasks");
                window.dispatchEvent(new PopStateEvent("popstate"));
              }}
            >
              {t("查看整理任务")} #{migrationId}
            </a>
          )}
        </div>
        <Popconfirm title={t("storage.migrateConfirm")} disabled={!draft.enabled || dirty || migration.isPending} onConfirm={() => { if (!draft.enabled || dirty || migration.isPending) return; migration.mutate(); }}>
          <Button type="tertiary" disabled={!draft.enabled || dirty || migration.isPending} loading={migration.isPending} icon={<RefreshCw size={16} />}>{t("storage.migrate")}</Button>
        </Popconfirm>
      </div>
    </Card>

    <Modal open={pickingDirectory} onClose={() => setPickingDirectory(false)} title={t("选择目录")} footer={null}>{pickingDirectory && <React.Suspense fallback={<ListSkeleton rows={4} />}><LocalDirectoryPicker path={target?.root ?? ""} onSelect={root => { if (!pickingDirectoryRef.current) return; changeRoot(root); setPickingDirectory(false); }} /></React.Suspense>}</Modal>

    <Modal
      open={targetsModalOpen}
      onClose={() => { setEditingTarget(null); setTargetsModalOpen(false); }}
      title={t("多存储目标管理 (Local / NAS / S3)")}
      width="min(92vw, 42rem)"
    >
      <div className="flex flex-col gap-3.5">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <span className="min-w-0 text-xs leading-[18px] text-fg-muted">{t("可配置多个本地目录、NAS 挂载路径或 S3/R2/MinIO 对象存储，配置完成后请点击外层“保存存储设置”。")}</span>
          <Button
            size="small"
            theme="solid"
            icon={<Plus size={14} />}
            onClick={() => {
              setIsNewTarget(true);
              setEditingSecrets(emptyS3Secrets());
              setEditingTarget({
                id: nextTargetId(draft.targets),
                name: "",
                type: "s3",
                version: 1,
                root: "",
                endpoint: "",
                region: "auto",
                bucket: "",
                accessKey: "",
                secretKey: "",
                sessionToken: "",
                accessKeyEnv: "",
                secretKeyEnv: "",
              });
            }}
          >
            {t("新增存储目标")}
          </Button>
        </div>

        <List
          className="settings-list"
          bordered
          split
          dataSource={draft.targets}
          renderItem={(item) => {
            const inUse = draft.default.targetId === item.id || Object.values(draft.rules).some((r) => r?.targetId === item.id);
            return (
              <List.Item
                key={item.id}
                main={
                  <div className="min-w-0 flex-1 space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-sm font-semibold text-fg">{item.name || item.id}</span>
                      <Tag size="sm">{item.type.toUpperCase()}</Tag>
                      <code className="text-xs text-fg-subtle">{item.id}</code>
                      {inUse && <Tag tone="brand" size="sm">{t("使用中")}</Tag>}
                    </div>
                    <div className="truncate font-mono text-xs text-fg-muted" title={item.type === "s3" ? `s3://${item.bucket ?? ""} (${item.endpoint || item.region || "default"})` : item.root || "—"}>
                      {item.type === "s3" ? `s3://${item.bucket ?? ""} (${item.endpoint || item.region || "default"})` : item.root || "—"}
                    </div>
                  </div>
                }
                extra={
                  <div className="flex items-center gap-1">
                    <Tooltip content={t("编辑存储目标")}>
                      <Button
                        size="small"
                        theme="borderless"
                        type="tertiary"
                        icon={<Pencil size={14} />}
                        aria-label={`${t("编辑存储目标")} ${item.name || item.id}`}
                        onClick={() => {
                          const serverTarget = query.data?.targets.find((saved) => saved.id === item.id);
                          setIsNewTarget(false);
                          setEditingSecrets(initS3Secrets(item, serverTarget));
                          setEditingTarget({ ...item, accessKey: "", secretKey: "", sessionToken: "" });
                        }}
                      />
                    </Tooltip>
                    {!inUse && draft.targets.length > 1 && (
                      <Popconfirm
                        title={t("移除存储目标")}
                        description={t("确定移除存储目标 “{{value0}}”？", { value0: item.name || item.id })}
                        okText={t("删除")}
                        cancelText={t("取消")}
                        danger
                        onConfirm={() => {
                          if (!isNewTarget && editingTarget?.id === item.id) {
                            setEditingTarget(null);
                          }
                          update({ ...draft, targets: draft.targets.filter((tItem) => tItem.id !== item.id) });
                        }}
                      >
                        <Button
                          size="small"
                          theme="borderless"
                          type="danger"
                          icon={<Trash2 size={14} />}
                          aria-label={`${t("移除存储目标")} ${item.name || item.id}`}
                          title={t("移除存储目标")}
                        />
                      </Popconfirm>
                    )}
                  </div>
                }
              />
            );
          }}
        />

        {editingTarget && (() => {
          const isS3 = editingTarget.type === "s3";
          const endpointTrimmed = (editingTarget.endpoint ?? "").trim();
          const endpointValid = !isS3 || isValidS3Endpoint(endpointTrimmed);
          const accessKeyEnvValid = !isS3 || isValidS3CredentialEnvName(editingTarget.accessKeyEnv);
          const secretKeyEnvValid = !isS3 || isValidS3CredentialEnvName(editingTarget.secretKeyEnv);
          const canApplyTarget =
            Boolean(editingTarget.id.trim()) &&
            (isS3
              ? endpointValid && Boolean(editingTarget.bucket?.trim()) && accessKeyEnvValid && secretKeyEnvValid
              : Boolean(editingTarget.root?.trim()));

          const updateSecretField = (field: S3SecretField, value: string) => {
            setEditingSecrets((prev) => ({
              ...prev,
              [field]: {
                ...prev[field],
                value,
                clear: value !== "" ? false : prev[field].clear,
              },
            }));
          };

          const setSecretClear = (field: S3SecretField, clear: boolean) => {
            setEditingSecrets((prev) => ({
              ...prev,
              [field]: {
                ...prev[field],
                clear,
                value: clear ? "" : prev[field].value,
              },
            }));
          };

          const renderSecretStatus = (field: S3SecretField, label: string) => {
            const state = editingSecrets[field];
            if (!state.hasSaved) return null;
            return (
              <div className="mt-1 flex flex-wrap items-center justify-between gap-2 text-xs">
                {state.clear ? (
                  <>
                    <span className="font-medium text-warning">{t("保存后将清除已保存凭据")}</span>
                    <Button
                      size="small"
                      type="tertiary"
                      theme="borderless"
                      aria-label={`${t("撤销清除")} ${label}`}
                      onClick={() => setSecretClear(field, false)}
                    >
                      {t("撤销清除")}
                    </Button>
                  </>
                ) : (
                  <>
                    <span className="text-fg-muted">{t("已保存 · 留空保持不变")}</span>
                    <Button
                      size="small"
                      type="danger"
                      theme="borderless"
                      aria-label={`${t("清除")} ${label}`}
                      onClick={() => setSecretClear(field, true)}
                    >
                      {t("清除")}
                    </Button>
                  </>
                )}
              </div>
            );
          };

          return (
            <Card header={<h3 className="m-0 text-sm font-semibold leading-5 text-fg">{isNewTarget ? t("新增存储目标") : t("编辑存储目标")}</h3>}>
              <div className="flex flex-col gap-4">
                <div className="grid gap-4 md:grid-cols-3">
                  <Field label={t("目标 ID")}>
                    <Input
                      value={editingTarget.id}
                      disabled={!isNewTarget}
                      onChange={(e) => setEditingTarget({ ...editingTarget, id: e.target.value })}
                      placeholder="s3-archive"
                    />
                  </Field>
                  <Field label={t("显示名称")}>
                    <Input
                      value={editingTarget.name}
                      onChange={(e) => setEditingTarget({ ...editingTarget, name: e.target.value })}
                      placeholder={t("例如：Cloudflare R2")}
                    />
                  </Field>
                  <Field label={t("存储类型")}>
                    <Select
                      ariaLabel={t("存储类型")}
                      value={editingTarget.type}
                      onChange={(type) => setEditingTarget({ ...editingTarget, type: type as StorageTarget["type"] })}
                      options={storageTypeOptions}
                    />
                  </Field>
                </div>
                {isS3 ? (
                  <div className="grid gap-4 md:grid-cols-2">
                    <Field label={t("S3 Endpoint")}>
                      <Input
                        value={editingTarget.endpoint ?? ""}
                        onChange={(e) => setEditingTarget({ ...editingTarget, endpoint: e.target.value })}
                        placeholder="https://<account>.r2.cloudflarestorage.com"
                      />
                      {endpointTrimmed !== "" && !endpointValid && (
                        <p className="m-0 mt-1 text-xs font-medium text-danger">
                          {t("S3 Endpoint 必须为有效的 http:// 或 https:// 地址（不含路径或查询参数）")}
                        </p>
                      )}
                    </Field>
                    <Field label={t("Bucket 名称")}>
                      <Input
                        value={editingTarget.bucket ?? ""}
                        onChange={(e) => setEditingTarget({ ...editingTarget, bucket: e.target.value })}
                        placeholder="x-archive"
                      />
                    </Field>
                    <Field label={t("Region")}>
                      <Input
                        value={editingTarget.region ?? ""}
                        onChange={(e) => setEditingTarget({ ...editingTarget, region: e.target.value })}
                        placeholder="auto / us-east-1"
                      />
                    </Field>
                    <Field label={t("Access Key")}>
                      <Input
                        value={editingSecrets.accessKey.value}
                        autoComplete="off"
                        onChange={(e) => updateSecretField("accessKey", e.target.value)}
                        placeholder={
                          editingSecrets.accessKey.hasSaved && !editingSecrets.accessKey.clear
                            ? t("已保存 · 留空保持不变")
                            : t("或通过下方环境变量提供")
                        }
                      />
                      {renderSecretStatus("accessKey", t("Access Key"))}
                    </Field>
                    <Field label={t("Secret Key")}>
                      <PasswordInput
                        value={editingSecrets.secretKey.value}
                        autoComplete="new-password"
                        onChange={(e) => updateSecretField("secretKey", e.target.value)}
                        placeholder={
                          editingSecrets.secretKey.hasSaved && !editingSecrets.secretKey.clear
                            ? t("已保存 · 留空保持不变")
                            : t("或通过下方环境变量提供")
                        }
                      />
                      {renderSecretStatus("secretKey", t("Secret Key"))}
                    </Field>
                    <Field label={t("Session Token")}>
                      <PasswordInput
                        value={editingSecrets.sessionToken.value}
                        autoComplete="new-password"
                        onChange={(e) => updateSecretField("sessionToken", e.target.value)}
                        placeholder={
                          editingSecrets.sessionToken.hasSaved && !editingSecrets.sessionToken.clear
                            ? t("已保存 · 留空保持不变")
                            : t("可选，临时凭证会话令牌")
                        }
                      />
                      {renderSecretStatus("sessionToken", t("Session Token"))}
                    </Field>
                    <Field label={t("凭证环境变量名 (可选，Access / Secret)")} className="md:col-span-2">
                      <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                        <Input
                          aria-label={t("Access Key 环境变量名")}
                          value={editingTarget.accessKeyEnv ?? ""}
                          onChange={(e) => setEditingTarget({ ...editingTarget, accessKeyEnv: e.target.value })}
                          placeholder="OPEN_XDOWNLOAD_S3_ACCESS_KEY"
                        />
                        <Input
                          aria-label={t("Secret Key 环境变量名")}
                          value={editingTarget.secretKeyEnv ?? ""}
                          onChange={(e) => setEditingTarget({ ...editingTarget, secretKeyEnv: e.target.value })}
                          placeholder="OPEN_XDOWNLOAD_S3_SECRET_KEY"
                        />
                      </div>
                      <p className="m-0 mt-1 text-xs leading-4 text-fg-muted">
                        {t("仅允许 OPEN_XDOWNLOAD_S3_ 前缀的环境变量名（如 OPEN_XDOWNLOAD_S3_ACCESS_KEY / OPEN_XDOWNLOAD_S3_SECRET_KEY）。")}
                      </p>
                      {(!accessKeyEnvValid || !secretKeyEnvValid) && (
                        <p className="m-0 mt-1 text-xs font-medium text-danger">
                          {t("凭证环境变量名需以 OPEN_XDOWNLOAD_S3_ 开头，且仅包含大写字母、数字和下划线")}
                        </p>
                      )}
                    </Field>
                  </div>
                ) : (
                  <Field label={t("根目录路径")}>
                    <Input
                      value={editingTarget.root ?? ""}
                      onChange={(e) => setEditingTarget({ ...editingTarget, root: e.target.value })}
                      placeholder="/mnt/nas/x-archive"
                    />
                  </Field>
                )}
                <div className="flex flex-wrap justify-end gap-2">
                  <Button size="small" type="tertiary" onClick={() => setEditingTarget(null)}>{t("取消")}</Button>
                  <Button
                    size="small"
                    theme="solid"
                    disabled={!canApplyTarget}
                    onClick={() => {
                      if (!canApplyTarget) return;
                      const id = editingTarget.id.trim();
                      const normalizedTarget: StorageTarget =
                        editingTarget.type === "s3"
                          ? {
                              ...editingTarget,
                              id,
                              name: editingTarget.name.trim() || id,
                              root: "",
                              endpoint: endpointTrimmed,
                              region: (editingTarget.region ?? "").trim(),
                              bucket: (editingTarget.bucket ?? "").trim(),
                              accessKey: resolveS3SecretValue(editingSecrets.accessKey),
                              secretKey: resolveS3SecretValue(editingSecrets.secretKey),
                              sessionToken: resolveS3SecretValue(editingSecrets.sessionToken),
                              accessKeyEnv: (editingTarget.accessKeyEnv ?? "").trim(),
                              secretKeyEnv: (editingTarget.secretKeyEnv ?? "").trim(),
                            }
                          : {
                              ...editingTarget,
                              id,
                              name: editingTarget.name.trim() || id,
                              endpoint: "",
                              region: "",
                              bucket: "",
                              accessKey: "",
                              secretKey: "",
                              sessionToken: "",
                              accessKeyEnv: "",
                              secretKeyEnv: "",
                            };
                      const exists = draft.targets.some((item) => item.id === id);
                      if (isNewTarget && exists) {
                        toast.error({ message: t("目标 ID 已存在") });
                        return;
                      }
                      const nextTargets = exists
                        ? draft.targets.map((item) => (item.id === id ? normalizedTarget : item))
                        : [...draft.targets, normalizedTarget];
                      update({ ...draft, targets: nextTargets });
                      setEditingTarget(null);
                    }}
                  >
                    {t("应用目标变更")}
                  </Button>
                </div>
              </div>
            </Card>
          );
        })()}
      </div>
    </Modal>
  </SettingsSection>;
});
