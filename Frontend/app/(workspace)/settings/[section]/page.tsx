"use client";
import { Fragment, useState } from "react";
import { useParams } from "next/navigation";
import Link from "next/link";
import useSWR from "swr";
import { Switch } from "radix-ui";
import {
  Check,
  BookOpen,
  Copy,
  FilePenLine,
  Info,
  MessageSquare,
  Loader2,
  Plus,
  RefreshCw,
  Trash2,
  UsersRound,
} from "lucide-react";
import { toast } from "sonner";
import { hasRole } from "@/lib/access";
import { api, useMe } from "@/lib/api/client";
import {
  settingsSections,
  settingFields,
  settingPayload,
  changeSettingValue,
  platformNames,
  type SettingField,
} from "@/lib/settings";
import {
  PageHeader,
  Panel,
  ErrorState,
  Loading,
  Empty,
  Status,
  Time,
  reportError,
  label,
} from "@/components/common";
import { Button } from "@/components/ui/button";
import { Dialog } from "@/components/ui/dialog";
import { Input, Textarea, Select, Field } from "@/components/ui/input";
import { SearchSelect } from "@/components/search-select";
import { cn, objectData } from "@/lib/utils";
import { ConnectionCapabilities } from "@/components/connection-capabilities";
import { AuthSettingsPanel, ExecutionSettingsPanel, ModelSettingsPanel } from "@/components/runtime-settings";
import { LarkCollectorPanel } from "@/components/lark-collector";
import { WorkspaceCLI } from "@/components/workspace-cli";
import { CliRuntime } from "@/components/cli-runtime";
import type { Connector } from "@/lib/api/generated/models";

type RecordValue = Record<string, unknown>;
const navigationGroups = [
  {
    label: "消息与反馈", icon: MessageSquare, links: [
      { id: "connections", label: "平台账号" },
      { id: "channels", label: "消息渠道" },
      { id: "lark-cli", label: "lark-cli" },
      { id: "argos", label: "bytedcli" },
    ]
  },
  {
    label: "开发与知识", icon: BookOpen, links: [
      { id: "repositories", label: "代码仓库" },
      { id: "runtimeMachines", label: "运行机器" },
      { id: "sources", label: "知识来源" },
      { id: "model", label: "模型接口" },
      { id: "execution", label: "任务执行" },
    ]
  },
  {
    label: "团队与流程", icon: UsersRound, links: [
      { id: "team", label: "团队成员" },
      { id: "identities", label: "身份绑定" },
      { id: "auth", label: "登录会话" },
      { id: "routing", label: "值班安排" },
      { id: "policies", label: "审批策略" },
    ]
  },
];
export default function SettingsPage() {
  const { section } = useParams<{ section: string }>();
  const { data: me } = useMe();
  const admin = hasRole(me, "admin");
  return (
    <>
      <PageHeader
        title="设置"
      />
      <nav aria-label="设置分类" className="mb-6 grid gap-3 lg:grid-cols-[1.3fr_2fr_2fr]">
        {navigationGroups.map((group) => (
          <div
            key={group.label}
            role="group"
            aria-label={group.label}
            className="min-w-0 rounded-lg border border-border bg-card p-3"
          >
            <p className="mb-2 flex items-center gap-2 px-1 text-xs font-medium text-muted-foreground">
              <group.icon aria-hidden="true" className="size-3.5" />
              {group.label}
            </p>
            <div className="flex flex-wrap gap-1">
              {group.links.filter((link) => !["lark-cli", "argos"].includes(link.id) || admin).map((link) => (
                <Link
                  key={link.id}
                  href={`/settings/${link.id}`}
                  aria-current={section === link.id ? "page" : undefined}
                  className={cn(
                    "inline-flex min-h-9 flex-1 items-center justify-center whitespace-nowrap rounded-md border px-2 py-1.5 text-sm font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/40",
                    section === link.id
                      ? "border-primary/15 bg-primary/8 font-medium text-primary"
                      : "border-transparent text-muted-foreground hover:bg-muted hover:text-foreground",
                  )}
                >
                  {link.label}
                </Link>
              ))}
            </div>
          </div>
        ))}
      </nav>
      {section === "lark-cli" ? (
        !me ? <Loading /> : admin ? <LarkCollectorPanel /> : <Empty title="仅管理员可以管理 lark-cli" />
      ) : section === "argos" ? (
        !me ? <Loading /> : me.id && admin ? <div className="space-y-4"><WorkspaceCLI userId={me.id} /><CliRuntime /></div> : <Empty title="仅管理员可管理工作区 bytedcli" />
      ) : <SettingsSection key={section} section={section} />}
    </>
  );
}
function SettingsSection({ section }: { section: string }) {
  const config = settingsSections[section];
  const { data: me } = useMe();
  const [record, setRecord] = useState<RecordValue | null>(null);
  const [deleteRecord, setDeleteRecord] = useState<RecordValue | null>(null);
  const [forceDelete, setForceDelete] = useState(false);
  const [values, setValues] = useState<RecordValue>({});
  const [busy, setBusy] = useState(false);
  const [running, setRunning] = useState("");
  const [deleting, setDeleting] = useState("");
  const [capabilityId, setCapabilityId] = useState<string | null>(null);
  const { data, error, isLoading, mutate } = useSWR<
    Awaited<ReturnType<typeof api.listSettings>>
  >(
    config ? ["settings", config.resource] : null,
    () => api.listSettings(config.resource, { limit: 100 }),
    { refreshInterval: ["connections", "channels"].includes(section) ? 5000 : 0 },
  );
  const { data: people } = useSWR("principals", () =>
    api.principals({ limit: 100 }),
  );
  const { data: connectors } = useSWR("connectors-options", () =>
    api.connectors({ limit: 100 }),
  );
  const { data: channels } = useSWR("channels-options", () =>
    api.channels({ limit: 100 }),
  );
  const { data: repos } = useSWR("repositories", () =>
    api.repositories({ limit: 100 }),
  );
  const { data: runtimeMachines } = useSWR("runtime-machines", () =>
    api.runtimeMachines({ limit: 100 }),
  );
  const lookups: Record<string, Array<{ id?: string | null; name?: string | null; provider?: string | null }>> = {
    principals: people?.items ?? [],
    connectors: connectors?.items ?? [],
    channels: channels?.items ?? [],
    repositories: repos?.items ?? [],
    runtimeMachines: runtimeMachines?.items ?? [],
  };
  const fields = settingFields(section, values, connectors?.items ?? []).map(field => section === "policies" && values.kind === "create_task" && field.key === "allowedPaths" ? { ...field, hint: "", options: (repos?.items?.find(repo => repo.id === values.repositoryId)?.allowedPaths ?? []).map(path => ({value:path,label:path})) } : field);
  const providerName = platformNames[String(values.provider)] || "平台";
  function changeValue(key: string, value: unknown) {
    setValues((current) => changeSettingValue(section, current, key, value));
  }
  const admin =
    hasRole(me, "admin") || (section === "sources" && hasRole(me, "knowledge"));
  const capabilityRecord =
    section === "connections"
      ? (data?.items as Connector[] | undefined)?.find(
        (item) => item.id === capabilityId,
      )
      : undefined;
  function options(field: SettingField) {
    if (!field.lookup) return field.options ?? [];
    return lookups[field.lookup]
      .filter(item => !["notificationChannelId", "notifyChannelId"].includes(field.key) || (item.id !== record?.id && channels?.items?.some(channel => channel.id === item.id && channel.enabled && channel.visibility === "internal")))
      .filter(item => field.key !== "sponsorPrincipalId" || people?.items?.some(person => person.id === item.id && person.active && hasRole(person, "developer") && (hasRole(person,"admin") || ((person.channelIds?.includes("*") || person.channelIds?.includes(String(values.channelId))) && (person.repositoryIds?.includes("*") || person.repositoryIds?.includes(String(values.repositoryId)))))))
      .filter((item: { id?: string | null; name?: string | null; provider?: string | null }) => section !== "sources" || field.lookup !== "connectors" ||
        ("provider" in item && ["feishu", "lark"].includes(String(item.provider))))
      .map((item: { id?: string | null; name?: string | null; provider?: string | null }) => ({
        value: item.id ?? "",
        label: field.lookup === "connectors" && "provider" in item
          ? `${item.name || item.id} · ${platformNames[String(item.provider)] || item.provider}`
          : item.name || item.id || "",
      }));
  }
  function edit(r: RecordValue) {
    setRecord(r);
    const next: RecordValue = {};
    for (const f of config.fields) {
      next[f.key] =
        f.kind === "password"
          ? ""
          : f.kind === "json"
            ? JSON.stringify(
              objectData(
                r[f.key] as
                { additionalData?: Record<string, unknown> } | undefined,
              ),
              null,
              2,
            )
            : (r[f.key] ??
              f.default ??
              (f.kind === "boolean" ? false : f.kind === "lines" ? [] : ""));
    }
    if (section === "policies" && r.expiresAt) { const date = new Date(String(r.expiresAt)); if (Number.isFinite(date.getTime())) next.expiresAt = new Date(date.getTime() - date.getTimezoneOffset()*60000).toISOString().slice(0,16); }
    if (section === "policies" && !r.id) next.senderTypes = ["human"];
    if (section === "channels") {
      next.lastSyncedAt = r.lastSyncedAt;
      next.botRemoved = r.botRemoved;
      next.larkEventsEnabled = r.larkEventsEnabled ?? (r.botRemoved || next.enabled);
    }
    setValues(next);
  }
  async function save(e: React.FormEvent) {
    e.preventDefault();
    let body: RecordValue;
    try {
      body = settingPayload(section, values, connectors?.items ?? []);
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "请检查填写内容");
      return;
    }
    setBusy(true);
    try {
      if (record?.id)
        await api.updateSetting(config.resource, String(record.id), {
          ...body,
          expectedVersion: record.version ?? 0,
        });
      else await api.createSetting(config.resource, body);
      toast.success("配置已保存");
      setRecord(null);
      await mutate();
    } catch (err) {
      reportError(err);
    } finally {
      setBusy(false);
    }
  }
  async function removeSetting() {
    if (!deleteRecord?.id) return;
    const id = String(deleteRecord.id);
    setDeleting(id);
    try {
      const latest = await mutate();
      const current = (latest?.items ?? data?.items ?? []).find(
        (item) => String((item as RecordValue).id) === id,
      ) as RecordValue | undefined;
      if (!current) {
        toast.success("配置已删除");
        setDeleteRecord(null);
        return;
      }
      await api.deleteSetting(config.resource, id, {
        expectedVersion: Number(current.version ?? deleteRecord.version ?? 0),
        force: forceDelete,
      });
      toast.success("配置已删除");
      setDeleteRecord(null);
      await mutate();
    } catch (err) {
      reportError(err);
    } finally {
      setDeleting("");
    }
  }
  async function extra(r: RecordValue) {
    setRunning(String(r.id));
    try {
      const result = await api.settingAction(
        config.resource,
        String(r.id),
        config.action ?? "sync",
        { expectedVersion: Number(r.version ?? 0) },
      );
      if (result && "message" in result)
        toast.success(result.message || "任务已提交");
      else toast.success("任务已提交");
      await mutate();
    } catch (e) {
      reportError(e);
    } finally {
      setRunning("");
    }
  }
  function renderFields(items: SettingField[]) {
    return items.filter((f) => !(section === "connections" && record?.id && f.key === "provider")).map((f, index, visibleFields) => (
      <Fragment key={f.key}>
        {f.group && f.group !== visibleFields[index - 1]?.group && (
          <h3 className="border-t border-border pt-4 text-xs font-semibold text-muted-foreground">{f.group}</h3>
        )}
        <Field
          key={f.key}
          label={`${f.label}${f.required ? " *" : ""}`}
          hint={f.hint}
          group={f.kind === "lines" && Boolean(f.lookup || f.options)}
        >
          {f.kind === "boolean" ? (
            <Switch.Root
              checked={Boolean(values[f.key])}
              onCheckedChange={(v) =>
                changeValue(f.key, v)
              }
              className="relative ml-3 h-6 w-10 rounded-full bg-stone-200 align-middle transition data-[state=checked]:bg-primary"
            >
              <Switch.Thumb className="block size-4 translate-x-1 rounded-full bg-white shadow transition data-[state=checked]:translate-x-5" />
            </Switch.Root>
          ) : f.kind === "lines" && (f.lookup || f.options) ? (
            <div className="max-h-40 space-y-2 overflow-y-auto rounded-lg border border-border p-3">
              {options(f).length ? (
                options(f).map((o: { value: string; label: string }) => (
                  <label
                    key={o.value}
                    className="flex items-center gap-2 text-xs"
                  >
                    <input
                      type="checkbox"
                      className="accent-primary"
                      checked={
                        Array.isArray(values[f.key]) &&
                        (values[f.key] as string[]).includes(o.value)
                      }
                      onChange={(e) => {
                        const existing = Array.isArray(values[f.key])
                          ? (values[f.key] as string[])
                          : [];
                        changeValue(f.key, e.target.checked
                          ? [...existing, o.value]
                          : existing.filter((v) => v !== o.value));
                      }}
                    />
                    {o.label}
                  </label>
                ))
              ) : (
                <p className="text-xs text-muted-foreground">
                  暂无选项
                </p>
              )}
            </div>
          ) : f.lookup ? (
            <SearchSelect
              value={String(values[f.key] ?? "")}
              onChange={(v) => changeValue(f.key, v)}
              options={[
              ...(f.required ? [] : [{ value: "", label: f.key === "notificationChannelId" ? "使用值班通知渠道" : section === "connections" && f.key === "repositoryId" ? "手动填写仓库" : "不指定" }]),
                ...options(f),
              ]}
            placeholder={f.key === "notificationChannelId" ? "使用值班通知渠道" : section === "connections" && f.key === "repositoryId" ? "手动填写仓库" : `选择${f.label}`}
            />
          ) : f.kind === "select" ? (
            <Select
              disabled={f.disabled}
              className="disabled:cursor-not-allowed disabled:bg-muted disabled:text-muted-foreground"
              value={String(values[f.key] ?? "")}
              onChange={(e) =>
                changeValue(f.key, e.target.value)
              }
              required={f.required}
            >
              {values[f.key] &&
                !f.options?.some((o) => o.value === values[f.key]) ? (
                <option value={String(values[f.key])}>
                  {label(String(values[f.key]))}{section === "channels" && f.key === "replyMode" ? "（此平台不支持，请重新选择）" : ""}
                </option>
              ) : null}
              {f.options?.map((o) => (
                <option key={o.value} value={o.value}>
                  {o.label}
                </option>
              ))}
            </Select>
          ) : f.kind === "textarea" ||
            f.kind === "lines" ||
            f.kind === "json" ? (
            <Textarea
              value={
                Array.isArray(values[f.key])
                  ? (values[f.key] as string[]).join("\n")
                  : String(values[f.key] ?? "")
              }
              onChange={(e) =>
                changeValue(f.key, f.kind === "lines"
                  ? e.target.value.split("\n") : e.target.value)
              }
              placeholder={f.placeholder}
              required={f.required}
              className="min-h-20 font-mono text-xs"
            />
          ) : (
            <Input
              type={
                section === "policies" && f.key === "expiresAt" ? "datetime-local" : f.kind === "password"
                  ? "password"
                  : f.kind === "number"
                    ? "number"
                    : "text"
              }
              autoComplete={
                f.kind === "password" ? "new-password" : "off"
              }
              value={String(values[f.key] ?? "")}
              onChange={(e) =>
                changeValue(f.key, e.target.value)
              }
              placeholder={
                f.kind === "password" && record?.id
                  ? "留空保持不变"
                  : f.placeholder
              }
              required={f.required}
              min={f.kind === "number" ? 0 : undefined}
            />
          )}
        </Field>
      </Fragment>
    ));
  }

  return (
    <>
      {section === "model" ? (
        <ModelSettingsPanel />
      ) : section === "execution" ? (
        <ExecutionSettingsPanel />
      ) : section === "auth" ? (
        <AuthSettingsPanel />
      ) : config ? (
        <Panel
          title={config.title}
          action={
            admin && (section === "connections" ? (
              <div className="flex flex-wrap gap-2">
                <Button variant="outline" size="sm" onClick={() => edit({ provider: "feishu" })}>
                  <Plus className="size-3.5" />飞书 / Lark
                </Button>
                <Button variant="outline" size="sm" onClick={() => edit({ provider: "github" })}>
                  <Plus className="size-3.5" />GitHub
                </Button>
              </div>
            ) : (
              <Button size="sm" onClick={() => edit({})}>
                <Plus className="size-3.5" />新增
              </Button>
            ))
          }
        >
          {!admin && (
            <div className="border-b border-border bg-muted/50 px-5 py-3 text-xs text-muted-foreground">
              当前为只读模式，仅管理员可修改此配置。
            </div>
          )}
          {isLoading ? (
            <Loading />
          ) : error ? (
            <ErrorState error={error} retry={() => void mutate()} />
          ) : data?.items?.length ? (
            <div className="overflow-x-auto">
              <table className="w-full text-left text-sm">
                <thead className="whitespace-nowrap border-b border-border bg-muted/35 text-sm text-muted-foreground">
                  <tr>
                    {config.columns.map((c) => (
                      <th key={c.key} className="px-3 py-3 font-medium">
                        {c.label}
                      </th>
                    ))}
                    <th className="px-3 py-3 text-right font-medium">操作</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border">
                  {data.items.map((raw) => {
                    const r = raw as unknown as RecordValue;
                    const account = section === "connections" ? (raw as Connector)
                      : section === "channels" && String(r.externalId).startsWith("oc_") && !r.private
                        ? connectors?.items?.find((item) => item.id === r.connectorId) : undefined;
                    const larkGroup = section === "channels" && (account?.provider === "feishu" || account?.provider === "lark");
                    const eventsEnabled = r.enabled && r.larkEventsEnabled !== false;
                    function renderCell(key: string) {
                      if (larkGroup && key === "replyMode" && !eventsEnabled) {
                        return <span className="text-xs text-muted-foreground" title="Bot 实时事件已暂停">{label(String(r.replyMode ?? ""))}（已暂停）</span>;
                      }
                      if (larkGroup && key === "enabled") {
                        const sync = r.larkSyncIdentity ?? ((r.larkCliEnabled ?? r.enabled) ? "user" : "off");
                        const reply = r.larkReplyIdentity ?? (r.enabled ? "bot" : "user");
                        return <span className="whitespace-nowrap">同步 {sync === "bot" ? "Bot" : sync === "user" ? "CLI" : "关闭"} · 实时事件 {eventsEnabled ? "开启" : "关闭"}<br />回复 {reply === "bot" ? "Bot" : reply === "user" ? "User" : "关闭"}</span>;
                      }
                      if (section === "policies" && key === "notificationEnabled") {
                        return r.notificationEnabled === false ? "关闭" : "开启";
                      }
                      if (section === "policies" && key === "scope") {
                        if (r.kind === "create_task") {
                          const channelName = channels?.items?.find((ch) => ch.id === r.channelId)?.name || "渠道已移除";
                          const repoName = repos?.items?.find((repo) => repo.id === r.repositoryId)?.name || "仓库已移除";
                          return `${channelName} → ${repoName}`;
                        }
                        if (r.kind === "reply_send") {
                          return Array.isArray(r.channelIds) && r.channelIds.length
                            ? r.channelIds.map((id) => channels?.items?.find((ch) => ch.id === id)?.name || "渠道已移除").join("、")
                            : "全部渠道";
                        }
                        if (r.kind === "knowledge_publish") return "全部知识";
                        return Array.isArray(r.repositoryIds) && r.repositoryIds.length
                          ? r.repositoryIds.map((id) => repos?.items?.find((repo) => repo.id === id)?.name || "仓库已移除").join("、")
                          : "全部仓库";
                      }
                      if (section === "team" && key === "roles") {
                        return Array.isArray(r.roles) ? r.roles.map((role: string) => label(role)).join("、") : "";
                      }
                      if (section === "policies" && key === "enabled" && r.enabled && r.expiresAt && new Date(String(r.expiresAt)).getTime() <= Date.now()) {
                        return "已过期";
                      }
                      if (["status", "mode", "replyMode"].includes(key)) {
                        return <Status value={String(r[key] ?? "")} />;
                      }
                      if (key === "wsStatus") {
                        if (r.provider === "github") return "—";
                        if (!r.wsEnabled) return "未启用";
                        if (!r.wsCheckedAt || Date.now() - new Date(String(r.wsCheckedAt)).getTime() > 45000) return "连接状态未知";
                        if (r.wsStatus === "connected") return "已连接";
                        if (r.wsStatus === "error") return String(r.wsError || "连接失败");
                        return "连接中";
                      }
                      if (key === "pollIntervalMinutes") {
                        const provider = connectors?.items?.find((item) => item.id === r.connectorId)?.provider ?? "";
                        if (provider !== "github" && !r.lastSyncedAt) return "—";
                        return Number(r[key] ?? 0) > 0 ? `每 ${r[key]} 分钟` : "关闭";
                      }
                      if (key.endsWith("At")) {
                        return <Time value={r[key] as string} />;
                      }
                      if (typeof r[key] === "boolean") {
                        return (
                          <span className={cn("inline-flex items-center gap-1.5", r[key] ? "text-primary" : "text-muted-foreground")}>
                            {r[key] ? <Check className="size-3" /> : null}
                            {key === "secretConfigured" ? (r[key] ? "已配置" : "未配置") : r[key] ? "已启用" : "已停用"}
                          </span>
                        );
                      }
                      if (["primaryId", "backupId", "principalId"].includes(key)) {
                        return people?.items?.find((p) => p.id === r[key])?.name || String(r[key] || "—");
                      }
                      if (key === "id" && section === "runtimeMachines") {
                        return (
                          <div className="flex items-center gap-2">
                            <code className="select-all rounded bg-muted px-2 py-1 font-mono text-[11px] text-muted-foreground">
                              {String(r.id || "—")}
                            </code>
                            {typeof r.id === "string" && (
                              <Button
                                type="button"
                                variant="ghost"
                                size="sm"
                                onClick={() =>
                                  void navigator.clipboard.writeText(String(r.id)).then(
                                    () => toast.success("机器 ID 已复制"),
                                    () => toast.error("复制失败，请手动选择 ID"),
                                  )
                                }
                              >
                                <Copy className="size-3.5" />
                                复制
                              </Button>
                            )}
                          </div>
                        );
                      }
                      if (key === "provider") {
                        return platformNames[String(r[key])] || String(r[key] || "—");
                      }
                      if (key === "kind") {
                        return config.fields.find((field) => field.key === key)?.options?.find((option) => option.value === r[key])?.label || String(r[key] || "—");
                      }
                      return String(r[key] || "—");
                    }
                    return (
                      <tr key={String(r.id)} className="table-row">
                        {config.columns.map((c) => (
                          <td
                            key={c.key}
                            className={
                              c.key === "lastError"
                                ? "min-w-56 max-w-md whitespace-normal break-words px-3 py-4 text-red-700"
                                : c.key === "id" && section === "runtimeMachines"
                                  ? "min-w-96 px-3 py-4"
                                  : "max-w-64 truncate px-3 py-4"
                            }
                          >
                            {renderCell(c.key)}
                          </td>
                        ))}
                        <td className="px-3 py-3">
                          <div className="flex justify-end gap-1">
                            {section === "connections" && (
                              <Button
                                variant="ghost"
                                size="sm"
                                onClick={() => setCapabilityId(String(r.id))}
                              >
                                <Info className="size-3.5" />
                                检查结果
                              </Button>
                            )}
                            {admin && account && (account.provider === "feishu" || account.provider === "lark") && (
                              <Button asChild variant="ghost" size="sm">
                                <Link href={{ pathname: "/settings/lark-cli", query: { connector: account.id } }}>lark-cli</Link>
                              </Button>
                            )}
                            {config.action && admin && (section !== "channels" || connectors?.items?.find((item) => item.id === r.connectorId)?.provider === "github") && (
                              <Button
                                variant="ghost"
                                size="sm"
                                disabled={!!running}
                                onClick={() => void extra(r)}
                              >
                                {running === r.id ? (
                                  <Loader2 className="size-3.5 animate-spin" />
                                ) : (
                                  <RefreshCw className="size-3.5" />
                                )}
                                {config.action === "verify" ? "检查接入" : "同步"}
                              </Button>
                            )}
                            {admin && (
                              <Button
                                variant="ghost"
                                size="sm"
                                onClick={() => edit(r)}
                              >
                                <FilePenLine className="size-3.5" />
                                编辑
                              </Button>
                            )}
                            {admin && (
                              <Button
                                variant="destructive"
                                size="sm"
                                disabled={!!deleting}
                                onClick={() => setDeleteRecord(r)}
                              >
                                {deleting === r.id ? (
                                  <Loader2 className="size-3.5 animate-spin" />
                                ) : (
                                  <Trash2 className="size-3.5" />
                                )}
                                删除
                              </Button>
                            )}
                          </div>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          ) : (
            <Empty
              title={`暂无${config.title}`}
              action={
                admin && section !== "connections" && (
                  <Button variant="outline" size="sm" onClick={() => edit({})}>
                    <Plus className="size-3.5" />
                    添加配置
                  </Button>
                )
              }
            />
          )}
        </Panel>
      ) : (
        <Empty title="未找到设置项" />
      )}
      <Dialog
        open={capabilityId !== null}
        onOpenChange={(open) => {
          if (!open) setCapabilityId(null);
        }}
        title={`${capabilityRecord?.name || "平台账号"} · 检查结果`}
      >
        {capabilityRecord ? (
          <ConnectionCapabilities
            record={capabilityRecord}
            channelNames={
              new Map(
                (channels?.items ?? []).map((channel) => [
                  channel.id ?? "",
                  channel.name || channel.id || "",
                ]),
              )
            }
          />
        ) : (
          <Empty title="未找到该平台账号，请刷新页面后重试" />
        )}
      </Dialog>
      {config && (
        <>
          <Dialog
            open={record !== null}
            onOpenChange={(o) => {
              if (!o) setRecord(null);
            }}
            title={section === "connections"
              ? `${record?.id ? "编辑" : "添加"}${providerName}账号`
              : `${record?.id ? "编辑" : "新增"}${config.title}`}
          >
            <form onSubmit={save} className="space-y-4">
              {renderFields(fields.filter((field) => !field.advanced))}
              {fields.some((field) => field.advanced) && (
                <details className="rounded-lg border border-border p-4">
                  <summary className="cursor-pointer text-sm font-medium">高级设置</summary>
                  <div className="mt-4 space-y-4">{renderFields(fields.filter((field) => field.advanced))}</div>
                </details>
              )}
              <div className="flex justify-end gap-2 border-t border-border pt-4">
                <Button
                  variant="ghost"
                  type="button"
                  onClick={() => setRecord(null)}
                >
                  取消
                </Button>
                <Button type="submit" disabled={busy}>
                  {busy && <Loader2 className="size-4 animate-spin" />}保存
                </Button>
              </div>
            </form>
          </Dialog>
          <Dialog
            open={deleteRecord !== null}
            onOpenChange={(open) => {
              if (!open && !deleting) {
                setDeleteRecord(null);
                setForceDelete(false);
              }
            }}
            title={`删除${config.title}`}
            description="删除后无法恢复，请谨慎操作。"
          >
            <div className="space-y-4">
              <p className="text-sm leading-6 text-muted-foreground">
                确认删除“{String(deleteRecord?.name ?? deleteRecord?.email ?? deleteRecord?.id ?? "此配置")}”？
              </p>
              <label className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50/60 p-3 text-sm text-red-800">
                <input
                  type="checkbox"
                  className="mt-1 accent-red-600"
                  checked={forceDelete}
                  onChange={(event) => setForceDelete(event.target.checked)}
                  disabled={!!deleting}
                />
                <span>
                  强制删除并解除关联（包括渠道授权、值班通知和审批策略；历史操作记录仍会保留）。
                </span>
              </label>
              <div className="flex justify-end gap-2 border-t border-border pt-4">
                <Button variant="ghost" type="button" onClick={() => { setDeleteRecord(null); setForceDelete(false); }} disabled={!!deleting}>
                  取消
                </Button>
                <Button variant="destructive" type="button" disabled={!!deleting} onClick={() => void removeSetting()}>
                  {deleting && <Loader2 className="size-4 animate-spin" />}{forceDelete ? "确认强制删除" : "确认删除"}
                </Button>
              </div>
            </div>
          </Dialog>
        </>
      )}
    </>
  );
}
