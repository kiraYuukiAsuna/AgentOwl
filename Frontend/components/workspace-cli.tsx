"use client";
import { useState } from "react";
import useSWR from "swr";
import { api } from "@/lib/api/client";
import type { WorkspaceCLIAction } from "@/lib/api/generated/models";
import { ErrorState, Loading, Panel, reportError } from "@/components/common";
import { Button } from "@/components/ui/button";

const labels: Record<string, string> = {
  disconnected: "尚未登录", starting: "正在获取授权链接", waiting: "等待官方授权", waiting_manual: "等待官方授权",
  review: "已登录，尚未共享", awaiting_initiator: "等待发起登录的管理员确认",
  checking: "正在核对账号", verifying: "正在验证连接", unverified: "共享已暂停", ready: "团队账号已授权", expired: "授权已过期", failed: "授权失败",
};

export function WorkspaceCLI({ userId }: { userId: string }) {
  const { data, error, mutate } = useSWR(["workspace-cli", userId], api.workspaceCLI, {
    refreshInterval: current => ["starting", "checking", "waiting", "waiting_manual", "review", "awaiting_initiator", "verifying"].includes(current?.status ?? "") ? 3000 : 0,
  });
  const [busy, setBusy] = useState(false);
  const change = async (body: WorkspaceCLIAction) => {
    if (busy || !data) return;
    setBusy(true);
    try { await api.manageWorkspaceCLI({ ...body, expectedVersion: data.version }); await mutate(); }
    catch (err) { reportError(err); await mutate(); }
    finally { setBusy(false); }
  };
  const status = data?.status ?? "disconnected";
  return <Panel title="bytedcli 工作区登录">
    {error ? <ErrorState error={error} retry={() => void mutate()} /> : !data ? <Loading /> :
      <div className="max-w-xl space-y-4 p-5 text-sm">
        <p role="status">{labels[status] ?? "状态未知"}{data.account ? ` · ${data.account}` : ""}</p>
        {data.detail && <p>{data.detail}</p>}
        {["disconnected", "expired", "failed"].includes(status) ? <Button disabled={busy} onClick={() => void change({ action: "authorize" })}>登录 ByteCloud</Button> : <div className="flex flex-wrap items-center gap-2">
          {["waiting", "waiting_manual"].includes(status) && (data.verificationUrl ? <>
            <Button asChild><a href={data.verificationUrl} target="_blank" rel="noopener noreferrer">打开官方授权页</a></Button>
            {status === "waiting_manual" ? <Button disabled={busy} onClick={() => void change({ action: "check" })}>检查登录</Button> : <span>完成授权后会自动显示登录账号。</span>}
          </> : <span>请由发起登录的管理员完成确认。</span>)}
          {status === "review" && data.account && <>
            <p className="w-full">请核对：{data.account} 是否为获准共享的团队专用账号？如果是个人账号，请取消。</p>
            <Button disabled={busy} onClick={() => void change({ action: "confirm", account: data.account, dedicated: true })}>确认共享 {data.account}</Button>
          </>}
          {["ready", "unverified"].includes(status) && <Button variant="outline" disabled={busy} onClick={() => void change({ action: "check" })}>验证连接</Button>}
          <Button variant="outline" disabled={busy} onClick={() => {
            if (window.confirm("断开工作区登录并清除本机授权？")) void change({ action: "disconnect" });
          }}>断开或取消</Button>
        </div>}
      </div>}
  </Panel>;
}
