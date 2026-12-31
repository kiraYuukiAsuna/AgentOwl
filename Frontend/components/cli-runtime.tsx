"use client";
import { useState } from "react";
import useSWR from "swr";
import { api } from "@/lib/api/client";
import type { CliAuthAction, CliRuntimeItem } from "@/lib/api/generated/models";
import { ErrorState, Loading, Panel, reportError } from "@/components/common";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";

const statusLabels: Record<string, string> = {
  ready: "可在会话中执行", not_installed: "未安装", team_login_required: "等待团队账号登录",
  login_required: "等待登录", auth_not_configured: "未开放", policy_blocked: "审批策略未放行", unknown: "尚未检测",
};
const authLabels: Record<string, string> = {
  bytecloud: "团队账号", bytecloud_jwt: "团队账号（JWT 注入）", device_code: "设备码登录", api_key: "API Key", lark: "工作区授权",
};
function statusLabel(item: CliRuntimeItem) {
  if (item.executable) return statusLabels.ready;
  if (item.status === "ready") return statusLabels.policy_blocked;
  return statusLabels[item.status ?? ""] ?? item.status;
}

function CliAuthControls({ item }: { item: CliRuntimeItem }) {
  const { mutate } = useSWR("cli-runtime");
  const [busy, setBusy] = useState(false);
  const [host, setHost] = useState("");
  const [apiKey, setApiKey] = useState("");
  const version = item.authVersion ?? 0;
  const run = async (body: Omit<CliAuthAction, "expectedVersion">) => {
    if (busy) return;
    setBusy(true);
    try { await api.manageCliAuth(item.name!, { ...body, expectedVersion: version }); await mutate(); }
    catch (err) { reportError(err); await mutate(); }
    finally { setBusy(false); }
  };
  if (item.auth === "device_code") {
    const waiting = Boolean(item.verificationUrl);
    return <div className="flex flex-wrap items-center gap-2">
      {waiting ? <>
        <Button asChild size="sm"><a href={item.verificationUrl!} target="_blank" rel="noopener noreferrer">打开官方授权页</a></Button>
        <Button size="sm" variant="outline" disabled={busy} onClick={() => void run({ action: "check" })}>我已授权，检查登录</Button>
        <Button size="sm" variant="ghost" disabled={busy} onClick={() => void run({ action: "disconnect" })}>取消</Button>
      </> : item.status === "ready" ? <>
        <span className="text-muted-foreground">已登录{item.account ? `：${item.account}` : ""}{item.host ? `（${item.host}）` : ""}</span>
        <Button size="sm" variant="outline" disabled={busy} onClick={() => void run({ action: "disconnect" })}>断开</Button>
      </> : <>
        {item.name === "meegle" && <Input className="w-56" placeholder="Meegle 主机名，如 project.feishu.cn" value={host} onChange={e => setHost(e.target.value.trim())} />}
        <Button size="sm" disabled={busy || (item.name === "meegle" && !host)} onClick={() => void run({ action: "authorize", host: host || undefined })}>登录</Button>
      </>}
    </div>;
  }
  if (item.auth === "api_key") {
    return <div className="flex flex-wrap items-center gap-2">
      <Input className="w-64" type="password" autoComplete="off" placeholder={item.status === "ready" ? "API Key 已保存，输入新值可替换" : "粘贴 API Key"} value={apiKey} onChange={e => setApiKey(e.target.value.trim())} />
      <Button size="sm" disabled={busy || apiKey.length < 8} onClick={() => { void run({ action: "save_key", apiKey }); setApiKey(""); }}>保存</Button>
      {item.status === "ready" && <Button size="sm" variant="outline" disabled={busy} onClick={() => void run({ action: "disconnect" })}>清除</Button>}
    </div>;
  }
  return <span className="text-muted-foreground">{item.auth === "bytecloud" || item.auth === "bytecloud_jwt" ? "复用上方团队账号" : "—"}</span>;
}

export function CliRuntime() {
  const { data, error, mutate } = useSWR("cli-runtime", api.cliRuntime);
  const [busy, setBusy] = useState(false);
  const items = (data?.items ?? []) as CliRuntimeItem[];
  const mode = data?.policyMode ?? "manual";
  const probe = async () => {
    if (busy) return;
    setBusy(true);
    try { await api.probeCliRuntime(); setTimeout(() => void mutate(), 3000); }
    catch (err) { reportError(err); }
    finally { setBusy(false); }
  };
  return <Panel title="会话可执行的 CLI">
    {error ? <ErrorState error={error} retry={() => void mutate()} /> : !data ? <Loading /> :
      <div className="space-y-3 p-5 text-sm">
        <p role="status">
          审批策略「会话执行 CLI」当前为{mode === "auto" ? "自动批准：开发者可在 AI 会话中运行下列只读命令。" : mode === "deny" ? "禁止执行：会话中不可运行任何 CLI。" : "人工审批或未配置：会话中不可运行 CLI；如需启用，请在「审批策略」中为「会话执行 CLI」新建自动批准规则。"}
        </p>
        <div className="flex flex-wrap items-center gap-3">
          <Button variant="outline" disabled={busy} onClick={() => void probe()}>{busy ? "正在提交…" : "重新检测"}</Button>
          <span className="text-muted-foreground">{data.checkedAt ? `Worker 上次检测：${new Date(data.checkedAt).toLocaleString()}` : "Worker 尚未上报检测结果，部署后约一分钟内自动检测。"}</span>
        </div>
        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm">
            <thead className="text-muted-foreground"><tr><th className="py-1 pr-4 font-medium">CLI</th><th className="py-1 pr-4 font-medium">版本</th><th className="py-1 pr-4 font-medium">凭据</th><th className="py-1 pr-4 font-medium">状态</th><th className="py-1 font-medium">登录 / 说明</th></tr></thead>
            <tbody>
              {items.map(item => <tr key={item.name} className="border-t align-top">
                <td className="py-2 pr-4 whitespace-nowrap"><code>{item.name}</code></td>
                <td className="py-2 pr-4 whitespace-nowrap">{item.version || "—"}</td>
                <td className="py-2 pr-4 whitespace-nowrap">{authLabels[item.auth ?? ""] ?? item.auth}</td>
                <td className="py-2 pr-4 whitespace-nowrap">{statusLabel(item)}</td>
                <td className="py-2 space-y-1"><CliAuthControls item={item} />{item.summary && <p className="text-muted-foreground">{item.summary}{item.detail ? ` · ${item.detail}` : ""}</p>}</td>
              </tr>)}
            </tbody>
          </table>
        </div>
        <p className="text-muted-foreground">设备码登录在 Worker 内完成，凭据只保存在 Worker 卷的 <code>cli-profiles/</code> 目录（权限 0700）；API Key 加密存库，执行时以环境变量注入。会话中仅允许只读查询命令，含写入、部署、登录等动词或跳过确认的参数会被拒绝；每次执行都会记录审计日志。</p>
      </div>}
  </Panel>;
}
