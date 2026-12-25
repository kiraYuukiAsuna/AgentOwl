"use client";
import { useState } from "react";
import Link from "next/link";
import { useRouter, useSearchParams } from "next/navigation";
import { ArrowUpRight, Download, Loader2, RefreshCw } from "lucide-react";
import useSWR from "swr";
import { toast } from "sonner";
import { api, useMe } from "@/lib/api/client";
import type { CollectorGroup, Connector, LarkReplyAuth } from "@/lib/api/generated/models";
import { Empty, ErrorState, Loading, Panel, reportError, Time } from "@/components/common";
import { Button } from "@/components/ui/button";
import { Field, Input, Select, Textarea } from "@/components/ui/input";
import { Dialog } from "@/components/ui/dialog";

async function larkAccounts() {
  const accounts: Connector[] = [];
  let cursor: string | undefined;
  do {
    const page = await api.connectors({ limit: 100, cursor });
    accounts.push(...(page?.items ?? []).filter((c) => c.provider === "feishu" || c.provider === "lark"));
    cursor = page?.nextCursor || undefined;
  } while (cursor);
  return accounts;
}

export function LarkCollectorPanel() {
  const { data: me } = useMe();
  const router = useRouter();
  const selected = useSearchParams().get("connector");
  const { data, error, mutate } = useSWR(["lark-accounts", me?.id], larkAccounts);
  const account = data?.find((c) => c.id === selected) ?? data?.[0];
  return (
    <Panel title="lark-cli" description="每个群可以分别选择同步身份和默认回复身份。切换身份会保留归档和同步位置。"
      action={account && (
        <Select aria-label="平台账号" className="w-auto max-w-full sm:max-w-80" value={account.id ?? ""}
          onChange={(e) => router.replace(`/settings/lark-cli?connector=${encodeURIComponent(e.target.value)}`)}>
          {data?.map((c) => <option key={c.id} value={c.id!}>{c.name} · {c.appId || "未配置应用 ID"}</option>)}
        </Select>
      )}>
      <CliVersion />
      {error ? <ErrorState error={error} retry={() => void mutate()} /> : !data ? <Loading /> : account ? <Collector key={account.id} connector={account} /> : (
        <Empty title="还没有飞书或 Lark 应用" description="先配置平台账号，再发起用户授权。"
          action={<Button asChild><Link href="/settings/connections">添加平台账号</Link></Button>} />
      )}
    </Panel>
  );
}

function CliVersion() {
  const [sending, setSending] = useState(false);
  const { data, error, mutate } = useSWR("lark-cli-version", api.larkCli, {
    refreshInterval: (state) => state?.pending ? 1500 : 30000,
    dedupingInterval: 500,
  });
  const current = data?.currentVersion;
  const latest = data?.latestVersion;
  const updating = data?.pending === "update";
  const busy = sending || !!data?.pending;

  async function run(action: "check" | "update") {
    if (action === "update" && !window.confirm(
      `确认${current ? "更新" : "安装"} lark-cli v${latest}？所有飞书和 Lark 应用共用此版本，已保存的授权将保留。`
    )) return;
    setSending(true);
    try {
      await api.manageLarkCli(action, action === "update" ? latest ?? undefined : undefined);
      await mutate();
    } catch (err) {
      reportError(err);
    } finally {
      setSending(false);
    }
  }

  if (error) return <ErrorState error={error} retry={() => void mutate()} />;
  return (
    <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border px-5 py-4 text-sm">
      <div className="min-w-0 space-y-1.5">
        <div className="flex flex-wrap items-center gap-3" role="status">
          <span className="font-medium">当前版本</span>
          <span className="font-mono">{current ? `v${current}` : current === "" ? "未安装" : "待检测"}</span>
          {data?.pending ? (
            <span className="inline-flex items-center gap-1.5 text-primary">
              <Loader2 className="size-3.5 animate-spin" />{updating ? "正在下载并校验…" : "正在检查更新…"}
            </span>
          ) : latest && !data?.errorEscaped && (
            <span className="rounded-md bg-primary/10 px-2 py-1 text-xs font-medium text-primary">
              {current === latest ? "已是最新版本" : `最新版本 v${latest}`}
            </span>
          )}
        </div>
        <p className="text-xs leading-5 text-muted-foreground">
          {data?.checkedAt ? <>上次检查 <Time value={data.checkedAt} /> · {data.source}</> : "所有应用共用同一版本，检查更新不会修改程序。"}
        </p>
        {data?.errorEscaped && !data.pending && <p role="alert" className="break-words text-red-700">{data.errorEscaped}</p>}
      </div>
      <div className="flex flex-wrap gap-2">
        <Button size="sm" variant="outline" disabled={busy || !data} onClick={() => void run("check")}>
          <RefreshCw className="size-3.5" />检查更新
        </Button>
        {data?.canUpdate && latest && (
          <Button size="sm" disabled={busy} onClick={() => void run("update")}>
            <Download className="size-3.5" />{current ? "更新至" : "安装"} v{latest}
          </Button>
        )}
      </div>
    </div>
  );
}

function Collector({ connector }: { connector: Connector }) {
  const id = connector.id!;
  const { data: me } = useMe();
  const [busy, setBusy] = useState(false);
  const { data, error, mutate } = useSWR(["lark-collector", me?.id, id], () => api.larkCollector(id), {
    refreshInterval: (v) => [v?.status, v?.replyAuth?.status].some((status) => status === "starting" || status === "waiting") || v?.groups?.some((g) => g.syncing) ? 2000 : 15000,
    dedupingInterval: 500,
  });
  const configured = connector.appId && connector.secretConfigured && !["disabled", "revoked"].includes(connector.status ?? "");

  async function authorize(action: Parameters<typeof api.changeLarkCollector>[2]) {
    if (action === "disconnect_reply" && !window.confirm("断开个人回复授权？群消息采集会继续运行。")) return;
    if (action === "disconnect" && !window.confirm("断开后，使用 CLI 采集的群将暂停同步。已归档的消息会保留。")) return;
    setBusy(true);
    try {
      await api.changeLarkCollector(id, Number(connector.version), action);
      await mutate();
    } catch (err) {
      reportError(err);
    } finally {
      setBusy(false);
    }
  }

  if (error) return <ErrorState error={error} retry={() => void mutate()} />;
  if (!data) return <Loading text="正在检查授权…" />;
  return (
    <div className="divide-y divide-border text-sm">
      {[false, true].map((reply) => {
        const auth = reply ? data.replyAuth : data;
        const status = auth?.status;
        const pending = status === "starting" || status === "waiting";
        const ready = status === "ready";
        return (
          <div key={String(reply)} className="flex flex-wrap items-center justify-between gap-3 px-5 py-4">
            <div className="min-w-0 flex-1 basis-72 space-y-1.5">
              <div className="flex flex-wrap items-center gap-2 font-medium" role="status">
                {reply ? "我的回复账号" : "只读采集账号"}
                {pending ? <Loader2 className="size-4 animate-spin" /> :
                  <span className={ready ? "size-2 rounded-full bg-primary" : "size-2 rounded-full bg-muted-foreground"} />}
                {ready ? auth?.userName || "已授权" : status === "starting" ? "正在生成授权链接" : pending ? "等待飞书确认" :
                  status === "expired" ? "授权链接已过期" : status === "failed" ? "需要重新授权" : "尚未授权"}
              </div>
              {auth?.detail && <p className="break-words text-amber-800">{auth.detail}</p>}
              <p className="text-xs leading-5 text-muted-foreground">
                {reply ? "仅你可使用，逐条确认后以本人身份回复。需要 im:message.send_as_user 和 im:message 权限。" :
                  "管理员共享，仅用于以 CLI 同步的群。授权失效时由 Bot 提醒内部值班群。"}
              </p>
              {status === "waiting" && (auth?.verificationUrl ?
                <p className="text-xs text-muted-foreground"><Time value={auth.expiresAt} /> 前有效</p> :
                <p>请由发起授权的管理员完成确认。</p>)}
            </div>
            <div className="flex flex-wrap items-center gap-2">
              {pending && auth?.verificationUrl && (
                <Button asChild><a href={auth.verificationUrl} target="_blank" rel="noreferrer noopener">
                  打开飞书确认 <ArrowUpRight className="size-4" />
                </a></Button>
              )}
              {ready || pending ? (
                <Button variant="outline" disabled={busy} onClick={() => void authorize(reply ? "disconnect_reply" : "disconnect")}>
                  {ready ? "断开授权" : "取消授权"}
                </Button>
              ) : configured ? (
                <Button disabled={busy} onClick={() => void authorize(reply ? "authorize_reply" : "authorize")}>
                  {reply ? "授权个人回复" : "授权只读采集"}
                </Button>
              ) : <Button asChild><Link href="/settings/connections">配置平台账号</Link></Button>}
            </div>
          </div>
        );
      })}
      <div className="flex flex-wrap items-center justify-between gap-2 px-5 py-3">
        <h3 className="font-semibold">群消息归档 · {data.groups?.length ?? 0}</h3>
        <div className="flex gap-2">
          <Button variant="ghost" size="sm" onClick={() => void mutate()}><RefreshCw className="size-3.5" />刷新</Button>
          <Button asChild variant="outline" size="sm"><Link href="/settings/channels">管理渠道</Link></Button>
        </div>
      </div>
      <p className="px-5 py-3 text-xs leading-5 text-muted-foreground">
        同步后，AI 在后台按话题识别问题。Bot 同步需要机器人入群并开通 <code>im:message.group_msg</code>。个人回复需本人确认。关闭回复后仍可同步和查看消息。
      </p>
      {data.groups?.length ? data.groups.map((group) => (
        <GroupRow key={group.id} channel={group} ready={data.status === "ready"} reply={data.replyAuth} refresh={mutate} />
      )) : <Empty title="还没有群聊渠道" description="在「消息渠道」添加该应用下的飞书群，群 ID 以 oc_ 开头。" />}
    </div>
  );
}

const unavailableReplyStyle = "bg-muted text-muted-foreground [&>option:enabled]:text-foreground";

function canReplyAsUser(reply?: LarkReplyAuth | null) {
  return reply?.status === "ready" && !!reply.authorizationId;
}

function GroupRow({ channel, ready, refresh, reply }: { channel: CollectorGroup; reply?: LarkReplyAuth | null; ready: boolean; refresh: () => Promise<unknown> }) {
  const [dialog, setDialog] = useState<"sync" | "timer" | null>(null);
  const [busy, setBusy] = useState(false);
  const [history, setHistory] = useState(false);
  const interval = channel.pollIntervalMinutes ?? 0;
  const [messages, setMessages] = useState(false);
  const sync = channel.larkSyncIdentity ?? ((channel.larkCliEnabled ?? channel.enabled) ? "user" : "off");
  const sender = channel.larkReplyIdentity ?? (channel.enabled ? "bot" : "user");
  const userReady = canReplyAsUser(reply);
  const canReply = sender !== "off" && (channel.enabled || userReady);
  const active = sync === "bot" || (sync === "user" && ready);

  async function configure(field: "larkSyncIdentity" | "larkReplyIdentity", value: string) {
    if (channel.syncing && !window.confirm("更改配置将中止当前任务，下次同步会从上次成功的位置继续。确认更改？")) return;
    setBusy(true);
    try {
      await api.updateSetting("channels", channel.id!, { expectedVersion: channel.version, [field]: value });
      await refresh();
      toast.success(field === "larkSyncIdentity" ? "同步身份已保存" : "默认回复身份已保存");
    } catch (err) {
      reportError(err);
    } finally {
      setBusy(false);
    }
  }
  const timer = dialog === "timer";
  const range = !channel.lastSyncedAt || history;

  async function submit(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const expectedVersion = Number(channel.version);
    setBusy(true);
    try {
      if (timer) {
        await api.updateSetting("channels", channel.id!, { expectedVersion, pollIntervalMinutes: Number(form.get("minutes")) });
        toast.success("定时同步设置已保存");
      } else {
        await api.syncLarkChannel(channel.id!, {
          expectedVersion,
          start: form.get("start") ? new Date(String(form.get("start"))).toISOString() : undefined,
          end: form.get("end") ? new Date(String(form.get("end"))).toISOString() : undefined,
        });
        toast.success("已提交同步，可在群列表查看进度");
      }
      setDialog(null);
      await refresh();
    } catch (err) {
      reportError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="px-5 py-4">
      <div className="grid items-center gap-4 sm:grid-cols-2 2xl:grid-cols-[minmax(0,1fr)_21rem_10rem_auto]">
        <div className="min-w-0">
          <p className="break-words font-medium">{channel.name}</p>
          <p className="mt-1 break-all font-mono text-xs text-muted-foreground">{channel.externalId}</p>
          {channel.botRemoved && <p className="mt-1 text-xs text-muted-foreground">机器人已退群</p>}
        </div>
        <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,9.25rem),1fr))] gap-3 [&_label>span]:block [&_select]:h-10">
          <Field label="同步身份">
            <Select value={sync} disabled={busy} aria-label={`${channel.name} 同步身份`}
              onChange={(e) => void configure("larkSyncIdentity", e.target.value)}>
              <option value="user">CLI · User</option>
              <option value="bot">Bot</option>
              <option value="off">关闭同步</option>
            </Select>
          </Field>
          <Field label="默认回复身份">
            <Select value={sender} disabled={busy} aria-label={`${channel.name} 默认回复身份`}
              className={sender === "user" && !userReady ? unavailableReplyStyle : undefined}
              onChange={(e) => void configure("larkReplyIdentity", e.target.value)}>
              <option value="bot" disabled={!!channel.botRemoved}>Bot{channel.botRemoved && " · 已退群"}</option>
              <option value="user" disabled={!userReady}>User · {userReady ? "本人" : "未授权"}</option>
              <option value="off">关闭回复</option>
            </Select>
          </Field>
        </div>
        <div className="space-y-1 text-xs text-muted-foreground">
          <p>{channel.lastSyncedAt ? <>已同步至 <Time value={channel.lastSyncedAt} /></> : "尚未同步"}</p>
          <p>{interval ? `每 ${interval} 分钟${active ? "" : "（暂停）"}` : "定时同步已关闭"}</p>
          {sync === "user" && !ready && <p className="text-amber-700">请授权只读采集</p>}
        </div>
        <div className="flex flex-wrap gap-2 2xl:grid 2xl:grid-cols-[6.25rem_repeat(2,5.25rem)]">
          <Button variant="outline" size="sm" onClick={() => setMessages(true)}>{canReply ? "查看与回复" : "查看消息"}</Button>
          <Button variant="outline" size="sm" disabled={busy || !!channel.syncing || (!interval && (!active || !channel.lastSyncedAt))}
            onClick={() => setDialog("timer")}>设置定时</Button>
          <Button size="sm" disabled={busy || !active || !!channel.syncing} onClick={() => { setHistory(false); setDialog("sync"); }}>
            {channel.syncing ? "同步中…" : channel.lastSyncedAt ? "同步消息" : "首次同步"}
          </Button>
        </div>
      </div>
      {messages && <MessageDialog channel={channel} reply={reply} close={() => setMessages(false)} />}
      {channel.pollLastError && <p role="alert" className="mt-2 break-words text-red-700">{channel.pollLastError}</p>}
      <Dialog open={dialog !== null} onOpenChange={(open) => { if (!open) setDialog(null); }}
        title={timer ? "设置定时同步" : "同步群消息"} description={`${channel.name} · ${sync === "bot" ? "Bot" : sync === "user" ? "CLI · User" : "已暂停"}`}>
        <form className="space-y-4 text-sm" onSubmit={submit}>
          {timer ? (
            <Field label="同步间隔（分钟）" hint={active ? "可填 1–1440，填 0 关闭定时同步。" : "同步已暂停，填 0 可关闭定时同步。"}>
              <Input type="number" name="minutes" required min={0} max={active ? 1440 : 0} defaultValue={active ? interval : 0} />
            </Field>
          ) : (
            <>
              {channel.lastSyncedAt && (
                <label className="flex items-center gap-2">
                  <input type="checkbox" checked={history} onChange={(e) => setHistory(e.target.checked)} />
                  补拉指定历史区间
                </label>
              )}
              {range ? (
                <div className="grid gap-3 sm:grid-cols-2">
                  <Field label="开始时间" hint="使用浏览器本地时间">
                    <Input type="datetime-local" name="start" required />
                  </Field>
                  <Field label="结束时间" hint="留空则同步到当前时间">
                    <Input type="datetime-local" name="end" />
                  </Field>
                </div>
              ) : <p>从上次同步位置增量归档至当前时间。</p>}
              <p className="text-muted-foreground">同步后，AI 按话题识别问题并合并追问。不会自动回复或通知群聊。</p>
            </>
          )}
          <Button type="submit" disabled={busy || !!channel.syncing || (!timer && !active)}>
            {timer ? "保存设置" : range ? "同步历史消息" : "增量同步"}
          </Button>
        </form>
      </Dialog>
    </div>
  );
}

const replyLabels: Record<string, string> = {
  pending: "已排队", dispatching: "发送中", succeeded: "已发送", failed: "发送失败",
  outcome_unknown: "发送结果未知，请先在飞书核对",
};

function MessageDialog({ channel, reply, close }: {
  channel: CollectorGroup; reply?: LarkReplyAuth | null; close: () => void;
}) {
  const { data: me } = useMe();
  const [query, setQuery] = useState("");
  const [selected, setSelected] = useState("");
  const [body, setBody] = useState("");
  const [busy, setBusy] = useState(false);
  const { data, error, mutate } = useSWR(["lark-messages", me?.id, channel.id, query], () => api.larkMessages(channel.id!, query), {
    refreshInterval: (v) => v?.items?.some((m) => ["pending", "dispatching"].includes(m.replyStatus ?? "")) ? 1500 : 0,
    dedupingInterval: 500,
  });
  const message = data?.items?.find((m) => m.id === selected);
  const defaultSender = channel.larkReplyIdentity ?? (channel.enabled ? "bot" : "user");
  const [override, setOverride] = useState<string>();
  const sender = override ?? defaultSender;
  const disabled = defaultSender === "off";
  const personal = sender === "user";
  const name = personal ? (reply?.userName || "本人") : "Bot";
  const userReady = canReplyAsUser(reply);
  const ready = personal ? userReady : channel.enabled;
  const sending = ["pending", "dispatching"].includes(message?.replyStatus ?? "");

  async function send() {
    if (disabled || !message || !ready || !body.trim() || busy || sending) return;
    if (!window.confirm(`确认以 ${name} 的身份在「${channel.name}」回复 ${message.senderName || message.externalId}？\n\n${body.trim()}`)) return;
    setBusy(true);
    try {
      await api.replyLarkMessage(channel.id!, {
        expectedVersion: channel.version, messageId: message.id, messageVersion: message.version,
        larkReplyIdentity: sender, authorizationId: personal ? reply?.authorizationId : undefined, body: body.trim(), confirmed: true,
      });
      setBody("");
      setOverride(undefined);
      toast.success("已提交回复，请查看发送结果");
      await mutate();
    } catch (err) {
      reportError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) close(); }} title={channel.name || "群消息"} description="显示最近 30 条匹配的归档消息。">
      <div className="space-y-4 text-sm">
        <form className="flex gap-2" onSubmit={(event) => {
          event.preventDefault();
          setQuery(String(new FormData(event.currentTarget).get("q")).trim());
          setSelected("");
        }}>
          <Input aria-label="搜索群消息" placeholder="消息内容或消息 ID" name="q" maxLength={120} />
          <Button variant="outline" type="submit">搜索</Button>
        </form>
        {error ? <ErrorState error={error} retry={() => void mutate()} /> : !data ? <Loading /> : (
          <div className="max-h-64 divide-y divide-border overflow-y-auto rounded-md border border-border">
            {!data.items?.length && <p className="p-4 text-muted-foreground">没有匹配的消息</p>}
            {data.items?.map((m) => (
              <button key={m.id} type="button" aria-pressed={m.id === selected} disabled={busy || disabled} onClick={() => setSelected(m.id!)}
                className="block w-full space-y-1 break-words px-3 py-2 text-left hover:bg-muted aria-pressed:bg-primary/10">
                <span className="block text-xs text-muted-foreground">{m.senderName || "群成员"} · <Time value={m.occurredAt} /></span>
                <span className="whitespace-pre-wrap">{m.content || m.externalId}</span>
                {m.replyStatus && <span className="block text-xs" role="status">
                  {m.replyIdentity === "bot" ? "Bot" : "User"} · {replyLabels[m.replyStatus]} {m.replyStatus === "failed" && m.replyError}
                </span>}
              </button>
            ))}
          </div>
        )}
        {disabled ? <p className="text-muted-foreground">该群已关闭回复</p> : (
          <>
            <Field label="本次回复身份">
              <Select aria-label="本次回复身份" value={sender} disabled={busy || (!userReady && !channel.enabled)}
                className={!ready ? unavailableReplyStyle : undefined}
                onChange={(e) => setOverride(e.target.value)}>
                <option disabled={!channel.enabled} value="bot">Bot{!channel.enabled && "（已关闭）"}</option>
                <option value="user" disabled={!userReady}>User · {userReady ? reply?.userName || "本人" : "未授权"}</option>
              </Select>
            </Field>
            {!ready ? <p>{personal ? "请先授权个人回复。" : "该群的 Bot 回复已关闭。"}</p> : (
              <>
                <Field label={message ? `回复 ${message.senderName || message.externalId}` : "请选择一条消息"}>
                  <Textarea rows={3} value={body} disabled={!message || busy} onChange={(e) => setBody(e.target.value)} />
                </Field>
                <Button onClick={() => void send()} disabled={busy || sending || !message || !body.trim()}>以 {name} 回复</Button>
              </>
            )}
          </>
        )}
      </div>
    </Dialog>
  );
}
