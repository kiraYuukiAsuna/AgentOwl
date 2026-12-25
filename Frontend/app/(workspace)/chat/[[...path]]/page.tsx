"use client";
import Link from "next/link";
import { useParams } from "next/navigation";
import { useState } from "react";
import useSWR from "swr";
import { Plus } from "lucide-react";
import { ChatPane } from "@/components/case-chat";
import { Empty, ErrorState, Loading, PageHeader } from "@/components/common";
import { Button } from "@/components/ui/button";
import { hasRole } from "@/lib/access";
import { api, useMe } from "@/lib/api/client";
import { cn } from "@/lib/utils";

export default function ChatPage() {
  const { data: me } = useMe();
  const { path = [] } = useParams<{ path: string[] }>();
  if (!me?.id) return <Loading />;
  if (!hasRole(me, "developer")) return <Empty title="仅开发者和管理员可使用 AI 对话" />;
  if (path.length && (path.length !== 2 || !["case", "thread"].includes(path[0]))) {
    return <Empty title="对话地址无效" action={<Link href="/chat">返回 AI 对话</Link>} />;
  }
  return <ChatWorkspace key={me.id} userId={me.id} id={path[1]} fromCase={path[0] === "case"} />;
}

function ChatWorkspace({ userId, id, fromCase }: { userId: string; id?: string; fromCase: boolean }) {
  const [cursors, setCursors] = useState([""]);
  const cursor = cursors[cursors.length - 1];
  const [draftNumber, setDraftNumber] = useState(0);
  const { data, error, mutate } = useSWR(["chat-history", userId, cursor], () => api.chats(cursor));
  function refreshHistory() {
    if (cursor) setCursors([""]);
    void mutate();
  }
  return <>
    <PageHeader title="AI 对话" />
    <p className="mb-4 text-sm text-muted-foreground">对话仅你可见，不会发到群里。请勿输入密钥或个人敏感信息。</p>
    <div className="grid items-start gap-4 lg:grid-cols-[15rem_minmax(0,1fr)]">
      <aside className="min-w-0 rounded-xl border border-border bg-card p-3" aria-label="我的对话">
        <Button asChild className="w-full"><Link href="/chat" onClick={() => { if (!id) setDraftNumber(n => n + 1); }}><Plus className="size-4" />新建对话</Link></Button>
        <h2 className="mb-2 mt-4 px-2 text-xs font-medium text-muted-foreground">历史对话</h2>
        {error ? <ErrorState error={error} retry={() => void mutate()} /> : !data ? <Loading /> :
          data.items?.length ? <nav className="max-h-40 space-y-1 overflow-y-auto lg:max-h-[55dvh]" aria-label="历史对话">
            {data.items.map(chat => {
              const selected = chat.id === id && !!chat.caseId === fromCase;
              return <Link key={`${chat.caseId ? "case" : "thread"}:${chat.id}`} href={`/chat/${chat.caseId ? "case" : "thread"}/${chat.id}`}
                aria-current={selected ? "page" : undefined}
                className={cn("block rounded-lg px-2 py-2 text-sm hover:bg-muted", selected && "bg-primary/10 font-medium text-primary")}>
                <span className="block truncate" title={chat.title ?? undefined}>{chat.title}</span>
                {chat.caseId && <span className="text-xs text-muted-foreground">关联问题</span>}
              </Link>;
            })}
          </nav> : <p className="px-2 py-3 text-sm text-muted-foreground">{cursor ? "这一页没有对话" : "发送第一条消息后，对话会保存在这里。"}</p>}
        {(!!cursor || !!data?.nextCursor) && <div className="mt-3 flex justify-between">
          <Button size="sm" variant="ghost" disabled={!cursor} onClick={() => setCursors(cursors.slice(0, -1))}>上一页</Button>
          <Button size="sm" variant="ghost" disabled={!data?.nextCursor} onClick={() => data?.nextCursor && setCursors([...cursors, data.nextCursor])}>下一页</Button>
        </div>}
      </aside>
      <ChatPane key={`${fromCase}:${id ?? `new-${draftNumber}`}`} id={id} fromCase={fromCase} userId={userId} onSent={refreshHistory} />
    </div>
  </>;
}
