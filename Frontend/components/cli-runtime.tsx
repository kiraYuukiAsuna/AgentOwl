"use client";
import { useState } from "react";
import useSWR from "swr";
import { api } from "@/lib/api/client";
import type { CliRuntimeItem } from "@/lib/api/generated/models";
import { ErrorState, Loading, Panel, reportError } from "@/components/common";
import { Button } from "@/components/ui/button";

const statusLabels: Record<string, string> = {
  ready: "可在会话中执行", not_installed: "未安装", team_login_required: "等待团队账号登录",
  auth_not_configured: "需单独登录或 API Key", policy_blocked: "审批策略未放行", unknown: "尚未检测",
};
const authLabels: Record<string, string> = {
  bytecloud: "团队账号", bytecloud_jwt: "团队账号（JWT 注入）", login: "单独登录", api_key: "API Key", lark: "工作区授权",
};
function statusLabel(item: CliRuntimeItem) {
  if (item.executable) return statusLabels.ready;
  if (item.status === "ready") return statusLabels.policy_blocked;
  return statusLabels[item.status ?? ""] ?? item.status;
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
            <thead className="text-muted-foreground"><tr><th className="py-1 pr-4 font-medium">CLI</th><th className="py-1 pr-4 font-medium">版本</th><th className="py-1 pr-4 font-medium">凭据</th><th className="py-1 pr-4 font-medium">状态</th><th className="py-1 font-medium">说明</th></tr></thead>
            <tbody>
              {items.map(item => <tr key={item.name} className="border-t">
                <td className="py-2 pr-4 whitespace-nowrap"><code>{item.name}</code></td>
                <td className="py-2 pr-4 whitespace-nowrap">{item.version || "—"}</td>
                <td className="py-2 pr-4 whitespace-nowrap">{authLabels[item.auth ?? ""] ?? item.auth}</td>
                <td className="py-2 pr-4 whitespace-nowrap">{statusLabel(item)}</td>
                <td className="py-2 text-muted-foreground">{item.summary}{item.detail ? ` · ${item.detail}` : ""}</td>
              </tr>)}
            </tbody>
          </table>
        </div>
        <p className="text-muted-foreground">会话中仅允许只读查询命令，含写入、部署、登录等动词或跳过确认的参数会被拒绝；每次执行都会记录审计日志。</p>
      </div>}
  </Panel>;
}
